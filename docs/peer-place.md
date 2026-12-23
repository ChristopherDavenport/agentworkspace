# A peer's place

What `checkout` keeps so a harness can give a peer a place of its own (machine 2 of
`docs/proposals/behaviours.md`): a derived place that survives its session, and that
the harness lists by the place it was derived from, brings from, lands and drops.
Everything is keyed by place id. The redeem secret and the handle are the harness's,
not checkout's.

## The source matters once

A derived place depends on its source at one moment, the snapshot. It has its own
clone, pin repository, pins in the person's repository, caches, services and
container, so returning, abandoning or losing the source changes nothing about it,
and it can be a source itself. `derived_from` records where it came from and decides
nothing about its life. A first stage ended derived places with their source; nothing
needed it, and it dropped their held work.

## States

| State | How it is reached | What follows |
| --- | --- | --- |
| working | `Derive`; `Reopen` | `Rest`, `Return`, `Abandon`, `Drop` |
| resting | `Rest` by the holder; or a `Sweep` that finds a derived place nobody holds | `Reopen`, `Drop`; a `Sweep` abandons it once `RestingMaxAge` (24 h) passed |
| held | the place's `Return` with work | `Bring` (then brought), `LandHeld`, `Drop`; a `Sweep` lands it once `RestingMaxAge` passed |
| brought | `Bring` of a held place (recorded; a second `Bring` leaves it) | `LandHeld` while its files are there, `Drop`; a `Sweep` removes it `RestingMaxAge` after the bring |
| gone | `Abandon`, `Drop`, `LandHeld`, a `Return` with nothing to hold, a sweep | a tombstone says how |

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
  `ErrNotResting` (wrapped with the state, or "working here/elsewhere") otherwise.
- `Drop(ctx, id) (Dropped, error)`: ends a derived place in any state but gone
  (container, volumes, held work, pins), frees its slot, names the state and the held heads.
  It ends the place's runs first, as `Abandon` does, and takes no other place's turn. A
  place that is gone is `ErrPlaceGone` before anything is touched, so what it keeps (the
  bundle or clone an abandon or a refused return kept) stays; `Abandon` treats it as it
  treats a plain place that is over. A held place's refused bundle stays too. What stays is
  named by repository and path: in `Dropped.Notes`, in the notes of `Abandon` and `LandHeld`,
  and in a sweep's `Why`. The path holds the place's id.
- `Derived(ctx, parent) ([]DerivedChild, error)`: each place derived from `parent` with its
  state, read from the manifests, in the order of their ids; then the gone ones that only a
  tombstone remembers, for as long as they are kept. It answers for an ended `parent` too.

`Swept.Why` says why a sweep kept or ended a derived place.

## Landing held work

`HeldLander` (root, implemented by `DockerMaker`): `LandHeld(ctx, id) (Returned, error)` puts
a returned derived place's held work in the person's repository the way a plain place's return
does, by `Land`: on `workspace/<id>/<branch>`, with the same checks, review items and
refusals, host git only. The held heads are `refs/returned/...` in `returned/<clone>.git`;
a repository made over it names them as a return's bundle does, and the bundle is made there
past the start head. The branch holds the snapshot commit the place began from, since the
work is on top of it.

Once every repository has landed the place is over, with a tombstone that says "landed". A
repository a return refused keeps its bundle, and the place's directory with it. When a
repository fails to land, the place keeps holding all its work, the result says which failed
(with an error), and a later call tries again; what landed is recorded and not landed twice.
Every held head of a repository must land, or the repository has failed. A refusal that is
final is recorded (`land_err`) and not tried again: the result says the repository cannot be
landed, the place stays held until it is dropped, and a sweep's `Why` says so.
A place that holds no work is an error that names its state, a place that is over is
`ErrPlaceGone`, and brought work whose files were freed is an error that says so.

A `Sweep` lands work held longer than `RestingMaxAge` (`held_since`), so nothing held is left
for ever and nothing held is dropped. A landing that fails keeps the place, with the reason in
`Swept.Err`, and the next sweep tries again.

Brought work is not landed by a sweep. `RestingMaxAge` after the bring (`brought_at`; a place
with none is dated by its first sweep) a sweep removes the place, its files and its pins, with
a tombstone that says "brought"; until then `MaxBroughtKept` bounds the files. A repository the
return refused keeps its bundle, and the place's directory with it.

## Services

A derived place has its own instances of its source's services (`docs/services.md`). `Rest` removes them, with their
data, and `Reopen` starts them fresh; `Drop`, return and sweep remove them with the place.

## Tombstones

When a derived place ends, `StateDir/tombstones/<id>.json` records the place it was derived
from, how it ended and when. It is written before the place's directory is removed, so another
process finds the one or the other; `Derived` lists a place with both once, by its manifest.
A place that returned with nothing to hold has one too ("returned"). A call on the place afterwards (`Return`, `Status`, `ExecArgv`,
`Rest`, `Reopen`, `Fetch` and the rest that go through the place) returns `ErrPlaceGone` with
the reason. They are bounded by `MaxTombstones` (256) and `TombstoneMaxAge` (7 days) and
pruned at each write and each `Sweep`.

## Not done

- `Abandon` of a resting place needs `Reopen` first, or use `Drop`; a `Sweep` abandons it.
- A resting place's tmpfs content is lost; its work tree and overlays are not.
- A directory that keeps a refused repository's bundle stays until it is dropped.

## Names that reach the place that brings

The place that brings must not learn a derived place's id from what checkout names. The derived clone's branch
is `derived` (`derivedBranch`), not `derived/<id>`, so held heads are `refs/returned/heads/derived`.
`BringAs(ctx, into, from, as)` (`BringerAs`, root) writes `refs/remotes/derived/<as>/<branch>` directly,
`as` being `[a-z0-9][a-z0-9-]{0,31}`; `Bring` is `BringAs` with the id as the name. The errors of
`Bring`, `BringAs` and `Drop`, and the held-work notes name no id (`DerivedChild.ID` is the one place the id is, for the harness that maps it). Docker's own
error text can still hold a container name; checkout removes the id from the text it returns.

Once the work is brought the heads are recorded in the manifest (`brought_refs`, `brought_into`,
`brought_as`, `brought_at`), and the held repositories (`returned/`) are kept, so a repeated `BringAs`
with the same `into` and `as` asks the place whether each recorded ref is still there at its oid and
fetches again, from the held repository, every head of a repository whose refs are missing or moved;
`Brought.Rewritten` names what it wrote again. The disk is bounded per source: only the newest
`DockerOptions.MaxBroughtKept` (default 4) brought places derived from one keep their held repositories; freeing
the oldest sets `freed` in its manifest first and then removes the files, so a record never claims data
that is gone. A freed place keeps its record: a repeat bring names the lost refs in `Brought.Missing` and
writes nothing. `Derived` reports a brought place's heads from the record and `Refetchable` says whether
its work can still be fetched again. `Drop` and `LandHeld` free everything. Another `into` or `as`
is refused. `Derived` reports a gone place's reason from its tombstone before any guess, and `Derived`
and `Drop` read state from disk alone, so a fresh process finds a resting place.
