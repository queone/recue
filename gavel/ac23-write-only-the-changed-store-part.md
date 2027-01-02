# AC23 Write only the store part that changed

## Summary

The watch service, the long-lived `recue watch-service` process, stops writing and rereading its whole
54 MB store on each small change. The store splits into two parts. The state part holds sessions, follower
places, findings, claims and counts. The evidence part holds goals, trail entries, AC versions and their
vectors. One manifest, the `current` file, names both parts, so each generation stays atomic. Every write
saves a new state part. It saves a new evidence part only when the evidence changed. The service keeps one
decoded copy of the evidence part in memory until a write by any process replaces it.

Measured on the live store, over 41m of active use:

- The service used 2m 59s of CPU, 7.2% of one core, and wrote 12 GB to disk. That is about 220
  whole-store writes.
- A load takes about 240 ms of elapsed time: gunzip 100 ms, JSON parse about 130 ms, vectors about 10 ms.
  A save takes about 195 ms.
- Vectors are 84% of the file's bytes. The unzipped JSON is 60 MB, most of it goal and trail text.
- The most frequent write, the follower's checkpoint, changes only transcript places.
- The service reread the whole store 189 times just to learn the client list.
- Estimate: loads and saves took about 140s of elapsed time, if untraced writes cost what traced ones do.
  Their share of the CPU time is not measured, since the service has no profiler.

## Known Solutions

The standard problem is write amplification: a whole-state snapshot is rewritten and reparsed for each
small change. The leading solutions are an atomic manifest over immutable files that are written only when
they change, as in LevelDB's MANIFEST; an embedded database, such as SQLite or `bbolt`; and a journal with
snapshots. This AC recommends the manifest. It keeps one atomic generation, adds no dependency, and leaves
what the store holds unchanged.

Two narrower fixes were compared. Reading only the client list removes the reloads, but every write would
still load and save the whole store. A separate vector file alone cuts most bytes written, but it saves
only about 10 ms of each 240 ms load, because gunzip and the JSON parse cost the most.

## In Scope

- `internal/watch/live_store.go`:
  - Store schema 3. `current` names a state segment and an evidence segment. Vectors stay with their
    entries in the evidence segment.
  - Each write checks whether the evidence changed by comparing it, by value, with the evidence it loaded
    under its lock, from the cache or from disk. No call site marks a change.
  - The cache shares no slice, map or vector buffer with any caller. Each transaction and each full read
    gets a deep copy. A committed write stores its own deep copy. A failed transaction leaves the cache
    as it was.
  - One mutex guards the cache. The cache key is the evidence segment's name, published together with its
    value, so a write by another process is seen.
  - A new read of the state part alone skips the evidence.
  - Publication order: sync each new segment and the staged manifest, rename it to `current`, then sync the
    folder. Only then remove old segments that the new manifest does not name.
  - Cleanup removes only segment files and manifest staging files. It keeps the lock, the pause file,
    queued events, receipts and any other file.
  - Byte limit: the new generation's parts, reused evidence included, together stay within today's
    per-generation cap, `(limit-8192)/2`. Peak bytes on disk count a shared evidence segment once.
  - Migration: the first load reads a schema 2 segment. The first write saves schema 3. The schema 2 segment
    is removed only after the new manifest is published.
- `internal/watch/live_test.go`: the tests below, and today's segment tests moved to schema 3.
- `cmd/recue/live.go`: the service creates the cache before it copies the store value, so traced copies
  share it. The client reload uses the state-only read.
- `arch.md`: the store format rule and when each part is written.

## Out Of Scope

- Storing AC text once. Today it is stored three times, and storing it once would cut the JSON by about a
  third. It is a follow-up after AT8's numbers.
- A database or a journal.
- Any change to what the store holds, to retention, or to the byte limit's value. The limit keeps counting
  only top-level files, as today.
- Short-lived commands, such as `recue log` and `recue close`, keep loading both parts.

## Acceptance Tests

**AT1** [Automated] [Pre-release gate] — A follower checkpoint saves a new state segment and writes no
evidence. Check: the state name changes, the evidence name stays, no evidence bytes are written, and a new
store value reads the new position.

**AT2** [Automated] [Pre-release gate] — Each evidence change saves a new evidence segment. Check: separately,
adding a goal, deleting a trail entry, adding an AC version, changing `Info`, replacing a vector and editing
one float in place each give a new evidence name. A new store value reads each change back.

**AT3** [Automated] [Pre-release gate] — The cache shares nothing and decodes once. Check each case:

- Reads through traced and untraced copies, with no evidence change between them, decode the evidence once.
- Concurrent cold reads decode it at most once, and each gets equal data.
- The client reload, from a cold cache, returns the saved clients and opens no evidence segment.
- A failed transaction that deleted entries and edited a float leaves the next read equal to the disk.
- Changing an earlier read's entries or floats, or the slices a committed write passed in, leaves later
  reads unchanged.
- A read held across a write that deletes entries and edits a float in place keeps its contents.
- A write by a second store value, with its own cache, is seen by the first value's next read.

**AT4** [Automated] [Pre-release gate] — A schema 2 store migrates whole. The fixture holds both entry
kinds, distinct vectors, follower places and claims. Check: after a first write that changes one follower
place, only schema 3 files remain. A new store value reads the fixture with that one change. A crash before
the manifest switch leaves the schema 2 segment readable, and the next write migrates it.

**AT5** [Automated] [Pre-release gate] — A crash on either side of the manifest switch, in a write that
changes both parts, leaves a complete generation. Check: a new store value reads the whole old pair before the
switch and the whole new pair after it. The next write removes only unnamed segments, and the lock, pause
file, events and receipts stay.

**AT6** [Automated] [Pre-release gate] — The byte limit counts both parts. Check each case:

- A state-only write near the cap succeeds.
- A write where each part fits alone, but their sum passes the cap, fails.
- A write whose generation fits the cap, but whose staged files and the other top-level files pass the
  limit, fails, and a pause can still be recorded.
- After each failure, a new store value reads the previous generation.

**AT7** [Automated] [Pre-release gate] — `Recover` still works across both parts. Check: its expiry,
version changes, session ends and event appear together. A refused write keeps the generation and the pause
token. After a success, a newer pause survives the removal of the older token.

**AT8** [Manual] [Post-release verification] — After `recue install` and 30m of active work like the
baseline's, measure the service's CPU time and disk writes per hour. Check: both are at most half the baseline
of 7.2% of one core and 17 GB an hour.

## Status

`PENDING` — awaiting user authorization to begin implementation.

Director choices, each with its recommendation:

1. Reopen the v0.9.0 decision to keep one segment per generation, and accept a two-part generation under
   one manifest. Recommended: yes. The manifest keeps scope, retention and the size limit atomic, which
   is why that decision was made.
2. Migrate the schema 2 store once, instead of starting fresh and losing up to 30 days of goals and trail.
   Recommended: migrate (AT4).
