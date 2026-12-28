package embed

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"time"
)

//go:embed inspect.py
var inspectScript string

// FetchScript downloads only the runtime files for the selected model with an approved setup.
//
//go:embed fetch.py
var FetchScript string

// Check holds the independent results of inspecting a single runtime and model.
type Check struct {
	Version, Prefix, Package, PackageError, Snapshot, Missing, CacheError string
	PythonError, ProbeError                                               string
	Dimensions                                                            int
}

// CheckLocal inspects the environment and tests the same offline embedder used by the watcher.
func CheckLocal(python, modelID, cache string) Check {
	env := append(os.Environ(), "HF_HUB_CACHE="+cache, "HF_HUB_OFFLINE=1", "TRANSFORMERS_OFFLINE=1")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-I", "-B", "-c", inspectScript, modelID)
	cmd.Env = env
	cmd.WaitDelay = time.Second
	b, err := cmd.Output()
	var c Check
	if err != nil {
		c.PythonError = err.Error()
		if exit, ok := err.(*exec.ExitError); ok {
			c.PythonError += tail(string(exit.Stderr))
		}
		return c
	}
	if err := json.Unmarshal(b, &c); err != nil || c.Version == "" {
		c.PythonError = "interpreter did not return its version and checks"
		return c
	}
	if c.Package == "" || c.Snapshot == "" || c.CacheError != "" {
		return c
	}
	_, vectors, err := (Proc{Timeout: 30 * time.Second}).embed([]string{"rede offline check"}, python, modelID, env, "")
	if err != nil {
		c.ProbeError = err.Error()
		return c
	}
	v := vectors[0][0]
	norm := Cosine(v, v)
	if !(norm > 0) || math.IsInf(float64(norm), 0) {
		c.ProbeError = fmt.Sprintf("invalid vector of %d dimensions", len(v))
		return c
	}
	c.Dimensions = len(v)
	c.Missing = ""
	return c
}
