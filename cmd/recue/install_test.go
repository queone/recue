package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/watch"
)

// Serve this checkout as @latest using a file proxy. No published binary or network is involved.
func candidateProxy(t *testing.T, base string) string {
	t.Helper()
	const version = "v0.99.0"
	dir := filepath.Join(base, programURL, "@v")
	write(t, filepath.Join(dir, "list"), version+"\n")
	write(t, filepath.Join(dir, version+".info"), `{"Version":"v0.99.0","Time":"2025-01-01T00:00:00Z"}`)
	root := filepath.Join("..", "..")
	mod, e := os.ReadFile(filepath.Join(root, "go.mod"))
	must(t, e)
	write(t, filepath.Join(dir, version+".mod"), string(mod))
	f, e := os.Create(filepath.Join(dir, version+".zip"))
	must(t, e)
	z := zip.NewWriter(f)
	for _, tree := range []string{"go.mod", "go.sum", "cmd", "internal"} {
		must(t, filepath.WalkDir(filepath.Join(root, tree), func(path string, d fs.DirEntry, e error) error {
			if e != nil {
				return e
			}
			if d.IsDir() || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			if !strings.HasSuffix(path, ".go") && d.Name() != "go.mod" && d.Name() != "go.sum" {
				return nil
			}
			rel, e := filepath.Rel(root, path)
			if e != nil {
				return e
			}
			w, e := z.Create(programURL + "@" + version + "/" + filepath.ToSlash(rel))
			if e != nil {
				return e
			}
			b, e := os.ReadFile(path)
			if e != nil {
				return e
			}
			_, e = w.Write(b)
			return e
		}))
	}
	must(t, z.Close())
	must(t, f.Close())
	return "file://" + base
}

