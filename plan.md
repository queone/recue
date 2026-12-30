# rede Plan

## Ideas To Explore

Highest IE number used: 14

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

- IE13: Revisit how matches reach the judge if notes keep proving noisy or wrong.
  Today no score floor applies: shared IDs fill up to two of five slots, similarity
  fills the rest, and the judge reads all five. Five weak matches may confuse the judge
  more than the embedding scores would. Options: a score floor or a margin over the
  turn's typical score, fewer matches sent, or skipping the call when every score is
  low. Calibrate on labeled cases from normal use, kept apart from the cases that test
  the result. Revisit when `rede log` and reported misses show repeated wrong notes,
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
  - Test: one ordinary Codex session started in the `rede` checkout. It passes when
    `rede` shows a useful, cited finding from another session inside Codex before
    the user approves the plan, without the user asking for a review or relaying it.
    A notice shown only in `rede watch` does not pass.

- IE12: Replace the hooks with session discovery, file watching and direct delivery.
  Treat each Claude Code or Codex session as the unit, keyed by its session ID. Write
  both client interfaces by hand, with no new libraries.
  - Identity: a session's launch folder is not its repository. Claude stamps each
    transcript line with the folder current at that moment, and a session can move
    between folders. Assign each message and file write to the repository its folder
    or written path names. Drop the "all repositories under a folder" scope shape.
  - Discovery: list running Claude sessions from the client's per-process session
    files (session ID, process, start time, name, busy or idle). These files are not
    documented. List loaded Codex sessions from the Codex app server
    (`thread/loaded/list`, `thread/read`: active, idle or not loaded). Codex unloads
    an idle session about 60 s after its last client leaves. Read past sessions from
    the transcripts and the Codex session table. Keep interactive sessions only:
    leave out `codex exec` runs, such as review sessions, subagents and scratch
    sessions.
  - Observation: both clients append to their transcripts as each message happens.
    Watch the files with file-change events instead of polling. Find the user's
    prompt and the agent's turn end in the transcript lines.
  - Delivery to Claude: the session's inbox socket, the one cross-session messaging
    uses. Its path is `messagingSocketPath` in the session's per-process file, beside
    the session ID and `status`. rede writes one JSON line,
    `{"type":"user","message":{"role":"user","content":NOTE}}`, and closes the
    connection. Tested: an idle session starts a turn and shows the note; a busy
    session queues it and runs it as its own turn when the current one ends. Claude
    labels it as a message from another session, never as the user's input or
    approval. It needs no plugin, flag or allowlist, and it works with feature-flag
    fetching off. The line format comes from the client's own help text, not the
    public docs. A session that skips permission prompts holds the note for the
    user's approval, and `crossSessionInbound` can hold or refuse it. Channels are
    ruled out: `DISABLE_TELEMETRY` turns off feature-flag fetching, so the client
    ignores the channel flag.
  - Delivery to Codex: `thread/inject_items` on the shared app server appends the note
    to one session's model-visible history, as a `developer` message, with no new
    turn. The note itself tells the agent to show it to the user. Tested on a TUI
    session hosted by the daemon: the terminal shows nothing at the inject; an idle
    session shows the note on its next turn, and a busy one at the end of the running
    turn. The daemon's socket speaks WebSocket; `codex app-server proxy` alone did
    not answer. A TUI started with `-c` overrides or `--no-daemon` runs its own app
    server, and rede cannot reach it. `turn/start` and
    `turn/steer` are ruled out, since they would look like user input. Generate the
    message shapes with `codex app-server generate-json-schema` for the installed
    version, since the protocol is experimental.
  - Service start: each session's own rede child starts the service if it is not
    running. In Claude, that is a plain user-level `rede` MCP server entry; Claude
    starts it with each session and passes `CLAUDE_CODE_SESSION_ID`. In Codex, it is
    a `rede` MCP server entry in the Codex configuration. Tested: for a session on
    the daemon, the daemon starts one child per thread, with no thread ID in its
    environment, and ends it when the thread unloads, about 60 s after its last
    client leaves. Neither client reads the child's messages. No login agent and no
    shared-rule step.
  - One service only: keep the service's exclusive, non-blocking lock on one fixed file
    per user, so a second copy exits at once; the kernel frees the lock if the service
    crashes. Each session's child keeps a connection to the service for the session's
    life. The service stops after a short grace period with no child connected. It
    closes its socket before it frees the lock. A child that cannot connect starts the
    service and retries, which covers a start that races a shutdown. Check that Codex
    keeps its MCP child running for the whole session.
  - Removal: drop the hooks, the 1 s handshake, its pause and recovery, the Codex hook
    trust entries and the process-ancestor liveness check. `rede install` removes its
    existing hooks.
  - Scope: read every interactive session. Keep each message or file write whose
    folder or path falls under the root.
  - Opt-in: every interactive session, automatically. Claude's inbox socket reaches
    every session, and Codex's `thread/inject_items` every session the daemon hosts,
    with no per-session step, no plugin and no launch flag.
  - Retire the release-notes tool: `rede event`, `rede notes`, the release fact
    gathering and its call. `rede close` stays, for watcher findings. A release happens
    in a session, so its evidence is already in trail. A later turn in an affected repository's session
    finds it like any other evidence. No separate release trigger.
  - Cost: keep the daily cap at 30 calls. A replay of busier past work suggests about
    90 question turns a day. Raise the cap only if `rede log` shows daily-cap refusals
    in normal use.
  - Docs: at the final documentation pass, rewrite `arch.md`'s design section as two
    indexes (trail and compass), two triggers (a new or changed plan, and an agent turn
    that ends with a question), shared IDs then similarity, one capped judge call, and
    delivery through each session's inbox.
  - Settled: the installer adds both MCP entries, each with its client's own command.
    A Codex child gets no thread ID; the service finds threads through the daemon.

