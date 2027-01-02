# recue Architecture

## Purpose

`recue` watches the user's interactive Claude Code and Codex sessions. When one
session's work bears on a choice another session faces, it puts a note with the facts that show it
into that session. It is read-only: it never edits a repository, approves an action, answers a prompt,
or starts a session in a repository.

## System Summary

recue follows each session's transcript and pushes its notes, and each session keeps it running, as
Behavior describes. Observation is on or off; on covers every interactive session on the Mac.

A changed AC or plan idea, or an agent's question or approval stop, finds earlier goals by local
embeddings. One read-only Claude call, the judge, decides whether a match bears on the choice. A finding
goes into the session as soon as it is ready. `recue close W-ID` records whether a finding was useful, wrong or
late. `recue log` sums the judge's calls, refusals and spend, and the watcher's counts.

## Current Platform

- Go, standard library only; macOS.
- Claude Code (`claude`) for the judge's call, found on the caller's `PATH`; `git` for reading
  repositories.

## Major Components

- `cmd/recue`: the CLI, the watcher service and the program each session runs, the backtest, and the judge with its limits.
- `internal/watch`: compass, trail, matching, the judge's prompts and checks, the on or off choice, and the
  live store.
- `internal/push`: the senders that put a note into a running Claude or Codex session.
- `internal/embed`: the local embeddings.
- `internal/agent`: the read-only Claude call, the session variables it drops, the agent homes, and each
  Codex home's setup, kept for a later Codex call.
- `internal/notes`: the judge's ledger and the judge lock, in the state folder.
- `internal/state`: the state folder.

## Data And Control Flow

The watcher service follows each transcript, indexes it and, at a stop, matches it against earlier evidence. The judge takes the judge lock, clears stale call folders, refuses a
call past the daily cap, logs the call's start, and runs `claude` with the turn and its matches on
standard input. It logs the call's end and cost, checks the finding, and logs a drop. A ready finding
is saved in the live store and pushed into its session. A note that cannot be pushed is tried again until the
user types.

## Architecture Notes

- The model gets no tools and no file but its input, so nothing else leaves the Mac and the model acts on
  nothing.
- A finding is advice: recue checks that its quotes exist word for word, not that the evidence supports
  the gap. The agent that reads it checks that.

## Product Direction

The name `recue` holds CUE, Contextual Understanding Engine: it cues a session again with what other
sessions learned.

recue is one session watcher: a single service that reads and keeps every interactive Claude
Code and Codex session on the Mac, whatever its folder, and puts a cited note into a session when
another session's work bears on a choice that session faces. It stays read-only and advisory.
`backlog.md` tracks the work.

### Design

- Unit: each session, keyed by its session ID. A launch folder is not an identity, since a session
  can move between folders. Each message and file write takes its repository from its own folder or
  written path.
- Choice: observation is on or off, asked at install. On covers every interactive session on the Mac,
  past and future, whatever its folder. recue leaves out `codex exec` runs, such as review sessions,
  Claude `-p` runs, subagents and scratch sessions. Off reads and judges nothing, and keeps the saved
  findings and verdicts.
- Two indexes:
  - trail: what sessions said and did, plus every AC and plan-idea version. It is the record of work.
  - compass: the user's messages, each paired with the agent message it answers. It is the record of
    where the user wants to go.
- Discovery: running Claude sessions come from Claude Code's per-process session files, which are not
  documented. Running Codex sessions come from the writer locks that Codex holds while a thread is
  loaded. Past sessions come from the transcripts.
- Following: both clients append to their transcripts as each message happens. recue follows them
  with file-change events, with no polling and no hooks.
- Two triggers: a new or changed AC or plan idea searches compass and other repositories' plan ideas. An
  agent turn that ends with a question or an approval stop searches trail. Both leave out the
  receiving session and any later evidence.
- Matching: shared IDs, then similarity. Local embeddings keep the text on the Mac for this step. Shared,
  repository-qualified IDs and paths fill up to two of five slots, and similarity fills the rest. No score
  floor applies.
- Judge: one capped Claude call per trigger reads the turn and its five matches. It decides whether a
  match bears on the choice, whether it is still true, and whether the receiving agent already knows it.
  At most 30 calls a day; raise the cap only if `recue log` shows refusals in normal use. recue checks
  that every quote in the answer exists.