func TestInstallerBootstrapAndRegistration(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	home := filepath.Join(base, "user's home")
	bin := filepath.Join(base, "bin")
	root := filepath.Join(home, "source tree")
	stateDir := filepath.Join(home, "my state")
	cache, e := exec.Command("go", "env", "GOCACHE").Output()
	must(t, e)
	gobin, e := exec.LookPath("go")
	must(t, e)
	must(t, os.MkdirAll(bin, 0700))
	must(t, os.Symlink(gobin, filepath.Join(bin, "go")))
	makeClient := func(name string) {
		p := filepath.Join(bin, name)
		write(t, p, "#!/bin/sh\nexit 0\n")
		must(t, os.Chmod(p, 0755))
	}
	makeClient("claude")
	makeClient("codex")
	for _, dir := range []string{root, filepath.Join(home, "code", "api"), filepath.Join(root, "api")} {
		must(t, os.MkdirAll(dir, 0700))
	}
	for _, repo := range []string{filepath.Join(home, "code", "api"), filepath.Join(root, "api")} {
		must(t, exec.Command("git", "init", "-q", repo).Run())
	}
	cfg := filepath.Join(home, "Claude conf", "settings.json")
	codex := filepath.Join(home, "Codex conf", "hooks.json")
	write(t, cfg, `{"disableAllHooks":true,"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/old/bin/recue hook claude"},{"type":"command","command":"keep-me"}]}]}}`)
	must(t, os.Chmod(cfg, 0640))
	if runtime.GOOS == "darwin" {
		must(t, exec.Command("/bin/chmod", "+a", "everyone allow readattr", cfg).Run())
	}
	// Dependencies come from the local module cache, which serves as a file proxy.
	modcache, e := exec.Command("go", "env", "GOMODCACHE").Output()
	must(t, e)
	proxy := candidateProxy(t, filepath.Join(base, "proxy")) + ",file://" + filepath.Join(strings.TrimSpace(string(modcache)), "cache", "download")
	env := []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin", "GOCACHE=" + strings.TrimSpace(string(cache)), "GOBIN=" + bin, "GOPROXY=" + proxy, "GOSUMDB=off", "GOFLAGS=-modcacherw", "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "RECUE_ROOT=" + root, "RECUE_STATE=" + stateDir, "CLAUDE_CONFIG_DIR=" + filepath.Dir(cfg), "CODEX_HOME=" + filepath.Dir(codex)}
	run := func(input string, extra []string, args ...string) (string, error) {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = home
		cmd.Env = append(append([]string{}, env...), extra...)
		cmd.Stdin = strings.NewReader(input)
		b, e := cmd.CombinedOutput()
		return string(b), e
	}
	binary := filepath.Join(bin, "recue")
	out, e := run("", nil, gobin, "run", programURL+"/cmd/recue@latest", "install")
	if e != nil || !strings.Contains(out, "codex hooks registered") {
		t.Fatalf("bootstrap: %v %s", e, out)
	}
	out, e = run("", nil, binary, "-v")
	if e != nil || strings.TrimSpace(out) != "recue v"+programVersion {
		t.Fatal(out, e)
	}
	// No repository access or state starts when the operator skips scope selection.
	check := func(path, client string) string {
		b, e := os.ReadFile(path)
		must(t, e)
		var conf struct {
			Hooks map[string][]struct {
				Matcher string
				Hooks   []struct{ Command string }
			}
		}
		must(t, json.Unmarshal(b, &conf))
		if len(conf.Hooks) != 5 {
			t.Fatal(conf)
		}
		var result string
		for _, event := range []string{"SessionStart", "UserPromptSubmit", "PostToolUse", "Stop", "SessionEnd"} {
			count := 0
			for _, g := range conf.Hooks[event] {
				for _, h := range g.Hooks {
					if h.Command == "keep-me" {
						continue
					}
					if !strings.HasSuffix(h.Command, " hook "+client) || strings.Contains(h.Command, "/old/bin/recue") {
						t.Fatal(h.Command)
					}
					want := ""
					if event == "PostToolUse" {
						want = "apply_patch"
						if client == "claude" {
							want = "Write|Edit|MultiEdit"
						}
					}
					if g.Matcher != want {
						t.Fatal(event, g.Matcher)
					}
					result = h.Command
					count++
				}
			}
			if count != 1 {
				t.Fatal(event, count)
			}
		}
		return result
	}
	for _, c := range []string{check(cfg, "claude"), check(codex, "codex")} {
		cmd := exec.Command("/bin/sh", "-c", c)
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		cmd.Stdin = strings.NewReader("invalid hook body")
		if b, e := cmd.CombinedOutput(); e != nil {
			t.Fatal(string(b), e)
		}
	}
	must(t, os.Remove(filepath.Join(bin, "codex")))
	must(t, os.Remove(codex))
	out, e = run("", nil, binary, "install")
	if e != nil || !strings.Contains(out, "codex was not found") {
		t.Fatal(e, out)
	}
	makeClient("codex")
	write(t, codex, "broken")
	out, e = run("", nil, binary, "install")
	if e == nil || !strings.Contains(out, codex) {
		t.Fatal(out, e)
	}
	b, e := os.ReadFile(codex)
	must(t, e)
	if string(b) != "broken" {
		t.Fatal("overwrote invalid JSON")
	}
	write(t, codex, "{}")
	_, e = run("", nil, binary, "install")
	must(t, e)
	if _, e := os.Stat(stateDir); !os.IsNotExist(e) {
		t.Fatal("hook created state", e)
	}
	out, e = run("individual\n\napi\n", nil, binary, "install")
	must(t, e)
	if !strings.Contains(out, "Local model unavailable") {
		t.Fatal(out)
	}
	realRoot, e := filepath.EvalSymlinks(root)
	must(t, e)
	scope, e := watch.LoadScope(stateDir, realRoot)
	must(t, e)
	if !scope.Allows("api") || scope.Allows(".") {
		t.Fatal(scope)
	}
	before, e := os.ReadFile(filepath.Join(stateDir, watch.ScopeFile))
	must(t, e)
	_, e = run("", nil, binary, "install")
	must(t, e)
	// Retry from a clean shell. A default state with a different grant must not take over.
	oldHooks, e := os.ReadFile(cfg)
	must(t, e)
	write(t, filepath.Join(home, ".local/state/recue", watch.ScopeFile), `{"sources":["different"]}`)
	_, e = run("", []string{"RECUE_ROOT=", "RECUE_STATE=", "CLAUDE_CONFIG_DIR=", "CODEX_HOME="}, binary, "install")
	must(t, e)
	gotHooks, e := os.ReadFile(cfg)
	must(t, e)
	if !bytes.Equal(oldHooks, gotHooks) {
		t.Fatal("upgrade rebound hooks")
	}
	if runtime.GOOS == "darwin" {
		acl, e := exec.Command("/bin/ls", "-le", cfg).Output()
		must(t, e)
		if !bytes.Contains(acl, []byte("everyone allow readattr")) {
			t.Fatal(string(acl))
		}
	}
	after, e := os.ReadFile(filepath.Join(stateDir, watch.ScopeFile))
	must(t, e)
	if !bytes.Equal(before, after) {
		t.Fatal("lost selection")
	}
	b, e = os.ReadFile(cfg)
	must(t, e)
	st, e := os.Stat(cfg)
	must(t, e)
	if st.Mode().Perm() != 0640 || !bytes.Contains(b, []byte("keep-me")) || !bytes.Contains(b, []byte(`"disableAllHooks": true`)) {
		t.Fatal(string(b), st.Mode())
	}
	_, e = run("all\n\n", nil, binary, "install")
	must(t, e)
	// The previously installed root may now be gone. Keeping all must not need it.
	must(t, os.Rename(root, root+"-moved"))
	for range 2 {
		_, e = run("", nil, binary, "install")
		must(t, e)
		for _, client := range [][2]string{{cfg, "claude"}, {codex, "codex"}} {
			if strings.Contains(check(client[0], client[1]), "RECUE_ROOT=") {
				t.Fatal("all hook kept obsolete root")
			}
		}
	}
	// Observe the environment at the configured executable, after the bootstrap has exited.
	stub := "#!/bin/sh\nprintf '%s\\n' \"$RECUE_ROOT\" \"$RECUE_STATE\" \"$1\" \"$2\"\n"
	must(t, os.WriteFile(binary, []byte(stub), 0755))
	for _, pair := range [][2]string{{cfg, "claude"}, {codex, "codex"}} {
		cmd := exec.Command("/bin/sh", "-c", check(pair[0], pair[1]))
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		b, e := cmd.Output()
		must(t, e)
		if string(b) != fmt.Sprintf("\n%s\nhook\n%s\n", stateDir, pair[1]) {
			t.Fatal(string(b))
		}
	}
}

