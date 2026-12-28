// The installer also runs from a temporary "go run" binary.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/queone/rede/internal/agent"
	"github.com/queone/rede/internal/embed"
	"github.com/queone/rede/internal/state"
	"github.com/queone/rede/internal/watch"
)

func replaceFile(path string, mode os.FileMode, inherit bool, write func(io.Writer) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".rede-install-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if inherit {
		// On macOS cp -p also copies the file ACL. Write through the open staging
		// descriptor, keeping that metadata on the inode that will be renamed.
		if b, e := exec.Command("/bin/cp", "-p", path, f.Name()).CombinedOutput(); e != nil {
			f.Close()
			return fmt.Errorf("preserve settings permissions: %w: %s", e, b)
		}
		if e := f.Truncate(0); e != nil {
			f.Close()
			return e
		}
	}
	if err = write(f); err == nil && !inherit {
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
	if path, e := exec.LookPath("rede"); e == nil {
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
	dest := filepath.Join(dir, "rede")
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
	err = replaceFile(dest, 0755, false, func(w io.Writer) error { _, e := io.Copy(w, f); return e })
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

func installScope(r *bufio.Reader, w io.Writer, home, dir string) (string, bool, error) {
	path := filepath.Join(dir, watch.ScopeFile)
	old, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	root := os.Getenv("REDE_ROOT")
	if root == "" {
		var saved struct{ AllRoot, Root string }
		if exists && json.Unmarshal(old, &saved) == nil {
			root = saved.AllRoot
			if root == "" {
				root = saved.Root
			}
		}
		if root == "" {
			root = filepath.Join(home, "code")
		}
	}
	choice, err := installAnswer(r, w, "Watch off, individual folders, or all repositories (including future ones and their eligible past sessions)? [Enter keeps current scope] ")
	if err != nil {
		return "", false, err
	}
	var grant any
	switch choice {
	case "":
	case "off":
		grant = map[string][]string{"sources": {}}
	case "all", "individual":
		selected, e := installAnswer(r, w, "Directory ["+root+"]: ")
		if e != nil {
			return "", false, e
		}
		if selected != "" {
			root = selected
		}
	default:
		return "", false, fmt.Errorf("unknown scope %q; rerun rede install and choose off, individual or all", choice)
	}
	if root == "~" {
		root = home
	} else if strings.HasPrefix(root, "~/") {
		root = filepath.Join(home, root[2:])
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "", false, err
	}
	if real, e := filepath.EvalSymlinks(root); e == nil {
		root = real
	} else if choice == "all" || choice == "individual" {
		return "", false, e
	}
	if choice == "all" || choice == "individual" {
		st, e := os.Stat(root)
		if e != nil || !st.IsDir() {
			return "", false, fmt.Errorf("choose an existing directory: %s", root)
		}
	}
	switch choice {
	case "all":
		grant = map[string]string{"allRoot": root}
	case "individual":
		names, e := installAnswer(r, w, "Folder names separated by commas (. selects the root): ")
		if e != nil {
			return "", false, e
		}
		sources := []string{}
		for part := range strings.SplitSeq(names, ",") {
			name := strings.TrimSpace(part)
			if name == "" {
				continue
			}
			if filepath.Base(name) != name || name == ".." {
				return "", false, fmt.Errorf("invalid source %q; select a folder directly under the root", name)
			}
			sources = append(sources, name)
		}
		grant = map[string]any{"root": root, "sources": sources}
	}
	if grant != nil {
		if err = state.Ensure(dir); err != nil {
			return "", false, err
		}
		if err = replaceFile(path, 0600, false, func(w io.Writer) error { return json.NewEncoder(w).Encode(grant) }); err != nil {
			return "", false, err
		}
		exists = true
	}
	if !exists {
		return root, false, nil
	}
	scope, err := watch.LoadScope(dir, root)
	return root, scope.AllRoot != "" || len(scope.Sources) > 0, err
}

func install(in io.Reader, out io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	// Remember install-time locations when a later shell or GUI has a different
	// environment. This file contains paths only. The scope file still grants access.
	profile, prior, err := readInstallProfile(home)
	if err != nil {
		return err
	}
	for _, key := range []string{"REDE_ROOT", "REDE_STATE", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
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
	root, enabled, err := installScope(reader, out, home, stateDir)
	if err != nil {
		return err
	}
	local, err := inspectRuntime(home, prior)
	if err != nil {
		return err
	}
	local.report(out)
	setupErr := local.setup(reader, out)
	python := local.python
	model := firstValue(os.Getenv("REDE_EMBED_MODEL"), prior["REDE_EMBED_MODEL"])
	cache := local.cache
	if local.Package == "" && local.explicit == "" {
		python = filepath.Join(local.venv, "bin", "python")
	}
	if local.Dimensions == 0 && prior["REDE_PYTHON"] != "" {
		oldCache := prior["HF_HUB_CACHE"]
		oldModel := prior["REDE_EMBED_MODEL"]
		// Legacy hooks inherited their cache from the client. Preserve that binding
		// even if the install shell cannot reproduce the client's cache location.
		previous := embed.CheckLocal(prior["REDE_PYTHON"], firstValue(oldModel, embed.DefaultModel), firstValue(oldCache, local.cache))
		if previous.Dimensions > 0 || oldCache == "" && previous.Package != "" {
			python, model, cache = prior["REDE_PYTHON"], oldModel, oldCache
			fmt.Fprintln(out, "Keeping the previous Python, model and cache settings for client hooks.")
		}
	}
	env := os.Environ()
	claude, err := filepath.Abs(agent.ClaudeHome(env))
	if err != nil {
		return err
	}
	codex, err := filepath.Abs(agent.CodexHome(env))
	if err != nil {
		return err
	}
	settings := []string{"REDE_ROOT=" + root, "REDE_STATE=" + stateDir, "REDE_PYTHON=" + python, "CLAUDE_CONFIG_DIR=" + claude, "CODEX_HOME=" + codex}
	if model != "" {
		settings = append(settings, "REDE_EMBED_MODEL="+model)
	}
	if cache != "" {
		settings = append(settings, "HF_HUB_CACHE="+cache)
	}
	saved := map[string]string{}
	for _, kv := range settings {
		k, v, _ := strings.Cut(kv, "=")
		saved[k] = v
	}
	if err = replaceFile(profile, 0600, false, func(w io.Writer) error { return json.NewEncoder(w).Encode(saved) }); err != nil {
		return err
	}
	var words []string
	for _, arg := range append(settings, binary) {
		words = append(words, agent.ShellQuote(arg))
	}
	prefix := "env " + strings.Join(words, " ")
	errs := []error{setupErr}
	for _, client := range []struct{ name, path string }{{"claude", filepath.Join(claude, "settings.json")}, {"codex", filepath.Join(codex, "hooks.json")}} {
		if _, e := exec.LookPath(client.name); e != nil {
			fmt.Fprintln(out, client.name, "was not found on PATH")
			continue
		}
		if e := registerHooks(client.path, client.name, prefix+" hook "+client.name); e != nil {
			errs = append(errs, fmt.Errorf("%s: %w; check %s and rerun rede install", client.name, e, client.path))
			continue
		}
		fmt.Fprintln(out, client.name, "hooks registered in", client.path)
	}
	if !local.supported || local.Dimensions == 0 || setupErr != nil {
		fmt.Fprintln(out, "Local model unavailable. Run rede doc for details.")
	} else {
		fmt.Fprintln(out, "Local model passed its offline check.")
	}
	if !enabled {
		fmt.Fprintln(out, "Observation is off. Run rede install to select sources.")
	}
	fmt.Fprintln(out, "Restart each client and review its hook trust settings. Open the watcher with:\n"+prefix+" watch")
	return errors.Join(errs...)
}

// readSettings rejects duplicate fields before merging, including in nested objects.
func readSettings(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var value func() (any, error)
	value = func() (any, error) {
		t, e := dec.Token()
		if e != nil {
			return nil, e
		}
		switch t {
		case json.Delim('{'):
			m := map[string]any{}
			for dec.More() {
				k, e := dec.Token()
				if e != nil {
					return nil, e
				}
				key, ok := k.(string)
				if !ok {
					return nil, errors.New("invalid setting name")
				}
				if _, dup := m[key]; dup {
					return nil, fmt.Errorf("duplicate field %q", key)
				}
				m[key], e = value()
				if e != nil {
					return nil, e
				}
			}
			_, e = dec.Token()
			return m, e
		case json.Delim('['):
			a := []any{}
			for dec.More() {
				v, e := value()
				if e != nil {
					return nil, e
				}
				a = append(a, v)
			}
			_, e = dec.Token()
			return a, e
		default:
			return t, nil
		}
	}
	v, e := value()
	if e != nil {
		return nil, e
	}
	if _, e = dec.Token(); e != io.EOF {
		return nil, errors.New("extra data after settings")
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("settings must be an object")
	}
	return obj, nil
}
