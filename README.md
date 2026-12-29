# rede

`rede` reads the repositories under one folder and tells each one about a release that affects it. When
`gavel` makes a release, `rede event` gathers facts about the release and about each repository that adopts
`gavel`, asks Claude which of them need to know and why, and writes a note for each. A session in that
repository reads its notes with `rede notes`.

`rede` only reads the repositories. It writes nothing but its own notes and log, in its state folder.

## Why

A change in one repository can matter to another, but the agent working in a repository rarely looks outside
it. `rede` looks for it: a note says why this repository needs to know, and cites the facts that show it.
A note is advice. The agent that reads it checks its evidence, and asks the Director before it acts on a
suggested step.

## Start

Install or upgrade rede and register its watcher with Claude Code and Codex on your PATH:

```sh
go run github.com/queone/rede/cmd/rede@latest install
```

Choose `all` for the selected directory's own Git repository and every repository below it,
including future ones. Choose `individual` to list folders, or press Enter on a fresh install
to leave observation off. An upgrade keeps your choice. Restart your clients and review
their hook trust settings. Setup prints a command to open the matching `rede watch` terminal.

Run `rede install` again after adding a client or changing scope. For the binary alone,
use `go install github.com/queone/rede/cmd/rede@latest`. See the v0.1 upgrade instructions
below if the old host is still running.

Embeddings run on the Mac's GPU with a pinned `llama.cpp` library and a pinned copy of
the `bge-small-en-v1.5` model; no Python is needed. On Apple Silicon, the installer shows
the two downloads, about 54 MB in all, and asks once. Press Enter to skip them. Run
`rede doc` to check the library, the model and one offline embedding. It exits nonzero
when a check fails. `REDE_PYTHON` and `REDE_EMBED_MODEL` no longer have any effect, and
rede leaves an older Python environment and Hugging Face cache in place.

For release notes, Claude Code must be installed and signed in, with `claude` on `PATH`. The repositories sit directly under
`~/code`, or under the folder that `REDE_ROOT` names.

After a `gavel` release, run:

```sh
rede event gavel v0.67.0
```

Then, in a repository the release affects:

```sh
rede notes
rede close 3f2a9c1b0d4e useful "updated check.sh before the update"
```

`rede log` shows what the notes cost and how many proved useful.

### Try the session watcher's backtest

This prototype checks whether `rede` can find, for a past AC, the earlier goal it should have been held to.
The search runs on the Mac with a small local model; only `--judge` calls Claude.

Use `rede install` for the embedding setup.

List the folders under the root whose sessions and `plan.md` ideas `rede` may read, `.` for the root
itself, in `watch-scope.json` in the state folder:

```sh
echo '{"sources": [".", "web", "api"]}' > ~/.local/state/rede/watch-scope.json
```

Then replay past ACs. Each run reads the transcripts and plans again and embeds them on the Mac, so it
takes a while; it prints how many chunks it embedded and how long it took:

```sh
rede backtest
rede backtest --cases held-out.json --judge --max-calls 10
```

`arch.md` describes the cases file.

### Live pilot

Run `rede opt-in .` in the Git work tree where you want Claude Code and Codex to show
findings. New sessions there inherit the setting. Work as usual. After an agent finishes
a turn, the watcher searches other sessions for evidence that could change the next
action. Only questions and approval stops in opted-in folders can reach the judge. The shared cap is 30 calls per local day. At your next prompt, the agent shows a ready cited finding marked
`[rede private-origin]` and asks you before acting. A finding that misses that prompt
counts as late. Run `rede log` to check readiness, delivery and late findings.

Use `rede opt-out .` to return to local matching. In a private terminal, `rede watch`
shows source excerpts matched locally for folders outside the opt-in. Record feedback with
`rede close W-ID useful|wrong|late REASON`.

The installer registers the five watcher events in each client's user hooks. To remove them,
delete only the command entries that invoke `rede hook claude` or `rede hook codex` from
the files named by the installer. Keep other hooks in the same event. The private live store
retains current plan ideas and 30 days of messages and versions within 256 MiB.
After a week, review timely useful notices, late or wrong notices, skips and misses.