//gavel:serial sets the root environment used by the interactive installer
func TestInstallerExplicitOff(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "root")
	must(t, os.Mkdir(root, 0700))
	t.Setenv("RECUE_ROOT", root)
	_, on, e := installScope(bufio.NewReader(strings.NewReader("all\n\n")), io.Discard, home, home)
	must(t, e)
	if !on {
		t.Fatal("all disabled")
	}
	_, on, e = installScope(bufio.NewReader(strings.NewReader("off\n")), io.Discard, home, home)
	must(t, e)
	if on {
		t.Fatal("off enabled")
	}
}

func TestInstallerRespectsConditionalManualHook(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hooks.json")
	for _, cmd := range []string{" /old/bin/recue\thook codex ", "sh -c 'recue hook codex'", "env CMD=recue helper", "sh -c '\"/old/recue\" hook codex'"} {
		original := fmt.Sprintf(`{"hooks":{"SessionStart":[{"matcher":"resume","hooks":[{"type":"command","command":%q}]}]}}`, cmd)
		write(t, path, original)
		if e := registerHooks(path, "codex", "/new/bin/recue hook codex"); e == nil {
			t.Fatal("broadened conditional hook", cmd)
		}
		b, e := os.ReadFile(path)
		must(t, e)
		if string(b) != original {
			t.Fatal("changed hook policy", cmd)
		}
	}
}

// A recue hook that carries settings install never writes is not install's own, so install refuses it
// unchanged.
func TestInstallerRefusesHookWithUnknownSettings(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "settings.json")
	old := "env RECUE_ROOT=/r RECUE_STATE=/s RECUE_PYTHON=/v/bin/python CLAUDE_CONFIG_DIR=/c CODEX_HOME=/x " +
		"RECUE_EMBED_MODEL=old/model HF_HUB_CACHE=/h /old/bin/recue hook claude"
	original := fmt.Sprintf(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":%q}]}]}}`, old)
	write(t, path, original)
	e := registerHooks(path, "claude", "/new/bin/recue hook claude")
	if e == nil || !strings.Contains(e.Error(), "ambiguous recue hook") {
		t.Fatal("accepted a retired hook:", e)
	}
	b, err := os.ReadFile(path)
	must(t, err)
	if string(b) != original {
		t.Fatal("changed a retired hook")
	}
}

func TestIndividualGrantsDoNotShareLiveEvidenceAcrossRoots(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, "api")
	for _, dir := range []string{w.root, filepath.Join(w.base, "second")} {
		must(t, os.MkdirAll(filepath.Join(dir, "api"), 0700))
	}
	root, e := filepath.EvalSymlinks(w.root)
	must(t, e)
	disk := watch.LiveStore{Dir: filepath.Join(w.state, "watch", notes.RootKey(root))}
	must(t, disk.Update(func(d *watch.LiveData) error {
		d.Compass = append(d.Compass, watch.Entry{Repo: "api", Text: "first root only", Kind: watch.KindIdea})
		return nil
	}))
	first := w.okW(nil, "log")
	if !strings.Contains(first, "1 compass chunks") {
		t.Fatal(first)
	}
	second := w.okW([]string{"RECUE_ROOT=" + filepath.Join(w.base, "second")}, "log")
	if strings.Contains(second, "1 compass chunks") {
		t.Fatal("shared first root's evidence")
	}
}
