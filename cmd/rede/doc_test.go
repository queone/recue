package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The fixture is a stand-in for a Python installation, package source, and Hub.
// Only the explicit setup operations can change its package and model markers.
const fixturePython = `#!/bin/sh
set -eu
prefix=${0%/bin/*}
cache=$HF_HUB_CACHE
case "$*" in
  *"-m venv "*)
    mkdir -p "$4/bin"
    cp "$0" "$4/bin/python"
    if test -f "$HOME/fail-venv"; then exit 1; fi
    touch "$4/pip-ready"
    echo venv >> "$HOME/operations";;
  *"-m pip "*)
    test "$prefix" = "$HOME/.local/share/rede/venv"
    test -f "$prefix/pip-ready"
    test "$6" = mlx-embeddings==0.1.0
    touch "$prefix/package"
    echo package >> "$HOME/operations";;
  *"fetch_model(sys.argv"*)
    test -f "$prefix/package"
    mkdir -p "$cache/revision"
    echo fetch >> "$HOME/operations"
    test ! -f "$HOME/fail-fetch"
    touch "$cache/revision/weights";;
  *"inspect(sys.argv"*)
    test "$HF_HUB_OFFLINE" = 1 && test "$TRANSFORMERS_OFFLINE" = 1
    printf '{"version":"3.15","prefix":"%s"' "$prefix"
    if test -f "$prefix/package"; then printf ',"package":"0.1.0"'; else printf ',"packageError":"missing package"'; fi
    if test -d "$cache/revision"; then printf ',"snapshot":"%s/revision"' "$cache"; fi
    if ! test -f "$cache/revision/weights"; then printf ',"missing":"weights"'; fi
    echo '}';;
  *)
    test "$HF_HUB_OFFLINE" = 1 && test "$TRANSFORMERS_OFFLINE" = 1
    test -f "$prefix/package" && test -f "$cache/revision/weights" || exit 1
    read -r input
    test "$input" = '{"text":"rede offline check"}'
    echo '{"model":"fixture/model"}'
    if test -f "$HOME/broken" || test "$5" = other/broken; then echo '[[0,0]]'; else echo '[[0,1]]'; fi;;
esac
`

type docFixture struct{ home, bin, cache, python, rede string }

func newDocFixture(t *testing.T) docFixture {
	t.Helper()
	home := t.TempDir()
	f := docFixture{home: home, bin: filepath.Join(home, "bin"), cache: filepath.Join(home, "custom-cache")}
	f.python = filepath.Join(f.bin, "python3.15")
	f.rede = filepath.Join(f.bin, "rede")
	write(t, f.python, fixturePython)
	must(t, os.Chmod(f.python, 0755))
	exe, err := os.Executable()
	must(t, err)
	must(t, os.Symlink(exe, f.rede))
	for _, name := range []string{"claude", "codex", "mkdir", "cp", "touch"} {
		path := "/usr/bin/true"
		if name != "claude" && name != "codex" {
			path, err = exec.LookPath(name)
			must(t, err)
		}
		must(t, os.Symlink(path, filepath.Join(f.bin, name)))
	}
	return f
}

func (f docFixture) run(t *testing.T, command, input string, success bool, extra ...string) string {
	t.Helper()
	cmd := exec.Command(f.rede, command)
	cmd.Dir = f.home
	cmd.Env = append([]string{"HOME=" + f.home, "PATH=" + f.bin, "REDE_TEST_ROLE=rede", "HF_HUB_CACHE=" + f.cache, "REDE_EMBED_MODEL=fixture/model"}, extra...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if (err == nil) != success {
		t.Fatalf("%s: %v\n%s", command, err, out)
	}
	return string(out)
}

func hasStrings(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Fatalf("missing %q in %s", w, got)
		}
	}
}

func operations(t *testing.T, f docFixture) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.home, "operations"))
	if os.IsNotExist(err) {
		return ""
	}
	must(t, err)
	return string(b)
}

