# rede Architecture

## Purpose

`rede` reads the repositories under one folder, the root, and writes a note for each repository that a
release affects, with the reason it needs to know and the facts that show it. It is read-only: it never
edits a repository, approves an action, answers a prompt, or starts a session in a repository.

## System Summary

`rede event gavel TAG` gathers facts about the release and about each adopter, makes one read-only Claude
call with those facts, checks each note the model proposes, and writes the notes that pass into the state
folder. A session in a repository runs `rede notes` to read its notes and `rede close` to close one as
useful or wrong. Closed notes go back to the model as context in later events. `rede log` sums the calls,
notes, closes and spend.

## Current Platform

- Go, standard library only; macOS.
- Claude Code (`claude`) for the call, found on the caller's `PATH`; `git` for reading repositories.

## Major Components

- `cmd/rede`: the CLI, the event flow, the call's prompt, and the limits.
- `internal/gather`: the facts for one release, read-only, and their rendering within the input cap.
- `internal/agent`: the read-only Claude call, the session variables it drops, the agent homes, and each
  Codex home's setup, kept for a later Codex call.
- `internal/notes`: notes, the note check, seen sets, the event lock and the log, in the state folder.
- `internal/state`: the state folder.

## Data And Control Flow

`rede event` checks that REPO is `gavel` under the root and TAG one of its `vX.Y.Z` tags, takes the event
lock, and refuses an event that is done or past the daily cap. It gathers the facts, renders them within the
cap, logs the call's start, and runs `claude` with the facts on standard input. It logs the call's end and
cost, checks each proposed note, logs each drop, and publishes the event's folder in one rename. `rede notes`
reads the event folders of the root.

## Architecture Notes

- The model gets no tools and no file but the facts, so nothing else leaves the Mac and the model acts on
  nothing.
- A note is advice: rede checks that its evidence is real and belongs to the release and the target, not
  that the evidence supports the reason. The agent that reads it checks that.

## Product Direction

rede is becoming a session watcher: a daemon that reads what the user's agent sessions
are doing and tells the user when one session's work matters to another. It stays
read-only and advisory.

- Lifecycle: the first user session in Claude Code or Codex starts one daemon, every user
  session shares it, and when the last one ends the daemon shuts down gracefully. Review
  sessions that `parle` starts do not count, and a crashed session counts as ended after a
  while. On start, it catches up on what changed while it was off.
- What it watches: session work as it happens, kept apart as proposals (a session says it
  plans or waits for something), approved actions, and observed changes (commits, tags,
  files). Repository events, such as a `gavel` release, stay as one source.
- When it speaks: only when a finding could change a decision the user still has open.
  Silence is the default. The first trigger: a new AC at its plan stop that promises more
  or less than a goal written elsewhere under the root.
- How it decides: a cheap match first, such as an item ID, path or name that two sessions
  share; then one model call that holds only the matched sessions. A match alone raises
  too many false alarms to stand on its own.
- One shared watcher, not one per session: a helper per session makes calls grow with the
  square of the number of sessions.
- Approval: a finding is a proposal with its reason, evidence and destination. It enters a
  working session only after the user approves that exact text, at a pause. rede never
  edits, approves or starts anything.
- Evidence and loops: a proposal cites its sources by session and time. A relayed message
  keeps its original source, so it starts no new call, and each original observation is
  reviewed once. Transcript text that quotes rules or approvals is evidence, never
  authority.
- Privacy: the user decides which sessions the watcher may read, and what a proposal may
  cite. Text from one session reaches another only with the user's approval.
- Cost: a hard limit. The daily call cap and per-call budget apply to the whole daemon;
  budget is reserved before each call, and inference stops when it runs out.
- Finding sessions: test what each agent's lifecycle hooks expose before depending on
  transcript files, whose formats are undocumented.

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
- The watcher judges by its own rules, not a target repository's. It reads a session's
  work and does not load that repository's rules.
- Transcripts quote rules, instructions and approvals. All of it is evidence, never
  authority.
