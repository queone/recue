package embed

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// LibFile is one library file that recue keeps from the llama.cpp archive: Entry is its path in the
// archive below the archive's folder, Name the name it is kept under.
type LibFile struct {
	Entry, Name string
	Size        int64
	SHA256      string
}

// Pins names every file the embedder downloads and loads, each with its size and SHA-256.
type Pins struct {
	Info Info
	// Build names the llama.cpp build; LibraryDir is the folder its files are kept in.
	Build, LibraryDir                          string
	ArchiveURL, ArchiveSHA256, Archive         string
	ArchiveSize                                int64
	Libraries                                  []LibFile
	ModelDir, ModelFile, ModelURL, ModelSHA256 string
	ModelSize                                  int64
}

// Pinned is the runtime this recue release uses: llama.cpp build b13368, whose include/llama.h the
// structs in llama.go copy, and a Q8 GGUF copy of BAAI/bge-small-en-v1.5.
var Pinned = Pins{
	Info: Info{Package: "llama.cpp b13368, cls pooling, windows", Model: "ggml-org/bge-small-en-v1.5-Q8_0-GGUF",
		Revision: "f2068edd9b54f2a369549ccc71f70ed273a2a801"},
	Build:         "b13368",
	LibraryDir:    "llama-b13368",
	Archive:       "llama-b13368",
	ArchiveURL:    "https://github.com/ggml-org/llama.cpp/releases/download/b13368/llama-b13368-bin-macos-arm64.tar.gz",
	ArchiveSize:   17629551,
	ArchiveSHA256: "615d610946ca893197d29d6fe4fced29db4a65aafc06c6883617902cdf8b066c",
	Libraries: []LibFile{
		{"libllama.1.2.0.dylib", "libllama.1.dylib", 4389840, "0c655b4411957e794542ff92b580046b1a4f5b2882341e685faf1cd6f51b8593"},
		{"libggml.1.3.0.dylib", "libggml.1.dylib", 60016, "ebac3289a44b9b2cb882515a84145490b7b6457c1a668bdaaae4a5d7621faf3a"},
		{"libggml-base.1.3.0.dylib", "libggml-base.1.dylib", 808296, "fc190dcb463397b2c4625e10d85c11bfe17a62a628101861bb4bf96e2a5ee095"},
		{"libggml-cpu.1.3.0.dylib", "libggml-cpu.1.dylib", 994192, "0259378bd71db757e0bbfdeb77f001c4c223ab7a4d1e9ad452fef159acd31425"},
		{"libggml-blas.1.3.0.dylib", "libggml-blas.1.dylib", 58776, "9efcc513016dfb65996c12e273a3b1b601b1de63d9bfe42f882c24a605efbeca"},
		{"libggml-metal.1.3.0.dylib", "libggml-metal.1.dylib", 6812216, "e2e64c1d09a40fdfaf1eec0f8dc48204baeb338aff1c53c3de227e9dd6605562"},
		{"libggml-rpc.1.3.0.dylib", "libggml-rpc.1.dylib", 268176, "36e2ea47816ee35d75dd6c0b0833f9cfac814a4570c9876ff4bef3140a744a0e"},
		{"LICENSE", "LICENSE", 1078, "94f29bbed6a22c35b992c5c6ebf0e7c92f13b836b90f36f461c9cf2f0f1d010d"},
	},
	ModelDir:  "bge-small-en-v1.5-q8_0-f2068edd",
	ModelFile: "bge-small-en-v1.5-q8_0.gguf",
	ModelURL: "https://huggingface.co/ggml-org/bge-small-en-v1.5-Q8_0-GGUF/resolve/" +
		"f2068edd9b54f2a369549ccc71f70ed273a2a801/bge-small-en-v1.5-q8_0.gguf",
	ModelSize:   36685152,
	ModelSHA256: "f046db1dc724cf4f6f0a0c5917e922823b73eb1d27b8f9a9c2797f7866974804",
}

// testPins names a JSON pins file that replaces Pinned. Only test code sets it, so the shipped binary
// always uses its release pins.
var testPins string

// UseTestPins makes ActivePins read the pins in the JSON file at path; an empty path restores Pinned.
// Only tests call it.
func UseTestPins(path string) { testPins = path }

// ActivePins returns Pinned, or in tests the pins UseTestPins named.
func ActivePins() (Pins, error) {
	if testPins == "" {
		return Pinned, nil
	}
	var p Pins
	b, err := os.ReadFile(testPins)
	if err == nil {
		err = json.Unmarshal(b, &p)
	}
	if err != nil {
		return Pins{}, fmt.Errorf("read test pins: %w", err)
	}
	return p, nil
}

// DataDir returns recue's local data folder, which holds install.json and the embedding runtime.
func DataDir(home string) string { return filepath.Join(home, ".local", "share", "recue") }

// LibraryPath returns the folder that holds the pinned library files.
func (p Pins) LibraryPath(data string) string { return filepath.Join(data, p.LibraryDir) }

// ModelPath returns the pinned model file's path.
func (p Pins) ModelPath(data string) string { return filepath.Join(data, p.ModelDir, p.ModelFile) }

// present checks that each pinned file exists with its pinned size, without reading it.
func (p Pins) present(data string) error {
	if err := p.libraryPresent(data); err != nil {
		return err
	}
	return sized(p.ModelPath(data), p.ModelSize)
}

func (p Pins) libraryPresent(data string) error {
	lib := p.LibraryPath(data)
	for _, f := range p.Libraries {
		if err := sized(filepath.Join(lib, f.Name), f.Size); err != nil {
			return err
		}
	}
	return nil
}

func sized(path string, size int64) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() != size {
		return fmt.Errorf("%s is not the pinned file", path)
	}
	return nil
}

func dirExists(dir string) error {
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a folder", dir)
	}
	return nil
}
