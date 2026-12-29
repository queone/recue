package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/queone/rede/internal/embed"
)

func readInstallProfile(home string) (string, map[string]string, error) {
	path := filepath.Join(embed.DataDir(home), "install.json")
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
	data, venv string
	supported  bool
}

func inspectRuntime(home string) localRuntime {
	data := embed.DataDir(home)
	return localRuntime{Check: embed.CheckLocal(data), data: data, venv: filepath.Join(data, "venv"),
		supported: runtime.GOOS == "darwin" && runtime.GOARCH == "arm64"}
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
	part := func(name, path, broken string, isMissing bool, okDetail string) {
		switch {
		case isMissing:
			row(name, "FAIL", path+" is missing; run rede install")
		case broken != "" && path == "":
			row(name, "FAIL", broken)
		case broken != "":
			row(name, "FAIL", broken+"; remove "+path+" and run rede install")
		default:
			row(name, "ok", okDetail)
		}
	}
	part("library", r.Library, r.LibraryError, r.LibraryMissing, r.Library+" (llama.cpp "+r.Pins.Build+")")
	modelDir := ""
	if r.Model != "" {
		modelDir = filepath.Dir(r.Model)
	}
	part("model", modelDir, r.ModelError, r.ModelMissing, r.Model+" ("+r.Pins.Info.Model+")")
	switch {
	case r.Dimensions > 0:
		row("offline embedding", "ok", fmt.Sprintf("%d dimensions on Metal %s", r.Dimensions, r.Device))
	case r.ProbeError != "":
		row("offline embedding", "FAIL", r.ProbeError+"; check the Metal GPU, then rerun rede doc")
	default:
		row("offline embedding", "skip", "requires the library and model")
	}
	w.Flush()
}

func doctor(out io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	_, _, profileErr := readInstallProfile(home)
	r := inspectRuntime(home)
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

func megabytes(n int64) string { return fmt.Sprintf("%.1f MB", float64(n)/1e6) }

// setup asks once, then downloads each missing pinned part. A part that is present but differs from its
// pin needs the user to remove it first.
func (r *localRuntime) setup(reader *bufio.Reader, out io.Writer) error {
	if !r.supported || r.Dimensions > 0 || !r.LibraryMissing && !r.ModelMissing {
		return nil
	}
	if r.LibraryMissing {
		fmt.Fprintf(out, "Download llama.cpp %s for macOS (%s) and keep its libraries in %s\n", r.Pins.Build,
			megabytes(r.Pins.ArchiveSize), r.Library)
	}
	if r.ModelMissing {
		fmt.Fprintf(out, "Download %s (%s) into %s\n", r.Pins.Info.Model, megabytes(r.Pins.ModelSize),
			filepath.Dir(r.Model))
	}
	answer, err := installAnswer(reader, out, "Set up missing embedding prerequisites? [y/N] ")
	if err != nil || !strings.EqualFold(answer, "yes") && !strings.EqualFold(answer, "y") {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := r.Pins.Fetch(ctx, r.data, r.LibraryMissing, r.ModelMissing); err != nil {
		return err
	}
	r.Check = embed.CheckLocal(r.data)
	if r.Dimensions == 0 {
		r.report(out)
		return errors.New("offline check failed after setup; run rede doc for details")
	}
	return nil
}