func TestLocalEmbeddingSetup(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("setup requires Apple Silicon")
	}
	const prompt = "Set up missing embedding prerequisites?"
	t.Run("inspect and reuse", func(t *testing.T) {
		f := newDocFixture(t)
		write(t, filepath.Join(f.home, "package"), "installed")
		write(t, filepath.Join(f.cache, "revision", "weights"), "cached")
		hasStrings(t, f.run(t, "doc", "", true), "CHECK", "STATUS", "DETAIL", f.python, "0.1.0", "fixture/model", f.cache, "2 dimensions")
		for _, path := range []string{".local", ".claude", ".codex", "operations"} {
			if _, err := os.Stat(filepath.Join(f.home, path)); !os.IsNotExist(err) {
				t.Fatal(path, err)
			}
		}
		stale := filepath.Join(f.home, "gone")
		hasStrings(t, f.run(t, "doc", "", false, "REDE_PYTHON="+stale), stale, "FAIL", "skip")
		p := filepath.Join(f.home, ".local/share/rede/install.json")
		prior, _ := json.Marshal(map[string]string{"REDE_PYTHON": stale})
		write(t, p, string(prior))
		out := f.run(t, "install", "\n", true)
		if strings.Contains(out, prompt) || operations(t, f) != "" {
			t.Fatal(out)
		}
		hasStrings(t, f.run(t, "doc", "", true, "HF_HUB_CACHE="), f.cache, f.python)
		// Execute each registered command in a clean client shell. The stand-in
		// binary prints the hook's bindings without reading any client sessions.
		must(t, os.Remove(f.rede))
		write(t, f.rede, "#!/bin/sh\nprintf '%s\\n' \"$REDE_PYTHON\" \"$HF_HUB_CACHE\" \"$REDE_EMBED_MODEL\" \"$*\"\n")
		must(t, os.Chmod(f.rede, 0755))
		for _, path := range []string{".claude/settings.json", ".codex/hooks.json"} {
			b, err := os.ReadFile(filepath.Join(f.home, path))
			must(t, err)
			hasStrings(t, string(b), "HF_HUB_CACHE="+f.cache, "REDE_PYTHON="+f.python)
			var settings struct {
				Hooks map[string][]struct{ Hooks []struct{ Command string } }
			}
			must(t, json.Unmarshal(b, &settings))
			cmd := exec.Command("/bin/sh", "-c", settings.Hooks["Stop"][0].Hooks[0].Command)
			cmd.Env = []string{"HOME=" + f.home, "PATH=/usr/bin:/bin"}
			output, err := cmd.Output()
			must(t, err)
			hasStrings(t, string(output), f.python+"\n"+f.cache+"\nfixture/model\nhook ")
		}
	})
	t.Run("fresh setup", func(t *testing.T) {
		f := newDocFixture(t)
		out := f.run(t, "install", "\ny\n", true)
		if strings.Count(out, prompt) != 1 || operations(t, f) != "venv\npackage\nfetch\n" {
			t.Fatal(out, operations(t, f))
		}
		out = f.run(t, "install", "\n", true)
		if strings.Contains(out, prompt) || operations(t, f) != "venv\npackage\nfetch\n" {
			t.Fatal(out, operations(t, f))
		}
	})
	t.Run("external runtime", func(t *testing.T) {
		f := newDocFixture(t)
		write(t, filepath.Join(f.home, "package"), "installed")
		hasStrings(t, f.run(t, "install", "\ny\n", true), prompt, "passed its offline check")
		if operations(t, f) != "fetch\n" {
			t.Fatal(operations(t, f))
		}
		hasStrings(t, f.run(t, "doc", "", true), f.python)
		before, err := os.ReadFile(filepath.Join(f.home, ".codex/hooks.json"))
		must(t, err)
		hasStrings(t, string(before), "REDE_PYTHON="+f.python, "HF_HUB_CACHE="+f.cache)
		write(t, filepath.Join(f.home, "fail-fetch"), "")
		bad := filepath.Join(f.home, "other-cache")
		hasStrings(t, f.run(t, "install", "\ny\n", false, "HF_HUB_CACHE="+bad, "REDE_EMBED_MODEL=other/model"), "Keeping the previous Python", "hooks registered")
		after, err := os.ReadFile(filepath.Join(f.home, ".codex/hooks.json"))
		must(t, err)
		if string(before) != string(after) {
			t.Fatal("failed replacement changed hook environment")
		}
		hasStrings(t, f.run(t, "doc", "", true, "HF_HUB_CACHE=", "REDE_EMBED_MODEL="), "fixture/model", f.cache, f.python)
		out := f.run(t, "install", "\n", true, "REDE_EMBED_MODEL=other/broken")
		hasStrings(t, out, "Keeping the previous Python")
		if strings.Contains(out, prompt) {
			t.Fatal(out)
		}
		after, err = os.ReadFile(filepath.Join(f.home, ".codex/hooks.json"))
		must(t, err)
		if string(before) != string(after) {
			t.Fatal("unloadable replacement changed hooks")
		}
		profile := filepath.Join(f.home, ".local/share/rede/install.json")
		data, err := os.ReadFile(profile)
		must(t, err)
		var legacy map[string]string
		must(t, json.Unmarshal(data, &legacy))
		delete(legacy, "HF_HUB_CACHE")
		data, err = json.Marshal(legacy)
		must(t, err)
		write(t, profile, string(data))
		hasStrings(t, f.run(t, "install", "\ny\n", false, "HF_HUB_CACHE="+bad, "HF_HOME="+f.home, "REDE_EMBED_MODEL=other/model"), "Keeping the previous Python")
		after, err = os.ReadFile(filepath.Join(f.home, ".codex/hooks.json"))
		must(t, err)
		hasStrings(t, string(after), "REDE_EMBED_MODEL=fixture/model")
		if strings.Contains(string(after), "HF_HUB_CACHE=") {
			t.Fatal("rebound legacy cache")
		}
	})
	t.Run("interrupted creation", func(t *testing.T) {
		f := newDocFixture(t)
		block := filepath.Join(f.home, "fail-venv")
		write(t, block, "")
		write(t, filepath.Join(f.home, ".local/share/rede/install.json"), `{"REDE_PYTHON":"/old/missing"}`)
		hasStrings(t, f.run(t, "install", "\ny\n", false), "hooks registered")
		hooks, err := os.ReadFile(filepath.Join(f.home, ".codex/hooks.json"))
		must(t, err)
		hasStrings(t, string(hooks), "REDE_PYTHON="+filepath.Join(f.home, ".local/share/rede/venv/bin/python"))
		must(t, os.Remove(block))
		hasStrings(t, f.run(t, "install", "\ny\n", true), "passed its offline check")
	})
	t.Run("profile error", func(t *testing.T) {
		f := newDocFixture(t)
		write(t, filepath.Join(f.home, ".local/share/rede/install.json"), "{")
		write(t, filepath.Join(f.home, "package"), "")
		write(t, filepath.Join(f.cache, "revision/weights"), "")
		hasStrings(t, f.run(t, "doc", "", false), "install profile", "apple silicon", "2 dimensions")
	})
	t.Run("retry and broken model", func(t *testing.T) {
		f := newDocFixture(t)
		fail := filepath.Join(f.home, "fail-fetch")
		write(t, fail, "")
		hasStrings(t, f.run(t, "install", "\ny\n", false), "hooks registered", "Local model unavailable")
		must(t, os.Remove(fail))
		write(t, filepath.Join(f.home, "broken"), "")
		hasStrings(t, f.run(t, "install", "\ny\n", false), "hooks registered", "invalid vector")
		if operations(t, f) != "venv\npackage\nfetch\nfetch\n" {
			t.Fatal(operations(t, f))
		}
		out := f.run(t, "install", "\ny\n", true)
		hasStrings(t, out, "invalid vector", "compatibility")
		if strings.Contains(out, prompt) {
			t.Fatal(out)
		}
		must(t, os.Remove(filepath.Join(f.home, "broken")))
		hasStrings(t, f.run(t, "doc", "", true), "2 dimensions")
	})
	t.Run("decline or end of input", func(t *testing.T) {
		for _, answer := range []string{"\nn\n", "\n\n", ""} {
			f := newDocFixture(t)
			hasStrings(t, f.run(t, "install", answer, true), prompt, "hooks registered")
			if operations(t, f) != "" {
				t.Fatal(operations(t, f))
			}
		}
	})
}
