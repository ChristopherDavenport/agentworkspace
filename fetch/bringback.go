package fetch

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

// Brought is one path a fetch wrote into the project. How is "new", "whole", or
// "fields" and the comma-separated members it took. Data is the content the
// write put at Path: the fetch's copy for "new" and "whole", and the project's
// object with the named members taken from the fetch's copy for "fields". A
// caller that shows what changed reads Data; the project's file at Path may be
// changed by anything that can write it after the bring-back.
type Brought struct {
	Path string
	How  string
	Data []byte
}

// errNotObject is what a file that is not a JSON object is refused with.
var errNotObject = errors.New("want a JSON object")

// BringBack writes what the fetch changed in its input back into the project
// at dst, a host directory, and returns each path written, sorted by path.
//
// The candidates are every copied file and each regular file the Back section
// names beside a copied one, so a lockfile the fetch created comes back. A stub
// is never a candidate. Every candidate is checked before anything is written.
// A file the fetch deleted or replaced, a change the Back section does not name,
// a project file that changed since the preparation, and a file over MaxFile
// each refuse the whole, and the project is left as it was.
//
// A whole file replaces the project's file. A JSON object takes only its named
// members from the fetch's copy, and keeps the rest of the project's file. The
// new contents are staged in files beside their targets and then renamed into
// place; when a step fails, the steps already made are undone, so nothing is
// written or left behind.
func BringBack(p *Prepared, dst string) ([]Brought, error) {
	clone, err := os.OpenRoot(dst)
	if err != nil {
		return nil, fmt.Errorf("the project: %w", err)
	}
	defer clone.Close()
	in, err := os.OpenRoot(p.Input)
	if err != nil {
		return nil, fmt.Errorf("the fetch's input: %w", err)
	}
	defer in.Close()
	cands, err := p.candidates(in)
	if err != nil {
		return nil, err
	}
	var plan []pending
	for _, rel := range cands {
		w, err := p.plan(clone, in, rel)
		if err != nil {
			return nil, err
		}
		if w != nil {
			plan = append(plan, *w)
		}
	}
	if err := commit(clone, plan); err != nil {
		return nil, err
	}
	out := make([]Brought, len(plan))
	for i, w := range plan {
		out[i] = Brought{Path: w.path, How: w.how, Data: w.data}
	}
	return out, nil
}

// candidates returns the paths that may come back, sorted: every copied file,
// and each regular file of the input that a Back pattern names, in a directory
// where a copied file is.
func (p *Prepared) candidates(in *os.Root) ([]string, error) {
	cands := map[string]bool{}
	dirs := map[string]bool{}
	for rel := range p.Files {
		cands[rel] = true
		dirs[path.Dir(rel)] = true
	}
	for _, d := range sortedKeys(dirs) {
		ents, err := readDirIn(in, d)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("the fetch's copy of %s: %w", ShowWord(d), err)
		}
		for _, e := range ents {
			rel := path.Join(d, e.Name())
			if e.Type().IsRegular() && (matchAny(p.Request.Back.Whole, rel) || len(jsonMembersFor(p.Request, rel)) > 0) {
				cands[rel] = true
			}
		}
	}
	for _, s := range p.Stubs {
		delete(cands, s)
	}
	return sortedKeys(cands), nil
}

// plan checks one candidate and returns what to write for it, or nil when the
// project already holds the fetch's version. It writes nothing.
func (p *Prepared) plan(clone, in *os.Root, rel string) (*pending, error) {
	want, inSnap := p.Files[rel]
	sfi, err := lstatIn(in, rel)
	if inSnap && (err != nil || !sfi.Mode().IsRegular()) {
		return nil, fmt.Errorf("%s was deleted or replaced by the fetch: the fetch's copy is not a regular file", ShowWord(rel))
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ShowWord(rel), err)
	}
	if !sfi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: want a regular file in the fetch's copy", ShowWord(rel))
	}
	scr, err := readRegular(in, rel, p.options().MaxFile)
	if err != nil {
		return nil, err
	}
	if inSnap && contentSum(scr) == want {
		return nil, nil
	}
	whole := matchAny(p.Request.Back.Whole, rel)
	members := jsonMembersFor(p.Request, rel)
	var how string
	switch {
	case !inSnap:
		how = "new"
	case whole:
		how = "whole"
	case len(members) > 0:
		how = "fields " + strings.Join(members, ",")
	default:
		return nil, fmt.Errorf("%s changed in the fetch and is not one the fetch brings back", ShowWord(rel))
	}
	if !inSnap {
		_, err := lstatIn(clone, rel)
		switch {
		case err == nil:
			return nil, fmt.Errorf("%s appeared in the project since the fetch was prepared", ShowWord(rel))
		case !errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("%s: %w", ShowWord(rel), err)
		}
		return &pending{path: rel, how: how, data: scr, mode: 0o644}, nil
	}
	cfi, cur, err := cloneCopy(clone, rel, want, p.options().MaxFile)
	if err != nil {
		return nil, err
	}
	data := scr
	if !whole {
		data, err = mergeFields(rel, cur, scr, members)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(data, cur) {
			return nil, nil
		}
	}
	return &pending{path: rel, how: how, data: data, mode: cfi.Mode().Perm(), hadOld: true}, nil
}

