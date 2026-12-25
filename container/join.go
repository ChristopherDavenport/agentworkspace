package container

import "strings"

// joinShell and joinScript are what JoinOutput puts in front of a command.
const (
	joinShell  = "/bin/sh"
	joinScript = `exec "$@" 2>&1`
)

// JoinOutput is argv run with one pipe, made inside the container, for both its
// standard output and its standard error:
//
//	/bin/sh -c 'exec "$@" 2>&1' sh argv...
//
// Use it when one writer is to get both, as ExecStream(ctx, argv, env, dir,
// stdin, w, w) does. Docker reads a container's two outputs through two pipes
// and sends them on apart, so what was written first on one can arrive after
// what was written later on the other, or in the middle of one of its lines.
// Joined, the writer gets them on docker's standard output, in the order written.
//
// The image needs a /bin/sh. exec leaves no process in between, so the exit
// status, signals and standard input are the program's. What the shell in front
// can change:
//
//   - It sets PWD to the directory it starts in, and some shells add or change
//     others (busybox's SHLVL; bash's SHLVL and _; IFS, OPTIND and PPID in
//     dash and busybox, where they were set). Where /bin/sh is bash it also reads
//     SHELLOPTS and BASHOPTS, so an inherited xtrace writes into the output.
//   - dash drops a variable whose name is not a shell identifier
//     ([A-Za-z_][A-Za-z0-9_]*). This package refuses such a name in a Config
//     or a command, so only the image's own ENV can have one.
//   - The shell looks the program up in PATH. A relative or empty entry is
//     taken from the command's directory, and a busybox built to prefer its
//     own applets runs those before a program of the same name.
//   - A program that cannot run is reported by the shell, in the output
//     ("sh: 1: exec: name: not found"), with status 127, or 126 when it is
//     not executable: not in docker's words.
//   - A file that is no program the kernel runs, such as a script with no #!
//     line, is run as a shell script, as docker's init runs it and docker exec
//     alone does not. A damaged binary, or one for another machine, may be too:
//     its status is then the script's, not 126.
//
// argv is returned as it is when it is empty, or its first word is empty or
// begins with "-", which some shells' exec takes as an option of its own; a
// path to such a program is not.
func JoinOutput(argv []string) []string {
	if len(argv) == 0 || argv[0] == "" || strings.HasPrefix(argv[0], "-") {
		return argv
	}
	return append([]string{joinShell, "-c", joinScript, "sh"}, argv...)
}
