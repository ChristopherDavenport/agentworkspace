package container

// A group: containers of one owner that share a network of their own and reach each
// other on it by name, and nothing else through it. The network is made by the first
// member to join and removed by the last to leave, under one lock of the lock directory,
// so no process has to outlive the members. Every member stays on what other networks its
// configuration gives it: the egress sidecar and the services are never on the group's.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

const (
	// groupLabel is the label of a group's network, with the group's name as its value,
	// and of a member, with the network's name.
	groupLabel = label + ".group"
	// groupMemberLabel is the label of a member with its name in the group.
	groupMemberLabel = groupLabel + ".member"
	// groupSuffix ends the name of every group's network. It is not "-net", which would
	// make the sweep read it as a box's own.
	groupSuffix = "-group"
	// GroupDomain is the domain of the members' names, <member>.internal. A member of
	// network allow has the proxy variables set, and its bypass list takes a domain, where
	// it could not take the names of members that join later. No service's name lies in it,
	// and the top-level domain is reserved for private use, so no host outside is hidden by it.
	GroupDomain = "internal"
	// groupLockFile is the lock of every group's network in a lock directory. It is no
	// container's lock file, which ends in .lock, and it is never removed.
	groupLockFile = "groups"
)

// groupLockPoll is how often a join or a leave asks for the lock another one holds.
var groupLockPoll = 20 * time.Millisecond

// groupLeaveWait bounds a leave: the wait for a join under way, which holds the lock over
// its docker run, and the docker calls after it.
const groupLeaveWait = 30 * time.Second

