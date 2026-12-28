# rede Plan

## Ideas To Explore

Highest IE number used: 10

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
  - For replay scoring, label conflicts and agreements, set pass marks before scoring,
    and calibrate on separate plans. On held-out plans, report missed goals and false
    warnings separately; count unreconstructed plans as misses and incomplete inputs
    as inconclusive.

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
