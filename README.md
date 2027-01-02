# recue

`recue` cues a session again with what other sessions learned. CUE stands for
Contextual Understanding Engine.

`recue` watches interactive Claude Code and Codex sessions in any folder. When an agent
stops on a question or an approval, `recue` looks for an earlier goal, in another session or a backlog
idea, that could change that choice. A cited finding goes into the session as
soon as it is ready.

`recue` only reads the repositories. It writes nothing but its own index, findings and log, in its state
folder.

## Why

Work in one session can bear on a choice in another, but the agent in a session rarely looks outside it.
`recue` looks for it: a finding names the earlier goal and quotes the words that show it. A finding is
advice. The agent checks its evidence, and asks the Director before it acts on it.

## Start

Install or upgrade recue and add it to Claude Code and Codex on your PATH:

```sh
go run github.com/queone/recue/cmd/recue@latest install
```

Answer `on` to watch every interactive session, past and future, in any folder, including work outside
Git. Its messages, replies and plan writes can supply evidence for a live judge call or an explicit
`backtest --judge`. Answer `off` to stop observing; recue keeps its saved findings and verdicts. Enter
keeps the current choice, and a new install starts off.

Each session that you open from then on keeps recue running. Both clients list it as an MCP server
named `recue`; it offers no tools. The installer restarts the watcher and keeps its state.

Run `recue install` again after adding a client or to turn observation on or off. For the binary alone,
use `go install github.com/queone/recue/cmd/recue@latest`.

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

Use `recue install` for the embedding setup, and answer `on`: the backtest reads nothing while observation
is off.

Replay past ACs. Each run reads the transcripts and plans again and embeds them on the Mac, so it
takes a while; it prints how many chunks it embedded and how long it took:

```sh
recue backtest
recue backtest --cases held-out.json --judge --max-calls 10
```

`arch.md` describes the cases file.

### Notes in your sessions

Work as usual. When an agent in Claude Code or Codex ends a turn with a question or an approval stop, the
watcher searches other sessions for evidence that could change your answer. It covers every interactive
session while observation is on. At most 30 such turns a day get a judge call.

A ready finding goes straight into the session as a short note, which opens with its time and
`recue private-origin`. An idle Claude Code session starts a turn: you see "Message from @recue", then the
agent shows the note. Codex shows it on its next turn. The agent asks you before it acts on it. If you
have already replied, the finding counts as late and is not sent. When recue cannot reach a session, it
tries again every 30 s until you reply.

Run `recue log` to see each finding and its status. Record feedback with
`recue close W-ID useful|wrong|late REASON`.

The watcher finds each running session and reads its transcript as it is written. The private live store
retains current plan ideas and 30 days of messages and versions within 256 MiB.
After a week, review timely useful notices, late or wrong notices, skips and misses.

To take recue out of both clients, run `claude mcp remove -s user recue` and `codex mcp remove recue`.

### Usage

```text
recue v0.23.1
Point interactive agent sessions to earlier goals that bear on their choices, read-only
github.com/queone/recue

Usage
  recue COMMAND [OPTIONS] [ARGUMENTS]

Commands
  install
    Add recue to Claude Code and Codex, so that each new session runs recue mcp.
    Ask whether observation is on or off. On reads every interactive session,
    past and future, in any folder, and its evidence can go to judge calls.
    Enter keeps the current choice; a new install starts off. Off stops the
    watch service and keeps the saved findings and verdicts.
    Offer to set up missing local embedding prerequisites.
    Install or upgrade with go run github.com/queone/recue/cmd/recue@latest install.
    For the binary alone, use go install github.com/queone/recue/cmd/recue@latest.
    Restart the watch service when observation is on.

  doc
    Check the pinned library and model and one offline embedding. Change no files.

  mcp
    Keep the watch service running for as long as a session is open. Each client
    runs this with every session. It is an MCP server that offers no tools.

  watch-service
    Follow each running session's transcript, and push each ready note into its
    session. recue mcp starts this service.

  missed PLAN SOURCE EVIDENCE
    Record a connection that the watcher missed for the AC at path PLAN, with
    evidence from the folder SOURCE. It works while observation is off.

  close W-ID useful|wrong|late REASON
    Close watcher finding W-ID as useful, wrong or late, with REASON. Write it
    in the state folder. It works while observation is off.

  log
    Say when observation is off, and why. Print the ledger's call, refusal and
    spend totals, old release calls included, tracked sessions by client, and
    each running session by client and session ID. Read the watcher counts from
    its latest saved state.

  backtest [--transcripts DIR] [--cases FILE] [--judge] [--max-calls N]
    With observation on, read the user's messages in every interactive Claude
    and Codex session, and each backlog idea of the work trees they touch, into
    an in-memory index of local embeddings. The backlog is backlog.md, or
    plan.md when no backlog.md exists. With it off, read nothing. Rebuild past AC versions from the same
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
