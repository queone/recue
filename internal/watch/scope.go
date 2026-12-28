// Package watch builds compass, rede's in-memory index of the user's direction, from one run's inputs, and
// replays past ACs from the same inputs against it to show whether the right earlier goal reaches the judge.
package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/queone/rede/internal/gather"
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
	Sources  []string `json:"sources"`
	AllRoot  string   `json:"allRoot,omitempty"`
	Root     string   `json:"root,omitempty"`
	resolved map[string]string
}

// ErrNoScope means the state folder has no scope file.
var ErrScopeRoot = errors.New("scope bound to a different root")

var ErrNoScope = errors.New("no " + ScopeFile)

// LoadScope reads the scope file in the state folder dir.
func LoadScope(dir, root string) (Scope, error) {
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
	if s.Root != "" && (s.Root != root || s.AllRoot != "") {
		return Scope{}, fmt.Errorf("%s: folder grant does not match this root: %w", p, ErrScopeRoot)
	}
	if s.AllRoot != "" {
		if s.Sources != nil || !filepath.IsAbs(s.AllRoot) || root != s.AllRoot {
			return Scope{}, fmt.Errorf("%s: directory grant does not match this root or also lists sources: %w", p, ErrScopeRoot)
		}
		s.resolved = make(map[string]string)
		return s, nil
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
func (s Scope) Allows(repo string) bool {
	if s.AllRoot == "" {
		return repo != "" && slices.Contains(s.Sources, repo)
	}
	return filepath.IsLocal(repo) && s.RepoOf(s.AllRoot, filepath.Join(s.AllRoot, repo)) == repo
}

// RepoOf identifies the session source using this grant's folder or work-tree rule.
func (s Scope) RepoOf(root, path string) string {
	if s.AllRoot == "" {
		return RepoOf(root, path)
	}
	if root != s.AllRoot || !filepath.IsAbs(path) {
		return ""
	}
	if repo, ok := s.resolved[path]; ok {
		return repo
	}
	repo := worktreeSource(root, path)
	if s.resolved != nil {
		s.resolved[path] = repo
	}
	return repo
}

func worktreeSource(root, path string) string {
	real, err := filepath.EvalSymlinks(path)
	if err != nil || RepoOf(root, real) == "" {
		return ""
	}
	out, err := gather.Git("-C", real, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return ""
	}
	top := strings.TrimSuffix(string(out), "\n")
	if marker, e := os.Lstat(filepath.Join(top, ".git")); e != nil || !(marker.IsDir() || marker.Mode().IsRegular()) {
		return ""
	}
	if RepoOf(root, top) == "" {
		return ""
	}
	rel, err := filepath.Rel(root, top)
	if err != nil {
		return ""
	}
	return rel
}

// Discover lists current work trees for a full index pass. Hooks resolve only their own directory.
func (s Scope) Discover() (Scope, error) {
	if s.AllRoot == "" {
		return s, nil
	}
	s.Sources = nil
	err := filepath.WalkDir(s.AllRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() != ".git" {
			return nil
		}
		if d.IsDir() || d.Type().IsRegular() {
			dir := filepath.Dir(path)
			rel, e := filepath.Rel(s.AllRoot, dir)
			if e == nil && s.Allows(rel) {
				s.Sources = append(s.Sources, rel)
			}
		}
		if d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	return s, err
}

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
