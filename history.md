# recue History

One section per release that made a decision or accepted a risk, newest first, with the reason for each.
What a release changed is in `CHANGELOG.md` and git, and settled design is in `arch.md`. Search this file
before you ask to reopen a decision.

## v0.24.0

Decisions:

- Split each store generation into a state segment, written by every write, and an evidence segment,
  written only when the evidence changed, under one manifest.
- This reopens the v0.9.0 one-segment rule. The one manifest keeps scope, retention and the size limit
  atomic, which was that rule's reason.
- Migrate the schema 2 store on its first write, so its goals and trail are kept.
- Keep one decoded evidence copy in the service, keyed by segment name and file identity, with 128-bit random
  segment names.

Risks:

- Every write still copies and compares the evidence in memory, about 40 ms on the live store.

## v0.23.0

Decisions:

- Read ideas from `backlog.md`, or from `plan.md` when no `backlog.md` exists, in each commit and the working
  tree, so history runs across `gavel`'s rename.
- Cite an idea as `backlog IE<N>`, which stays right for both files.
- Keep the working tree's `plan.md` fallback until every adopter has moved.
- Run `gavel update` only after this release is installed, since the old service reads a missing `plan.md`
  as every idea withdrawn.
- Treat a `backlog.md` that is not a regular file as holding no ideas, with no fallback, so a folder's file
  list never becomes ideas.

Risks:

- The first live refresh reads the backlog file twice, so an edit in between gets the first read's time.

## v0.22.1

Decisions:

- Skip the minute expiry pass's store write when it ended no session and aged nothing out, since each write
  rewrites the whole 54 MB store.

## v0.22.0

Decisions:

- Keep a session record's pending plan write across a restart, unless it has an open stop, so the turn is
  judged with its plan. Rewinding would replay events.
- Give a turn that a newer turn replaced before its claim no call, since its note could only be late.

Risks:

- A newer turn end recorded after the older turn's claim still finds that call made, and its finding ends late.

## v0.21.0

Decisions:

- Read the records of one Claude reply together, by message ID, so a shown note's parts are never evidence or
  context. Matching against sent notes could miss reworded text.

Risks:

- An idle session keeps a split note already in its evidence until it writes again or 30 days pass.
- A note shown across two replies leaves the part without the header as evidence.

## v0.20.0

Decisions:

- Give each goal, in its exact wording, to a session at most once, and spend no call on it. Another session
  can still get it.
- Count a goal as given only while its note is sending, delivered or unconfirmed. A ready note ends late once
  the user types.

Risks:

- Two turns judged while the first note waits can each cost a call.
- A call that gives no finding cites no goal, so a later turn can spend a call on the same evidence.

## v0.19.0

Decisions:

- Make observation on or off, with no choice of folders. Each interactive session is the unit, wherever it
  works.
- Keep no code for older versions: the user has the only install, and its store moved by hand.
- Keep saved data while off, within the 30-day limit, so `recue log` still shows past records.
- Let an answer of `on` or `off` replace an unreadable choice. The error names install as the repair.
- Stop a backtest once observation turns off during its reads.

Risks:

- A write to the choice during a judge call withholds the note, but the call already counts.
- No command-level test turns observation off during a backtest's reads. A package test covers it.

## v0.18.0

Decisions:

- Start the service from a `recue mcp` entry in each client. It lives as long as the session, and needs no
  hook or login agent.
- End a note as late when the user types before it can be pushed. Only the hook could add it to a prompt.
- Run one service for each state folder, not each user, so tests and trials stay apart.
- Keep the service while a followed session runs, even with no program connected.
- Leave Codex's saved trust entries. Codex owns that file, and they do nothing without the hooks.

Risks:

- A Codex session on its own app server, or a Claude session with no inbox socket, gets no notes.
- An install that stops the service during a judge call loses that finding and its call.
- The last review round's fixes had no reviewer pass. Tests cover them.

## v0.17.0

Decisions:

- Open each note with a header line, its time and `recue private-origin`, so Claude Code's folded message
  shows only that line.
- Send notes to Claude Code in its `<cross-session-message>` form, named `recue`, because its terminal then
  hides the client's long safety text.
- Tell the agent to answer other requests as usual, since a note can arrive with an unrelated prompt.
- Keep matching the older `[recue private-origin]`, because old notes stay in transcripts.

Risks:

- Claude Code does not document that form. A version without it would show tags and the long text, but the
  note would still arrive.
