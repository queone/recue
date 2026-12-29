package main

import (
	"bytes"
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

// Leave an unrecognized command mentioning rede for the adopter to reconcile.
// Its shell wrapper, matcher and conditions may all be meaningful. Looking for
// the name independently of its arguments also catches nested shell commands.
var redeName = regexp.MustCompile(`(^|[^[:alnum:]_])rede($|[^[:alnum:]_])`)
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
		// Older hooks also bind REDE_PYTHON, REDE_EMBED_MODEL and HF_HUB_CACHE; a
		// reinstall replaces them.
		for _, name := range []string{"REDE_ROOT", "REDE_STATE", "?REDE_PYTHON", "CLAUDE_CONFIG_DIR", "CODEX_HOME",
			"?REDE_EMBED_MODEL", "?HF_HUB_CACHE"} {
			optional := strings.HasPrefix(name, "?")
			name = strings.TrimPrefix(name, "?")
			if len(args) == 0 || !strings.HasPrefix(args[0], name+"=") {
				if optional {
					continue
				}
				return false
			}
			args = args[1:]
		}
	}
	return len(args) == 3 && (args[0] == "rede" || filepath.IsAbs(args[0]) && filepath.Base(args[0]) == "rede") && args[1] == "hook" && args[2] == client
}

func registerHooks(path, client, command string) error {
	// Update a managed symlink's target; keep the link itself in place.
	if p, e := filepath.EvalSymlinks(path); e == nil {
		path = p
	} else if _, se := os.Lstat(path); se == nil || !errors.Is(e, os.ErrNotExist) {
		return e
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	settings := map[string]any{}
	mode := os.FileMode(0600)
	original, err := os.ReadFile(path)
	if err == nil {
		st, e := os.Stat(path)
		if e != nil {
			return e
		}
		mode = st.Mode().Perm()
		settings, err = readSettings(original)
		if err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	hooks, ok := settings["hooks"].(map[string]any)
	if !ok {
		if _, exists := settings["hooks"]; exists {
			return errors.New("hooks must be an object")
		}
		hooks = map[string]any{}
		settings["hooks"] = hooks
	}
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
			return fmt.Errorf("%s hooks must be an array", event)
		}
		kept := []any{}
		for _, raw := range groups {
			group, ok := raw.(map[string]any)
			if !ok {
				return fmt.Errorf("invalid %s hook group", event)
			}
			entries, ok := group["hooks"].([]any)
			if !ok {
				return fmt.Errorf("invalid %s hooks array", event)
			}
			rest := []any{}
			removed := false
			for _, x := range entries {
				item, _ := x.(map[string]any)
				cmd, _ := item["command"].(string)
				owned := item["type"] == "command" && ownedHook(cmd, client)
				if !owned && item["type"] == "command" && redeName.MatchString(shellQuotes.Replace(cmd)) {
					return fmt.Errorf("ambiguous rede hook under %s; reconcile it before retrying", event)
				}
				if !owned {
					rest = append(rest, x)
					continue
				}
				// Do not replace a conditional or otherwise customized hook with an unconditional one.
				if len(item) != 2 || len(group) > 2 || (len(group) == 2 && group["matcher"] == nil) || (group["matcher"] != nil && group["matcher"] != matcher) {
					return fmt.Errorf("custom rede hook under %s; reconcile it before retrying", event)
				}
				removed = true
			}
			if !removed {
				kept = append(kept, raw)
			} else if len(rest) > 0 {
				group["hooks"] = rest
				kept = append(kept, group)
			}
		}
		group := map[string]any{"hooks": []any{map[string]string{"type": "command", "command": command}}}
		if matcher != "" {
			group["matcher"] = matcher
		}
		hooks[event] = append(kept, group)
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if bytes.Equal(original, data) {
		return nil
	}
	return replaceFile(path, mode, original != nil, func(w io.Writer) error { _, e := w.Write(data); return e })
}
