package embed

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// installed returns a data folder holding the fixture's runtime, with its pins in use.
func installed(t *testing.T) (*fixture, string) {
	t.Helper()
	f := newFixture(t)
	data := t.TempDir()
	if err := f.pins.Fetch(context.Background(), data, true, true); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(f.pins)
	p := filepath.Join(t.TempDir(), "pins.json")
	if err := os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
	UseTestPins(p)
	t.Cleanup(func() { UseTestPins("") })
	// A probe that runs when it should not fails the test instead of starting this binary.
	t.Setenv("RECUE_TEST_EMBED", script(t, "exit 9\n"))
	return f, data
}

//gavel:serial sets the test pins and RECUE_TEST_EMBED
func TestCheckLocal(t *testing.T) {
	const metal = `read -r line; echo '{"model":"test/model","device":"MTL0"}'; `
	t.Run("ready", func(t *testing.T) {
		_, data := installed(t)
		t.Setenv("RECUE_TEST_EMBED", script(t, metal+"echo '[[0,3,4]]'\n"))
		if c := CheckLocal(data); c.Dimensions != 3 || c.Device != "MTL0" || c.ProbeError != "" {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("probe gets the fixed string", func(t *testing.T) {
		_, data := installed(t)
		t.Setenv("RECUE_TEST_EMBED", script(t, `read -r line; test "$line" = '{"text":"recue offline check"}' || exit 3; `+
			`echo '{"model":"test/model","device":"MTL0"}'; echo '[[1]]'`+"\n"))
		if c := CheckLocal(data); c.Dimensions != 1 {
			t.Fatalf("%+v", c)
		}
	})
	for name, body := range map[string]string{
		"no metal":    `read -r line; echo '{"model":"test/model"}'; echo '[[1,0]]'` + "\n",
		"zero vector": metal + "echo '[[0,0]]'\n",
		"failed":      "exit 1\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, data := installed(t)
			t.Setenv("RECUE_TEST_EMBED", script(t, body))
			if c := CheckLocal(data); c.Dimensions != 0 || c.ProbeError == "" {
				t.Fatalf("%+v", c)
			}
		})
	}
	t.Run("missing", func(t *testing.T) {
		_, data := installed(t)
		os.RemoveAll(filepath.Join(data, "llama-b1"))
		os.RemoveAll(filepath.Join(data, "model-r1"))
		c := CheckLocal(data)
		if !c.LibraryMissing || !c.ModelMissing || c.Dimensions != 0 || c.ProbeError != "" {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("corrupt", func(t *testing.T) {
		f, data := installed(t)
		t.Setenv("RECUE_TEST_EMBED", script(t, metal+"echo '[[1]]'\n"))
		corrupt := func(path string) {
			b, _ := os.ReadFile(path)
			b[0] ^= 1
			os.WriteFile(path, b, 0600)
		}
		corrupt(f.pins.ModelPath(data))
		c := CheckLocal(data)
		if c.ModelMissing || !strings.Contains(c.ModelError, "SHA-256") || c.Dimensions != 0 {
			t.Fatalf("%+v", c)
		}
		corrupt(filepath.Join(data, "llama-b1", "libggml.1.dylib"))
		if c := CheckLocal(data); c.LibraryMissing || !strings.Contains(c.LibraryError, "libggml.1.dylib") {
			t.Fatalf("%+v", c)
		}
	})
}
