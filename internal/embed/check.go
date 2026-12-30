package embed

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"
	"strings"
	"time"
)

// Check holds the independent results of checking the pinned library, the pinned model and one offline
// embedding. A Missing flag means setup can download the part; an error alone means it needs repair.
type Check struct {
	Pins                                 Pins
	Library, Model                       string
	LibraryError, ModelError, ProbeError string
	LibraryMissing, ModelMissing         bool
	Device                               string
	Dimensions                           int
}

// ProbeText is the one fixed string the offline check embeds; no session text reaches the probe.
const ProbeText = "recue offline check"

// CheckLocal checks every pinned file's SHA-256, then embeds ProbeText with the same child the watcher
// runs. It downloads nothing.
func CheckLocal(data string) Check {
	p, err := ActivePins()
	if err != nil {
		// No paths are known, so no remedy names one.
		return Check{LibraryError: err.Error(), ModelError: err.Error()}
	}
	c := Check{Pins: p, Library: p.LibraryPath(data), Model: p.ModelPath(data)}
	c.LibraryMissing, c.LibraryError = verifyLibrary(p, data)
	c.ModelMissing, c.ModelError = verifyOne(filepath.Dir(c.Model), c.Model, p.ModelSize, p.ModelSHA256)
	if c.LibraryMissing || c.ModelMissing || c.LibraryError != "" || c.ModelError != "" {
		return c
	}
	_, device, vectors, err := (Proc{Timeout: 2 * time.Minute}).embed([]string{ProbeText})
	if err != nil {
		c.ProbeError = err.Error()
		return c
	}
	if !strings.HasPrefix(device, "MTL") {
		c.ProbeError = "the embedder did not run on Metal"
		return c
	}
	v := vectors[0][0]
	var sum float64
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			c.ProbeError = fmt.Sprintf("invalid vector of %d dimensions", len(v))
			return c
		}
		sum += float64(x) * float64(x)
	}
	if math.Abs(sum-1) > 1e-3 {
		c.ProbeError = fmt.Sprintf("invalid vector of %d dimensions", len(v))
		return c
	}
	c.Device, c.Dimensions = device, len(v)
	return c
}

func verifyLibrary(p Pins, data string) (bool, string) {
	lib := p.LibraryPath(data)
	if missing, msg := verifyOne(lib, "", 0, ""); missing || msg != "" {
		return missing, msg
	}
	for _, f := range p.Libraries {
		if err := verifyFile(filepath.Join(lib, f.Name), f.Size, f.SHA256); err != nil {
			return false, err.Error()
		}
	}
	if err := p.libraryPresent(data); err != nil {
		return false, err.Error()
	}
	return false, ""
}

// verifyOne reports a missing folder as missing. With a file, it checks the file's size and SHA-256.
func verifyOne(dir, file string, size int64, sum string) (bool, string) {
	if err := dirExists(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true, ""
		}
		return false, err.Error()
	}
	if file == "" {
		return false, ""
	}
	if err := verifyFile(file, size, sum); err != nil {
		return false, err.Error()
	}
	return false, ""
}