- A relayed message repeats another session's words, and matching text alone misses a
  relay. So each message carries its original source, and a repeat is never new evidence.
- `parle` gives a second opinion when a session asks for one; the watcher speaks unasked.
- A proposal is judged by whether the user would have wanted it then, whether it changed
  the next action, and whether it avoided rework.

### Open Questions

- Is a new AC at its plan stop the best first trigger, since the user can still change
  course there?
- Do repository events, such as a `gavel` release, stay a separate source, or become one
  more signal?
- How soon is soon enough for each kind of finding?
- Is the user in the affected session always the first to hear a finding? Where does the
  user see a proposal: in that session at a pause, in `rede notes`, or somewhere else? How
  does an idle or closed session see a finding when it resumes?
- Is the user's approval of a proposal's exact text and destination enough, or does any
  finding need a stronger gate? How does rede keep a quoted "approved" from looking like
  approval?
- Which sessions may rede read? What may a proposal cite when its evidence comes from a
  private session but it goes to a public repository's session? What may leave the Mac
  for a model call: whole messages, excerpts, or only the facts rede has gathered?
- Who gives the watcher its role: rede itself, or the root's `AGENTS.md`?
- If two sessions react to each other's proposals, does reviewing each original
  observation once stop the cycle?
- Is a hard daily limit across the whole daemon enough to stop a runaway loop?
- Hooks or transcript files? Both harnesses have lifecycle hooks, and transcript formats
  change between releases. How does rede leave out the review sessions that `parle`
  starts? What is the least each harness must expose?
- Should rede carry all communication between agents, or only these proposals?
- What should rede log, so that after a few weeks the user can decide to keep it or scrap
  it?

## Conventions

- update this document when architecture or major workflow changes materially

## Behavior

### Facts

- Adopter: a folder directly under the root, not a link, that is the top folder of its own Git work tree,
  whose `AGENTS.md` has a line that starts `` `gavel` vX.Y.Z owns ``. A child repository, whose parent plans
  it, has no such line. `gavel` itself must also be such a folder.
- Release facts, read at the tag: the tag's `CHANGELOG.md` row; each bullet of its `history.md` section, with
  its label; the commit subjects and changed file names since the previous release. The previous release is
  the highest lower `vX.Y.Z` tag reachable from the tag; with none, commits and files are left out. The
  tag's root folder listing (`git show TAG:`) says whether each file is there: a file the tag lacks gives no
  fact. A release read that Git cannot make, such as a tree or blob a partial clone lacks, stops the event
  with no call, and the event stays undone.
- Adopter facts: its `gavel` version line, its `build.sh` pin line, its latest tag (the highest `vX.Y.Z`
  tag reachable from `HEAD`), its stack (`go.mod`, `Cargo.toml`, `Package.swift`, or none), its file names
  under `gavel/`, each `gavel/acN-*.md` title and Status line, each idea under `### Open` in `plan.md`, and
  its closed notes with kind and reason.
- Only a regular file whose real path stays inside its repository is read. A file fact names `HEAD` and its
  short commit when the file matches its `HEAD` version, else the working tree and a hash of its content.
- `git` runs only commands that write nothing: `show`, `log`, `tag`, `ls-tree`, `diff --name-only` and
  `rev-parse`.
  Each run, `rede notes`'s lookup of its repository too, is without the caller's `GIT_*` variables, so none
  points it at another repository, and with `GIT_OPTIONAL_LOCKS=0`, `GIT_TERMINAL_PROMPT=0` and
  `GIT_NO_LAZY_FETCH=1`, so a partial clone never fetches a missing object.

### Input cap

- The facts get at most 64 KiB. The release facts and each adopter's version, pin, tag, stack and file names
  come first; when they do not fit, the event is refused and logged, with no call.
- The room left is split into equal shares, one per adopter; an adopter that needs less leaves the rest to
  the others. Within a share, ACs come first, then plan ideas, then closed notes.
- A fact cut to fit keeps its ID and source and ends with `[cut: N bytes]`. A fact with no room for its ID
  and source is left out, and the log names it.

