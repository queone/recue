package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/queone/rede/internal/embed"
)

func sha(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// docFixture is a home folder with stand-in clients, a local server that plays GitHub and Hugging Face,
// pins that match what it serves, and the fake embedder.
type docFixture struct {
	home, bin, rede, pins string
	requests              *atomic.Int32
	fail                  *atomic.Bool
	p                     embed.Pins
}

func newDocFixture(t *testing.T) docFixture {
	t.Helper()
	home := t.TempDir()
	f := docFixture{home: home, bin: filepath.Join(home, "bin"), requests: &atomic.Int32{}, fail: &atomic.Bool{}}
	f.rede = filepath.Join(f.bin, "rede")
	exe, err := os.Executable()
	must(t, err)
	must(t, os.MkdirAll(f.bin, 0700))
	must(t, os.Symlink(exe, f.rede))
	must(t, os.Symlink(exe, filepath.Join(f.bin, "embed")))
	for _, name := range []string{"claude", "codex"} {
		must(t, os.Symlink("/usr/bin/true", filepath.Join(f.bin, name)))
	}
	lib, model := []byte("library"), []byte("model weights")
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range map[string][]byte{"llama-b1/libllama.1.2.0.dylib": lib, "llama-b1/llama-cli": []byte("tool")} {
		must(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0755, Size: int64(len(body)), Typeflag: tar.TypeReg}))
		_, err = tw.Write(body)
		must(t, err)
	}
	must(t, tw.Close())
	must(t, gz.Close())
	archive := buf.Bytes()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		if f.fail.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/archive":
			w.Write(archive)
		case "/model":
			w.Write(model)
		}
	}))
	t.Cleanup(srv.Close)
	f.p = embed.Pins{Info: embed.Info{Package: "test runtime", Model: "test/model", Revision: "r1"}, Build: "b1",
		LibraryDir: "llama-b1", Archive: "llama-b1", ArchiveURL: srv.URL + "/archive", ArchiveSize: int64(len(archive)),
		ArchiveSHA256: sha(archive), Libraries: []embed.LibFile{{Entry: "libllama.1.2.0.dylib", Name: "libllama.1.dylib",
			Size: int64(len(lib)), SHA256: sha(lib)}},
		ModelDir: "model-r1", ModelFile: "model.gguf", ModelURL: srv.URL + "/model", ModelSize: int64(len(model)),
		ModelSHA256: sha(model)}
	b, err := json.Marshal(f.p)
	must(t, err)
	f.pins = filepath.Join(home, "pins.json")
	write(t, f.pins, string(b))
	return f
}