- IE14: Close the gaps the hookless-follower change review left open, which shipped
  as they were.
  - Launch filter: the follower reads only Claude transcripts whose launch folder is
    allowed, so a session started elsewhere that later moves in stays unseen. Option:
    read every Claude transcript and keep only in-scope lines, as for Codex rollouts.
  - Writer rule: a write counts only when its writer's folder is allowed, so a write
    from an outside folder to an allowed path gives no version. That change's scope
    said the written path's repository decides.
  - `plan.md`: a write to it gives no version; its ideas are read from disk. That change's
    tests said it gives a version.
  - Rewrites: the follower rereads a transcript that is replaced, shorter, or whose
    header or bytes before the saved place changed. A same-length rewrite between the
    header and the tail goes unseen. That change's scope said "different file".
  - Failed event: the saved place moves past it, and the store pauses until the next
    prompt recovers from the transcripts. A failed write is not retried.
  - Relative Codex paths: a waiting file change with a relative path is dropped. All
    7,315 local file-change paths are absolute today.
  - Pending receipts: a later turn end can replace a failed turn's pending receipt.
  - Bad lines: one invalid line stops reading that transcript until it changes. The
    log shows it.
  - Scan cost: each scan briefly takes a shared lock on any unheld stale Codex lock,
    and runs `ps` once per Claude session file.
  - Late notes: a lost prompt hook lets a late note be delivered; this predates the
    follower. Let the follower record each prompt's time on the pending receipt, so
    the late deadline holds without the hook. Fits the delivery change.
  - Repeat judging: `judgeTurn` has no already-offered check, and no test covers
    repeat judging on the live turn path.
  - Tests:
    - The pause test shows only that observation resumes; it cannot inject a
      short-lived store failure.
    - The upgrade test writes the old store with today's code, not a v0.11.0 binary.
    - The unchanged-goal and lost-hook cases were removed with the legacy stop path;
      no live-path test replaces them.
