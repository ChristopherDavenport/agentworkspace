# Contributing

Issues and pull requests are welcome.

## Before you start

This library is where an agent's tools act: a file system, processes,
a working directory and an environment, behind one interface. It does
not decide what a tool may do (that is the product's policy), and it
does not hold the tools themselves. A change to the interface is a
change every backend must make, so open an issue first for anything
larger than a bug fix, and say which rule in `AGENTS.md` it touches.

## Development

Go 1.26 or later is required, on Linux or macOS. The full local check
is:

```sh
make check        # gofmt, tidy, vet, deps, staticcheck, govulncheck, race tests, guard tests
```

The root module imports the standard library alone, and so does
`mcpworkspace/wire`; `make deps` and a test fail if anything else creeps
in. `mcpworkspace`, `tunnel` and `compose` are nested modules, released at the
root's version from the same commit (`make release` tags all four and
pushes them in two pushes of at most three, since GitHub creates no events
for more: the nested tags with the branch, then the root's);
`make extracted` builds each the way a consumer gets it, against the
published root, and needs the network.

## Pull requests

- Keep the change focused; unrelated cleanups belong in their own PR.
- Add or update tests. Tests are table-driven and run offline; a rule
  every backend keeps is a table in `workspacetest`, which every
  backend runs.
- Run `make check` before pushing. CI runs the same steps on the minimum
  and current Go versions.
- Note user-visible changes under *Unreleased* in `CHANGELOG.md`.

## Releases

`make release VERSION=v0.1.0` dates the changelog, sets the root's
version in each nested module, runs `make check`, commits, and tags and
pushes the root and every nested module. The same release can run on
GitHub instead of here, from the Actions tab's *Cut release* or with

```sh
gh workflow run cut-release.yml -f version=v0.1.0 -f dry_run=true
```

`dry_run` does everything, `make check` included, but publish; leave it
out to release. An optional `trailer` ends the release commit. The job
runs `make release` on `main` and publishes the GitHub releases itself,
since a push made by a workflow does not start the release workflow.
