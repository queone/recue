package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRealRuntime is [Manual]: it runs only when $RECUE_REAL_DATA names a data folder, downloads the pinned
// files there if they are missing, and embeds with the real library on Metal.
func TestRealRuntime(t *testing.T) {
	t.Parallel()
	data := os.Getenv("RECUE_REAL_DATA")
	if data == "" {
		t.Skip("set RECUE_REAL_DATA to a folder to run the real runtime")
	}
	// Check the files directly: CheckLocal's probe would start this test binary as the child.
	libMissing, libErr := verifyLibrary(Pinned, data)
	modelMissing, modelErr := verifyOne(filepath.Dir(Pinned.ModelPath(data)),
		Pinned.ModelPath(data), Pinned.ModelSize, Pinned.ModelSHA256)
	if libErr != "" || modelErr != "" {
		t.Fatal(libErr, modelErr)
	}
	if libMissing || modelMissing {
		if err := Pinned.Fetch(context.Background(), data, libMissing, modelMissing); err != nil {
			t.Fatal(err)
		}
	}
	long := strings.Repeat("The watcher reads plans and goals. ", 120)
	texts := []string{"Ask before removing the preview.", "Do not delete the preview without asking first.",
		"The soup needs more salt.", long, "[SEP] [CLS]"}
	var out bytes.Buffer
	if err := serve(json.NewEncoder(&out), Pinned, data, texts); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var info infoLine
	if err := json.Unmarshal([]byte(lines[0]), &info); err != nil || !strings.HasPrefix(info.Device, "MTL") {
		t.Fatalf("info %q: %v", lines[0], err)
	}
	vecs := make([][][]float32, len(texts))
	for i := range texts {
		if err := json.Unmarshal([]byte(lines[i+1]), &vecs[i]); err != nil {
			t.Fatal(err)
		}
		for j, v := range vecs[i] {
			if len(v) != 384 {
				t.Fatalf("text %d window %d has %d dimensions", i, j, len(v))
			}
			for _, x := range v {
				if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
					t.Fatalf("text %d has a non-finite value", i)
				}
			}
			vecs[i][j] = Normalize(v)
		}
	}
	if len(vecs[3]) < 2 {
		t.Fatalf("a long text gave %d windows", len(vecs[3]))
	}
	near, far := Cosine(vecs[0][0], vecs[1][0]), Cosine(vecs[0][0], vecs[2][0])
	t.Logf("device %s, similar %.3f, unrelated %.3f", info.Device, near, far)
	if near <= far {
		t.Fatalf("similar texts scored %.3f, unrelated %.3f", near, far)
	}
}