- Delivery: a note goes into each session's inbox, under its session ID. The note tells the agent to show
  it and wait before acting on the user's choice. A note ready only after the user replies is late.
  - Claude Code: recue writes the note as one JSON line to the session's inbox socket, the one
    cross-session messaging uses; its path is in the session's per-process file. The note goes in the
    client's `<cross-session-message>` form, which names `recue` as the sender. An idle session
    starts a turn with it; a busy one runs it when the current turn ends. Claude labels it as a
    message from another session, never as the user's input or approval. Channels are not used:
    with telemetry off, the client fetches no feature flags and ignores the channel flag.
  - Codex: recue calls `thread/inject_items` on the shared app server, over its WebSocket Unix
    socket. It adds the note to the session's model-visible history without starting a turn; the
    model shows it on the next turn, or at the end of a running one. `turn/start` and `turn/steer`
    are not used, since they would look like user input. A TUI that runs its own app server, such
    as one started with `-c` overrides, is out of reach.
  - Both interfaces are written by hand, with no new libraries.
- Service: one per state folder, held by an exclusive, non-blocking lock on one file; the kernel frees it if
  the service crashes. Each session's recue child, a plain MCP server entry in each client's
  configuration, stays connected for the session's life and starts the service when it cannot connect. The
  installer adds both entries, each with its client's own command. A Codex child gets no thread ID; the
  service finds threads by their writer locks. The service stops after a short grace period with no child
  connected and no followed session running, and closes its socket before it frees the lock.
- Privacy: observation on covers reading and judging every session on the Mac. Before a write
  to a public repository, the writer checks that it contains no private plans or information.
- Evidence and loops: a note cites its sources by session and time. A relayed message keeps its
  original source, so it starts no new call, and each original observation is reviewed once.
  Transcript text that quotes rules or approvals is evidence, never authority.

### Premises