// cloneCopy returns the project's file rel with its content, which must be the
// regular file of hash want that the preparation copied.
func cloneCopy(clone *os.Root, rel, want string, limit int64) (fs.FileInfo, []byte, error) {
	cfi, err := lstatIn(clone, rel)
	if err == nil && cfi.Mode().IsRegular() {
		var cur []byte
		cur, err = readRegular(clone, rel, limit)
		if err == nil && contentSum(cur) == want {
			return cfi, cur, nil
		}
	}
	return nil, nil, fmt.Errorf("%s changed in the project since the fetch was prepared", ShowWord(rel))
}

// jsonMembersFor returns the JSON members the Back section brings back from rel:
// the members of every JSONFields key that names rel, each once, in key order.
func jsonMembersFor(req Request, rel string) []string {
	var out []string
	for _, k := range sortedKeys(req.Back.JSONFields) {
		if !matchPath(k, rel) {
			continue
		}
		for _, m := range req.Back.JSONFields[k] {
			if !slices.Contains(out, m) {
				out = append(out, m)
			}
		}
	}
	return out
}

// pending is one file BringBack has checked and will write, and the state of
// its write.
type pending struct {
	path, how string
	data      []byte
	mode      fs.FileMode
	hadOld    bool   // the project holds a file at path that the write replaces
	tmp, bak  string // the staged file, and where the replaced file is kept
	staged    bool   // tmp was written
	moved     bool   // the replaced file was moved to bak
	placed    bool   // tmp was renamed to path
}

// renameHook, when a test sets it, is called before each rename that commit and
// undo make; a non-nil error stands for that rename failing, so a test can
// fail a step at a chosen point.
var renameHook func(from, to string) error

// rename renames from to to in root, through renameHook when a test set one.
func rename(root *os.Root, from, to string) error {
	if renameHook != nil {
		if err := renameHook(from, to); err != nil {
			return err
		}
	}
	return root.Rename(from, to)
}

// commit writes the plan: each new file is staged beside its target, then each
// replaced file is moved aside and the staged file renamed into its place. When
// a step fails, every step made is undone. The error says that the undo worked,
// so the project is as it was. When the undo fails too, the error says so and
// names what was left, since the project may then be partly written.
func commit(root *os.Root, plan []pending) error {
	if len(plan) == 0 {
		return nil
	}
	nonce, err := randomHex(8)
	if err != nil {
		return err
	}
	var created []string // the directories made for the writes, outermost first
	fail := func(err error) error {
		if uerr := undo(root, plan, created); uerr != nil {
			return fmt.Errorf("%w; undoing the bring-back failed as well, so the project may be left partly written: %w", err, uerr)
		}
		return fmt.Errorf("%w; the bring-back was undone, so the project is as it was", err)
	}
	for i := range plan {
		w := &plan[i]
		dir, base := path.Dir(w.path), path.Base(w.path)
		if dir != "." {
			made, err := mkdirAllRecord(root, dir)
			created = append(created, made...)
			if err != nil {
				return fail(fmt.Errorf("bringing back %s: %w", ShowWord(w.path), err))
			}
		}
		w.tmp = path.Join(dir, "."+base+".fetch-"+nonce+"-"+strconv.Itoa(i))
		if err := writeNew(root, w.tmp, w.data, w.mode); err != nil {
			return fail(fmt.Errorf("bringing back %s: %w", ShowWord(w.path), err))
		}
		w.staged = true
	}
	for i := range plan {
		w := &plan[i]
		if w.hadOld {
			dir, base := path.Dir(w.path), path.Base(w.path)
			w.bak = path.Join(dir, "."+base+".fetch-old-"+nonce+"-"+strconv.Itoa(i))
			if err := rename(root, w.path, w.bak); err != nil {
				return fail(fmt.Errorf("bringing back %s: %w", ShowWord(w.path), err))
			}
			w.moved = true
		}
		if err := rename(root, w.tmp, w.path); err != nil {
			return fail(fmt.Errorf("bringing back %s: %w", ShowWord(w.path), err))
		}
		w.placed = true
	}
	// A leftover backup is a dotfile beside its file, which nothing reads.
	for i := range plan {
		if plan[i].moved {
			_ = root.Remove(plan[i].bak)
		}
	}
	return nil
}

