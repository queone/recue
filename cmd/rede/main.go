// Command rede reads the repositories under one folder and writes reasoned, read-only notes for the ones that
// a release affects.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/queone/rede/internal/embed"
)

const programVersion = "0.10.0"

const (
	programName = "rede"
	description = "Advise each repository under one folder on the releases that affect it, read-only"
	programURL  = "github.com/queone/rede"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// usageError is an error in how rede was called.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

// commandFlags maps each command's accepted flag forms to their long names. A flag is a switch unless
// valueFlags names it.
var commandFlags = map[string]map[string]string{
	"install": {}, "doc": {}, "event": {}, "hook": {}, "watch-service": {}, "opt-in": {}, "opt-out": {}, "watch": {}, "missed": {},
	// The embedding child, which help leaves out.
	embed.WorkerCommand: {},
	"notes":             {"-a": "all", "--all": "all"},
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
			return nil, nil, nil, usageError{fmt.Sprintf("rede %s does not take %s; see: rede help", cmd, flag)}
		}
		if !valueFlags[name] {
			if hasInline {
				return nil, nil, nil, usageError{fmt.Sprintf("rede %s %s takes no value; see: rede help", cmd, flag)}
			}
			set[name] = true
			continue
		}
		if !hasInline {
			if i+1 >= len(args) {
				return nil, nil, nil, usageError{fmt.Sprintf("rede %s %s needs a value; see: rede help", cmd, flag)}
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
	if _, ok := commandFlags[cmd]; !ok {
		fmt.Fprintf(stderr, "rede: unknown command %q; see: rede help\n", cmd)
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
		fmt.Fprintf(stderr, "rede: %v\n", err)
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
		return usageError{fmt.Sprintf("usage: rede %s %s; see: rede help", cmd, form)}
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
	case "hook", "opt-in", "opt-out", "watch-service", "watch", "missed":
		return liveCommand(cmd, pos, stdout)
	case "event":
		if err := want(cmd, pos, 2, "REPO TAG"); err != nil {
			return err
		}
		return runEvent(pos[0], pos[1], stdout)
	case "notes":
		if err := want(cmd, pos, 0, "[-a]"); err != nil {
			return err
		}
		return runNotes(set["all"], stdout, stderr)
	case "close":
		if len(pos) < 3 {
			return want(cmd, pos, 3, "ID useful|wrong REASON")
		}
		if strings.HasPrefix(pos[0], "W-") {
			return liveCommand(cmd, pos, stdout)
		}
		return runClose(pos[0], pos[1], strings.Join(pos[2:], " "), stdout)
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