func (f docFixture) run(t *testing.T, command, input string, success bool, extra ...string) string {
	t.Helper()
	cmd := exec.Command(f.rede, command)
	cmd.Dir = f.home
	cmd.Env = append([]string{"HOME=" + f.home, "PATH=" + f.bin, "REDE_TEST_ROLE=rede", "REDE_TEST_PINS=" + f.pins,
		"REDE_TEST_EMBED=" + filepath.Join(f.bin, "embed")}, extra...)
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

func lacks(t *testing.T, got string, unwanted ...string) {
	t.Helper()
	for _, w := range unwanted {
		if strings.Contains(got, w) {
			t.Fatalf("unexpected %q in %s", w, got)
		}
	}
}

const setupPrompt = "Set up missing embedding prerequisites?"

func TestLocalEmbeddingSetup(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("setup requires Apple Silicon")
	}
	t.Run("fresh setup then nothing to do", func(t *testing.T) {
		f := newDocFixture(t)
		out := f.run(t, "install", "\ny\n", true)
		hasStrings(t, out, "Download llama.cpp b1", "Download test/model", "passed its offline check", "hooks registered")
		if strings.Count(out, setupPrompt) != 1 || f.requests.Load() != 2 {
			t.Fatal(f.requests.Load(), out)
		}
		lacks(t, out, "no longer uses")
		hasStrings(t, f.run(t, "doc", "", true), "library", "model", "5 dimensions on Metal MTL0")
		lacks(t, f.run(t, "doc", "", true), "python", "mlx")
		out = f.run(t, "install", "\n", true)
		if strings.Contains(out, setupPrompt) || f.requests.Load() != 2 {
			t.Fatal(f.requests.Load(), out)
		}
	})
	t.Run("old python hooks are replaced", func(t *testing.T) {
		f := newDocFixture(t)
		venv := filepath.Join(f.home, ".local/share/rede/venv")
		cache := filepath.Join(f.home, ".cache/huggingface/hub")
		write(t, filepath.Join(venv, "bin/python"), "")
		write(t, filepath.Join(cache, "marker"), "")
		old := "env REDE_ROOT=/r REDE_STATE=/s REDE_PYTHON=" + venv + "/bin/python CLAUDE_CONFIG_DIR=/c CODEX_HOME=/x " +
			"REDE_EMBED_MODEL=old/model HF_HUB_CACHE=" + cache + " /old/bin/rede hook claude"
		hooks, _ := json.Marshal(map[string]any{"hooks": map[string]any{"Stop": []any{map[string]any{
			"hooks": []any{map[string]string{"type": "command", "command": old}}}}}})
		write(t, filepath.Join(f.home, ".claude/settings.json"), string(hooks))
		write(t, filepath.Join(f.home, ".local/share/rede/install.json"),
			`{"REDE_PYTHON":"`+venv+`/bin/python","REDE_EMBED_MODEL":"old/model","HF_HUB_CACHE":"`+cache+`"}`)
		hasStrings(t, f.run(t, "install", "\ny\n", true), "rede no longer uses the Python environment at "+venv)
		for _, path := range []string{".claude/settings.json", ".codex/hooks.json", ".local/share/rede/install.json"} {
			b, err := os.ReadFile(filepath.Join(f.home, path))
			must(t, err)
			lacks(t, string(b), "REDE_PYTHON", "REDE_EMBED_MODEL", "HF_HUB_CACHE", "/old/bin/rede")
		}
		b, err := os.ReadFile(filepath.Join(f.home, ".claude/settings.json"))
		must(t, err)
		if strings.Count(string(b), " hook claude") != 5 {
			t.Fatal(string(b))
		}
		for _, path := range []string{filepath.Join(venv, "bin/python"), filepath.Join(cache, "marker")} {
			if _, err := os.Stat(path); err != nil {
				t.Fatal("setup touched an old file:", err)
			}
		}
	})
	t.Run("decline or end of input", func(t *testing.T) {
		for _, answer := range []string{"\nn\n", "\n\n", ""} {
			f := newDocFixture(t)
			venv := filepath.Join(f.home, ".local/share/rede/venv/bin/python")
			write(t, venv, "")
			out := f.run(t, "install", answer, true)
			hasStrings(t, out, setupPrompt, "hooks registered", "Local model unavailable")
			if f.requests.Load() != 0 {
				t.Fatal("a declined setup downloaded", f.requests.Load())
			}
			if _, err := os.Stat(venv); err != nil {
				t.Fatal("a declined setup touched the old venv:", err)
			}
		}
	})
	t.Run("failed setup still registers hooks", func(t *testing.T) {
		f := newDocFixture(t)
		f.fail.Store(true)
		venv := filepath.Join(f.home, ".local/share/rede/venv/bin/python")
		write(t, venv, "")
		hasStrings(t, f.run(t, "install", "\ny\n", false), "hooks registered", "Local model unavailable")
		if _, err := os.Stat(venv); err != nil {
			t.Fatal("a failed setup touched the old venv:", err)
		}
		if _, err := os.Stat(filepath.Join(f.home, ".local/share/rede/llama-b1")); !os.IsNotExist(err) {
			t.Fatal("a failed setup published a folder:", err)
		}
		f.fail.Store(false)
		hasStrings(t, f.run(t, "install", "\ny\n", true), "passed its offline check")
	})
	t.Run("doc names each failure and its fix", func(t *testing.T) {
		f := newDocFixture(t)
		out := f.run(t, "doc", "", false)
		hasStrings(t, out, "llama-b1 is missing; run rede install", "model-r1 is missing; run rede install",
			"requires the library and model")
		lacks(t, out, "python")
		f.run(t, "install", "\ny\n", true)
		hasStrings(t, f.run(t, "doc", "", false, "REDE_FAKE_EMBED=nometal"), "did not run on Metal")
		hasStrings(t, f.run(t, "doc", "", false, "REDE_FAKE_EMBED=zero"), "invalid vector")
		model := filepath.Join(f.home, ".local/share/rede/model-r1")
		write(t, filepath.Join(model, "model.gguf"), "model weightz")
		hasStrings(t, f.run(t, "doc", "", false), "differs from its pinned SHA-256", "remove "+model+" and run rede install")
		// Corrupt files are not replaced without the user; after removal, install repairs them.
		out = f.run(t, "install", "\ny\n", true)
		hasStrings(t, out, "remove "+model, "Local model unavailable")
		lacks(t, out, setupPrompt)
		must(t, os.RemoveAll(model))
		f.run(t, "install", "\ny\n", true)
		hasStrings(t, f.run(t, "doc", "", true), "5 dimensions")
	})
	t.Run("unreadable pins name no folder to remove", func(t *testing.T) {
		f := newDocFixture(t)
		out := f.run(t, "doc", "", false, "REDE_TEST_PINS="+filepath.Join(f.home, "gone.json"))
		hasStrings(t, out, "read test pins")
		lacks(t, out, "remove ")
	})
	t.Run("profile error", func(t *testing.T) {
		f := newDocFixture(t)
		write(t, filepath.Join(f.home, ".local/share/rede/install.json"), "{")
		hasStrings(t, f.run(t, "doc", "", false), "install profile", "apple silicon")
	})
}
