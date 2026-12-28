package watch

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/queone/rede/internal/gather"
)

var ideaLine = regexp.MustCompile(`^- (IE[0-9]+):`)

// parseIdeas returns each plan.md idea's ID and its wording, on one line.
func parseIdeas(text string) map[string]string {
	out := map[string]string{}
	id := ""
	var parts []string
	flush := func() {
		if id != "" {
			out[id] = strings.Join(strings.Fields(strings.Join(parts, " ")), " ")
		}
		id, parts = "", nil
	}
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if m := ideaLine.FindStringSubmatch(line); m != nil {
			flush()
			id, parts = m[1], []string{line}
			continue
		}
		if id != "" && strings.HasPrefix(line, "  ") {
			parts = append(parts, line)
			continue
		}
		if id != "" && strings.TrimSpace(line) != "" {
			flush()
		}
	}
	flush()
	return out
}

// planRevision is plan.md's ideas at one time.
type planRevision struct {
	Time  time.Time
	Ideas map[string]string
}

// planRevisions returns plan.md's revisions in dir, oldest first: each commit that changed it, then the
// working tree's, dated now. A listed source that is missing, a plan.md that exists but cannot be read, in a
// commit or in the working tree, or a history that Git cannot read, is an error, so no idea is taken as
// withdrawn. Only a folder with no .git entry in it or above it has no history.
func planRevisions(dir string, now time.Time) ([]planRevision, error) {
	if info, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("the listed source cannot be read: %w", err)
	} else if !info.IsDir() {
		return nil, errors.New("the listed source is not a folder")
	}
	// A linked source is judged by where it really is, so a .git entry above its target counts.
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("the listed source cannot be read: %w", err)
	}
	git := func(args ...string) ([]byte, error) {
		cmd := gather.Git(append([]string{"-C", dir}, args...)...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return out, fmt.Errorf("git %s: %v %s", args[0], err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
	var revs []planRevision
	switch out, err := git("rev-parse", "--is-inside-work-tree"); {
	case !inRepository(real):
		// No .git entry in dir or above it, so its working tree is its only revision.
	case err != nil:
		return nil, err
	case strings.TrimSpace(string(out)) != "true":
		return nil, fmt.Errorf("git rev-parse: %s is not in a work tree", dir)
	default:
		log, err := git("log", "--reverse", "--format=%H %cI", "--", "plan.md")
		if err != nil {
			// A newly initialized work tree has no commit history yet.
			ref, refErr := git("symbolic-ref", "-q", "HEAD")
			if refErr != nil {
				return nil, err
			}
			exists := gather.Git("-C", dir, "show-ref", "--exists", strings.TrimSpace(string(ref))).Run()
			var exit *exec.ExitError
			if !errors.As(exists, &exit) || exit.ExitCode() != 2 {
				return nil, err
			}
			log = nil
		}
		for line := range strings.SplitSeq(strings.TrimSpace(string(log)), "\n") {
			if line == "" {
				continue
			}
			h, when, _ := strings.Cut(line, " ")
			t, err := time.Parse(time.RFC3339, when)
			if err != nil {
				return nil, fmt.Errorf("git log gave a bad date for %s: %q", h, when)
			}
			// Paths are relative to dir, which may be a folder inside a larger repository. A commit that
			// deletes plan.md holds no ideas.
			tree, err := git("ls-tree", h, "--", "plan.md")
			if err != nil {
				return nil, err
			}
			var text []byte
			if len(bytes.TrimSpace(tree)) > 0 {
				if text, err = git("show", h+":./plan.md"); err != nil {
					return nil, err
				}
			}
			revs = append(revs, planRevision{Time: t, Ideas: parseIdeas(string(text))})
		}
	}
	// A missing plan.md, or one that is not a regular file inside dir, holds no ideas.
	work, err := readInside(dir, "plan.md")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	revs = append(revs, planRevision{Time: now, Ideas: parseIdeas(string(work))})
	return revs, nil
}

// inRepository reports whether dir or a folder above it holds a .git entry, so Git must read its history.
func inRepository(dir string) bool {
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return true
		}
		if filepath.Dir(d) == d {
			return false
		}
	}
}

// PlanEntries returns the plan.md entries of source repo under root: each wording and withdrawal, dated.
func PlanEntries(root, repo string, now time.Time) ([]Entry, error) {
	dir := root
	if repo != "." {
		dir = filepath.Join(root, repo)
	}
	revs, err := planRevisions(dir, now)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, "plan.md"), err)
	}
	return ideaEntries(repo, revs), nil
}

// readInside reads dir's file rel when it is a regular file inside dir, so a link out of the repository is
// never read.
func readInside(dir, rel string) ([]byte, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(filepath.Join(dir, rel))
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(real, root+string(filepath.Separator)) {
		return nil, os.ErrNotExist
	}
	if info, err := os.Lstat(real); err != nil || !info.Mode().IsRegular() {
		return nil, os.ErrNotExist
	}
	return os.ReadFile(real)
}

// ideaEntries returns repo's idea entries over revs: each new wording, and a withdrawal for an idea a revision
// no longer holds. A wording that returns keeps its own date.
func ideaEntries(repo string, revs []planRevision) []Entry {
	type last struct {
		kind, hash string
		time       time.Time
	}
	latest := map[string]last{}
	var out []Entry
	for _, r := range revs {
		ids := make([]string, 0, len(r.Ideas))
		for id := range r.Ideas {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			text := r.Ideas[id]
			h := textHash(text)
			if l, ok := latest[id]; ok && l.kind == KindIdea && l.hash == h {
				continue
			}
			for i, c := range Chunks(text) {
				e := Entry{ID: entryID(KindIdea, repo, id, h, r.Time.UTC().Format(time.RFC3339Nano),
					string(rune('a'+i))), Kind: KindIdea, Repo: repo, Idea: id, Time: r.Time,
					Text: c, Hash: h}
				if i == 0 {
					e.Full = text
				}
				out = append(out, e)
			}
			latest[id] = last{KindIdea, h, r.Time}
		}
		gone := []string{}
		for id, l := range latest {
			if _, ok := r.Ideas[id]; !ok && l.kind == KindIdea {
				gone = append(gone, id)
			}
		}
		sort.Strings(gone)
		for _, id := range gone {
			out = append(out, Entry{ID: entryID(KindWithdrawal, repo, id, r.Time.UTC().Format(time.RFC3339Nano)),
				Kind: KindWithdrawal, Repo: repo, Idea: id, Time: r.Time,
				Text: id + " was removed from plan.md", Hash: textHash("")})
			latest[id] = last{KindWithdrawal, "", r.Time}
		}
	}
	return out
}
