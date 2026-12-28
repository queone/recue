package embed

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestInspectCachedFiles(t *testing.T) {
	t.Parallel()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("huggingface_hub/errors.py", "class LocalEntryNotFoundError(Exception): pass")
	write("huggingface_hub/__init__.py", `from pathlib import Path
from .errors import LocalEntryNotFoundError
def snapshot_download(model, local_files_only):
    assert local_files_only
    path = Path(model)
    if not path.exists(): raise LocalEntryNotFoundError()
    return str(path)
`)
	probe := func() Check {
		t.Helper()
		cmd := exec.Command(python, "-I", "-B", "-c", "import sys; sys.path.insert(0, sys.argv.pop(1))\n"+inspectScript, dir, filepath.Join(dir, "snapshot"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		var c Check
		if err := json.Unmarshal(out, &c); err != nil {
			t.Fatal(err, string(out))
		}
		return c
	}
	if c := probe(); c.Missing != "cached snapshot" || c.Version == "" {
		t.Fatal(c)
	}
	write("snapshot/config.json", "{}")
	if c := probe(); c.Missing != "model weights" {
		t.Fatal(c)
	}
	write("snapshot/model-1.safetensors", "x")
	if c := probe(); c.Missing != "tokenizer vocabulary" {
		t.Fatal(c)
	}
	write("snapshot/vocab.json", "{}")
	if c := probe(); c.Missing != "merges.txt" {
		t.Fatal(c)
	}
	write("snapshot/merges.txt", "")
	if c := probe(); c.Missing != "" {
		t.Fatal(c)
	}
	write("snapshot/tokenizer.json", "{}")
	write("snapshot/model-00001-of-00002.safetensors", "first")
	if c := probe(); c.Missing != "weight shard" {
		t.Fatal(c)
	}
	write("snapshot/model-00002-of-00002.safetensors", "second")
	write("snapshot/model.safetensors.index.json", `{"weight_map":{"layer":"model-2.safetensors"}}`)
	if c := probe(); c.Missing != "weight shard" {
		t.Fatal(c)
	}
	write("snapshot/model-2.safetensors", "x")
	if c := probe(); c.Missing != "" || c.CacheError != "" || c.Snapshot == "" {
		t.Fatal(c)
	}
	write("snapshot/model.safetensors.index.json", "{")
	if c := probe(); c.CacheError == "" {
		t.Fatal(c)
	}
}

func TestDownloadOnlyRequiredFiles(t *testing.T) {
	t.Parallel()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	snapshot := filepath.Join(dir, "revision")
	if err := os.Mkdir(snapshot, 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"config.json": "{}", "vocab.json": "{}", "model.safetensors.index.json": `{"weight_map":{"layer":"model-1.safetensors"}}`, "model-1.safetensors": "existing"}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(snapshot, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	module := `from pathlib import Path
def list_repo_files(model, revision):
    assert revision == "revision"
    return ["merges.txt","vocab.json","model-1.safetensors","alternate.safetensors","onnx/model.onnx",
            "model-00001-of-00002.safetensors","model-00002-of-00002.safetensors","model-fp32.safetensors"]
def snapshot_download(model, revision, allow_patterns):
    path = Path(model) / "revision"
    if "config.json" not in allow_patterns:
        expected = ["merges.txt"] if (path / "model.safetensors.index.json").exists() else ["model-00002-of-00002.safetensors"]
        assert revision == "revision" and allow_patterns == expected, allow_patterns
        (path / expected[0]).touch()
    return str(path)
`
	if err := os.WriteFile(filepath.Join(dir, "huggingface_hub.py"), []byte(module), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(python, "-I", "-B", "-c", "import sys; sys.path.insert(0, sys.argv[1])\n"+FetchScript, dir, "revision")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	if _, err := os.Stat(filepath.Join(snapshot, "merges.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(snapshot, "model.safetensors.index.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapshot, "model-00001-of-00002.safetensors"), []byte("cached"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command(python, "-I", "-B", "-c", "import sys; sys.path.insert(0, sys.argv[1])\n"+FetchScript, dir, "revision")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	if _, err := os.Stat(filepath.Join(snapshot, "model-00002-of-00002.safetensors")); err != nil {
		t.Fatal(err)
	}
}
