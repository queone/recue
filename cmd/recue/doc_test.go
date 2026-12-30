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

	"github.com/queone/recue/internal/embed"
)

func sha(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// docFixture is a home folder with stand-in clients, a local server that plays GitHub and Hugging Face,
// pins that match what it serves, and the fake embedder.
type docFixture struct {
	home, bin, recue, pins string
	requests               *atomic.Int32
	fail                   *atomic.Bool
	p                      embed.Pins
}

func newDocFixture(t *testing.T) docFixture {
	t.Helper()
	home := t.TempDir()
	f := docFixture{home: home, bin: filepath.Join(home, "bin"), requests: &atomic.Int32{}, fail: &atomic.Bool{}}
	f.recue = filepath.Join(f.bin, "recue")
	exe, err := os.Executable()
	must(t, err)
	must(t, os.MkdirAll(f.bin, 0700))
	must(t, os.Symlink(exe, f.recue))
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
	cmd := exec.Command(f.recue, command)
	cmd.Dir = f.home
	cmd.Env = append([]string{"HOME=" + f.home, "PATH=" + f.bin, "RECUE_TEST_ROLE=recue", "RECUE_TEST_PINS=" + f.pins,
		"RECUE_TEST_EMBED=" + filepath.Join(f.bin, "embed")}, extra...)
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
		hasStrings(t, f.run(t, "doc", "", true), "library", "model", "5 dimensions on Metal MTL0")
		out = f.run(t, "install", "\n", true)
		if strings.Contains(out, setupPrompt) || f.requests.Load() != 2 {
			t.Fatal(f.requests.Load(), out)
		}
	})
	t.Run("decline or end of input", func(t *testing.T) {
		for _, answer := range []string{"\nn\n", "\n\n", ""} {
			f := newDocFixture(t)
			out := f.run(t, "install", answer, true)
			hasStrings(t, out, setupPrompt, "hooks registered", "Local model unavailable")
			if f.requests.Load() != 0 {
				t.Fatal("a declined setup downloaded", f.requests.Load())
			}
		}
	})
	t.Run("failed setup still registers hooks", func(t *testing.T) {
		f := newDocFixture(t)
		f.fail.Store(true)
		hasStrings(t, f.run(t, "install", "\ny\n", false), "hooks registered", "Local model unavailable")
		if _, err := os.Stat(filepath.Join(f.home, ".local/share/recue/llama-b1")); !os.IsNotExist(err) {
			t.Fatal("a failed setup published a folder:", err)
		}
		f.fail.Store(false)
		hasStrings(t, f.run(t, "install", "\ny\n", true), "passed its offline check")
	})
	t.Run("doc names each failure and its fix", func(t *testing.T) {
		f := newDocFixture(t)
		out := f.run(t, "doc", "", false)
		hasStrings(t, out, "llama-b1 is missing; run recue install", "model-r1 is missing; run recue install",
			"requires the library and model")
		f.run(t, "install", "\ny\n", true)
		hasStrings(t, f.run(t, "doc", "", false, "RECUE_FAKE_EMBED=nometal"), "did not run on Metal")
		hasStrings(t, f.run(t, "doc", "", false, "RECUE_FAKE_EMBED=zero"), "invalid vector")
		model := filepath.Join(f.home, ".local/share/recue/model-r1")
		write(t, filepath.Join(model, "model.gguf"), "model weightz")
		hasStrings(t, f.run(t, "doc", "", false), "differs from its pinned SHA-256", "remove "+model+" and run recue install")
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
		out := f.run(t, "doc", "", false, "RECUE_TEST_PINS="+filepath.Join(f.home, "gone.json"))
		hasStrings(t, out, "read test pins")
		lacks(t, out, "remove ")
	})
	t.Run("profile error", func(t *testing.T) {
		f := newDocFixture(t)
		write(t, filepath.Join(f.home, ".local/share/recue/install.json"), "{")
		hasStrings(t, f.run(t, "doc", "", false), "install profile", "apple silicon")
	})
}
