# recue

`recue` cues a session again with what other sessions learned. CUE stands for
Contextual Understanding Engine.

`recue` watches interactive Claude Code and Codex sessions in any folder. When an agent in an opted-in folder
stops on a question or an approval, `recue` looks for an earlier goal, in another session or a `plan.md`
idea, that could change that choice. A cited finding reaches the agent at your next prompt.

`recue` only reads the repositories. It writes nothing but its own index, findings and log, in its state
folder.

`recue` is being redesigned as one session watcher that needs no hooks. See `## Product Direction` in
`arch.md`.

## Why

Work in one session can bear on a choice in another, but the agent in a session rarely looks outside it.
`recue` looks for it: a finding names the earlier goal and quotes the words that show it. A finding is
advice. The agent checks its evidence, and asks the Director before it acts on it.

## Start

This tool was named `rede` through v0.14.0. To move from it, do this first, with every Claude and Codex
session closed: stop the `rede watch-service`; move `~/.local/state/rede` and `~/.local/share/rede` to the
same paths named `recue`; change the store segment's leading `rede-seg1` to `recue-seg1`; in every Claude
transcript and Codex rollout, keeping a copy, replace `[rede private-origin]` with `[recue private-origin]`
and `rede question` with `recue question`; and remove each `rede hook` entry from the Claude settings and
the Codex hooks file.

Install or upgrade recue and register its watcher with Claude Code and Codex on your PATH:

```sh
go run github.com/queone/recue/cmd/recue@latest install
```

Choose `all` to watch interactive sessions anywhere, including work outside Git. Eligible earlier
messages, replies and plan writes from any folder can supply evidence for an opted-in live judge
call or an explicit `backtest --judge`. Choose `individual` for a folder list or `off` to disable
observation. Enter keeps the current choice. Fresh installations start off.

If you already selected `all`, the upgraded binary uses it on first run, including from an old
prompt hook. The upgrade stops the old watcher and keeps its state. Older binaries cannot read
the upgraded store. For a new hook installation, restart the clients and review hook trust.

Run `recue install` again after adding a client or changing scope. For the binary alone,
use `go install github.com/queone/recue/cmd/recue@latest`. See the v0.1 upgrade instructions
below if the old host is still running.

Embeddings run on the Mac's GPU with a pinned `llama.cpp` library and a pinned copy of
the `bge-small-en-v1.5` model; no Python is needed. On Apple Silicon, the installer shows
the two downloads, about 54 MB in all, and asks once. Press Enter to skip them. Run
`recue doc` to check the library, the model and one offline embedding. It exits nonzero
when a check fails.

The judge calls Claude Code, which must be installed and signed in, with `claude` on `PATH`.
`recue log` shows calls, refusals and spend.

### Try the session watcher's backtest

This prototype checks whether `recue` can find, for a past AC, the earlier goal it should have been held to.
The search runs on the Mac with a small local model; only `--judge` calls Claude.

Use `recue install` for the embedding setup.

For individual scope only, list the folders under the root whose session work and `plan.md` ideas `recue` may use, `.` for the root
itself, in `watch-scope.json` in the state folder:

```sh
echo '{"sources": [".", "web", "api"]}' > ~/.local/state/recue/watch-scope.json
```

Then replay past ACs. Each run reads the transcripts and plans again and embeds them on the Mac, so it
takes a while; it prints how many chunks it embedded and how long it took:

```sh
recue backtest
recue backtest --cases held-out.json --judge --max-calls 10
```

`arch.md` describes the cases file.

### Live pilot

Run `recue opt-in .` in the Git work tree where you want Claude Code and Codex to show
findings. New sessions there inherit the setting. Work as usual. After an agent finishes
a turn, the watcher searches other sessions for evidence that could change the next
action. Only questions and approval stops in opted-in folders can reach the judge. The shared cap is 30 calls per local day. At your next prompt, the agent shows a ready cited finding marked
`[recue private-origin]` and asks you before acting. A finding that misses that prompt
counts as late. Run `recue log` to check readiness, delivery and late findings.

Use `recue opt-out .` to return to local matching. In a private terminal, `recue watch`
shows source excerpts matched locally for folders outside the opt-in. Record feedback with
`recue close W-ID useful|wrong|late REASON`.

The watcher finds each running session and reads its transcript as it is written. Of the
five watcher events the installer registers in each client's user hooks, it uses only the
prompt, to collect a ready note. To remove them,
delete only the command entries that invoke `recue hook claude` or `recue hook codex` from
the files named by the installer. Keep other hooks in the same event. The private live store
retains current plan ideas and 30 days of messages and versions within 256 MiB.
After a week, review timely useful notices, late or wrong notices, skips and misses.

## Upgrade from v0.1

Version 0.1 ran a background host. Before you install this version, read the process ID in `host.pid` in the
state folder, check with `ps -p PID -o command=` that it is a running `rede serve`, stop it with
`kill PID`, and check that it has exited. The old session records stay in the state folder, unused.

### Usage

```text
recue v0.15.5
Point interactive agent sessions to earlier goals that bear on their choices, read-only
github.com/queone/recue

Usage
  recue COMMAND [OPTIONS] [ARGUMENTS]

Commands
  install
    Register watcher hooks and select off, individual folders, or all interactive sessions.
    Offer to set up missing local embedding prerequisites.
    Install or upgrade with go run github.com/queone/recue/cmd/recue@latest install.
    For the binary alone, use go install github.com/queone/recue/cmd/recue@latest.
    Remove only recue hook commands from the user settings named during setup.

  doc
    Check the pinned library and model and one offline embedding. Change no files.

  watch
    Stream local matches for allowed folders outside the in-session pilot.

  opt-in PATH | opt-out PATH
    Enable or clear in-session findings for this Git work tree.

  hook claude|codex
    Take a client hook. Only a prompt is used; it can collect a ready note.

  watch-service
    Follow each running session's transcript. A prompt hook starts this service.

  missed PLAN SOURCE EVIDENCE
    Record a connection that the watcher missed for a plan in scope.

  close W-ID useful|wrong|late REASON
    Close watcher finding W-ID as useful, wrong or late, with REASON. Write it
    in the state folder.

  log
    Print the ledger's call, refusal and spend totals, old release calls included,
    tracked sessions by client, and each running session by client and session ID.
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
  --transcripts DIR          Also read the transcripts in DIR, such as an archive.
  --cases FILE               Score only the labeled AC versions FILE lists.
  --judge                    Judge each version with a candidate.
  --max-calls N              Make at most N judge calls (default 5).
  -v, --version              Print the version. Change no files.
  -h, -?, --help             Print this help. Change no files.

Environment
  RECUE_ROOT                  The parent of individually selected folders. Ignored for all sessions.
  RECUE_STATE                 The state folder (default $XDG_STATE_HOME/recue, else
                             ~/.local/state/recue).
  RECUE_MATCH_MIN             The score threshold (default 0.80).
  RECUE_BACKTEST_MAX_CHUNKS   The most chunks one backtest embeds (default 50000).

Examples
  recue close W-3f2a9c1b0d4e5a67 useful "the plan now covers the earlier goal"
  recue log
  recue backtest
  recue backtest --cases held-out.json --judge --max-calls 10
```

A session in a sandbox that cannot write the state folder, such as Codex's, needs approval to run
`recue close` outside the sandbox.

## Governance

[`AGENTS.md`](AGENTS.md) states the working rules for the Director and agents.
