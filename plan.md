# rede Plan

## Ideas To Explore

Highest IE number used: 11

### Deferred

- IE9: Review the session watcher after its first live week. Use `rede log` and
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
    changed goal wording. Check whether the log distinguishes a slow acknowledgment
    from a lost event, explains skipped stops and describes offline pruning correctly.
    Verify that expired metadata is pruned while replay protection still works.
  - Evidence of a slow acknowledgment: Codex showed `Hook failed` on three prompts on
    December 28. Each prompt reached Codex. Each `UserPromptSubmit` hook exited 1 after
    about one second, and the watcher's latest error for the session was `i/o timeout`.
    In `cmd/rede/live.go`, one 1-second deadline covers the dial, the greeting and the
    reply after the watcher handles the event, and the hook also pauses the repository.
    The warning now names the step that failed, and the service's `timings` file splits
    each reply into store steps. Use them to find which wait expires and whether the
    watcher records each prompt, so a warning tells the user whether an event was lost
    or its reply was late.
  - All three prompts appear in the watcher's index, but transcript catch-up could
    explain that, so live receipt stays unknown for them. In a later Codex session,
    the watcher saved the matching turn ID and hook timestamp, and the hook timed out
    after 1.044 seconds. That confirms live receipt for that one event.
  - The plan for the Python-free embedder was open for about six minutes in Claude
    Code, and the watcher recorded no plan stop or notice. The cause is open.
  - The watch service outlives its clients when Codex runs through its app-server
    daemon. `clientProcess` in `cmd/rede/live.go` records the first ancestor named
    `codex`, which is the long-lived daemon, so a Codex session never looks ended and
    the service never exits. After every session closed, the index still held two
    Codex clients tied to that daemon, both in the root folder. One of them was later
    confirmed as an ordinary Codex session resumed by the user, so their IDs prove
    nothing about `parle`. Still check whether `parle`'s Codex reviews are tracked.
  - For replay scoring, label conflicts and agreements, set pass marks before scoring,
    and calibrate on separate plans. On held-out plans, report missed goals and false
    warnings separately; count unreconstructed plans as misses and incomplete inputs
    as inconclusive.

- IE11: Consider a Swift embedding helper built on `ml-explore/mlx-swift-lm`'s
  `MLXEmbedders`, which runs `BAAI/bge-small-en-v1.5` on MLX, if `rede` comes to
  fine-tune its embedding model on real data. `llama.cpp` runs models but does not
  train them. A `gavel` repository builds one stack, so the helper would live in a
  child repository. Deferred until fine-tuning is planned.

### Open

- IE7: Tighten four tests of the gavel release notes: check a fact left out for the input
  cap through `rede event`, not only in the render unit test; write the call limits out in
  the test, not the production constants; give `rede log`'s test nonzero refused and
  closed-as-useful counts; check the exact content hash of a working-tree file fact.

- IE10: Guide ongoing tuning by one question: what did one session learn that
  would help the user decide what to do in another session, while there is still
  time to act? The watcher should notice this during ordinary work in Claude Code
  or Codex, without the user having to ask for a review or relay the finding.
  For example, if one session is waiting on work that another has finished,
  show what finished and where that was confirmed while the next task is still
  undecided. If the user already knows, stay quiet. The user chooses what to do.
  Plan approval is the first place to try this. Use timely notices, needless
  interruptions and missed connections from live use to choose what to tune next.
  - Test: one ordinary Codex session started in the `rede` checkout. It passes when
    `rede` shows a useful, cited finding from another session inside Codex before
    the user approves the plan, without the user asking for a review or relaying it.
    A notice shown only in `rede watch` does not pass.
