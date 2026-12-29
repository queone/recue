package embed

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

type entry struct {
	name, body string
	link       bool
}

func tarball(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0755, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		if e.link {
			h = &tar.Header{Name: e.name, Linkname: e.body, Typeflag: tar.TypeSymlink}
		} else if strings.HasSuffix(e.name, "/") {
			h = &tar.Header{Name: e.name, Mode: 0755, Typeflag: tar.TypeDir}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// fixture serves an archive and a model, and returns pins that match them.
type fixture struct {
	pins           Pins
	archive, model []byte
	srv            *httptest.Server
	requests       int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{model: []byte("gguf model bytes")}
	libs := map[string]string{"libllama.1.2.0.dylib": "llama", "libggml.1.3.0.dylib": "ggml", "LICENSE": "MIT"}
	f.pins = Pins{Info: Info{Package: "test runtime", Model: "test/model", Revision: "r1"}, Build: "b1",
		LibraryDir: "llama-b1", Archive: "llama-b1",
		ModelDir: "model-r1", ModelFile: "model.gguf", ModelSize: int64(len(f.model)), ModelSHA256: sum(f.model)}
	for _, entry := range []string{"libllama.1.2.0.dylib", "libggml.1.3.0.dylib", "LICENSE"} {
		name := strings.Replace(strings.Replace(entry, ".1.2.0", ".1", 1), ".1.3.0", ".1", 1)
		f.pins.Libraries = append(f.pins.Libraries, LibFile{entry, name, int64(len(libs[entry])), sum([]byte(libs[entry]))})
	}
	f.archive = tarball(t, entry{name: "llama-b1/"}, entry{name: "llama-b1/llama-cli", body: "a tool"},
		entry{name: "llama-b1/libllama.1.2.0.dylib", body: "llama"}, entry{name: "llama-b1/libllama.1.dylib", body: "libllama.1.2.0.dylib", link: true},
		entry{name: "llama-b1/libggml.1.3.0.dylib", body: "ggml"}, entry{name: "llama-b1/LICENSE", body: "MIT"})
	f.setArchive(f.archive)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests++
		switch r.URL.Path {
		case "/archive":
			w.Write(f.archive)
		case "/model":
			w.Write(f.model)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	f.pins.ArchiveURL, f.pins.ModelURL = f.srv.URL+"/archive", f.srv.URL+"/model"
	return f
}

func (f *fixture) setArchive(b []byte) {
	f.archive = b
	f.pins.ArchiveSize, f.pins.ArchiveSHA256 = int64(len(b)), sum(b)
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestDownloadPublishesOnlyPinnedFiles(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	data := t.TempDir()
	if err := f.pins.Fetch(context.Background(), data, true, true); err != nil {
		t.Fatal(err)
	}
	got := names(t, f.pins.LibraryPath(data))
	if want := []string{"LICENSE", "libggml.1.dylib", "libllama.1.dylib"}; !slices.Equal(got, want) {
		t.Fatalf("library folder holds %v, want %v", got, want)
	}
	if got := names(t, data); !slices.Equal(got, []string{"llama-b1", "model-r1"}) {
		t.Fatalf("data folder holds %v", got)
	}
	if err := f.pins.present(data); err != nil {
		t.Fatal(err)
	}
	if missing, msg := verifyLibrary(f.pins, data); missing || msg != "" {
		t.Fatal(missing, msg)
	}
}

func TestDownloadRejectsFilesThatDifferFromPins(t *testing.T) {
	t.Parallel()
	// Each case names the check that must reject it.
	cases := map[string]func(f *fixture) string{
		"archive hash": func(f *fixture) string { f.pins.ArchiveSHA256 = sum([]byte("other")); return "SHA-256" },
		"short body":   func(f *fixture) string { f.pins.ArchiveSize++; return "bytes, want" },
		"long body":    func(f *fixture) string { f.pins.ArchiveSize--; return "bytes, want" },
		"missing entry": func(f *fixture) string {
			f.setArchive(tarball(t, entry{name: "llama-b1/libllama.1.2.0.dylib", body: "llama"}, entry{name: "llama-b1/LICENSE", body: "MIT"}))
			return "archive lacks libggml.1.3.0.dylib"
		},
		"entry is a link": func(f *fixture) string {
			f.setArchive(tarball(t, entry{name: "llama-b1/libllama.1.2.0.dylib", body: "llama"},
				entry{name: "llama-b1/libggml.1.3.0.dylib", body: "/etc/passwd", link: true}, entry{name: "llama-b1/LICENSE", body: "MIT"}))
			return "not a regular file"
		},
		"entry differs": func(f *fixture) string {
			f.setArchive(tarball(t, entry{name: "llama-b1/libllama.1.2.0.dylib", body: "llama"},
				entry{name: "llama-b1/libggml.1.3.0.dylib", body: "ggmx"}, entry{name: "llama-b1/LICENSE", body: "MIT"}))
			return "differs from its pin"
		},
		// A valid library is not published when the model in the same setup fails.
		"model fails": func(f *fixture) string { f.pins.ModelSHA256 = sum([]byte("x")); return "SHA-256" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			want := change(f)
			data := t.TempDir()
			err := f.pins.Fetch(context.Background(), data, true, true)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("got %v, want an error naming %q", err, want)
			}
			if got := names(t, data); len(got) != 0 {
				t.Fatalf("a failed setup left %v", got)
			}
		})
	}
	t.Run("model", func(t *testing.T) {
		for _, change := range []func(f *fixture){
			func(f *fixture) { f.pins.ModelSHA256 = sum([]byte("x")) },
			func(f *fixture) { f.model = append(f.model, 'x') },
			func(f *fixture) { f.pins.ModelURL += "-gone" },
		} {
			f := newFixture(t)
			change(f)
			data := t.TempDir()
			if err := f.pins.Fetch(context.Background(), data, false, true); err == nil {
				t.Fatal("setup accepted a model that differs from its pin")
			}
			if got := names(t, data); len(got) != 0 {
				t.Fatalf("a failed setup left %v", got)
			}
		}
	})
}

func TestInterruptedSetupLeavesNoPartialFolder(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// The server sends half the archive, then stalls until the setup gives up.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(f.archive[:len(f.archive)/2])
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(slow.Close)
	f.pins.ArchiveURL = slow.URL
	data := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := f.pins.Fetch(ctx, data, true, false); err == nil {
		t.Fatal("an interrupted setup succeeded")
	}
	if got := names(t, data); len(got) != 0 {
		t.Fatalf("an interrupted setup left %v", got)
	}
}

func TestOldStagesAreRemovedOnlyWhenMarked(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	past := mustTime(t, "2026-01-01T00:00:00Z")
	mk := func(name string, marked, old bool) {
		dir := filepath.Join(data, name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if marked {
			os.WriteFile(filepath.Join(dir, stageMarker), nil, 0600)
		}
		if old {
			os.Chtimes(dir, past, past)
		}
	}
	mk(stagePrefix+"left", true, true)
	mk(stagePrefix+"backup", false, true)
	mk(stagePrefix+"running", true, false)
	removeOldStages(data)
	if got := names(t, data); !slices.Equal(got, []string{stagePrefix + "backup", stagePrefix + "running"}) {
		t.Fatalf("data folder holds %v", got)
	}
}

func TestPresentChecksSizes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	data := t.TempDir()
	if err := f.pins.Fetch(context.Background(), data, true, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.pins.ModelPath(data), []byte("short"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.pins.present(data); err == nil || !strings.Contains(err.Error(), "not the pinned file") {
		t.Fatalf("a wrong-sized model passed: %v", err)
	}
}

func TestFailedPublishTakesBackTheLibrary(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	data := t.TempDir()
	// A file where the model folder goes makes the second rename fail after the first succeeded.
	if err := os.WriteFile(filepath.Join(data, f.pins.ModelDir), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.pins.Fetch(context.Background(), data, true, true); err == nil {
		t.Fatal("setup succeeded with a blocked model folder")
	}
	if _, err := os.Stat(f.pins.LibraryPath(data)); !os.IsNotExist(err) {
		t.Fatal("a failed setup left the library published:", err)
	}
}