// undo reverses what commit made, last first: each placed file is removed and
// each moved file restored, each staged file that was not placed is removed, and
// the directories made are removed when they are empty. A step that fails is
// named in the error; a file whose restore failed is kept at its backup, which
// the error names.
func undo(root *os.Root, plan []pending, created []string) error {
	var errs []error
	for i := len(plan) - 1; i >= 0; i-- {
		w := plan[i]
		if w.placed {
			if err := root.Remove(w.path); err != nil {
				errs = append(errs, err)
			}
		}
		if w.moved {
			if err := rename(root, w.bak, w.path); err != nil {
				errs = append(errs, fmt.Errorf("the replaced %s could not be restored; it is kept at %s: %w", ShowWord(w.path), ShowWord(w.bak), err))
			}
		}
		if w.staged && !w.placed {
			if err := root.Remove(w.tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	for i := len(created) - 1; i >= 0; i-- {
		_ = root.Remove(created[i])
	}
	return errors.Join(errs...)
}

// mkdirAllRecord makes dir and its missing parents in root, and returns the
// directories it made, outermost first. A path element that exists and is not a
// directory is an error.
func mkdirAllRecord(root *os.Root, dir string) ([]string, error) {
	var made []string
	parts := strings.Split(dir, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		fi, err := root.Lstat(p)
		switch {
		case err == nil:
			if !fi.IsDir() {
				return made, fmt.Errorf("%s: want a directory, not a link or a file", ShowWord(p))
			}
		case errors.Is(err, fs.ErrNotExist):
			if err := root.Mkdir(p, 0o755); err != nil {
				return made, err
			}
			made = append(made, p)
		default:
			return made, err
		}
	}
	return made, nil
}

// writeNew writes data to the new file name in root with mode, and syncs it. It
// fails when name exists.
func writeNew(root *os.Root, name string, data []byte, mode fs.FileMode) (err error) {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = root.Remove(name)
	}
	return err
}

// randomHex returns n random bytes as hex.
func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// contentSum is the sha256 hex of b, as a preparation records a copied file.
func contentSum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// jsonMember is one member of a JSON object: its key and its value's bytes.
type jsonMember struct {
	key string
	raw json.RawMessage
}

// objectMembers returns the members of b, a JSON object, in their order. A value
// that is not an object, or a text that is not one JSON value, is an error.
func objectMembers(b []byte) ([]jsonMember, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errNotObject
	}
	var out []jsonMember
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errNotObject
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		out = append(out, jsonMember{key: key, raw: raw})
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, errNotObject
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errNotObject
	}
	return out, nil
}

// mergeFields returns the project's JSON object cur with the members named in
// members taken from the fetch's object scr. A member scr lacks is removed from
// cur, and a member cur lacks is appended at the end, in scr's order. Every other
// member keeps its place and its value. Values are re-indented at the project's
// indentation, and the project's trailing newline, if any, is kept. rel names the
// file in the errors.
func mergeFields(rel string, cur, scr []byte, members []string) ([]byte, error) {
	curM, err := objectMembers(cur)
	if err != nil {
		return nil, fmt.Errorf("%s in the project: %w", ShowWord(rel), err)
	}
	scrM, err := objectMembers(scr)
	if err != nil {
		return nil, fmt.Errorf("%s in the fetch's copy: %w", ShowWord(rel), err)
	}
	listed := make(map[string]bool, len(members))
	for _, m := range members {
		listed[m] = true
	}
	fromScratch := make(map[string]json.RawMessage, len(scrM))
	for _, m := range scrM {
		fromScratch[m.key] = m.raw
	}
	var out []jsonMember
	decided := map[string]bool{}
	for _, m := range curM {
		if !listed[m.key] {
			out = append(out, m)
			continue
		}
		if decided[m.key] {
			continue // a repeated listed member is dropped; its first copy decides
		}
		decided[m.key] = true
		if v, ok := fromScratch[m.key]; ok {
			out = append(out, jsonMember{key: m.key, raw: v})
		}
	}
	added := map[string]bool{}
	for _, m := range scrM {
		if listed[m.key] && !decided[m.key] && !added[m.key] {
			added[m.key] = true
			out = append(out, jsonMember{key: m.key, raw: fromScratch[m.key]})
		}
	}
	unit := indentOf(cur)
	var buf bytes.Buffer
	if len(out) == 0 {
		buf.WriteString("{}")
	} else {
		buf.WriteByte('{')
		for i, m := range out {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.WriteString("\n" + unit)
			key, err := encodeKey(m.key)
			if err != nil {
				return nil, err
			}
			buf.Write(key)
			buf.WriteString(": ")
			if err := json.Indent(&buf, m.raw, unit, unit); err != nil {
				return nil, fmt.Errorf("%s: the value of %q: %w", ShowWord(rel), m.key, err)
			}
		}
		buf.WriteString("\n}")
	}
	if bytes.HasSuffix(cur, []byte("\n")) {
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// indentOf is the indentation of the first indented key of cur: the unit one
// nesting level adds. A file with no indented key uses two spaces.
func indentOf(cur []byte) string {
	for _, line := range bytes.Split(cur, []byte("\n")) {
		rest := bytes.TrimLeft(line, " \t")
		if len(rest) < len(line) && len(rest) > 0 && rest[0] == '"' {
			return string(line[:len(line)-len(rest)])
		}
	}
	return "  "
}

// encodeKey is the JSON text of the object key k, without HTML escaping.
func encodeKey(k string) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(k); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}