### The call

- `claude -p --output-format json --tools "" --safe-mode --permission-mode plan --setting-sources ""
  --strict-mcp-config --no-session-persistence --disable-slash-commands --model opus --max-budget-usd 2
  --json-schema S --system-prompt P`, with the facts on standard input.
- It runs in a new empty folder under the state folder's `calls/`, removed after, with the caller's
  variables less `REDE_SESSION` and the session variables: `CLAUDECODE`, `CLAUDE_PID`, `CLAUDE_EFFORT`,
  `CLAUDE_CODE_SESSION_ID`, `CLAUDE_CODE_CHILD_SESSION`, `CLAUDE_CODE_CHILD_NOTES_DIR`,
  `CLAUDE_CODE_MESSAGING_SOCKET`, `CLAUDE_CODE_MESSAGING_TOKEN`, `CLAUDE_CODE_BRIDGE_SESSION_ID`,
  `CLAUDE_CODE_SESSION_ATTENDED`, `CLAUDE_CODE_ENTRYPOINT`, `CLAUDE_CODE_EXECPATH`,
  `CLAUDE_CODE_STARTER_READS_FOLDER_SETTINGS`, `CODEX_CI`, `CODEX_PERMISSION_PROFILE`, `CODEX_SANDBOX`,
  `CODEX_SANDBOX_NETWORK_DISABLED`, `CODEX_SESSION_ID`, `CODEX_THREAD_ID`, `CODEX_TOOL_CALL_ID`,
  `CODEX_VERSION` and `CODEX_APPLY_PATCH_PRESERVE_LINE_ENDINGS`.
- It runs in its own process group. A shell starts the group and waits until rede has recorded the group in
  `event.lock`, then runs `claude` in its place; if rede dies first, the shell exits and `claude` never runs.
  The 10-minute limit, a SIGINT or SIGTERM to rede, and the call's end each kill the group.
  `REDE_TEST_CALL_TIMEOUT` can only shorten the limit, for tests.
- Claude prints one JSON result: `subtype`, `is_error`, `session_id`, `total_cost_usd`, `modelUsage`, and
  the answer in `structured_output` (probe, Claude Code 2.1.352, 2026-12-18). A result with `is_error` or a
  subtype other than `success` fails the call, with its cost logged.
- Managed Claude settings and managed-plugin hooks still apply under `--safe-mode`; none were in force at
  the probe.

### Notes and the check

- A note is written only when its target is an adopter named once in the answer, its reason has text, every
  cited fact was sent and is the release's or the target's, and it cites at least one release fact and one
  target fact other than the version and pin lines. Each other proposal is dropped and logged with its cause.
  An answer that does not match the schema's exact property names and types fails the call: no `notes`
  array, or a note without a string `target`, a string `reason` and an `evidence` array of strings, or with
  a `step` that is not a string.
- A note keeps each cited fact as the model saw it, cut marker and all.
- The state folder is `$REDE_STATE`, else `$XDG_STATE_HOME/rede`, else `~/.local/state/rede`, mode 0700.
- `events/ROOTKEY/REPO@TAG/` holds an event's notes, one JSON file per note; ROOTKEY is a hash of the root's
  real path, so two roots keep separate events. The folder appears in one rename, also with no notes, and
  marks the event done; `rede` does not run a done event again.
- A note ID is 12 random hex digits, unique in the state folder.
- `rede close` closes an open note from any repository; the first close wins, under `close.lock`, and the
  note file is replaced in one rename, then its log line, dated at the close, is written under the same lock.
- `seen/HASH.json` holds the note IDs a session has seen, named by a hash of the session value. `rede notes`
  holds that session's `seen-HASH.lock` from reading the set to saving it, so other sessions do not wait,
  and adds only the IDs of notes it wrote in full. A
  session that cannot write the state folder still reads its notes, with one line on stderr that they will
  show again; `rede close` then fails and names the folder.
- A v0.1 state folder's `sessions/`, `host.lock` and `host.pid` stay and are ignored.

### Event lock and log

