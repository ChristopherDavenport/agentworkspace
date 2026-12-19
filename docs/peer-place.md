# A peer's place

What `checkout` keeps so a harness can give a peer a place of its own (machine 2 of
`docs/proposals/behaviours.md`): a derived place that survives its session, ends with
its parent, and that the parent lists, brings from and drops. Everything is keyed by
place id. The redeem secret and the handle are the harness's, not checkout's.

## What there was (found before building)

- A derived place found at `Sweep` by a new process was abandoned (`place.go`
  `sweepFinish`, whatever its parent's state), and its work kept only as an abandon
  keeps it.
- A parent's `Return` or `Abandon` abandoned each child through `abandonPlace`
  (`derive.go` `abandonDerived`), which can keep a child's directory with bundles in it;
  the child's holder got a docker or "no such file" error, with no reason.
- No resume path existed for a derived place: `m.place` attaches a running container
  for `Return`, `Abandon` and `Status` only, and `Persistent` finds a persistent
  place by location. A stopped container was refused (`container.Attach`).
  `MaxPlaces` counted it (`checkCap`: not ended, container recorded).
- Derive from a derived place was refused (`derivable`: "the place is itself
  derived"), untyped.
- A child's limits and network were the parent's or narrower by construction at
  `Derive` (`narrow`, `ErrWider`), read from the parent's manifest.

## States

| State | How it is reached | What follows |
| --- | --- | --- |
| working | `Derive`; `Reopen` | `Rest`, `Return`, `Abandon`, `Drop`, the parent's end |
| resting | `Rest` by the holder; or a `Sweep` that finds a derived place nobody holds | `Reopen`; `Sweep` ends it when its parent is gone or `RestingMaxAge` (24 h) passed |
| held | the child's `Return` | `Bring` (then brought), `Drop`, the parent's end |
| brought | `Bring` of a held place (recorded; a second `Bring` leaves it) | `Drop`, the parent's end |
| gone | `Abandon`, `Drop`, the parent's end, a sweep | a tombstone says how |

A working or resting place holds a slot of `MaxPlaces`. A held or brought one has no
container and holds none.

## Calls

`PeerPlaces` (root, implemented by `DockerMaker`):

- `Rest(ctx, id) error`: stops the container (`docker stop`, not removed), records
  `resting_since`, lets go of the place's lock and of this maker. The work tree (a bind of
  the clone) and the overlay volumes survive; the container's `/tmp` and home (tmpfs) do not.
  Idempotent.
- `Reopen(ctx, id) (Made, error)`: starts the container again (`container.Attach` with
  `WithStart`), checks the image id, finds the new keep-alive process, holds the place, and
  returns the statement the place was made with. No host git runs: the tree is as it was.
  `ErrNotResting` (wrapped with the state, or "working here/elsewhere") otherwise;
  `ParentEndedError` when the parent is gone.
- `Drop(ctx, id) (Dropped, error)`: ends a derived place in any state but gone
  (container, volumes, held work), frees its slot, names the state and the held heads.
- `Derived(ctx, parent) ([]DerivedChild, error)`: each child with its state; the gone ones
  from tombstones, for as long as they are kept.

`Returned.Derived` is the same list as it stood when a parent's `Return` or `Abandon` ended
its children. Held work is dropped with the parent and named in the notes. A working or
resting child is stopped and removed with what it made, its unreturned work included.

`Swept.Why` says why a sweep kept or ended a derived place.

## Services

A derived place has its own instances of its parent's services (`docs/services.md`). `Rest` removes them, with their
data, and `Reopen` starts them fresh; `Drop`, the parent's end, return and sweep remove them with the place.

## Tombstones

When a derived place ends, `StateDir/tombstones/<id>.json` records its parent, how it ended
and when. A call on the place afterwards (`Return`, `Status`, `ExecArgv`, `Rest`, `Reopen`,
`Fetch` and the rest that go through the place) returns a `*ParentEndedError` (unwraps to
`ErrParentEnded`; `Kind` is `returned`, `abandoned` or `gone`) when the parent ended it, and
`ErrPlaceGone` with the reason otherwise. They are bounded by `MaxTombstones` (256) and
`TombstoneMaxAge` (7 days) and pruned at each write and each `Sweep`. A holder that
execs through its own docker handle, not `ExecArgv`, gets docker's error: checkout cannot
change that.

## Not done

- `Abandon` of a resting place needs `Reopen` first, or use `Drop`; a `Sweep` abandons it.
- A resting place's tmpfs content is lost; its work tree and overlays are not.

## Names that reach the parent (part 3)

The parent must not learn a child's id from what checkout names. The derived clone's branch
is `derived` (`derivedBranch`), not `derived/<id>`, so held heads are `refs/returned/heads/derived`.
`BringAs(ctx, into, from, as)` (`BringerAs`, root) writes `refs/remotes/derived/<as>/<branch>` directly,
`as` being `[a-z0-9][a-z0-9-]{0,31}`; `Bring` is `BringAs` with the id as the name. The notes of a
parent's `Return` or `Abandon`, the errors of `Bring`, `BringAs` and `Drop`, and the held-work notes
name no id (`DerivedChild.ID` is the one place the id is, for the harness that maps it). Docker's own
error text can still hold a container name; checkout removes the id from the text it returns.

Once the work is brought the heads are recorded in the manifest (`brought_refs`, `brought_into`,
`brought_as`, `brought_at`), and the held repositories (`returned/`) are kept, so a repeated `BringAs`
with the same `into` and `as` asks the place whether each recorded ref is still there at its oid and
fetches again, from the held repository, every head of a repository whose refs are missing or moved;
`Brought.Rewritten` names what it wrote again. The disk is bounded per parent: only the newest
`DockerOptions.MaxBroughtKept` (default 4) brought children keep their held repositories; freeing
the oldest sets `freed` in its manifest first and then removes the files, so a record never claims data
that is gone. A freed child keeps its record: a repeat bring names the lost refs in `Brought.Missing` and
writes nothing. `Derived` reports a brought child's heads from the record and `Refetchable` says whether
its work can still be fetched again. The parent's end and `Drop` free everything. Another `into` or `as`
is refused. `Derived` reports a gone child's reason from its tombstone before any guess, and `Derived`
and `Drop` read state from disk alone, so a fresh process finds a resting child.