- A reply that shows a note and answers another request stays out of the evidence whole.
- The last review round's two fixes had no reviewer pass. Tests cover them.

## v0.16.0

Decisions:

- Push each note into its session at most once, and never resend after an unknown result, since neither
  client drops repeats.
- Give notes to every interactive session in scope, with no folder opt-in, because the unit is the session.
- Remove `recue watch` and its local matches, which served only folders without opt-in.
- Call a note late when a prompt comes before its receipt is ready. Reading the store in the hook
  caused races. (replaced in v0.18.0)

Risks:

- The senders do not check folders above the socket's own. Other users cannot normally change them.
- A Claude session that holds or refuses messages counts as delivered, because the client sends no reply.
- Two turns ending in the same millisecond with the same words can lose a note, never repeat one.
- A Codex reply with two IDs could allow a repeat, but Codex writes none.
- The last review round's fixes had no reviewer pass. Tests cover them.

## v0.15.4

Decisions:

- Tests no longer prove that the retired release commands and release notes stay gone, by gavel's test rule.
  The kept old state stays tested.

## v0.15.1

Decisions:

- Catch-up drops a Codex turn that ends without a folder, such as a shell command, as the follower does.
  Waiting on it blocked every note.

## v0.15.0

Decisions:

- Rename the tool from rede to recue everywhere, names no user sees included, so no old name invites
  confusion later. CUE stands for Contextual Understanding Engine.
- Read no old name in code. The user converts the moved state, data, hooks and transcript markers once,
  by hand.

Risks:

- Replacing the old note markers in transcripts also rewrites quoted mentions in user messages; a copy
  keeps the originals.

## v0.14.0

Decisions:

- Honor the saved `all` choice on upgrade so interactive sessions anywhere contribute evidence without another selection.
- Keep live judging and delivery opt-in per work tree. (replaced in v0.16.0)
- Use each message's folder and each write's target to identify its work tree. Outside Git, keep the message with its session and folder.
- Stop the old watcher before upgrading its store so concurrent hooks share one watcher and keep prior feedback, receipts and call claims.
- Use distinct work-tree labels in judge citations so equal folder names remain distinguishable without sending their absolute paths.

Risks:

- Older binaries cannot read schema 2 because the upgraded store records sources differently.
- Stopping the watcher during a judge call can leave a paid call without a finding. Keep its ledger entry to prevent a second charge.

## v0.13.0

Decisions:

- Read every Claude transcript, wherever its session started, as for Codex rollouts. The start
  folder never limits which sessions rede reads.
- Skip a transcript that vanished or cannot be identified during catch-up, as the follower does, so
  one broken file anywhere cannot stop catch-up.

Risks:

- A transcript with a broken header is skipped without a log line in catch-up.

## v0.12.0

Decisions:

- Follow sessions from their transcripts. Keep the hooks registered, and use only the prompt hook,
  until direct delivery replaces it. (replaced in v0.18.0)
- Keep the folder opt-in and scope choice until direct delivery ships.
- Treat turns that ended before the service's first scan as history, so a restart judges nothing twice.
- Count a write only from an allowed folder, as the opt-in did before.

Risks:

- A Claude session started outside the allowed folders stays unseen after it moves in.
  (replaced in v0.13.0)
- A same-length rewrite inside a transcript goes unseen, because clients only append.
- A failed event pauses the store until the next prompt recovers from the transcripts.
- One invalid line stops reading that transcript until it changes; the log shows it.

## v0.11.0

Decisions:

- Retire the release-notes tool, `rede event` and `rede notes`. A release happens in a session, so
  the watcher already sees its evidence.
- Keep `rede close` only for watcher findings, which need user feedback.
- Keep old release calls in the totals and the daily cap, because they were real spend.
- Leave old event folders and seen sets on disk, never read or changed, so no user data is lost.

## v0.10.1

Decisions:

- Retire the Python setup and its hook settings. Install now refuses a hook that still
  carries them, instead of replacing it, so the user reconciles it.

## v0.10.0

Decisions:

- Judge only a final question or approval stop in an opted-in folder, because about 90 such
  turns a day exceed the daily cap.
- Raise the daily judge cap from 20 to 30 calls.
- Deliver a ready finding once, at the next prompt in its session. Mark a later finding late and
  show it in `rede watch`.
- Let one install grant cover reading and judging across the whole scope, root included.
- Discard the old watcher store instead of migrating it, because it held no stops, notices or
  feedback.