- `event.lock` keeps one event at a time. The call inherits it, so a call that outlives a killed `rede` keeps
  others out. The lock file records the call's process group, path and deadline; a later run that finds the
  lock held past the deadline kills the group, when its leader's command line still starts with that whole
  path, spaces and all.
- `log.jsonl` has one line per call start, call end (model, session, input bytes, seconds, cost, error),
  published event (its note IDs), drop, left-out facts, close and refusal. Every writer appends under
  `log.lock`, and each entry starts a line of its own, so a line a crash cut short joins nothing, and
  reading skips it; a cut call start hides no call, since the call starts only after that line is written.
  The daily cap counts call starts on the local day; a log that cannot be read stops the event with no call.
  A run under the lock removes the folders of runs and calls that stopped before they cleaned up, follows
  no link at or in `events/`, and logs each event folder and each closed note that has no log line.
- `rede log` counts events and notes from the event folders, and calls, refusals, drops and spend from the
  log. A call start with no end, or an end with no cost, counts as a call of unknown cost.

### compass

- `compass` is the user's direction, for the session watcher. Each `rede backtest` run builds it fresh in
  memory from the declared inputs and writes none of it to disk.
- Scope: `watch-scope.json` in the state folder, such as `{"sources": [".", "web"]}`, lists folder names
  under the root, with `.` for the root itself. Without the file, `rede backtest` reads nothing and names
  it. A transcript belongs to the source that holds its session's working folder; one outside the root, or
  outside `sources`, gives no entry.
- Inputs: Claude transcripts under `$CLAUDE_CONFIG_DIR/projects/` (default `~/.claude`), Codex rollouts
  under `$CODEX_HOME/sessions/` (default `~/.codex`), every `.jsonl` file under each `--transcripts` folder,
  and each listed source's `plan.md` history. One read gives both the goals and the AC versions; Codex
  rollouts give goals only. Every copy of a transcript is read, a live one and its archive alike, and each
  distinct message and version counts once. Only an interactive session counts: a Claude record must say
  `entrypoint` `cli`, and a Codex session's metadata must name the terminal client (`codex-tui` or
  `codex_cli_rs`) or the desktop app (`Codex Desktop`), started from `cli` or `vscode`, and not as a
  subagent. Sidechains, meta records, compaction summaries, tool results and the wrappers that a client
  adds, such as command tags and environment blocks, give no entry.
- Complete inputs: the run names each cause that makes its inputs incomplete: a transcript, folder or
  `plan.md` that cannot be read; a transcript line ending in a newline that does not parse; a Claude user
  or assistant record, or a Codex `session_meta` or `response_item` record, without a field rede reads or
  with no content, or with content that is neither text nor a list of blocks that each hold the fields rede
  reads; a session folder that is not an absolute path; a Codex session without its client or source, or an
  item without its type; a line with no type; a link to a folder inside a walked folder, which is not
  followed; a `--transcripts` path that is missing or not a folder; a listed source that is missing; and a
  listed source whose `plan.md` history Git cannot read. Only a folder with no `.git` entry in it or above
  its real path has no history. Blank lines, and a missing Claude `projects` folder or Codex `sessions`
  folder, are no cause: they mean no history. A transcript whose session's folder is outside the root or `sources` is no input, so its
  problems do not count. Every cause prints before anything else can stop the run. Other record types are read only for their time. A last line with no
  newline is read when it parses; when it does not, it is an append still being written in a live
  transcript, and a cause in an archive. A transcript that expired before the user archived it is unknown,
  not a cause.
- A message entry holds the user's own typed words, cut into chunks of at most 1,500 bytes. The agent reply
  just before it is kept as context, cut to 2,000 characters; the judge never takes it as a goal.
- A plan entry holds one `- IE<N>:` line of a source's `plan.md`, with its indented continuation lines.
  Each new wording is a new entry, dated by its commit. The working tree counts as one more revision, dated
  by the run. An idea that a revision no longer holds gets a dated withdrawal. A missing `plan.md`, or one
  that is not a regular file inside its repository, holds no ideas. The history comes from `git rev-parse`,
  `log`, `ls-tree` and `show`, run as in `### Facts`.
