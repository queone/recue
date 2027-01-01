// Command recue watches the Claude and Codex interactive sessions and, read-only, points a session to an
// earlier goal that bears on its choice.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/queone/recue/internal/embed"
)

const programVersion = "0.18.0"

const (
	programName = "recue"
	description = "Point interactive agent sessions to earlier goals that bear on their choices, read-only"
	programURL  = "github.com/queone/recue"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// usageError is an error in how recue was called.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

// commandFlags maps each command's accepted flag forms to their long names. A flag is a switch unless
// valueFlags names it.
var commandFlags = map[string]map[string]string{
	"install": {}, "doc": {}, "mcp": {}, "watch-service": {}, "missed": {},
	// The embedding child, which help leaves out.
	embed.WorkerCommand: {},
	"close":             {},
	"log":               {},
	"backtest":          {"--transcripts": "transcripts", "--cases": "cases", "--judge": "judge", "--max-calls": "max-calls"},
}

// valueFlags are the flags that take the next argument as their value.
var valueFlags = map[string]bool{"transcripts": true, "cases": true, "max-calls": true}

// parse splits args into the switches set, the flag values, and positional arguments. Flags may come anywhere.
func parse(cmd string, args []string) (map[string]bool, map[string][]string, []string, error) {
	spec := commandFlags[cmd]
	set := map[string]bool{}
	vals := map[string][]string{}
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			continue
		}
		flag, inline, hasInline := strings.Cut(a, "=")
		name, ok := spec[flag]
		if !ok {
			return nil, nil, nil, usageError{fmt.Sprintf("recue %s does not take %s; see: recue help", cmd, flag)}
		}
		if !valueFlags[name] {
			if hasInline {
				return nil, nil, nil, usageError{fmt.Sprintf("recue %s %s takes no value; see: recue help", cmd, flag)}
			}
			set[name] = true
			continue
		}
		if !hasInline {
			if i+1 >= len(args) {
				return nil, nil, nil, usageError{fmt.Sprintf("recue %s %s needs a value; see: recue help", cmd, flag)}
			}
			i++
			inline = args[i]
		}
		vals[name] = append(vals[name], inline)
	}
	return set, vals, pos, nil
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		writeHelp(stdout)
		return 0
	}
	cmd := args[0]
	switch cmd {
	case "-h", "-?", "--help", "help":
		writeHelp(stdout)
		return 0
	case "-v", "--version", "version":
		fmt.Fprintf(stdout, "%s v%s\n", programName, programVersion)
		return 0
	}
	if cmd == "hook" {
		retiredHook(os.Stdin)
		return 0
	}
	if _, ok := commandFlags[cmd]; !ok {
		fmt.Fprintf(stderr, "recue: unknown command %q; see: recue help\n", cmd)
		return 2
	}
	for _, a := range args[1:] {
		if a == "-h" || a == "-?" || a == "--help" {
			writeHelp(stdout)
			return 0
		}
	}
	set, vals, pos, err := parse(cmd, args[1:])
	if err == nil {
		err = dispatch(cmd, set, vals, pos, stdout, stderr)
	}
	if err != nil {
		fmt.Fprintf(stderr, "recue: %v\n", err)
		if _, ok := errors.AsType[usageError](err); ok {
			return 2
		}
		return 1
	}
	return 0
}

// want returns a usage error unless pos has n arguments.
func want(cmd string, pos []string, n int, form string) error {
	if len(pos) != n {
		return usageError{fmt.Sprintf("usage: recue %s %s; see: recue help", cmd, form)}
	}
	return nil
}

func dispatch(cmd string, set map[string]bool, vals map[string][]string, pos []string, stdout, stderr io.Writer) error {
	switch cmd {
	case "doc":
		if err := want(cmd, pos, 0, ""); err != nil {
			return err
		}
		return doctor(stdout)
	case "install":
		if err := want(cmd, pos, 0, ""); err != nil {
			return err
		}
		return install(os.Stdin, stdout)
	case embed.WorkerCommand:
		if err := want(cmd, pos, 0, ""); err != nil {
			return err
		}
		return embed.Serve(os.Stdin, stdout)
	case "mcp":
		if err := want(cmd, pos, 0, ""); err != nil {
			return err
		}
		return mcpServe(os.Stdin, stdout)
	case "watch-service", "missed":
		return liveCommand(cmd, pos, stdout)
	case "close":
		if len(pos) < 3 {
			return want(cmd, pos, 3, "W-ID useful|wrong|late REASON")
		}
		if !strings.HasPrefix(pos[0], "W-") {
			return usageError{fmt.Sprintf("recue close takes a watcher finding's ID, which begins with W-, "+
				"not %q; see: recue help", pos[0])}
		}
		return liveCommand(cmd, pos, stdout)
	case "log":
		if err := want(cmd, pos, 0, ""); err != nil {
			return err
		}
		if err := runLog(stdout); err != nil {
			return err
		}
		return liveCommand(cmd, pos, stdout)
	case "backtest":
		if err := want(cmd, pos, 0, "[--transcripts DIR] [--cases FILE] [--judge] [--max-calls N]"); err != nil {
			return err
		}
		return runBacktest(set, vals, stdout)
	}
	return nil
}
