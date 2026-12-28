package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/queone/rede/internal/embed"
)

const embedPackage = "mlx-embeddings==0.1.0"

func readInstallProfile(home string) (string, map[string]string, error) {
	path := filepath.Join(home, ".local", "share", "rede", "install.json")
	var prior map[string]string
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, nil, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &prior)
	}
	if err != nil {
		return path, nil, fmt.Errorf("read installer paths in %s: %w", path, err)
	}
	return path, prior, nil
}

type localRuntime struct {
	embed.Check
	python, model, cache, venv, explicit string
	supported                            bool
}

func inspectRuntime(home string, prior map[string]string) (localRuntime, error) {
	r := localRuntime{explicit: os.Getenv("REDE_PYTHON"), venv: filepath.Join(home, ".local", "share", "rede", "venv"),
		supported: runtime.GOOS == "darwin" && runtime.GOARCH == "arm64"}
	r.model = firstValue(os.Getenv("REDE_EMBED_MODEL"), prior["REDE_EMBED_MODEL"], embed.DefaultModel)
	hfHome := firstValue(os.Getenv("HF_HOME"), filepath.Join(firstValue(os.Getenv("XDG_CACHE_HOME"), filepath.Join(home, ".cache")), "huggingface"))
	cache := firstValue(os.Getenv("HF_HUB_CACHE"), os.Getenv("HUGGINGFACE_HUB_CACHE"))
	if cache == "" && os.Getenv("HF_HOME") == "" && os.Getenv("XDG_CACHE_HOME") == "" {
		cache = prior["HF_HUB_CACHE"]
	}
	var err error
	r.cache, err = filepath.Abs(firstValue(cache, filepath.Join(hfHome, "hub")))
	if err != nil {
		return r, err
	}
	owned := filepath.Join(r.venv, "bin", "python")
	candidates := []string{r.explicit}
	if r.explicit == "" {
		candidates = []string{prior["REDE_PYTHON"], owned}
		for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
			if !filepath.IsAbs(dir) {
				continue
			}
			for _, name := range []string{"python3", "python3.15", "python"} {
				p := filepath.Join(dir, name)
				if _, err := exec.LookPath(p); err == nil {
					candidates = append(candidates, p)
				}
			}
		}
	}
	seen := []string{}
	for _, path := range candidates {
		if path == "" {
			continue
		}
		if executable, e := exec.LookPath(path); e == nil {
			path = executable
		}
		path, err = filepath.Abs(path)
		if err != nil {
			return r, err
		}
		if slices.Contains(seen, path) {
			continue
		}
		seen = append(seen, path)
		check := embed.CheckLocal(path, r.model, r.cache)
		if r.python == "" || check.Version != "" && (r.Version == "" || check.Package != "" && r.Package == "") {
			r.python, r.Check = path, check
		}
		if check.Dimensions > 0 {
			r.python, r.Check = path, check
			break
		}
	}
	return r, nil
}