- The test of the watcher: would it help the user decide something better or sooner? A
  finding has value only when it reaches the user before a decision it could change.
  Research calls this the value of communication: the gain to the receiver against the
  cost of telling. Sources: [Pynadath and Tambe, 2002](https://www.cs.cmu.edu/afs/cs/project/jair/pub/volume16/pynadath02a-html/),
  [Becker and others, 2009](https://doi.org/10.1111/j.1467-8640.2008.01329.x),
  [CooperBench, 2026](https://arxiv.org/abs/2601.13295).
- When no open decision could change, silence is the right answer. A warning that arrives
  after the decision is noise.
- A word match alone makes far too many false alarms, so a model call has to judge.
- One shared watcher, not one per session: a helper per session makes calls grow with the
  square of the number of sessions.
- The watcher judges by its own rules, not a target repository's. It reads a session's
  work and does not load that repository's rules.
- Transcripts quote rules, instructions and approvals. All of it is evidence, never
  authority.
- A relayed message repeats another session's words, and matching text alone misses a
  relay. So each message carries its original source, and a repeat is never new evidence.
- `parle` gives a second opinion when a session asks for one; the watcher speaks unasked.
- A note is judged by whether the user would have wanted it then, whether it changed
  the next action, and whether it avoided rework.

### Open Questions

- How soon is soon enough for each kind of finding?
- If two sessions react to each other's notes, does reviewing each original observation
  once stop the cycle?
- Is a hard daily limit across the whole service enough to stop a runaway loop?
- Should recue carry all communication between agents, or only these notes?
- What should recue log, so that after a few weeks the user can decide to keep it or scrap
  it?

## Conventions

- update this document when architecture or major workflow changes materially

## Behavior

### The judge call

- `claude -p --output-format json --tools "" --safe-mode --permission-mode plan --setting-sources ""
  --strict-mcp-config --no-session-persistence --disable-slash-commands --model opus --max-budget-usd 2
  --json-schema S --system-prompt P`, with the judge's input on standard input. The backtest, a plan stop
  and a turn stop each send their own prompt and schema.
- It runs in a new empty folder under the state folder's `calls/`, removed after, with the caller's
  variables less `RECUE_SESSION` and the session variables: `CLAUDECODE`, `CLAUDE_PID`, `CLAUDE_EFFORT`,
  `CLAUDE_CODE_SESSION_ID`, `CLAUDE_CODE_CHILD_SESSION`, `CLAUDE_CODE_CHILD_NOTES_DIR`,
  `CLAUDE_CODE_MESSAGING_SOCKET`, `CLAUDE_CODE_MESSAGING_TOKEN`, `CLAUDE_CODE_BRIDGE_SESSION_ID`,
  `CLAUDE_CODE_SESSION_ATTENDED`, `CLAUDE_CODE_ENTRYPOINT`, `CLAUDE_CODE_EXECPATH`,
  `CLAUDE_CODE_STARTER_READS_FOLDER_SETTINGS`, `CODEX_CI`, `CODEX_PERMISSION_PROFILE`, `CODEX_SANDBOX`,
  `CODEX_SANDBOX_NETWORK_DISABLED`, `CODEX_SESSION_ID`, `CODEX_THREAD_ID`, `CODEX_TOOL_CALL_ID`,
  `CODEX_VERSION` and `CODEX_APPLY_PATCH_PRESERVE_LINE_ENDINGS`.
- It runs in its own process group. A shell starts the group and waits until recue has recorded the group in
  the judge lock, then runs `claude` in its place; if recue dies first, the shell exits and `claude` never
  runs. The 10-minute limit, a SIGINT or SIGTERM to recue, and the call's end each kill the group.
  `RECUE_TEST_CALL_TIMEOUT` can only shorten the limit, for tests.
- Claude prints one JSON result: `subtype`, `is_error`, `session_id`, `total_cost_usd`, `modelUsage`, and
  the answer in `structured_output` (probe, Claude Code 2.1.352, 2026-12-18). A result with `is_error` or a
  subtype other than `success` fails the call, with its cost logged.
- Managed Claude settings and managed-plugin hooks still apply under `--safe-mode`; none were in force at
  the probe.

### Judge lock and ledger

- The state folder is `$RECUE_STATE`, else `$XDG_STATE_HOME/recue`, else `~/.local/state/recue`, mode 0700.
- The judge lock, `event.lock` in the state folder, keeps one judge call at a time across the backtest and
  the watcher service. The call inherits it, so a call that outlives a killed `recue` keeps others out. The
  lock file records the call's process group, path and deadline; a later judge that finds the lock held
  past the deadline kills the group, when its leader's command line still starts with that whole path,
  spaces and all. A judge that finds the lock held makes no call and reaches no cap check.
- Under the lock, the judge removes `calls/`, the folders of calls that stopped before they cleaned up. It
  reads, changes and logs nothing else.
- `log.jsonl` is the ledger: one line per call start, call end (model, session, input bytes, seconds,
  cost, error), dropped finding and refusal. Every writer appends under `log.lock`, and each entry starts a
  line of its own, so a line a crash cut short joins nothing, and reading skips it; a cut call start hides
  no call, since the call starts only after that line is written.
- The daily cap is 30 call starts on the local day, checked under the judge lock with the call start
  written in the same step. A call past the cap is refused and logged. A log that cannot be read stops
  the judge with no call.
- `recue log` counts calls, refusals and spend from the ledger. A call start with no end, or an end with no
  cost, counts as a call of unknown cost.

### compass

- `compass` is the user's direction, for the session watcher. Each `recue backtest` run builds it fresh in
  memory from the declared inputs and writes none of it to disk.
- Choice: `observation.json` in the state folder holds `{"on": true}` or `{"on": false}`. A missing file is
  off, and so is one that cannot be read. While off, `recue backtest` reads nothing, not even the embedder's
  setting, and names `recue install`. While on, it reads every interactive session. It reads the choice
  again before each transcript and each plan source, and stops with an error once observation is off or the
  choice cannot be read; before each judge call, off leaves that case not judged.
- Inputs: Claude transcripts under `$CLAUDE_CONFIG_DIR/projects/` (default `~/.claude`), Codex rollouts
  under `$CODEX_HOME/sessions/` (default `~/.codex`), every `.jsonl` file under each `--transcripts` folder,
  and the backlog history of each work tree that an interactive session's records touch. One read gives
  both the goals and the AC versions, confirmed Codex file changes included. Every copy of a transcript is read, a live one and its archive alike, and each
  distinct message and version counts once. Only an interactive session counts: a Claude record must say
  `entrypoint` `cli`, and a Codex session's metadata must name the terminal client (`codex-tui` or
  `codex_cli_rs`) or the desktop app (`Codex Desktop`), started from `cli` or `vscode`, and not as a
  subagent. Sidechains, meta records, compaction summaries, tool results and the wrappers that a client
  adds, such as command tags and environment blocks, give no entry.
- Complete inputs: the run names each cause that makes its inputs incomplete: a transcript, folder or
  backlog file that cannot be read; a transcript line ending in a newline that does not parse; a Claude user
  or assistant record, or a Codex `session_meta` or `response_item` record, without a field recue reads or
  with no content, or with content that is neither text nor a list of blocks that each hold the fields recue
  reads; a session folder that is not an absolute path; a Codex session without its client or source, or an
  item without its type; a line with no type; a link to a folder inside a walked folder, which is not
  followed; a `--transcripts` path that is missing or not a folder; and a plan source whose backlog history
  Git cannot read. Only a folder with no `.git` entry in it or above
  its real path has no history. Blank lines, and a missing Claude `projects` folder or Codex `sessions`
  folder, are no cause: they mean no history. Every cause prints before anything else can stop the run. Other record types are read only for their time. A last line with no
  newline is read when it parses; when it does not, it is an append still being written in a live
  transcript, and a cause in an archive. A transcript that expired before the user archived it is unknown,
  not a cause.
- A message entry holds the user's own typed words, cut into chunks of at most 1,500 bytes. The agent reply
  just before it is kept as context, cut to 2,000 characters; the judge never takes it as a goal.
- A plan entry holds one `- IE<N>:` line of a source's backlog, with its indented continuation lines. The
  backlog is `backlog.md`, or `plan.md`, the name `gavel` used before it renamed the file. Each revision
  reads `backlog.md` when it has that entry, else `plan.md`, so the history runs across the rename: an idea
  keeps its first date, and the rename withdraws nothing. An unusable `backlog.md` never falls back to
  `plan.md`. Each new wording is a new entry, dated by its commit. The working tree counts as one more
  revision, dated by the run. An idea that a revision no longer holds gets a dated withdrawal, which reads
  `IE<N> was removed from the backlog`. A missing backlog file, or one that is not a regular file inside its
  repository, holds no ideas. A finding cites an idea as `REPO backlog IE<N>`. The history comes from
  `git rev-parse`, `log`, `ls-tree` and `show`, run as in `### Facts`.
- Embeddings: a child `recue` process embeds each batch with a pinned `llama.cpp` build, loaded through
  recue's own `purego` binding with no cgo, and a pinned Q8 GGUF copy of `BAAI/bge-small-en-v1.5`. The
  parent passes texts as JSON lines and can kill the child at its timeout, so a library crash cannot stop the watcher. A text's
  vector is the model's first-token state (CLS pooling), as BGE models specify. Session text is tokenized
  as plain text and never parsed into control tokens. A text past the model's 512-token limit, special
  tokens included, is split into token windows, each with its own vector, so no words are dropped. The
  child opens `libllama` by its absolute path in the pinned folder, drops `GGML_` settings and searches
  for no backends. recue selects the Metal device and requires `llama.cpp` to report N/N layers offloaded
  when loading the model, before any inference. Individual operations may still run on the CPU.
  A missing or failing runtime stops the run with one error line. Each vector is scaled to length 1, so
  a score is the cosine similarity of two texts. Vectors carry the runtime, model and revision that made
  them; when these change, the next refresh re-embeds every goal and old trail vectors are recomputed
  when next needed.
- Limit: before it embeds anything, the run counts the chunks to embed: every goal chunk, and every chunk
  of each version it scores. At or above `RECUE_BACKTEST_MAX_CHUNKS`, default 50,000, it embeds nothing and
  says so. Each run prints the chunks it found, the chunks it embedded and its elapsed time. A run with
  incomplete inputs, or past the limit, ends with `verdict: inconclusive` and the reason, with or without
  `--cases`.

### Watcher installation and the on or off choice

The Go bootstrap copies its binary to GOBIN or the first GOPATH's bin folder. For each client found on PATH, it
adds a user-level MCP server entry named `recue`, which runs `recue mcp`, with the client's own `mcp add` command.
The entry binds `RECUE_STATE`, `CLAUDE_CONFIG_DIR` and `CODEX_HOME` to absolute paths, and nothing else.
A private install.json in the user's local recue data folder remembers those paths for future installs.
A retry picks up missing clients. It replaces recue's own older entry, keeps an equal one, and leaves and reports
another program's entry of that name. When Claude Code refuses the new entry, install tries to put the older one back, and says so if that fails. Claude Code keeps user entries in its configuration folder when
`CLAUDE_CONFIG_DIR` is set, even to the default folder, and in the home folder otherwise. So its command gets that
variable as the install shell has it; when the shell has none, it gets a saved folder that is not the default.

The installer asks whether observation is on or off, and says that on reads past and future sessions in any
folder and that their evidence can go to judge calls. Enter keeps the saved choice; a new install starts off.
Another answer exits nonzero and changes no choice, client entry or service; an upgrade has already replaced the
binary by then. With Enter, a saved choice that cannot be read makes install exit nonzero and name it; an answer of
`on` or `off` replaces it. The answer goes to `observation.json` in the state folder. Off stops the running service at once and
keeps the saved data. Install changes no client hook.

With observation on, the installer then stops the running service and starts the new one. It first checks the
socket's peer, the command and the lock's holder. It waits for the new one to answer, for up to a minute, and exits nonzero
when that one fails. A judge call that runs at that moment is spent and its finding lost.

`recue doc` and `recue install` check each pinned file's size and SHA-256 in the local data folder that
holds install.json, then embed one fixed string offline with the same child the watcher runs. No session
evidence goes to the probe. The diagnostic exits nonzero unless it produces a finite vector of length 1,
from a child that passed the Metal check, on Apple Silicon. A missing part can be downloaded; a part that
differs from its pin is named with the command to remove it, and setup leaves it alone.

After the choice, the installer asks once before downloading missing parts: the `llama.cpp`
b13368 macOS archive from GitHub and the model file from Hugging Face, each over HTTPS with a deadline.
It rejects a body shorter or longer than its pinned size or with another SHA-256. From the archive it
keeps only the pinned libraries and their license, under the names the libraries load, and skips every
other entry. Each part is staged in a hidden folder and published by one rename after every check
passes; a stage that an interrupted setup left is removed after an hour. Decline or EOF skips setup and
continues with the clients. An approved setup failure exits nonzero and each client's result is reported
separately.
Sign-in remains under the user's control.

The watcher and backtest discover plan sources from the records of interactive sessions. Git identifies the
containing work tree; a folder outside Git is its own source. A message outside Git
keeps its session and folder. A write belongs to its target work tree. Linked work trees share a
repository for excluding a plan's own ideas. Standalone replay resolves the paths it sees today.
A backtest case can name the absolute AC path; a relative path must identify one file. Judge
metadata uses distinct work-tree labels and relative citations. Evidence text stays verbatim.

The live store is `watch/store` in the state folder, and the service's socket and lock follow from that path.
A store generation is schema 3: the `current` manifest names a state segment and an evidence segment, and
each must open with `recue-seg1` and hold schema 3. The evidence segment holds the goals, trail entries, AC
versions, their vectors and the model; the state segment holds the rest. Every write saves a new state
segment, and saves a new evidence segment only when the evidence changed by value. The service keeps one
decoded copy of the evidence segment, keyed by its name and file. Its own evidence write stores a copy that
equals a disk read; evidence written by another process is decoded on the next read. It learns the client
list from the state segment alone. A manifest naming one schema 2 segment is read as it is until the first
write migrates it; recue reads no other form. Before staging, a write syncs the folder and removes any segment or
staged manifest that `current` does not name; after the switch it removes the segments the new manifest
does not name. The new generation's segments, reused evidence included, stay within half the byte limit,
less the reserve for a pause record. A concurrent session uses the same store and service. The ledger keeps
started calls, even when shutdown interrupts one.

While observation is off, only the 30-day limit removes saved data. An aged sent finding keeps its ID and
verdict and loses its quotes and reason; an aged unsent finding or missed connection goes. `recue log`,
`recue close` and `recue missed` keep working. `recue log` says that observation is off, and why when the
choice cannot be read, and lists running sessions without reading a transcript. Turning observation on again
reads the turns written while off as history, with no judge call for them.

### Live session findings

Compass holds user direction paired with the preceding visible agent reply. Trail holds
agent messages, confirmed AC versions and plan-file ideas with their revisions. The AC
belongs to the work tree containing its target. Its writer keeps its own source.
A turn-end search uses the final reply and the user input it answers against other
sessions' trail. At a plan stop, the plan also searches compass and effective plan-file
ideas. Earlier evidence must come from outside the recipient session. At most two of five distinct matches can share a qualified
ID or path. Select the newest exact hit and the best remaining exact hit by similarity.
Fill remaining slots by window similarity. A path needs a file extension or must exist.
A turn is searched and judged when its final reply asks a question or ends at an approval stop, in every
interactive session while observation is on.
The shared daily cap
is 30 calls. One decision gets at most one call under the common
call ledger and budget. A note needs exact quotes from the decision and its source.
A session gets each goal, in its exact wording, at most once. The search leaves out each goal that a finding
for the session cites while its note is sending, delivered or unconfirmed, so a fresh goal takes its place. A
late or closed note never reached the user, and a ready one never will once the session's next turn ends, so
their goals can be given again. A turn with no match left for that reason ends `already given`, with no call,
and the claim just before the call checks again. Another session can still get the goal.

The service finds each session itself, keyed by its session ID. It follows each Claude
transcript whose header shows the `cli` entrypoint and no sidechain, and each Codex rollout
from a client the user types in. It leaves out `-p` runs, subagents and `exec` review runs.
A Claude session runs while its session file names a live process with the recorded start
time. A Codex session runs while its writer lock exists and is held, and its rollout's header
shows a client the user types in. The service watches the transcripts of running sessions, whatever
their age, and those changed in the last hour, each Claude project folder, and the folders where
session files, rollouts and writer locks appear, with the system's file events. It rescans
every 30 s for what they miss.

Each new complete line becomes an event: a prompt, a successful write, or
a turn end with the final reply. Claude's turn ends at its `turn_duration` record; Codex's at
`task_complete`. A Codex write is a completed `FileChange` item. The service saves its place
in a transcript only after complete lines. It reads a transcript
again from its start when the file is replaced or shorter, or when its header or the bytes
before its place changed. Reading stops before a line that is not a valid record or lacks a
required field, and the service logs it. An event the store fails to record pauses
observation; the next prompt recovers from the transcripts. A turn that ended before the service's first scan after it started is history and
gets no judge call. A turn end is recorded, with its event, in its session's receipt before
it is judged, so a restart judges a recorded turn once. A call whose start is in the ledger
is never made again. A session record ends when its client no longer reports it running and
no judgement is in flight. At startup, a record with an open stop ends, since a previous process's stop cannot
publish a result; any other record keeps its pending plan write, since the service goes on from its saved place
and cannot read that write again. The claim before a call closes when a newer turn end has replaced the turn's
receipt, since its note could only be late; one recorded after the claim finds the call made.

`recue mcp` is the program that each client runs with every session. It answers as an MCP server that offers
nothing, holds one connection to the service, and ends when the client closes its input. With no service to connect
to, it starts one and tries again, after 250 ms at first and up to 30 s. With observation off it starts none. The
service holds an exclusive lock on one file beside its socket, so a second one exits at once. It writes one byte to
each connection it takes, so a program can tell a service that is stopping from one that runs. It ends after 30 s
with no program connected, no judge call, and no followed session running. Turning observation off ends it as soon as no judge call runs. It closes its socket before the lock is free.

Each message counts for the repository its own line names: Claude's per-line folder and
Codex's turn folder. A write counts for the repository of the written path. The folder a
session started in decides nothing else. A Codex turn's lines wait for its folder; a turn
that ends with none counts for no repository.

The service pushes a ready note itself. Just before the send it reads the transcript after the turn's own end
record. If the user has typed since, the note is late and is not sent. If that record is missing, the
session's folder is unknown, the session is not running exactly once, or its socket is unsafe, the note
stays ready, and the service tries all such notes again every 30 s, side by side. It is late once the user types or a newer turn ends. A socket is safe when the user owns it and its folder, and no one else can
write there. Processes of the same user are trusted.

- Claude Code: one JSON line to the session's inbox socket, within 1 s. The client sends no reply, so
  delivered means that its socket took the line. A session that holds or refuses messages from other
  sessions looks the same.
- Codex: `initialize`, `initialized` and `thread/inject_items` over the app server's WebSocket, within 5 s.
  A session on its own app server is out of reach, so its notes end late.

Each note is sent at most once. The finding is saved first, then its receipt becomes ready. The receipt and
then the finding become `sending` before the send. The result makes both `delivered`, `ready` again when the
client surely did not take the note, or `unconfirmed` when that is unknown. An unconfirmed note is never sent
again. The finding decides after a crash: one left at `sending` becomes `unconfirmed`, and one still ready is
pushed when the service starts. A newer turn's receipt is never changed by an older send. A pushed finding
records when it was sent.

Every new note opens with a header line, its local time and `recue private-origin`. The question, the open choice, the gap
and the evidence follow, one line each. The last line tells the agent to show those lines once, wait for the
answer before it acts on that choice, answer any other request as usual, and keep private plans out of public writes.

A pushed note goes to Claude Code in the client's `<cross-session-message>` form, with `recue` as the sender.
The terminal then shows the header and folds the rest; the agent still gets the client's safety text for such
messages. The form is not in the client's public documentation. A version without it would show the tags and
that text. Codex shows nothing until the agent does.

A user message or a reply that holds the header's time and name, or the `[recue private-origin]` that older notes
opened with, is never evidence. A reply that shows a note and answers another request is left out
whole. Claude can save one reply as several records with one message ID; when any of them holds the header, no
record of that reply is evidence or the next user message's context, in whatever order they come. This applies
when recue reads the transcript again, after it grows or its start changes. A note shown across two replies,
such as before and after a tool call, leaves the part without the header as evidence.

The prompt's arrival sets the deadline: a late note cannot enter a later prompt. A note follows its
session into any folder. The turn that a pushed note starts holds no user words, so it is
not judged and cannot cause another note. The saved choice applies at search, send and delivery: while off, none of them happens. `recue log`
shows the turn status without requiring the user to read the note.

Each verified Claude write or Codex turn can open one decision. The service
remembers that identity across restart. A late Claude write event adds evidence
for a future stop. It cannot close an open decision. A refresh that started
before a new stop must read the current state again before publishing.
Codex must supply its turn folder before the final reply. A goal that arrives
before its folder waits at the previous checkpoint. Only goals from a known
turn folder enter the live search. When detailed stops expire, a small opaque
reply key remains in the bounded store to prevent another call on replay.

The service finds Claude sessions started in any folder.
It checks required record fields before advancing a transcript checkpoint. When a
transcript changes, the service discards versions that relied on the replaced evidence.
The final reply anchors the stop, so input that arrives before the stop is processed can
still close it. Claude must mark its reply as ending the turn. A stop for an earlier
turn leaves the current write pending.
At a Claude plan stop the watcher reads the current transcript in order, starting
with no edit base. It keeps each write event's tool ID, path and input hash until
the stop. Each event needs a matching input and result. The last successful plan
write in transcript order must match an event and precede the turn's final reply. A user message,
including an attachment beside a tool result, closes the decision. Each result
has its own identity and order, including results with the same timestamp. The
result time sets the cutoff for earlier goals. Catch-up reads draft versions only
through the verified source checkpoint. Saved embeddings still retrieve goals.
When stop verification fails, `recue log` counts the failed check with a fixed label.
These counters contain no transcript text, paths or tool IDs.
Codex plain-text goals and approvals use the same reader as replay. A missing turn
folder leaves the last confirmed checkpoint in place.

### Backtest

- `recue backtest` rebuilds each AC version, `REPO/gavel/acN-*.md` in a Git work tree, that a
  Claude session left at the end of a turn, from its Write, Edit and MultiEdit calls with a successful
  result. Only an AC written by a session the user types in is replayed. A message the user typed ends a turn. A version's time
  is that of the result of its last write. An edit to text that the transcript does not show, such as an AC
  begun in another session, leaves that version not rebuilt. A transcript found twice, by a link or in an
  archive, gives each version once, rebuilt when any copy rebuilds it. Under `--cases`, only the listed
  versions are scored.
- Match: each chunk of the version against every entry dated before its time, leaving out the AC
  session's own entries, its own repository's plan entries, and each
  plan wording that a later one or a withdrawal replaced by then. An entry's score is its best score over
  every pair of windows. Entries at or above `RECUE_MATCH_MIN`, default 0.80, are candidates. A goal's best chunk stands for it,
  and the top 5 goals are sent. A message is one goal by its session, time and text.
  Of two plan revisions with the same time, the later commit is in force.
- Judge: the judge call's flags, limits, process group and log, with its own prompt and schema: no
  finding, or one finding that names a goal it was sent, quotes the AC, quotes the goal's own words, states
  the gap, and asks whether the goal still holds. The cap check and the call start are one step under
  the judge lock; when another run holds the lock, that version is not judged, and the run goes on. Just
  before each call, the saved choice is read again: once observation is off, no later version is sent, and
  a choice that cannot be read ends the run. A finding whose goal was not sent, or whose quotes are not found word for
  word, or that states no gap or asks no question, is dropped and logged. An answer without its
  `finding` field is a failed call. An AC longer than
  48 KiB is not judged. `--max-calls N`, default 5, bounds a run's calls.
- Cases file, for `--cases`: `{"pass": {"retrieved": 0.8, "conflicts": 0.7, "agreements": 0.7}, "cases":
  [{"ac": "web/gavel/ac12-login.md", "at": "2026-12-01T10:00:00Z", "label": "conflict", "goal": "words of
  the right goal"}]}`. `at` names the one version written then, as the run prints it in local time, such
  as `2026-12-01 10:00:00.000`, or in RFC 3339; to the millisecond when it has a fraction, else to the
  second. It may be left out when the AC has one version. All three pass marks are needed, each a fraction
  from 0 to 1. A conflict's goal words, in any case, must pick out one goal: one user message, or one
  backlog idea in any of its wordings, found in the whole text, not chunk by chunk. Words that match several stop the run before it embeds, naming the
  case; words that match none make that case a miss. Retrieval is measured on the local top 5: the goal
  counts as retrieved when one of the 5 entries sent belongs to it.
- Counts cover every listed case, each over all cases of its label: one not rebuilt is a miss. A conflict
  counts as found only when the judge names an entry of its goal; a finding on another goal is a miss. An agreement counts as
  right when the judge stays silent or no candidate reached it; the run says how many had no candidate. A
  failed call or a dropped finding counts as no judgment, never as silence. The run names each case
  whose goal was not in the top 5, each missed conflict with its goal and why, each finding on another
  goal, each false warning, and each case it could not judge.
- A cases run without `--judge` says that its pass or fail is on retrieval only.
- The verdict is inconclusive when the inputs are incomplete, the run passed its chunk limit, a listed case with a candidate was not judged
  (the cap, `--max-calls`, a busy lock, a failed call, a dropped finding, an AC past the judge's
  limit, or observation turned off), or
  no conflict or no agreement reached the judge.

### Agent probe findings

A live probe on 2026-12-18 (`claude` 2.1.352, `codex-cli` 0.179.0, macOS). Agent homes are
`$CLAUDE_CONFIG_DIR` (default `~/.claude`) and `$CODEX_HOME` (default `~/.codex`).

- `--setting-sources ""` drops the user's permission rules and every instruction file: the repository's own,
  those above it, and the user's global rules.
- Claude cannot sign in under a test-only `CLAUDE_CONFIG_DIR`, so a live call uses the user's own home.
  `--no-session-persistence` keeps the call's transcript out of it.
- A Codex session in its normal `workspace-write` sandbox cannot create `~/.local/state/recue`.
- Each Codex home that `codexhome.go` makes holds a link to the user's `auth.json`, a copy of the global
  `AGENTS.md`, and no rules or `config.toml`; only the user's one-line `model` and `model_reasoning_effort`
  pass as `-c` overrides. The v0.1.1 app-server findings are in `git show v0.1.1:arch.md`.