Risks:

- Release without the staged and ordinary-session live checks or a plan and change review.
  Both live checks run after release.
- Plan stops outside opted-in folders no longer reach the judge.
- A turn not yet indexed when it ends closes as unverified, with no retry.

## v0.9.0

Decisions:

- Store goal vectors as raw float32 after the gzipped JSON, because JSON numbers under gzip made each hook transaction miss the 1 s deadline.
- Keep one segment for each generation, so scope, retention and the size limit stay atomic. A separate vector file and a receipt journal were rejected.
- Let a paused prompt recover and record in one transaction.

Risks:

- A store that neither process can write can miss a gap. Both warnings name the failure.
- An older rede cannot read the new segment layout.

## v0.8.0

Decisions:

- Measure each hook reply before changing the 1 s deadline or the store design, because the slow step is not yet proven.
- Keep the reply after the disk write, so a reply still means that the service recorded the event.

Risks:

- A slow store rewrite can still time out each hook and renew the pause until a fix ships.
- The timing log keeps session and turn IDs, but no text, in the private store folder.

## v0.7.0

Decisions:

- Embed on Metal with a pinned llama.cpp build and GGUF model, so rede needs no Python or CPU runtime.
- Bind llama.cpp with rede's own purego code, because yzma's libffi package runs in every rede process and writes to the user cache.
- Embed in a child process, so a timeout or crash cannot stop the watcher.
- Check each download's size and SHA-256 before publishing, and ask once. This replaces reusing working Python and model files.
- Drop the Python and model settings from hooks; leave the old environment for the user.

Risks:

- rede requires llama.cpp to report N/N layers offloaded to Metal; individual operations may still run on the CPU.
- Q8 scores can differ from bf16 scores; REDE_MATCH_MIN stays 0.80.
- A failed setup leaves embedding unavailable until rede install succeeds.

## v0.6.0

Decisions:

- Test one fixed string offline so the diagnostic verifies the watcher's actual embedding runtime without reading session text.
- Reuse working Python and model files. Ask once before setting up missing parts so the user controls downloads and changes to the private environment.
- Keep a working hook configuration if replacement setup fails so an upgrade can be retried while sessions keep using embeddings.

## v0.4.0

Decisions:

- Register watcher hooks during installation so adopters can use either client without editing its settings. Preserve existing hook restrictions on upgrade. (replaced in v0.18.0)
- Leave observation off until the user chooses individual folders or all Git repositories under one directory. The directory grant includes its root repository and future repositories. (replaced in v0.14.0)
- Bind the hooks to the selected paths so a client launched from another shell uses the same grant. Keep client trust under user control. (replaced in v0.18.0)

## v0.3.0

Decisions:

- Replay rebuilds its index from the supplied evidence so each run can report gaps. The live watcher saves goals and plan versions for reuse.
- Show a cited question in a private terminal while a plan can still change. The user keeps control of the decision and each session.
- Limit observation to allowed sources and share the judge budget with release events to bound spending.

Risks:

- A finished Codex turn without a folder can stall judging. Excluded text can reach the chunk limit before its folder is known.
- A late Codex prompt can hide a plan question. Indexes from earlier development builds can omit goals.
- The final client rerun, remaining watcher coverage and held-out replay scoring are deferred so ordinary use can guide tuning.

## v0.2.0

Decisions:

- `rede` is a read-only advisor, not a supervisor. A small, dedicated program can
  reason about why a repository needs to know something. The supervisor commands, the host and the grant
  leave, so each v0.1.0 supervisor decision no longer applies.
- The first event is a `gavel` release: `rede event gavel TAG` reads facts about the release and about
  each repository under the root that adopts `gavel`, asks Claude, and writes a note only for an adopter
  that a release fact and an adopter fact together show an effect on.
- The limits are: model `opus`, 20 calls each local day, 64 KiB of facts, and $2 and
  10 minutes each call. A log that cannot be read stops the call, so the cap cannot be passed.
- The model gets no tools, only the facts. Claude runs with `--tools ""`, `--safe-mode`, no setting
  sources, no MCP servers and no saved session, in an empty folder in the state folder.
- `rede` checks each note: the target is an adopter named once, the reason has text, and the cited facts
  were sent and belong to the release and to the target. It does not check that the facts support the
  reason; the agent that reads the note checks that.