## Upgrade from v0.1

Version 0.1 ran a background host. Before you install this version, read the process ID in `host.pid` in the
state folder, check with `ps -p PID -o command=` that it is a running `rede serve`, stop it with
`kill PID`, and check that it has exited. The old session records stay in the state folder, unused.

### Usage

```text
rede v0.1.1
Advise each repository under one folder on the releases that affect it, read-only
github.com/queone/rede

Usage
  rede COMMAND [OPTIONS] [ARGUMENTS]

Commands
  install
    Register watcher hooks and select off, individual folders, or all repositories.
    Offer to set up missing local embedding prerequisites.
    Install or upgrade with go run github.com/queone/rede/cmd/rede@latest install.
    For the binary alone, use go install github.com/queone/rede/cmd/rede@latest.
    Remove only rede hook commands from the user settings named during setup.

  doc
    Check the pinned library and model and one offline embedding. Change no files.

  event REPO TAG
    Read the facts about REPO's release TAG and about each repository under the
    root that adopts it, make one read-only Claude call, and write a note for each
    repository that needs to know. REPO must be gavel. Change no repository; write
    the notes and the log in the state folder.

  notes [-a]
    Print the open notes for the repository that holds this folder, which must sit
    directly under the root, that this session has not seen. Record them as seen in
    the state folder. Print nothing when there is nothing new.

  watch
    Stream local matches for allowed folders outside the in-session pilot.

  opt-in PATH | opt-out PATH
    Enable or clear in-session findings for this Git work tree.

  hook claude|codex
    Record a client event. A prompt in an opted-in folder can collect a ready note.

  watch-service
    Serve live hooks until the last client exits. Hooks normally start this service.

  missed PLAN SOURCE EVIDENCE
    Record a connection that the watcher missed for a plan under the root.

  close ID useful|wrong REASON
    Close note ID as useful or wrong, with REASON. Write the note and the log in
    the state folder. Watcher IDs begin with W- and also accept late.

  log
    Print events, calls, notes, closes, spend and tracked sessions by client.
    Read the watcher counts from its latest saved state.

  backtest [--transcripts DIR] [--cases FILE] [--judge] [--max-calls N]
    Read the user's messages in Claude and Codex sessions, and each plan.md idea,
    from the sources that watch-scope.json in the state folder lists, into an
    in-memory index of local embeddings. Rebuild past AC versions from the same
    transcripts and print, for each, the goals known when it was written that
    score at or above the threshold. With --judge, make read-only Claude calls
    that ask whether an AC misses an earlier goal. Write only the log in the
    state folder.

  help
    Print this help. Change no files.

  version
    Print the version. Change no files.

Options
  -a, --all                  Print every open note, seen or not.
  --transcripts DIR          Also read the transcripts in DIR, such as an archive.
  --cases FILE               Score only the labeled AC versions FILE lists.
  --judge                    Judge each version with a candidate.
  --max-calls N              Make at most N judge calls (default 5).
  -v, --version              Print the version. Change no files.
  -h, -?, --help             Print this help. Change no files.

Environment
  REDE_ROOT                  The folder that holds the repositories (default
                             ~/code).
  REDE_STATE                 The state folder (default $XDG_STATE_HOME/rede, else
                             ~/.local/state/rede).
  REDE_SESSION               The session that reads notes (default
                             $CLAUDE_CODE_SESSION_ID, else $CODEX_THREAD_ID).
  REDE_MATCH_MIN             The score threshold (default 0.80).
  REDE_BACKTEST_MAX_CHUNKS   The most chunks one backtest embeds (default 50000).

Examples
  rede event gavel v0.67.0
  rede notes
  rede close 3f2a9c1b0d4e useful "updated check.sh before the update"
  rede log
  rede backtest
  rede backtest --cases held-out.json --judge --max-calls 10
```

A session in a sandbox that cannot write the state folder, such as Codex's, still reads its notes, but
`rede notes` shows them again next time, and `rede close` needs approval to run outside the sandbox.

## Governance

[`AGENTS.md`](AGENTS.md) states the working rules for the Director and agents.