// groupNetworkName is the name of a group's network.
var groupNetworkName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*` + groupSuffix + `$`)

// Group is a container's place in a group: the containers of one owner that name the same
// Network reach each other as <Member>.internal (GroupDomain), on every port.
type Group struct {
	// Network is the docker network of the group (GroupNetworkName). The first member
	// makes it and the last to leave removes it.
	Network string `json:"network"`
	// Name is what the group is called, in the place statement.
	Name string `json:"name"`
	// Member is the container's name in the group, which no other member has. Name and
	// Member are what a PlaceGroup's may be.
	Member string `json:"member"`
}

// GroupNetworkName is the name of the docker network of the group named name among those
// of scope, which tells one caller's groups from another's of the same name.
func GroupNetworkName(scope, name string) string {
	return "agentworkspace-" + scope + "-" + name + groupSuffix
}

// check reports every way g cannot be the group of the container c, joined.
func (g *Group) check(c Config) error {
	var errs []error
	if !groupNetworkName.MatchString(g.Network) {
		errs = append(errs, fmt.Errorf("container: group network %q is not a network name ending in %s", g.Network, groupSuffix))
	}
	if err := (workspace.PlaceGroup{Name: g.Name, Member: g.Member}).Check(); err != nil {
		errs = append(errs, err)
	}
	if strings.HasSuffix(strings.ToLower(c.Name), "."+GroupDomain) {
		// Docker's resolver answers a container's own name too, beside its aliases.
		errs = append(errs, fmt.Errorf("container: a member of a group is not named %q: it would answer for the member of that name", c.Name))
	}
	if c.ServicesOf != "" {
		errs = append(errs, errors.New("container: a container on another place's service network joins no group"))
	}
	if c.Runtime != RuntimeRunc {
		// Docker answers a container's name lookups through a rule in the container's own
		// network namespace, which gVisor's and Kata's network stacks do not see.
		errs = append(errs, fmt.Errorf("container: a group needs the runtime runc: under %s the members' names do not resolve", c.Runtime))
	}
	return errors.Join(errs...)
}

// note is what the place statement says of the group: the container's own part in it, and
// how the others are found, never who they are.
func (g Group) note() string {
	return fmt.Sprintf("the place is %q in the group %q, a network its members share: each reaches the others at http://<name>.%s:<port>, on any port, and this one is %s.%s; "+
		"a server here must listen on 0.0.0.0, not on localhost, to be reached; nothing else is on that network, and it has no route out",
		g.Member, g.Name, GroupDomain, g.Member, GroupDomain)
}

// Left is p, the statement of a place that was in the group, once it is in none.
func (g Group) Left(p workspace.Place) workspace.Place {
	p.Notes = slices.DeleteFunc(slices.Clone(p.Notes), func(n workspace.Note) bool { return n.Text == g.note() })
	if p.Network != nil && p.Network.Mode == workspace.NetworkInternal && len(p.Services) == 0 {
		n := *p.Network
		n.Mode = workspace.NetworkNone
		p.Network = &n
	}
	return p
}

// args are docker's arguments that join the container to its group. The group's network
// comes after any other the container has (specArgs), so it is never the one docker reads
// the container's mode from, unless it is the only one.
func (g *Group) args() []string {
	return []string{
		"--network", "name=" + g.Network + ",alias=" + g.Member + "." + GroupDomain,
		// A member on two networks forwards nothing from one to the other.
		"--sysctl", "net.ipv4.ip_forward=0",
	}
}

// labels are the labels a member of the group carries.
func (g *Group) labels() map[string]string {
	return map[string]string{groupLabel: g.Network, groupMemberLabel: g.Member}
}

// lockGroups takes the lock of dir's groups, waiting for a join or a leave under way.
func lockGroups(ctx context.Context, dir string) (unlockGroups func(), err error) {
	for {
		f, err := tryLock(filepath.Join(dir, groupLockFile), true)
		if err == nil {
			return func() { _ = unlock(f) }, nil
		}
		if !errors.Is(err, ErrLocked) {
			return nil, fmt.Errorf("container: lock the groups: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("container: waiting for another member to join or leave: %w", ctx.Err())
		case <-time.After(groupLockPoll):
		}
	}
}

// joinGroup makes the network of c's group when it has none, and checks that c may join:
// the network is this owner's and has no route out, and no member has c's name.
// It returns holding the groups' lock, which the caller gives back once docker has made
// the container, or has failed to: until then the network has no member that keeps a
// leaving one from removing it.
func joinGroup(ctx context.Context, d Docker, dir, owner string, c Config) (done func(), err error) {
	if err := checkEngine(ctx, d); err != nil {
		return nil, err
	}
	release, err := lockGroups(ctx, dir)
	if err != nil {
		return nil, err
	}
	if err := openGroup(ctx, d, owner, c); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// openGroup is joinGroup under the groups' lock.
func openGroup(ctx context.Context, d Docker, owner string, c Config) error {
	g := c.Group
	_, have, found, err := findNetwork(ctx, d, g.Network)
	switch {
	case err != nil:
		return err
	case found && have != owner:
		return fmt.Errorf("container: the network %q is not this owner's", g.Network)
	case !found:
		if _, err := dockerOutput(ctx, d, networkCreateArgs(g.Network, owner, map[string]string{groupLabel: g.Name}), nil); err != nil {
			return fmt.Errorf("container: making the network %s: %w", g.Network, err)
		}
	}
	if err := checkClosedNetwork(ctx, d, g.Network); err != nil {
		return err
	}
	return checkGroupName(ctx, d, g)
}

// checkGroupName refuses a name another member has: docker would answer with either.
func checkGroupName(ctx context.Context, d Docker, g *Group) error {
	out, err := dockerOutput(ctx, d, []string{"ps", "-a", "--filter", "network=" + g.Network, "--format", `{{.Label "` + groupMemberLabel + `"}}`}, nil)
	if err != nil {
		return fmt.Errorf("container: the members of the group %q: %w", g.Name, err)
	}
	if slices.Contains(lines(out), g.Member) {
		return fmt.Errorf("container: the group %q already has a member named %q; choose another name", g.Name, g.Member)
	}
	return nil
}

// leaveGroup removes the group network named network when no container, running or
// stopped, is on it: the last member to leave removes it, whoever made it. It does
// nothing for "", for a network that is gone and for another owner's. It runs on a context
// of its own (groupLeaveWait): the member is gone by then, and a cancelled caller would
// leave its network behind.
func leaveGroup(ctx context.Context, d Docker, dir, owner, network string) error {
	if network == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), groupLeaveWait)
	defer cancel()
	done, err := lockGroups(ctx, dir)
	if err != nil {
		return err
	}
	defer done()
	return removeEmptyGroup(ctx, d, owner, network)
}

// removeEmptyGroup is leaveGroup under the groups' lock.
func removeEmptyGroup(ctx context.Context, d Docker, owner, network string) error {
	id, have, found, err := findNetwork(ctx, d, network)
	if err != nil || !found || have != owner {
		return err
	}
	// Docker removes a network that only stopped containers are on, and they never start
	// again, so it is asked who is on it first.
	out, err := dockerOutput(ctx, d, []string{"ps", "-aq", "--filter", "network=" + network}, nil)
	if err != nil {
		return fmt.Errorf("container: the members on the network %s: %w", network, err)
	}
	if len(lines(out)) > 0 {
		return nil
	}
	if _, err := dockerOutput(ctx, d, []string{"network", "rm", id}, nil); err != nil && !missingNetwork(err) {
		return fmt.Errorf("container: removing the network %s: %w", network, err)
	}
	return nil
}

// LeaveGroup takes the stopped container id out of its group, and removes the group's
// network when it was the last on it. The container can then start again, in no group: the
// others may be gone by then, and a stopped container on a network that is gone never
// starts. It does nothing for a container in no group and for one docker no longer has.
// Container.Stop does it; a caller that stopped a container by other means calls it.
func LeaveGroup(ctx context.Context, id string, opts ...Option) error {
	o := newOptions(opts)
	dir, owner, err := o.scope()
	if err != nil {
		return err
	}
	in, err := inspect(ctx, o.docker, id)
	if noSuchContainer(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return detachGroup(ctx, o.docker, dir, owner, id, in.Labels[groupLabel])
}

// detachGroup is LeaveGroup for the container id, whose label names network ("" for none).
func detachGroup(ctx context.Context, d Docker, dir, owner, id, network string) error {
	if network == "" {
		return nil
	}
	_, err := dockerOutput(ctx, d, []string{"network", "disconnect", network, id}, nil)
	if err != nil && !missingNetwork(err) && !noSuchContainer(err) && !strings.Contains(err.Error(), "is not connected") {
		return fmt.Errorf("container: leaving the network %s: %w", network, err)
	}
	return leaveGroup(ctx, d, dir, owner, network)
}

// SweepGroups removes the group networks of the lock directory's owner that no container is
// on, as a member killed while it joined leaves one. Sweep does it too.
func SweepGroups(ctx context.Context, opts ...Option) error {
	o := newOptions(opts)
	dir, owner, err := o.scope()
	if err != nil {
		return err
	}
	return sweepGroups(ctx, o.docker, dir, owner)
}

func sweepGroups(ctx context.Context, d Docker, dir, owner string) error {
	if _, err := os.Stat(filepath.Join(dir, groupLockFile)); errors.Is(err, os.ErrNotExist) {
		return nil // no group was ever joined from this directory
	}
	nets, err := listOwnNetworks(ctx, d, owner, groupSuffix)
	if err != nil || len(nets) == 0 {
		return err
	}
	done, err := lockGroups(ctx, dir)
	if err != nil {
		return err
	}
	defer done()
	var errs []error
	for _, n := range nets {
		if strings.HasSuffix(n.name, groupSuffix) {
			errs = append(errs, removeEmptyGroup(ctx, d, owner, n.name))
		}
	}
	return errors.Join(errs...)
}
