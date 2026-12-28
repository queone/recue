// Package watch builds compass, rede's in-memory index of the user's direction, from one run's inputs, and
// replays past ACs from the same inputs against it to show whether the right earlier goal reaches the judge.
package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ScopeFile is the file in the state folder that lists the sources rede may read.
const ScopeFile = "watch-scope.json"

// Scope lists, by folder name under the root, the sources whose sessions and plan ideas may enter compass and
// reach the judge. "." is the root itself.
type Scope struct {
	Sources []string `json:"sources"`
}

// ErrNoScope means the state folder has no scope file.
var ErrNoScope = errors.New("no " + ScopeFile)

// LoadScope reads the scope file in the state folder dir.
func LoadScope(dir string) (Scope, error) {
	p := filepath.Join(dir, ScopeFile)
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return Scope{}, fmt.Errorf("%w: write %s with the folders under the root whose sessions rede may read, "+
			`such as {"sources": [".", "myrepo"]}`, ErrNoScope, p)
	}
	if err != nil {
		return Scope{}, fmt.Errorf("cannot read %s: %w", p, err)
	}
	var s Scope
	if err := json.Unmarshal(b, &s); err != nil {
		return Scope{}, fmt.Errorf("%s is not valid: %w", p, err)
	}
	if s.Sources == nil {
		return Scope{}, fmt.Errorf("%s requires a sources array", p)
	}
	for _, src := range s.Sources {
		if src != "." && (src == "" || strings.ContainsRune(src, '/') || src == "..") {
			return Scope{}, fmt.Errorf("%s: %q is not a folder name directly under the root", p, src)
		}
	}
	return s, nil
}

// Allows reports whether repo, a folder name under the root or ".", is a source.
func (s Scope) Allows(repo string) bool { return repo != "" && slices.Contains(s.Sources, repo) }

// RepoOf returns the folder directly under root that holds path, "." for root itself, or "" when path is
// outside root.
func RepoOf(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return ""
	}
	if rel == "." {
		return "."
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	return first
}
