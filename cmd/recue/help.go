package main

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// helpBody is the help after its three title lines. Section headings are the lines that start with no space.
const helpBody = `Usage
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
`

const (
	bold     = "\033[1;38;5;231m"
	gray     = "\033[38;5;245m"
	darkGray = "\033[38;5;242m"
	reset    = "\033[0m"
)

// writeHelp prints the help, in color only on a color terminal.
func writeHelp(w io.Writer) {
	color := false
	if f, ok := w.(*os.File); ok {
		color = colorEnabled(f)
	}
	fmt.Fprint(w, renderHelp(color))
}

// renderHelp returns the help text, with color when color is true.
func renderHelp(color bool) string {
	paint := func(code, s string) string {
		if !color {
			return s
		}
		return code + s + reset
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s v%s\n%s\n%s\n\n", paint(bold, programName), programVersion,
		paint(gray, description), paint(darkGray, programURL))
	for _, line := range strings.SplitAfter(helpBody, "\n") {
		if line != "" && line != "\n" && !strings.HasPrefix(line, " ") {
			b.WriteString(paint(bold, strings.TrimSuffix(line, "\n")) + "\n")
			continue
		}
		b.WriteString(line)
	}
	return b.String()
}

// colorEnabled reports whether f is a color terminal: NO_COLOR is unset, TERM is not dumb, and f is a
// character device.
func colorEnabled(f *os.File) bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
