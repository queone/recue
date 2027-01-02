// The installer also runs from a temporary "go run" binary.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/queone/recue/internal/agent"
	"github.com/queone/recue/internal/state"
	"github.com/queone/recue/internal/watch"
)

func replaceFile(path string, mode os.FileMode, write func(io.Writer) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".recue-install-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = write(f); err == nil {
		err = f.Chmod(mode)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func installBinary() (string, error) {
	src, err := os.Executable()
	if err != nil {
		return "", err
	}
	if path, e := exec.LookPath("recue"); e == nil {
		current, e := os.Stat(path)
		running, se := os.Stat(src)
		if e == nil && se == nil && os.SameFile(current, running) {
			return filepath.Abs(path)
		}
	}
	out, err := exec.Command("go", "env", "-json", "GOBIN", "GOPATH").Output()
	if err != nil {
		return "", fmt.Errorf("cannot locate the Go bin directory: %w", err)
	}
	var env struct{ GOBIN, GOPATH string }
	if err = json.Unmarshal(out, &env); err != nil {
		return "", err
	}
	dir := env.GOBIN
	if dir == "" {
		dirs := filepath.SplitList(env.GOPATH)
		if len(dirs) == 0 {
			return "", errors.New("go env returned no GOPATH")
		}
		dir = filepath.Join(dirs[0], "bin")
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("expected an absolute Go bin directory, got %s", dir)
	}
	dest := filepath.Join(dir, "recue")
	f, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer f.Close()
	running, err := f.Stat()
	if err != nil {
		return "", err
	}
	if existing, e := os.Stat(dest); e == nil && os.SameFile(existing, running) {
		return dest, nil
	}
	err = replaceFile(dest, 0755, func(w io.Writer) error { _, e := io.Copy(w, f); return e })
	return dest, err
}

func installAnswer(r *bufio.Reader, w io.Writer, prompt string) (string, error) {
	fmt.Fprint(w, prompt)
	line, err := r.ReadString('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// installChoice asks whether observation is on and saves the answer in the state folder dir. Enter keeps the saved
// choice, which is off when none is saved. Nothing changes when the answer or the saved choice is not valid.
func installChoice(r *bufio.Reader, w io.Writer, dir string) (bool, error) {
	saved, loadErr := watch.LoadScope(dir)
	current := "off"
	if saved.On {
		current = "on"
	}
	answer, err := installAnswer(r, w, "Watch interactive sessions, on or off? On reads past and future sessions "+
		"anywhere, and their evidence can go to judge calls. [Enter keeps "+current+"] ")
	if err != nil {
		return false, err
	}
	switch answer {
	case "":
		return saved.On, loadErr
	case "on", "off":
	default:
		return false, fmt.Errorf("unknown answer %q; rerun recue install and answer on or off", answer)
	}
	on := answer == "on"
	if err = state.Ensure(dir); err != nil {
		return false, err
	}
	err = replaceFile(filepath.Join(dir, watch.ChoiceFile), 0600, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(map[string]bool{"on": on})
	})
	return on, err
}

// mcpEntry is the entry in a client's settings that makes the client run recue mcp with each session.
type mcpEntry struct {
	Type, Command string
	Args          []string
	Env           map[string]string
}

var mcpArgs = []string{"mcp"}

// runClient runs one of a client's own commands and gives its output.
func runClient(env []string, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	var errs bytes.Buffer
	cmd.Stderr = &errs
	out, err := cmd.Output()
	if err != nil {
		err = fmt.Errorf("%s %s failed: %w: %s", name, strings.Join(args[:min(2, len(args))], " "), err, strings.TrimSpace(errs.String()))
	}
	return out, err
}

// register makes want the client's user-level entry named recue. It replaces an older one of recue's own, and
// leaves any other. Each client writes its own file, so both are changed through the client's command.
func register(client string, env []string, have *mcpEntry, want mcpEntry) error {
	add := func(e mcpEntry) error {
		args, flag := []string{"mcp", "add"}, "--env"
		if client == "claude" {
			args, flag = append(args, "-s", "user"), "-e"
		}
		for _, k := range slices.Sorted(maps.Keys(e.Env)) {
			args = append(args, flag, k+"="+e.Env[k])
		}
		_, err := runClient(env, client, append(append(args, "--", programName, e.Command), e.Args...)...)
		return err
	}
	if have == nil {
		return add(want)
	}
	// Every entry of recue's own names its state folder.
	if have.Type != want.Type || filepath.Base(have.Command) != programName || !slices.Equal(have.Args, mcpArgs) || have.Env["RECUE_STATE"] == "" {
		return errors.New("another MCP server is named recue; rename or remove it")
	}
	if have.Command == want.Command && maps.Equal(have.Env, want.Env) {
		return nil
	}
	// codex mcp add replaces an entry. claude mcp add refuses one that exists.
	if client != "claude" {
		return add(want)
	}
	if _, err := runClient(env, client, "mcp", "remove", "-s", "user", programName); err != nil {
		return err
	}
	err := add(want)
	if err != nil {
		if e := add(*have); e != nil {
			err = fmt.Errorf("%w; the older entry is gone too: %w", err, e)
		}
	}
	return err
}

// claudeEntry gives Claude Code's saved entry named recue, or nil, and the environment for its command. Claude
// keeps user entries in its configuration folder when CLAUDE_CONFIG_DIR is set, even to the default folder, and in
// the home folder otherwise. shell is the variable as the user's shell has it, and saved the folder install uses.
func claudeEntry(home, shell, saved string) (*mcpEntry, []string, error) {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") })
	dir := shell
	if dir == "" && saved != filepath.Join(home, ".claude") {
		dir = saved
	}
	file := filepath.Join(home, ".claude.json")
	if dir != "" {
		env = append(env, "CLAUDE_CONFIG_DIR="+dir)
		file = filepath.Join(dir, ".claude.json")
	}
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, env, nil
	}
	var conf struct {
		Servers map[string]*mcpEntry `json:"mcpServers"`
	}
	if err == nil {
		err = json.Unmarshal(b, &conf)
	}
	if err != nil {
		return nil, env, fmt.Errorf("read %s: %w", file, err)
	}
	e := conf.Servers[programName]
	if e != nil && e.Type == "" {
		e.Type = "stdio"
	}
	return e, env, nil
}

// codexEntry gives Codex's saved entry named recue, or nil, and the environment for its command.
func codexEntry(saved string) (*mcpEntry, []string, error) {
	env := append(os.Environ(), "CODEX_HOME="+saved)
	out, err := runClient(env, "codex", "mcp", "list", "--json")
	if err != nil {
		return nil, env, err
	}
	var servers []struct {
		Name      string
		Transport mcpEntry
	}
	if err = json.Unmarshal(out, &servers); err != nil {
		return nil, env, fmt.Errorf("read the output of codex mcp list: %w", err)
	}
	for _, s := range servers {
		if s.Name == programName {
			return &s.Transport, env, nil
		}
	}
	return nil, env, nil
}

// stopStarted stops the service behind socket. One that is still starting cannot be identified yet, so it gets time.
func stopStarted(socket string) error {
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(250 * time.Millisecond) {
		if err := stopService(socket); err == nil || time.Now().After(end) {
			return err
		}
	}
}

// restartService replaces the running service, which can be an older one, with binary's. answers is false when the
// new one runs but does not answer yet: a first read of the transcripts can take long.
func restartService(binary string) (answers bool, err error) {
	p, err := liveSetup()
	if err != nil {
		return false, err
	}
	if err = stopStarted(p.socket); err != nil {
		return false, err
	}
	ended, err := startService(binary)
	if err != nil {
		return false, err
	}
	for end := time.Now().Add(lastWait); time.Now().Before(end); {
		if con, e := dialService(p.socket); e == nil {
			return true, con.Close()
		}
		select {
		case err = <-ended:
			// One that ends well has left the lock to a service that a session started.
			if err != nil {
				return false, fmt.Errorf("it ended at once (%w); run recue watch-service to see why", err)
			}
			ended = nil
		case <-time.After(100 * time.Millisecond):
		}
	}
	if ended == nil {
		return false, errors.New("it does not answer; run recue install again")
	}
	return false, nil
}

func install(in io.Reader, out io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	// Remember install-time locations when a later shell or GUI has a different
	// environment. This file contains paths only. The saved choice still turns observation on.
	profile, prior, err := readInstallProfile(home)
	if err != nil {
		return err
	}
	shellClaude := os.Getenv("CLAUDE_CONFIG_DIR")
	for _, key := range []string{"RECUE_STATE", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		if os.Getenv(key) == "" && prior[key] != "" {
			if e := os.Setenv(key, prior[key]); e != nil {
				return e
			}
		}
	}
	stateDir, err := state.Dir()
	if err != nil {
		return err
	}
	stateDir, err = filepath.Abs(stateDir)
	if err != nil {
		return err
	}
	binary, err := installBinary()
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "Installed", binary)
	reader := bufio.NewReader(in)
	enabled, err := installChoice(reader, out, stateDir)
	if err != nil {
		return err
	}
	if !enabled {
		p, e := liveSetup()
		if e == nil {
			e = stopStarted(p.socket)
		}
		if e != nil {
			return fmt.Errorf("the watch service: %w; stop it, then rerun recue install", e)
		}
	}
	local := inspectRuntime(home)
	local.report(out)
	setupErr := local.setup(reader, out)
	env := os.Environ()
	claude, err := filepath.Abs(agent.ClaudeHome(env))
	if err != nil {
		return err
	}
	codex, err := filepath.Abs(agent.CodexHome(env))
	if err != nil {
		return err
	}
	saved := map[string]string{"RECUE_STATE": stateDir, "CLAUDE_CONFIG_DIR": claude, "CODEX_HOME": codex}
	if err = replaceFile(profile, 0600, func(w io.Writer) error { return json.NewEncoder(w).Encode(saved) }); err != nil {
		return err
	}
	errs := []error{setupErr}
	want := mcpEntry{Type: "stdio", Command: binary, Args: mcpArgs, Env: saved}
	for _, name := range []string{"claude", "codex"} {
		if _, e := exec.LookPath(name); e != nil {
			fmt.Fprintln(out, name, "was not found on PATH")
			continue
		}
		entry := func() (*mcpEntry, []string, error) { return codexEntry(codex) }
		if name == "claude" {
			entry = func() (*mcpEntry, []string, error) { return claudeEntry(home, shellClaude, claude) }
		}
		have, clientEnv, e := entry()
		if e == nil {
			e = register(name, clientEnv, have, want)
		}
		if e != nil {
			errs = append(errs, fmt.Errorf("%s: %w; then rerun recue install", name, e))
			continue
		}
		fmt.Fprintln(out, name, "runs recue with each new session")
	}
	if enabled {
		if answers, e := restartService(binary); e != nil {
			errs = append(errs, fmt.Errorf("the watch service: %w", e))
		} else if answers {
			fmt.Fprintln(out, "Started the watch service.")
		} else {
			fmt.Fprintln(out, "Started the watch service. It does not answer yet; the first read of your transcripts can take long.")
		}
	}
	if !local.supported || local.Dimensions == 0 || setupErr != nil {
		fmt.Fprintln(out, "Local model unavailable. Run recue doc for details.")
	} else {
		fmt.Fprintln(out, "Local model passed its offline check.")
	}
	if !enabled {
		fmt.Fprintln(out, "Observation is off. Run recue install and answer on to start it.")
	}
	return errors.Join(errs...)
}
