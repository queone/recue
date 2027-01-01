# recue Plan

## Ideas To Explore

Highest IE number used: 15

### Deferred

- IE9: Review the session watcher after its first live week. Use `recue log` and
  reported misses to count eligible plan stops, timely useful questions, repeats,
  late questions and missed decisions. If no eligible plans appeared, record that
  the week gave too little evidence. Prioritize fixes by what affected a decision.
  - Known limits: A finished Codex turn with user text but no folder can stall
    judging for every session. A replayed Codex prompt can hide the next plan stop.
    Text waiting for a folder can hit the chunk limit even if the folder turns out
    to be excluded. An index from an earlier development build can still omit goals
    written after Codex reported its turn folder.
  - Check the released binary in both Claude and Codex. An earlier build passed
    both client checks; the final candidate was not rerun. Verify that an invalid
    stop stays quiet, feedback survives, and the next valid stop shows one question.
    Keep checking that excluded words never reach the judge.
  - Remaining watcher checks cover concurrent starts, idle and excluded sessions,
    interrupted writes, recovery at the storage limit, silence when five goals agree,
    approval appended during a call, replay after restart, verdicts, older state and
    changed goal wording. Check whether the log explains skipped stops and describes
    offline pruning correctly.
    Verify that expired metadata is pruned while replay protection still works.
  - The plan for the Python-free embedder was open for about six minutes in Claude
    Code, and the watcher recorded no plan stop or notice. The cause is open.
  - Check whether `parle`'s Codex reviews are tracked as sessions.
  - For replay scoring, label conflicts and agreements, set pass marks before scoring,
    and calibrate on separate plans. On held-out plans, report missed goals and false
    warnings separately; count unreconstructed plans as misses and incomplete inputs
    as inconclusive.

- IE11: Consider a Swift embedding helper built on `ml-explore/mlx-swift-lm`'s
  `MLXEmbedders`, which runs `BAAI/bge-small-en-v1.5` on MLX, if `recue` comes to
  fine-tune its embedding model on real data. `llama.cpp` runs models but does not
  train them. A `gavel` repository builds one stack, so the helper would live in a
  child repository. Deferred until fine-tuning is planned.

- IE13: Revisit how matches reach the judge if notes keep proving noisy or wrong.
  Today no score floor applies: shared IDs fill up to two of five slots, similarity
  fills the rest, and the judge reads all five. Five weak matches may confuse the judge
  more than the embedding scores would. Options: a score floor or a margin over the
  turn's typical score, fewer matches sent, or skipping the call when every score is
  low. Calibrate on labeled cases from normal use, kept apart from the cases that test
  the result. Revisit when `recue log` and reported misses show repeated wrong notes,
  missed connections, or calls that find nothing.

### Open

- IE10: Guide ongoing tuning by one question: what did one session learn that
  would help the user decide what to do in another session, while there is still
  time to act? The watcher should notice this during ordinary work in Claude Code
  or Codex, without the user having to ask for a review or relay the finding.
  For example, if one session is waiting on work that another has finished,
  show what finished and where that was confirmed while the next task is still
  undecided. If the user already knows, stay quiet. The user chooses what to do.
  Plan approval is the first place to try this. Use timely notices, needless
  interruptions and missed connections from live use to choose what to tune next.
  - Test: one ordinary Codex session started in the `recue` checkout. It passes when
    `recue` shows a useful, cited finding from another session inside Codex before
    the user approves the plan, without the user asking for a review or relaying it.

- IE12: Finish the session watcher: observation is on or off, with no choice of folders.
  Treat each Claude Code or Codex session as the unit, keyed by its session ID.
  - Scope: read and keep every interactive session on the Mac, wherever it started
    or works. No folder limits what recue reads or keeps. Drop the "all repositories
    under a folder" scope shape and the install choice of folders. The saved `all`
    choice covers this on upgrade. Settle what a saved folder list becomes, since to
    widen it silently would read sessions that the user never granted.
  - Left open when sessions began to start recue without hooks:
    - A scope file written by hand with no root, plus a changed `RECUE_ROOT`, can give
      two services. Dropping the choice of folders ends this.
    - The retired `recue hook` takes 1 s when a client leaves its input open. Remove the
      command once no settings file calls it.
    - When Claude Code refuses both the new entry and the older one, neither is left.
      Install says so, and a rerun adds it.
  - Cost: keep the daily cap at 30 calls. A replay of busier past work suggests about
    90 question turns a day. Raise the cap only if `recue log` shows daily-cap refusals
    in normal use.
  - Docs: at the final documentation pass, rewrite `arch.md`'s design section as two
    indexes (trail and compass), two triggers (a new or changed plan, and an agent turn
    that ends with a question), shared IDs then similarity, one capped judge call, and
    delivery through each session's inbox.

- IE14: Close the follower's open gaps.
  - Repeat judging: the live turn path has no already-offered check, so a later turn
    can spend another judge call on the same evidence, up to the daily cap, and push a
    repeat note.
  - Bad lines: one invalid, complete line pins that transcript's saved place before
    it, and the shared catch-up can then fail and pause the store for every session.
    None has been seen.
  - Restart: startup ends every tracked session but keeps its saved place, so a plan
    write read before a restart has no pending turn when its turn end arrives, and
    that turn is not judged.
  - Replaced receipt: a later turn end replaces an earlier turn's unjudged receipt,
    so that turn is never judged. Its note would be late anyway.
  - Failed event: the saved place moves past it, and the store pauses until the next
    prompt recovers from the transcripts. Accepted in v0.12.0.
  - Rewrites: a same-length rewrite between a transcript's header and its tail goes
    unseen. Accepted in v0.12.0.
  - Relative Codex paths: a file change with a relative path that arrives before its
    turn's folder is dropped. None has been seen.
  - Split replies: Claude can save one reply as several transcript records, and recue
    checks each record alone for a note's header. When an agent shows the header in one
    and the finding in another, the second becomes evidence. Read the records of one
    reply together.
  - Store reloads: the service reloads its whole store, about 200 ms each, several
    times a minute while a session works. Measure its share of CPU before fixing.
  - Tests:
    - The pause test shows only that observation resumes; it cannot inject a
      short-lived store failure.
    - The upgrade test writes the old store with today's code, not a v0.11.0 binary.
    - No live-path test covers unchanged goals since the legacy
      cases were removed.