- Embeddings: a child `rede` process embeds each batch with a pinned `llama.cpp` build, loaded through
  rede's own `purego` binding with no cgo, and a pinned Q8 GGUF copy of `BAAI/bge-small-en-v1.5`. The
  parent passes texts as JSON lines and can kill the child at its timeout, so a library crash cannot stop the watcher. A text's
  vector is the model's first-token state (CLS pooling), as BGE models specify. Session text is tokenized
  as plain text and never parsed into control tokens. A text past the model's 512-token limit, special
  tokens included, is split into token windows, each with its own vector, so no words are dropped. The
  child opens `libllama` by its absolute path in the pinned folder, drops `GGML_` settings and searches
  for no backends. rede selects the Metal device and requires `llama.cpp` to report N/N layers offloaded
  when loading the model, before any inference. Individual operations may still run on the CPU.
  A missing or failing runtime stops the run with one error line. Each vector is scaled to length 1, so
  a score is the cosine similarity of two texts. Vectors carry the runtime, model and revision that made
  them; when these change, the next refresh re-embeds every goal and old trail vectors are recomputed
  when next needed.
- Limit: before it embeds anything, the run counts the chunks to embed: every goal chunk, and every chunk
  of each version it scores. At or above `REDE_BACKTEST_MAX_CHUNKS`, default 50,000, it embeds nothing and
  says so. Each run prints the chunks it found, the chunks it embedded and its elapsed time. A run with
  incomplete inputs, or past the limit, ends with `verdict: inconclusive` and the reason, with or without
  `--cases`.

### Watcher installation and scope

The Go bootstrap copies its binary to GOBIN or the first GOPATH's bin folder. It merges
the five watcher events in Claude Code's settings.json and Codex's hooks.json for clients
found on PATH. The commands bind the root, state and client homes to absolute paths.
A private install.json in the user's local rede data folder remembers those paths for future installs.
A retry picks up missing clients and retains existing settings. Resolve any reported settings
error before retrying. A custom command naming rede is left for the adopter to reconcile.
Commands that call an external script without naming rede keep their existing registration.

`rede doc` and `rede install` check each pinned file's size and SHA-256 in the local data folder that
holds install.json, then embed one fixed string offline with the same child the watcher runs. No session
evidence goes to the probe. The diagnostic exits nonzero unless it produces a finite vector of length 1,
from a child that passed the Metal check, on Apple Silicon. A missing part can be downloaded; a part that
differs from its pin is named with the command to remove it, and setup leaves it alone.

After scope selection, the installer asks once before downloading missing parts: the `llama.cpp`
b13368 macOS archive from GitHub and the model file from Hugging Face, each over HTTPS with a deadline.
It rejects a body shorter or longer than its pinned size or with another SHA-256. From the archive it
keeps only the pinned libraries and their license, under the names the libraries load, and skips every
other entry. Each part is staged in a hidden folder and published by one rename after every check
passes; a stage that an interrupted setup left is removed after an hour. Decline or EOF skips setup and
continues hook registration. An approved setup failure exits nonzero and hook registration reports its
result separately. The installer drops `REDE_PYTHON`, `REDE_EMBED_MODEL` and `HF_HUB_CACHE` from hooks
and install.json; those settings no longer have any effect. It leaves an older Python environment and
Hugging Face cache in place and names the environment as no longer used.
Client trust, disabled hooks and sign-in remain under the user's control.

An explicit sources array keeps its folder semantics. An empty array turns observation off.
Alternatively, the scope file may hold a single `allRoot` with the chosen directory's canonical
absolute path. A different root cannot use this grant. Repo identities are relative Git work-tree
roots, including `.` for the chosen directory's own repository. Each session belongs to the
innermost work tree that contains it. Live indexing and replay discover later repositories
and their eligible historical sessions. Discovery skips directory links. Changing scope
rechecks evidence before a judge call.

### Live plan stops