- An answer that does not match the schema, or a release file that Git cannot read, fails the event. The
  event stays undone, so it can run again.
- `git` runs without the caller's `GIT_*` variables and with no lazy fetch, so a read never goes to another
  repository or to the network.
- The call starts in a waiting shell and runs only after `rede` records its process group in the event
  lock, so a killed `rede` cannot leave a call that the next run does not know about.
- `rede notes` shows only the notes of the repository that holds the working folder, and marks a note seen
  only when it wrote that note in full.
- A session that cannot write the state folder, such as a sandboxed Codex session, still reads its notes,
  with one line that the next run shows them again. It runs `rede close` with approval to leave its
  sandbox. Full Codex delivery waits for a `gavel` rule.
- The daemon, its launchd service and the `rede notes` warning when the daemon is down come in a later
  change. (replaced in v0.3.0)

Risks:

- The fixes for the last code review round had no reviewer pass, since a change gets three rounds. The
  build and new tests cover each fix.
- `rede` trusts links that the same user puts in its own state folder, which is mode 0700. It follows no
  link at or in `events/`, but it does not check `seen/`, `calls/` or `log.jsonl` for links.
- Four tests are weaker than the review asked: the input-cap test through `rede event`, the call limits,
  nonzero counts in `rede log`, and an exact content hash. They wait as a plan idea.
- A live call signs in through the user's own Claude home. `--no-session-persistence` keeps its
  transcript out, and the live test found none.

## v0.1.1

Decisions:

- The help test compares the `README.md` Usage block with `rede help` without the version line, and only
  checks that line's form. Each release changes the version, and the v0.1.0 release broke the exact match.

## v0.1.0

Decisions:

- The supervisor must be Claude in this release. A Codex supervisor's sandbox blocks the host's Unix
  socket; that pair waits for its own change with a narrow `rede.rules` check. (replaced in v0.2.0)
- The supervisor drives `rede` through CLI commands, not an MCP server. (replaced in v0.2.0)
- An implementer takes instructions from files and approvals only from `rede`. Claude runs with
  `--setting-sources ""`, so no user permission rule approves an action; `rede` supplies its instructions.
  (replaced in v0.2.0)
- Each Codex session gets its own home: a link to the user's `auth.json`, a copy of the global
  `AGENTS.md`, and no rules and no `config.toml`. Only the user's top-level `model` and
  `model_reasoning_effort` pass, as `-c` overrides, as one-line strings. (replaced in v0.2.0)
- Codex runs with the `read-only` sandbox, so a write reaches the supervisor as a prompt. A Codex
  permissions allow covers the rest of that turn. (replaced in v0.2.0)
- `rede` keeps the user's global instructions in each implementer, and the repository's root instruction
  file with its imports. A deliberate import of a file above the repository is allowed; discovery of
  parent files is not. (replaced in v0.2.0)
- The grant delegates the Director's authority and does not confine. `rel` counts only when the
  supervisor relays it as the Director's own word. (replaced in v0.2.0)
- `rede` forces no sign-in refresh. It checks the `auth.json` link after each Codex turn and before each
  Codex start, and fails with the command that restores it. (replaced in v0.2.0)
- The repository must be the root of a Git work tree. (replaced in v0.2.0)
- Each agent gets the environment and `PATH` of the `rede start` call that started it, without the
  supervisor's session variables, so supervisors with different homes can share one host.
  (replaced in v0.2.0)
- A write to an agent that fails or takes over 30 seconds stops that agent, since its input may hold part
  of a line. (replaced in v0.2.0)
- The host keeps each turn's result until it has written that result to a caller, and then for 16 more
  turns. `send` and `answer` wait for their own turn. (replaced in v0.2.0)

Risks:

- A caller killed after the host writes a result to its socket can lose that result. Only a result
  older than the last reply is at risk, since `rede wait` prints the last reply again.
- A Codex `model` value that spans lines gives no override. Such a value is not a model name in practice.
- `rede` does not detect an indented code block inside a list item or a block quote, so an `@path` there
  counts as an import. A Markdown parser would add a dependency.
- A live Claude implementer signs in through the user's own Claude home, so Claude writes its session
  transcripts there. Claude cannot sign in under a test-only home.
- Three live checks did not fully run: a Codex implementer declined to read a parent's sibling file;
  Claude's own-home rule check ran only as an automated test, since Claude cannot sign in under a
  test-only home; and no Codex sign-in refresh happened during the sign-in check.
