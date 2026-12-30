// Package watch builds compass, recue's in-memory index of the user's direction, from one run's inputs, and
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

// ScopeFile is the file in the state folder that lists the sources recue may read.
const ScopeFile = "watch-scope.json"

// Scope lists, by folder name under the root, the sources whose sessions and plan ideas may enter compass and
// reach the judge. "." is the root itself.
type Scope struct {
	stamps                        map[string]string
	lineFolder, lineRepo, lineKey string
	Sources                       []string `json:"sources"`
	AllRoot                       string   `json:"allRoot,omitempty"`
	Root                          string   `json:"root,omitempty"`
	base                          string
	resolved                      map[string]string
	common                        map[string]string
}

// ErrNoScope means the state folder has no scope file.
var ErrScopeRoot = errors.New("scope bound to a different root")

var ErrNoScope = errors.New("no " + ScopeFile)

// LoadScope reads the scope file in the state folder dir.
func LoadScope(dir, root string) (Scope, error) {
	p := filepath.Join(dir, ScopeFile)
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return Scope{}, fmt.Errorf("%w: write %s with the folders under the root whose sessions recue may read, "+
			`such as {"sources": [".", "myrepo"]}`, ErrNoScope, p)
	}
	if err != nil {
		return Scope{}, fmt.Errorf("cannot read %s: %w", p, err)
	}
	var s Scope
	if err := json.Unmarshal(b, &s); err != nil {
		return Scope{}, fmt.Errorf("%s is not valid: %w", p, err)
	}
	s.base = root
	if s.Root != "" && (s.Root != root || s.AllRoot != "") {
		return Scope{}, fmt.Errorf("%s: folder grant does not match this root: %w", p, ErrScopeRoot)
	}
	if s.AllRoot != "" {
		if s.Sources != nil || !filepath.IsAbs(s.AllRoot) || filepath.Clean(s.AllRoot) != s.AllRoot {
			return Scope{}, fmt.Errorf("%s: directory grant does not match this root or also lists sources: %w", p, ErrScopeRoot)
		}
		s.resolved = make(map[string]string)
		s.common = make(map[string]string)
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
	return filepath.IsAbs(repo) && filepath.Clean(repo) == repo
}

// RepoOf identifies the session source using this grant's folder or work-tree rule.
func (s Scope) RepoOf(root, path string) string {
	if s.AllRoot == "" {
		return RepoOf(root, path)
	}
	if !filepath.IsAbs(path) {
		return ""
	}
	if path == s.lineFolder && s.lineRepo != "" {
		return s.lineRepo
	}
	if repo, ok := s.resolved[path]; ok {
		return repo
	}
	repo := sessionSource(path)
	if s.resolved != nil {
		s.resolved[path] = repo
	}
	return repo
}

// withLine pins attribution to this transcript record. A changed record gets a new identity.
func (s Scope) withLine(root, id, cwd string, line []byte) Scope {
	s.lineFolder, s.lineRepo, s.lineKey = "", "", ""
	if s.stamps == nil || !filepath.IsAbs(cwd) {
		return s
	}
	s.lineKey = entryID(id, string(line))
	s.lineFolder, s.lineRepo = cwd, s.stamps[s.lineKey]
	return s
}

// sessionSource keeps the recorded directory when no Git work tree can be identified.
func sessionSource(path string) string {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return filepath.Clean(path)
	}
	out, err := Git("-C", real, "rev-parse", "--show-toplevel").Output()
	if err == nil {
		top := strings.TrimSuffix(string(out), "\n")
		if isWorkTree(top) {
			return top
		}
	}
	return real
}

func isWorkTree(path string) bool {
	marker, err := os.Lstat(filepath.Join(path, ".git"))
	return err == nil && (marker.IsDir() || marker.Mode().IsRegular())
}

// PlanSources returns the work trees identified by eligible records during this index pass.
func (s Scope) PlanSources(observed []string) []string {
	if s.AllRoot == "" {
		return s.Sources
	}
	seen := map[string]bool{}
	var trees []string
	for _, repo := range observed {
		if seen[repo] {
			continue
		}
		seen[repo] = true
		if s.Allows(repo) && isWorkTree(repo) {
			trees = append(trees, repo)
		}
	}
	slices.Sort(trees)
	return trees
}

// sameRepository groups linked work trees for the exclusion of a plan's own ideas.
func (s Scope) sameRepository(left, right string) bool {
	if left == right {
		return true
	}
	if s.AllRoot == "" {
		return false
	}
	common := func(repo string) string {
		if p, ok := s.common[repo]; ok {
			return p
		}
		var p string
		if isWorkTree(repo) {
			out, err := Git("-C", repo, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
			if err == nil {
				p = strings.TrimSuffix(string(out), "\n")
			}
		}
		if s.common != nil {
			s.common[repo] = p
		}
		return p
	}
	a := common(left)
	return a != "" && a == common(right)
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