Historical replay and the live service use the same local matcher. The service keeps source
positions, vectors and current plan ideas in compass, along with versioned AC text in
trail. A private generation and manifest publish these together. Scope revocation removes
derived evidence. Current plan ideas survive the 30-day message and version window.
Staging counts toward the 256 MiB limit. A missing session header delays admission.
A temporary scope error pauses observation and preserves feedback. A valid sources array
authorizes pruning. The service skips stops that lose their verified transcript or evidence.
A later verified session event can resume observation. Reads apply retention even when the
daemon is offline. Linked plan files cannot supply another repository's direction.

A hook waits at most 1 s for the service, then pauses observation. Its warning names the
step that failed. "No greeting" means the service never got the event. "Sent but no reply"
means the service got the event and answered late. The service appends a line for each hook
reply to `timings` in its store folder. The line gives the lock wait, load, change and save
of each store transaction the reply waited for. The file also keeps any other transaction
that takes 100 ms or more. Two files of at most 64 KiB hold the latest lines. Each reply line
also gives the time since the hook built the event, which covers a wait before accept.

The service replies to an event only after it records it. While the watcher is paused it
skips every event other than `SessionStart` and `UserPromptSubmit`, and answers success. When
it cannot record an event, it pauses and replies with a failure byte that says whether that
pause persisted. The hook then warns that the watcher could not record the event, and does not
retry. It pauses only when the service's pause failed, and says so when its own pause fails
too. A store that neither process can write can then miss the gap. A paused `SessionStart` or
`UserPromptSubmit` recovers and records in one transaction. If the pause cannot be removed
after that commit, it stays, and the next eligible event recovers again. Each pause ends with
a unique token. Under a small pause lock, recovery removes only the pause it read, so a pause
written during recovery stays for the next eligible event. Repeating a recovery reopens
nothing.

Each segment is a short header, then the gzipped JSON of the store without goal vectors, then
those vectors as little-endian `float32`, in compass order. The JSON gives each goal's window
count and the vector length. Raw vectors make a transaction several times cheaper than JSON
numbers under gzip. A segment of gzipped JSON with inline vectors still loads, and the next
transaction rewrites it in the new layout. Trail vectors stay inline.

A successful write and a final standalone approval marker identify the decision. For
Codex the native patch hook supplies the patch and result. For Claude the transcript
confirms the tool result. User input closes the stop. Only the private terminal sees
questions. A judge uses the release call ledger, budget and deadline. A notice is tied
to its evidence, verdict and stop. Local feedback never initiates another model call.

Each verified Claude write or Codex turn can open one decision. The service
remembers that identity across restart. A late Claude write hook adds evidence
for a future stop. It cannot close an open decision. A refresh that started
before a new stop must read the current state again before publishing.
Codex must supply its turn folder before the final reply. A goal that arrives
before its folder waits at the previous checkpoint. Only goals from allowed
turn folders enter the live search. When detailed stops expire, a small opaque
reply key remains in the bounded store to prevent another call on replay.

The service finds Claude sessions started in subfolders of allowed repositories.
It checks required record fields before advancing a transcript checkpoint. When a
transcript changes, the service discards versions that relied on the replaced evidence.
The final reply anchors the stop, so input that arrives before hook processing can
still close it. Claude must mark its reply as ending the turn. A terminal write
that sends zero bytes releases its repeat key. Reconnect can display the question
while its evidence is still allowed and the decision is open. A partial write counts
as offered. A stop for an earlier turn leaves the current write pending.
At a Claude plan stop the watcher reads the current transcript in order, starting
with no edit base. It keeps each write hook's tool ID, path and input hash until
the stop. Each hook needs a matching input and result. The last successful plan
write in transcript order must match a hook and precede the turn's final reply. A user message,
including an attachment beside a tool result, closes the decision. Each result
has its own identity and order, including results with the same timestamp. The
result time sets the cutoff for earlier goals. Catch-up reads draft versions only
through the verified source checkpoint. Saved embeddings still retrieve goals.
When stop verification fails, `rede log` counts the failed check with a fixed label.
These counters contain no transcript text, paths or tool IDs.
Codex plain-text goals and approvals use the same reader as replay. A missing turn
folder leaves the last confirmed checkpoint in place.

