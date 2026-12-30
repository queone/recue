package embed

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// stagePrefix marks a folder that setup writes before it publishes; nothing loads from one.
const stagePrefix = ".recue-stage-"

// stageMarker is the file that marks a folder as a stage this code made; cleanup removes no other folder.
const stageMarker = "recue-stage"

// Fetch downloads the library, the model or both into hidden stages and checks every file. Only after
// every requested part passes does it publish each by one rename, so a failed setup publishes nothing.
func (p Pins) Fetch(ctx context.Context, data string, library, model bool) error {
	if err := os.MkdirAll(data, 0700); err != nil {
		return err
	}
	removeOldStages(data)
	type part struct{ stage, dest string }
	var parts []part
	defer func() {
		for _, pt := range parts {
			os.RemoveAll(pt.stage)
		}
	}()
	newStage := func(dest string) (string, error) {
		stage, err := os.MkdirTemp(data, stagePrefix+"*")
		if err != nil {
			return "", err
		}
		parts = append(parts, part{stage, dest})
		if err := os.WriteFile(filepath.Join(stage, stageMarker), nil, 0600); err != nil {
			return "", err
		}
		return stage, os.Mkdir(filepath.Join(stage, "out"), 0700)
	}
	if library {
		stage, err := newStage(p.LibraryPath(data))
		if err != nil {
			return err
		}
		if err := p.stageLibrary(ctx, stage); err != nil {
			return err
		}
	}
	if model {
		stage, err := newStage(filepath.Dir(p.ModelPath(data)))
		if err != nil {
			return err
		}
		out := filepath.Join(stage, "out", p.ModelFile)
		if err := download(ctx, p.ModelURL, p.ModelSize, p.ModelSHA256, out); err != nil {
			return err
		}
	}
	var published []string
	for _, pt := range parts {
		if err := os.Rename(filepath.Join(pt.stage, "out"), pt.dest); err != nil {
			// Take back what this setup published, so a failed setup publishes nothing.
			for _, dest := range published {
				os.RemoveAll(dest)
			}
			return fmt.Errorf("publish %s: %w; check that folder and rerun recue install", pt.dest, err)
		}
		published = append(published, pt.dest)
	}
	return nil
}

func (p Pins) stageLibrary(ctx context.Context, stage string) error {
	archive := filepath.Join(stage, "archive.tar.gz")
	if err := download(ctx, p.ArchiveURL, p.ArchiveSize, p.ArchiveSHA256, archive); err != nil {
		return err
	}
	return p.extract(archive, filepath.Join(stage, "out"))
}

// removeOldStages removes stages that an interrupted setup left over an hour ago. It removes only a folder
// that holds this code's marker, so a folder the user made is never touched.
func removeOldStages(data string) {
	old, err := filepath.Glob(filepath.Join(data, stagePrefix+"*"))
	if err != nil {
		return
	}
	for _, dir := range old {
		st, err := os.Lstat(dir)
		if err != nil || !st.IsDir() || time.Since(st.ModTime()) <= time.Hour {
			continue
		}
		if m, err := os.Lstat(filepath.Join(dir, stageMarker)); err == nil && m.Mode().IsRegular() {
			os.RemoveAll(dir)
		}
	}
}

// download writes url's body to path. It fails unless the body is exactly size bytes with the given SHA-256.
func download(ctx context.Context, url string, size int64, sum, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: %s", url, resp.Status)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	h := sha256.New()
	// One byte past the pinned size shows a longer body.
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, size+1))
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	if n != size {
		return fmt.Errorf("download %s: got %d bytes, want %d", url, n, size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return fmt.Errorf("download %s: SHA-256 %s, want %s", url, got, sum)
	}
	return nil
}

// extract writes each pinned library file from the archive into dir, skipping every other entry. It fails
// when a pinned entry is missing, repeated, not a regular file, or differs from its pin.
func (p Pins) extract(archive, dir string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("read archive: %w", err)
	}
	want := map[string]LibFile{}
	for _, l := range p.Libraries {
		want[p.Archive+"/"+l.Entry] = l
	}
	done := map[string]bool{}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		l, ok := want[strings.TrimPrefix(hdr.Name, "./")]
		if !ok {
			continue
		}
		if done[l.Entry] {
			return fmt.Errorf("archive repeats %s", l.Entry)
		}
		done[l.Entry] = true
		if hdr.Typeflag != tar.TypeReg {
			return fmt.Errorf("archive entry %s is not a regular file", l.Entry)
		}
		if err := writeChecked(tr, filepath.Join(dir, l.Name), l); err != nil {
			return err
		}
	}
	for _, l := range p.Libraries {
		if !done[l.Entry] {
			return fmt.Errorf("archive lacks %s", l.Entry)
		}
	}
	return nil
}

func writeChecked(r io.Reader, path string, l LibFile) error {
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(r, l.Size+1))
	if e := out.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if n != l.Size || hex.EncodeToString(h.Sum(nil)) != l.SHA256 {
		return fmt.Errorf("archive entry %s differs from its pin", l.Entry)
	}
	return nil
}

// verifyFile checks that path is a regular file with the pinned size and SHA-256.
func verifyFile(path string, size int64, sum string) error {
	if err := sized(path, size); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != sum {
		return fmt.Errorf("%s differs from its pinned SHA-256", path)
	}
	return nil
}
