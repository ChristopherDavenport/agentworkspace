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
| resting | `Rest` by the holder; or a `Sweep`, or a `Reopen`, that finds a derived place nobody holds | `Reopen`, `Drop`; a `Sweep` returns it once `RestingMaxAge` (24 h) passed |
| held | the place's `Return` with work | `Bring`, `LandHeld`, `Drop`; a `Sweep` lands it once `RestingMaxAge` passed |
| gone | `Bring`, `Abandon`, `Drop`, `LandHeld`, a `Return` with nothing to hold | a tombstone says how |

A working or resting place holds a slot of `MaxPlaces`. A held one has no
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
  A place recorded working whose holder died (its lock is free) is first rested, as a
  `Sweep` rests it: container stopped, services removed. `ErrNotResting` (wrapped with the
  state, or "working here/elsewhere") otherwise.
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
A place that holds no work is an error that names its state, and a place that is over is
`ErrPlaceGone`.

A `Sweep` lands work held longer than `RestingMaxAge` (`held_since`), so nothing held is left
for ever and nothing held is dropped. A landing that fails keeps the place, with the reason in
`Swept.Err`, and the next sweep tries again.

A place that rested past `RestingMaxAge` with work reaches a branch the same way, in two
sweeps: the first returns it through fresh containers over its volumes, and dates the hold
from when the place began to rest; the next finds it held past the bound and lands it. A
return that fails is tried again by a later sweep. No sweep removes work that was neither
landed nor brought.

## Services

A derived place has its own instances of its source's services (`docs/services.md`). `Rest` removes them, with their
data, as does resting a place whose holder died, and `Reopen` starts them fresh; `Drop`, return and sweep remove them with the place.

## Tombstones

When a derived place ends, `StateDir/tombstones/<id>.json` records the place it was derived
from, how it ended and when. It is written before the place's directory is removed, so another
process finds the one or the other; `Derived` lists a place with both once, by its manifest.
A place that returned with nothing to hold has one too ("returned"). A call on the place afterwards (`Return`, `Status`, `ExecArgv`,
`Rest`, `Reopen`, `Fetch` and the rest that go through the place) returns `ErrPlaceGone` with
the reason. They are bounded by `MaxTombstones` (256) and `TombstoneMaxAge` (7 days) and
pruned at each write and each `Sweep`.

## Not done

- `Abandon` of a resting place needs `Reopen` first, or use `Drop`.
- A resting place's tmpfs content is lost; its work tree and overlays are not.
- A directory that keeps a refused repository's bundle stays until it is dropped.

## Bringing

`BringAs(ctx, into, from, as)` (`BringerAs`, root) writes each held head as the branch
`brought/<as>/<branch>` in `into`, `as` being `[a-z0-9][a-z0-9-]{0,31}`; `Bring` is `BringAs`
with the id as the name. The fetch is not forced: a branch of that name whose tip the work
does not contain is refused, and `from` holds its work as before. A caller that numbers its
peers afresh can meet a name an earlier one used; renaming that branch in `into` frees it.

Branches, because `into`'s own return then carries what it has not merged, to
`workspace/<into>/brought/<as>/<branch>` when it lands. A `brought/` branch whose tip another
carried head contains is left out: its work travels with that head.

The read-back is `into`'s own git, so a place whose git is broken can lose only the work of its
own child.

Once every branch is read back from `into` at its oid, `from` is over: the manifest records
the bring (`brought_into`, `brought_as`, `brought_at`), then the held repositories and pins
go, with a tombstone that says "brought". A second bring, or any call on `from`, is
`ErrPlaceGone` saying when and where the work went. A bring that fails before the record can
be run again. A process that dies after the record leaves the held files; a sweep removes
them and lands none. A place an earlier version brought, whose held files are still there, is
held work again: that bring wrote refs no return carries. A repository
the return refused keeps its bundle, and the place's directory with it.

## Names that reach the place that brings

The place that brings must not learn a derived place's id from what checkout names. The derived
clone's branch is `derived` (`derivedBranch`), not `derived/<id>`, so held heads are
`refs/returned/heads/derived`. The errors of `Bring`, `BringAs` and `Drop`, and the held-work
notes name no id (`DerivedChild.ID` is the one place the id is, for the harness that maps it).
Docker's own error text can still hold a container name; checkout removes the id from the text
it returns. `Derived` reports a gone place's reason from its tombstone before any guess, and
`Derived` and `Drop` read state from disk alone, so a fresh process finds a resting place.