### Backtest

- `rede backtest` rebuilds each AC version, `REPO/gavel/acN-*.md`, or `gavel/acN-*.md` for the root, that a
  Claude session left at the end of a turn, from its Write, Edit and MultiEdit calls with a successful
  result. Only an AC in a listed source, written by a listed session the user types in, is replayed. A message the user typed ends a turn. A version's time
  is that of the result of its last write. An edit to text that the transcript does not show, such as an AC
  begun in another session, leaves that version not rebuilt. A transcript found twice, by a link or in an
  archive, gives each version once, rebuilt when any copy rebuilds it. Under `--cases`, only the listed
  versions are scored.
- Match: each chunk of the version against every entry dated before its time, leaving out the AC
  session's own entries, its own repository's plan entries, any source no longer in `sources`, and each
  plan wording that a later one or a withdrawal replaced by then. An entry's score is its best score over
  every pair of windows. Entries at or above `REDE_MATCH_MIN`, default 0.80, are candidates. A goal's best chunk stands for it,
  and the top 5 goals are sent. A message is one goal by its session, time and text.
  Of two plan revisions with the same time, the later commit is in force.
- Judge: the `rede event` call's flags, limits, process group and log, with its own prompt and schema: no
  finding, or one finding that names a goal it was sent, quotes the AC, quotes the goal's own words, states
  the gap, and asks whether the goal still holds. The cap check and the call start are one step under
  `event.lock`; when another run holds the lock, that version is not judged, and the run goes on. Just
  before each call, `watch-scope.json` is read again: an AC whose source, or whose writer's source, is no
  longer listed, or a candidate whose source is no longer listed, is not sent. A finding whose goal was not sent, or whose quotes are not found word for
  word, or that states no gap or asks no question, is dropped and logged. An answer without its
  `finding` field is a failed call. An AC longer than
  48 KiB is not judged. `--max-calls N`, default 5, bounds a run's calls.
- Cases file, for `--cases`: `{"pass": {"retrieved": 0.8, "conflicts": 0.7, "agreements": 0.7}, "cases":
  [{"ac": "web/gavel/ac12-login.md", "at": "2026-12-01T10:00:00Z", "label": "conflict", "goal": "words of
  the right goal"}]}`. `at` names the one version written then, as the run prints it in local time, such
  as `2026-12-01 10:00:00.000`, or in RFC 3339; to the millisecond when it has a fraction, else to the
  second. It may be left out when the AC has one version. All three pass marks are needed, each a fraction
  from 0 to 1. A conflict's goal words, in any case, must pick out one goal: one user message, or one
  `plan.md` idea in any of its wordings, found in the whole text, not chunk by chunk. Words that match several stop the run before it embeds, naming the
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
  limit, or a source no longer listed), or
  no conflict or no agreement reached the judge.

### Agent probe findings

A live probe on 2026-12-18 (`claude` 2.1.352, `codex-cli` 0.179.0, macOS). Agent homes are
`$CLAUDE_CONFIG_DIR` (default `~/.claude`) and `$CODEX_HOME` (default `~/.codex`).

- `--setting-sources ""` drops the user's permission rules and every instruction file: the repository's own,
  those above it, and the user's global rules.
- Claude cannot sign in under a test-only `CLAUDE_CONFIG_DIR`, so a live call uses the user's own home.
  `--no-session-persistence` keeps the call's transcript out of it.
- A Codex session in its normal `workspace-write` sandbox cannot create `~/.local/state/rede`.
- Each Codex home that `codexhome.go` makes holds a link to the user's `auth.json`, a copy of the global
  `AGENTS.md`, and no rules or `config.toml`; only the user's one-line `model` and `model_reasoning_effort`
  pass as `-c` overrides. The v0.1.1 app-server findings are in `git show v0.1.1:arch.md`.