func firstValue(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func (r localRuntime) report(out io.Writer) {
	w := tabwriter.NewWriter(out, 0, 1, 2, ' ', 0)
	fmt.Fprintln(w, "CHECK\tSTATUS\tDETAIL")
	row := func(name, status, detail string) { fmt.Fprintf(w, "%s\t%s\t%s\n", name, status, detail) }
	platform := runtime.GOOS + "/" + runtime.GOARCH
	if r.supported {
		row("apple silicon", "ok", platform)
	} else {
		row("apple silicon", "FAIL", platform+"; use an Apple Silicon Mac")
	}
	if r.Version != "" {
		row("python", "ok", r.python+" ("+r.Version+")")
	} else {
		row("python", "FAIL", r.python+" "+r.PythonError+"; choose a working REDE_PYTHON or install Python 3.15")
	}
	switch {
	case r.Package != "":
		row("mlx-embeddings", "ok", r.Package)
	case r.Version == "":
		row("mlx-embeddings", "skip", "requires Python")
	default:
		row("mlx-embeddings", "FAIL", r.PackageError+"; use rede install or fix the selected environment")
	}
	switch {
	case r.CacheError != "":
		row("model", "FAIL", r.model+" "+r.CacheError+"; check the cache and Hugging Face library")
	case r.Missing != "":
		row("model", "FAIL", r.model+" in "+r.cache+"; missing "+r.Missing+"; run rede install")
	case r.Snapshot != "":
		row("model", "ok", r.model+" "+r.Snapshot)
	default:
		row("model", "skip", r.model+" in "+r.cache+"; requires a working Python runtime")
	}
	switch {
	case r.Dimensions > 0:
		row("offline embedding", "ok", fmt.Sprintf("%d dimensions", r.Dimensions))
	case r.ProbeError != "":
		row("offline embedding", "FAIL", r.ProbeError+"; check model files and runtime compatibility")
	default:
		row("offline embedding", "skip", "requires the embedding package and cached model")
	}
	w.Flush()
}

func doctor(out io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	_, prior, profileErr := readInstallProfile(home)
	r, err := inspectRuntime(home, prior)
	if err != nil {
		return err
	}
	r.report(out)
	if profileErr != nil {
		fmt.Fprintln(out, "install profile  FAIL ", profileErr, "; repair the profile and rerun rede doc")
		return profileErr
	}
	if !r.supported || r.Dimensions == 0 {
		return errors.New("local embedding checks failed; see the remedies above")
	}
	return nil
}

// Check the venv boundary before writing packages. Its Python may be a symlink to
// the base interpreter, but sys.prefix must identify the private environment itself.
func (r localRuntime) canProvisionVenv(resume bool) error {
	for dir := r.venv; ; dir = filepath.Dir(dir) {
		st, err := os.Lstat(dir)
		if err == nil && (!st.IsDir() || st.Mode()&os.ModeSymlink != 0) {
			return fmt.Errorf("expected a private directory at %s", dir)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if filepath.Base(dir) == ".local" {
			break
		}
	}
	if _, err := os.Stat(r.venv); errors.Is(err, os.ErrNotExist) {
		if resume {
			return nil
		}
		return err
	}
	if resume && r.Prefix == "" {
		if b, err := os.ReadFile(filepath.Join(r.venv, ".rede-creating")); err == nil && string(b) == "incomplete venv\n" {
			return nil
		}
	}
	root, err := filepath.EvalSymlinks(r.venv)
	prefix, e := filepath.EvalSymlinks(r.Prefix)
	if err != nil || e != nil || prefix != root {
		return fmt.Errorf("check the existing environment at %s before retrying", r.venv)
	}
	return nil
}

func runSetup(out io.Writer, cache, python string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, args...)
	cmd.Env = append(os.Environ(), "HF_HUB_CACHE="+cache)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = time.Second
	return cmd.Run()
}

func (r *localRuntime) setup(reader *bufio.Reader, out io.Writer) error {
	if !r.supported || r.Dimensions > 0 {
		return nil
	}
	owned := filepath.Join(r.venv, "bin", "python")
	installPackage := r.Package == ""
	create := false
	var base string
	if installPackage {
		if r.explicit != "" && r.python != owned {
			fmt.Fprintln(out, "Repair the explicit REDE_PYTHON environment or unset it and rerun rede install.")
			return nil
		}
		// The selected external Python may only provide a diagnostic fallback.
		private := embed.CheckLocal(owned, r.model, r.cache)
		check := *r
		check.Prefix = private.Prefix
		if err := check.canProvisionVenv(true); err != nil {
			fmt.Fprintln(out, err)
			return nil
		}
		_, markerErr := os.Lstat(filepath.Join(r.venv, ".rede-creating"))
		create = private.Version == "" || markerErr == nil
		if create {
			var err error
			base, err = exec.LookPath("python3.15")
			if err != nil {
				fmt.Fprintln(out, "Install Python 3.15 on PATH, then rerun rede install.")
				return nil
			}
			fmt.Fprintln(out, "Create Python 3.15 environment at", r.venv)
		}
		fmt.Fprintln(out, "Install", embedPackage, "in", r.venv)
	} else if r.Missing == "" {
		return nil
	}
	if r.Missing != "" || installPackage && r.Snapshot == "" {
		fmt.Fprintln(out, "Fetch any missing files for", r.model, "into", r.cache)
	}
	answer, err := installAnswer(reader, out, "Set up missing embedding prerequisites? [y/N] ")
	if err != nil || !strings.EqualFold(answer, "yes") && !strings.EqualFold(answer, "y") {
		return err
	}
	if create {
		if err := os.MkdirAll(filepath.Dir(r.venv), 0700); err != nil {
			return err
		}
		if err := os.Mkdir(r.venv, 0700); err == nil {
			if err := os.WriteFile(filepath.Join(r.venv, ".rede-creating"), []byte("incomplete venv\n"), 0600); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrExist) {
			return err
		} else {
			marker, err := os.ReadFile(filepath.Join(r.venv, ".rede-creating"))
			if err != nil || string(marker) != "incomplete venv\n" {
				return errors.New("environment changed during setup; rerun rede install")
			}
		}
		if err := runSetup(out, r.cache, base, "-I", "-m", "venv", r.venv); err != nil {
			return err
		}
	}
	if installPackage {
		r.python = owned
		private := embed.CheckLocal(owned, r.model, r.cache)
		r.Prefix = private.Prefix
		if err := r.canProvisionVenv(false); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(r.venv, ".rede-creating")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := runSetup(out, r.cache, owned, "-I", "-m", "pip", "--isolated", "install", embedPackage); err != nil {
			return err
		}
		r.Check = embed.CheckLocal(owned, r.model, r.cache)
	}
	if r.Package != "" && r.Missing != "" {
		revision := ""
		if r.Snapshot != "" {
			revision = filepath.Base(r.Snapshot)
		}
		if err := runSetup(out, r.cache, r.python, "-I", "-B", "-c", embed.FetchScript, r.model, revision); err != nil {
			return err
		}
		r.Check = embed.CheckLocal(r.python, r.model, r.cache)
	}
	if r.Dimensions == 0 {
		r.report(out)
		return errors.New("offline check failed after setup; run rede doc for details")
	}
	return nil
}
