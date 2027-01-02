// Package watch builds compass, recue's in-memory index of the user's direction, from one run's inputs, and
// replays past ACs from the same inputs against it to show whether the right earlier goal reaches the judge.
package watch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ChoiceFile is the file in the state folder that says whether observation is on.
const ChoiceFile = "observation.json"

// Scope is the saved choice: whether recue observes every interactive session on the Mac. Each session source
// is a Git work tree, or the folder itself outside Git, named by its absolute path.
type Scope struct {
	On                            bool `json:"on"`
	stamps                        map[string]string
	lineFolder, lineRepo, lineKey string
	resolved                      map[string]string
	common                        map[string]string
}

// LoadScope reads the saved choice in the state folder dir. A missing file means off. A file that cannot be read
// or parsed gives an error, and observation stays off.
func LoadScope(dir string) (Scope, error) {
	p := filepath.Join(dir, ChoiceFile)
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return Scope{}, nil
	}
	if err != nil {
		return Scope{}, fmt.Errorf("cannot read %s (%v); run recue install to choose on or off", p, err)
	}
	on, ok := parseChoice(b)
	if !ok {
		return Scope{}, fmt.Errorf("%s is not valid; run recue install to choose on or off", p)
	}
	return NewScope(on), nil
}

// parseChoice reads exactly one JSON object that holds one key, "on", with a boolean value, and nothing after it.
func parseChoice(b []byte) (on, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	want := func(check func(json.Token) bool) bool {
		t, err := dec.Token()
		return err == nil && check(t)
	}
	ok = want(func(t json.Token) bool { return t == json.Delim('{') }) &&
		want(func(t json.Token) bool { return t == "on" }) &&
		want(func(t json.Token) bool { v, isBool := t.(bool); on = v; return isBool }) &&
		want(func(t json.Token) bool { return t == json.Delim('}') })
	if _, err := dec.Token(); !ok || err != io.EOF {
		return false, false
	}
	return on, true
}

// NewScope returns the choice on or off, ready to name sources.
func NewScope(on bool) Scope {
	return Scope{On: on, resolved: map[string]string{}, common: map[string]string{}}
}

// Allows reports whether repo names a session source: an absolute, clean path.
func (s Scope) Allows(repo string) bool {
	return filepath.IsAbs(repo) && filepath.Clean(repo) == repo
}

// RepoOf names the source of a session folder: its Git work tree, or the folder itself outside Git.
func (s Scope) RepoOf(path string) string {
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
func (s Scope) withLine(id, cwd string, line []byte) Scope {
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
