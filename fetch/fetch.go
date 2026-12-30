// Package fetch brings files from outside into a place with no network.
//
// A Request names the commands to run, their variables, the hosts they may
// reach, the project files they start from, and what comes back. Prepare
// copies the start files out of a project's fs.FS into a directory of its
// own, refuses what the request forbids, and diffs each copy against its
// content at HEAD for a person to read. A Runner runs the commands somewhere
// that reaches only the request's hosts; a container is one Runner, a fake is
// another. Fetch then brings the changed files back into the project through
// an os.Root, all or nothing.
//
// The package knows no language. Its commands are argv lists, run without a
// shell, and the ecosystem package builds the requests. The package imports
// the standard library alone.
package fetch

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// MaxOutput is the most output, in bytes, a Runner reports: the last bytes
// the commands wrote.
const MaxOutput = 64 << 10

// Request is what a fetch runs and what comes back from it.
type Request struct {
	// Commands are the argv lists to run, in order. The first element of each
	// is the program, a literal. No command runs through a shell.
	Commands [][]string
	// Env are the variables for the commands. A value may hold {staging},
	// which a Runner replaces with the place's path to the staging directory
	// (see ExpandStaging).
	Env map[string]string
	// Hosts are the DNS names, each with an optional :port, that the commands
	// may reach. Nothing else is reachable.
	Hosts []string
	// Start are the project files copied into the fetch's input: a relative
	// path, or **/ and a file name for that name at any depth.
	Start []string
	// Stubs are **/ and a glob. A matching file is made empty in the input, so
	// a tool that needs its presence runs without its content. Stubs are never
	// brought back.
	Stubs []string
	// Dir is the slash-separated directory, relative to the project's root,
	// where the commands run. "" and "." are the root.
	Dir string
	// Caches are the names of the directories the commands fill under the
	// staging directory, one each. The staged caches are left for the maker to
	// bring into the place; the fetch does not.
	Caches []string
	// Back names what comes back into the project.
	Back Back
	// Refuse names the files and contents that refuse the fetch.
	Refuse Refusal
}

// Back names what comes back into the project from a fetch's input: whole
// files, and members of JSON files.
type Back struct {
	// Whole are the patterns whose files come back whole.
	Whole []string
	// JSONFields maps a pattern to the members of its JSON object that come
	// back. The project's file keeps its other members.
	JSONFields map[string][]string
}

// Refusal names what makes a fetch refuse: a file whose presence refuses, and
// strings whose presence in a named file refuses.
type Refusal struct {
	// Exists are patterns whose matching file's presence refuses the fetch.
	Exists []string
	// Contains maps a pattern to the strings whose presence in a matching
	// copied file refuses the fetch, as they stand or spelled with the escapes
	// of a JSON or YAML string ("\u0044", "\x44"). No file is parsed, so a
	// string in a comment refuses too.
	Contains map[string][]string
}

// Job is what a Runner is asked to do: the request's commands in its place.
type Job struct {
	// Commands are the argv lists, in order.
	Commands [][]string
	// Env are the variables as NAME=value, sorted by name. Their values may
	// hold {staging}; the Runner expands it with ExpandStaging, to the place's
	// path of Staging.
	Env []string
	// Hosts are the only hosts the commands may reach.
	Hosts []string
	// Input is a host directory holding the start files. The commands may
	// write it. Nothing else of the project is in the place.
	Input string
	// Dir is the directory under Input where the commands run, slash-separated,
	// "." for the root.
	Dir string
	// Staging is a host directory with one subdirectory per cache name, which
	// the commands fill. The commands may write it.
	Staging string
	// Caches are the cache names, the subdirectories of Staging.
	Caches []string
}

// Result is how a Job's commands ended.
type Result struct {
	// Ran is how many commands exited 0.
	Ran int
	// Failed is the first command that failed, joined by spaces, "" when all
	// ran. A failure is a result, not an error of Run.
	Failed string
	// Exit is the failed command's exit status: 127 for one that cannot start.
	Exit int
	// Output is the last bytes the commands wrote, at most MaxOutput.
	Output string
}

// Runner runs a Job's commands in a confined place: one that reaches only
// Job.Hosts, and writes only Job.Input and Job.Staging, and reads nothing of
// the project but what those hold. A Runner that cannot run the job at all
// returns an error; a command that fails is a Result. A container runner and
// a test fake both fit.
type Runner interface {
	Run(ctx context.Context, job Job) (Result, error)
}

// RunnerFunc adapts a function to Runner.
type RunnerFunc func(ctx context.Context, job Job) (Result, error)

// Run calls f.
func (f RunnerFunc) Run(ctx context.Context, job Job) (Result, error) {
	return f(ctx, job)
}

// ExpandStaging returns env with {staging} in each value replaced by the
// place's path of the staging directory. A Runner calls it on Job.Env.
func ExpandStaging(env []string, staging string) []string {
	out := make([]string, len(env))
	for i, kv := range env {
		out[i] = strings.ReplaceAll(kv, stagingToken, staging)
	}
	return out
}

// Outcome is what a fetch did: how its commands ended, the files it brought
// back into the project, and the host directory of its staged caches.
type Outcome struct {
	Run     Result
	Brought []Brought
	Staging string
}

// Fetch runs p's commands once through runner, then, when every command ran,
// brings the changed files back into the project at dst, a host directory.
// A failed command brings nothing back, and neither does a cancelled context.
// The bring-back is all or nothing (see BringBack). The staged caches stay in
// p.Staging for the maker to take.
func Fetch(ctx context.Context, p *Prepared, runner Runner, dst string) (Outcome, error) {
	res, err := runner.Run(ctx, Job{
		Commands: p.Request.Commands,
		Env:      envList(p.Request.Env),
		Hosts:    slices.Clone(p.Request.Hosts),
		Input:    p.Input,
		Dir:      dirOf(p.Request.Dir),
		Staging:  p.Staging,
		Caches:   slices.Clone(p.Request.Caches),
	})
	out := Outcome{Run: res, Staging: p.Staging}
	if err != nil {
		return out, fmt.Errorf("fetch: %w", err)
	}
	if res.Failed != "" {
		return out, nil
	}
	if err := ctx.Err(); err != nil {
		return out, fmt.Errorf("fetch cancelled before the bring-back: %w", err)
	}
	brought, err := BringBack(p, dst)
	out.Brought = brought
	if err != nil {
		return out, fmt.Errorf("bring back: %w", err)
	}
	return out, nil
}

// dirOf is the request's Dir, "." when it is empty.
func dirOf(dir string) string {
	if dir == "" {
		return "."
	}
	return dir
}

// envList is a variables map as NAME=value, sorted by name.
func envList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for _, k := range sortedKeys(env) {
		out = append(out, k+"="+env[k])
	}
	return out
}
