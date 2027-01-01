package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// hookWords accepts the literal arguments produced by ShellQuote and simple manual
// registrations. It does not interpret operators, expansions or shell wrappers.
var literalWord = regexp.MustCompile(`^(?:[a-zA-Z0-9/._+=:@,-]+|'[^']*'|\\'|"[^"$\\\x60]*")+`)

// Leave an unrecognized command mentioning recue in place, and report it.
// Its shell wrapper, matcher and conditions may all be meaningful. Looking for
// the name independently of its arguments also catches nested shell commands.
var recueName = regexp.MustCompile(`(^|[^[:alnum:]_])recue($|[^[:alnum:]_])`)
var shellQuotes = strings.NewReplacer("'", "", "\"", "", "\\", "")

func ownedHook(command, client string) bool {
	command = strings.TrimSpace(command)
	var args []string
	for command != "" {
		raw := literalWord.FindString(command)
		if raw == "" {
			return false
		}
		// Remove only shell quoting, preserving literal apostrophes between quoted parts.
		var word strings.Builder
		for i := 0; i < len(raw); i++ {
			switch raw[i] {
			case 39, 34:
				j := strings.IndexByte(raw[i+1:], raw[i])
				word.WriteString(raw[i+1 : i+j+1])
				i += j + 1
			case 92:
				i++
				word.WriteByte(raw[i])
			default:
				word.WriteByte(raw[i])
			}
		}
		args = append(args, word.String())
		command = command[len(raw):]
		if command != "" && command[0] != ' ' && command[0] != '\t' {
			return false
		}
		command = strings.TrimLeft(command, " \t")
	}
	if len(args) > 0 && args[0] == "env" {
		args = args[1:]
		if len(args) > 0 && strings.HasPrefix(args[0], "RECUE_ROOT=") {
			args = args[1:]
		}
		for _, name := range []string{"RECUE_STATE", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
			if len(args) == 0 || !strings.HasPrefix(args[0], name+"=") {
				return false
			}
			args = args[1:]
		}
	}
	return len(args) == 3 && (args[0] == "recue" || filepath.IsAbs(args[0]) && filepath.Base(args[0]) == "recue") && args[1] == "hook" && args[2] == client
}

// removeHooks removes the hooks that install registered for client, up to v0.17.0, from the settings at path. It
// keeps everything else, and names each recue hook that it keeps because someone changed it.
func removeHooks(path, client string) (removed bool, err error) {
	// Update a managed symlink's target; keep the link itself in place.
	if p, e := filepath.EvalSymlinks(path); e == nil {
		path = p
	} else if _, se := os.Lstat(path); errors.Is(se, os.ErrNotExist) {
		return false, nil
	} else {
		return false, e
	}
	lock, err := os.Open(filepath.Dir(path))
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return false, err
	}
	original, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	settings, err := readSettings(original)
	if err != nil {
		return false, err
	}
	hooks, ok := settings["hooks"].(map[string]any)
	if !ok {
		if _, exists := settings["hooks"]; exists {
			return false, errors.New("hooks must be an object")
		}
		return false, nil
	}
	var custom []error
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "PostToolUse", "Stop", "SessionEnd"} {
		matcher := ""
		if event == "PostToolUse" {
			matcher = "apply_patch"
			if client == "claude" {
				matcher = "Write|Edit|MultiEdit"
			}
		}
		groups, ok := hooks[event].([]any)
		if _, exists := hooks[event]; !ok && exists {
			return false, fmt.Errorf("%s hooks must be an array", event)
		}
		kept, changed := []any{}, false
		for _, raw := range groups {
			group, ok := raw.(map[string]any)
			if !ok {
				return false, fmt.Errorf("invalid %s hook group", event)
			}
			entries, ok := group["hooks"].([]any)
			if !ok {
				return false, fmt.Errorf("invalid %s hooks array", event)
			}
			rest := []any{}
			for _, x := range entries {
				item, _ := x.(map[string]any)
				cmd, _ := item["command"].(string)
				// A group with no matcher covers every tool, which install never asked for after a tool.
				given := group["matcher"]
				if given == nil {
					given = ""
				}
				switch {
				case item["type"] != "command" || !recueName.MatchString(shellQuotes.Replace(cmd)):
				case !ownedHook(cmd, client), len(item) != 2, len(group) > 2, len(group) == 2 && group["matcher"] == nil, given != matcher:
					custom = append(custom, fmt.Errorf("a custom recue hook stays under %s; recue no longer uses it", event))
				default:
					continue
				}
				rest = append(rest, x)
			}
			if len(rest) == len(entries) {
				kept = append(kept, raw)
				continue
			}
			changed = true
			if len(rest) > 0 {
				group["hooks"] = rest
				kept = append(kept, group)
			}
		}
		if !changed {
			continue
		}
		removed = true
		if hooks[event] = kept; len(kept) == 0 {
			delete(hooks, event)
		}
	}
	if !removed {
		return false, errors.Join(custom...)
	}
	if len(hooks) == 0 {
		delete(settings, "hooks")
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return false, err
	}
	data = append(data, '\n')
	if err = replaceFile(path, 0, true, func(w io.Writer) error { _, e := w.Write(data); return e }); err != nil {
		return false, err
	}
	return true, errors.Join(custom...)
}
