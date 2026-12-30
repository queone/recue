package embed

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"
)

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// script writes an executable shell script and returns its path.
func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "embed")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	return p
}

//gavel:serial sets RECUE_TEST_EMBED and library settings
func TestChildTimeoutAndCrash(t *testing.T) {
	t.Run("hang", func(t *testing.T) {
		t.Setenv("RECUE_TEST_EMBED", script(t, "sleep 30\n"))
		start := time.Now()
		_, _, err := (Proc{Timeout: 200 * time.Millisecond}).Embed([]string{"x"})
		if err == nil || !strings.Contains(err.Error(), "killed") || time.Since(start) > 5*time.Second {
			t.Fatalf("hung child: %v after %v", err, time.Since(start))
		}
	})
	t.Run("crash", func(t *testing.T) {
		t.Setenv("RECUE_TEST_EMBED", script(t, "echo '{\"model\":\"m\"}'\nkill -SEGV $$\n"))
		if _, _, err := (Proc{}).Embed([]string{"x"}); err == nil || !strings.Contains(err.Error(), "the embedder failed") {
			t.Fatalf("crashed child: %v", err)
		}
	})
	t.Run("environment", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "env")
		t.Setenv("GGML_METAL_PATH_RESOURCES", "/elsewhere")
		t.Setenv("RECUE_TEST_EMBED", script(t, "env > "+out+"\necho '{\"model\":\"m\"}'\n"))
		if _, _, err := (Proc{}).Embed(nil); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(out)
		if err != nil || !strings.Contains(string(b), "PATH=") {
			t.Fatalf("no environment captured: %v", err)
		}
		if strings.Contains(string(b), "GGML_") {
			t.Fatalf("child inherited a library setting:\n%s", b)
		}
	})
}

//gavel:serial sets HOME and reads the release pins
func TestServeEmptyInputGivesInfoAlone(t *testing.T) {
	// No library or model exists under this home; an empty input must not need them.
	t.Setenv("HOME", t.TempDir())
	var out bytes.Buffer
	if err := Serve(strings.NewReader(""), &out); err != nil {
		t.Fatal(err)
	}
	var line infoLine
	if err := json.Unmarshal(out.Bytes(), &line); err != nil || line.Info != Pinned.Info || line.Device != "" {
		t.Fatalf("got %q", out.String())
	}
	if n := strings.Count(out.String(), "\n"); n != 1 {
		t.Fatalf("got %d lines", n)
	}
	out.Reset()
	if err := Serve(strings.NewReader(`{"text":"x"}`+"\n"), &out); err == nil || !strings.Contains(err.Error(), "run recue doc") {
		t.Fatalf("missing runtime: %v", err)
	}
}

func TestWindowsCoverEveryToken(t *testing.T) {
	t.Parallel()
	const cls, sep = 101, 102
	ids := make([]int32, 1100)
	for i := range ids {
		ids[i] = int32(1000 + i)
	}
	ws := windows(ids, cls, sep)
	// The model takes 512 tokens with CLS and SEP: 510 + 510 + 80 text tokens.
	if len(ws) != 3 || len(ws[0]) != 512 || len(ws[1]) != 512 || len(ws[2]) != 82 {
		t.Fatalf("got %d windows", len(ws))
	}
	var inner []int32
	for _, w := range ws {
		if w[0] != cls || w[len(w)-1] != sep {
			t.Fatalf("window of %d tokens from %d to %d", len(w), w[0], w[len(w)-1])
		}
		inner = append(inner, w[1:len(w)-1]...)
	}
	if !slices.Equal(inner, ids) {
		t.Fatal("windows drop, repeat or reorder tokens")
	}
	if ws := windows(nil, cls, sep); len(ws) != 1 || !slices.Equal(ws[0], []int32{cls, sep}) {
		t.Fatalf("empty text: %v", ws)
	}
}

func TestTokenizeReadsPlainText(t *testing.T) {
	t.Parallel()
	// The fake parses "[SEP]" into the control token only when asked to, as llama.cpp does.
	fake := func(text string, addSpecial, parseSpecial bool) []int32 {
		var out []int32
		if addSpecial {
			out = append(out, 101)
		}
		for w := range strings.FieldsSeq(text) {
			if w == "[SEP]" && parseSpecial {
				out = append(out, 102)
				continue
			}
			for range w {
				out = append(out, 7)
			}
		}
		return out
	}
	if got := tokenize(fake, "a [SEP] b"); slices.Contains(got, 102) || slices.Contains(got, 101) || len(got) != 7 {
		t.Fatalf("got %v", got)
	}
}

func TestRuntimeSettings(t *testing.T) {
	t.Parallel()
	c := setContext(contextParams{})
	if c.PoolingType != poolingCLS || !c.Embeddings || c.NCtx != MaxTokens || c.NBatch != MaxTokens ||
		c.NUbatch != MaxTokens {
		t.Fatalf("context settings %+v", c)
	}
	devs := unsafe.Pointer(&[]uintptr{1, 0}[0])
	if m := setModel(modelParams{}, devs); m.NGpuLayers < 999 || m.Devices != devs {
		t.Fatalf("offloads %d layers", m.NGpuLayers)
	}
	// The load log decides whether every layer reached the GPU.
	for log, want := range map[string]bool{"load_tensors: offloaded 13/13 layers to GPU\n": true,
		"load_tensors: offloaded 12/13 layers to GPU\n": false, "": false} {
		if allOffloaded(log) != want {
			t.Fatalf("%q: want %v", log, want)
		}
	}
}

func TestNormalize(t *testing.T) {
	t.Parallel()
	v := Normalize([]float32{3, 4})
	if math.Abs(float64(Cosine(v, v))-1) > 1e-6 {
		t.Fatal(v)
	}
}

//gavel:serial sets RECUE_TEST_PINS
func TestReleasePinsIgnoreTheEnvironment(t *testing.T) {
	t.Setenv("RECUE_TEST_PINS", filepath.Join(t.TempDir(), "pins.json"))
	if p, err := ActivePins(); err != nil || p.ArchiveURL != Pinned.ArchiveURL || p.ArchiveSHA256 != Pinned.ArchiveSHA256 {
		t.Fatalf("the environment changed the release pins: %v", err)
	}
}
