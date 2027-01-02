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
)

var ideaLine = regexp.MustCompile(`^- (IE[0-9]+):`)

// parseIdeas returns each backlog idea's ID and its wording, on one line.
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

// ideaFile names dir's backlog file: backlog.md when its entry exists, else plan.md, the name gavel used
// before it renamed the file. An entry that cannot be checked is an error, with backlog.md named, so plan.md
// is never read in its place.
func ideaFile(dir string) (string, error) {
	_, err := os.Lstat(filepath.Join(dir, "backlog.md"))
	switch {
	case err == nil:
		return "backlog.md", nil
	case errors.Is(err, fs.ErrNotExist):
		return "plan.md", nil
	}
	return "backlog.md", err
}

// readBacklog reads dir's backlog file with read, which takes the file's name, and returns that name. After
// plan.md is read, the choice is made again, so a rename to backlog.md that lands between the two steps reads
// the new file and withdraws nothing, even when a new plan.md appears meanwhile.
func readBacklog(dir string, read func(name string) ([]byte, error)) (string, []byte, error) {
	name, err := ideaFile(dir)
	if err != nil {
		return name, nil, err
	}
	b, err := read(name)
	if name == "plan.md" {
		switch again, e := ideaFile(dir); {
		case e != nil:
			return again, nil, e
		case again == "backlog.md":
			name = again
			b, err = read(name)
		}
	}
	return name, b, err
}

// fileError is a failure to read one backlog file, in a commit or in the working tree; its message names it.
type fileError struct {
	path string
	err  error
}

func (e fileError) Error() string { return e.path + ": " + e.err.Error() }
func (e fileError) Unwrap() error { return e.err }

// regularBlob reports whether a Git tree entry's mode is a regular file's.
func regularBlob(mode string) bool { return mode == "100644" || mode == "100755" }

// backlogRevision is the backlog's ideas at one time.
type backlogRevision struct {
	Time  time.Time
	Ideas map[string]string
}

// backlogRevisions returns the backlog's revisions in dir, oldest first: each commit that changed backlog.md
// or plan.md, then the working tree's, dated now. Each revision reads backlog.md when it has one, else
// plan.md, so history runs across gavel's rename. A plan source that is missing, a backlog file that exists
// but cannot be read, in a commit or in the working tree, or a history that Git cannot read, is an error, so
// no idea is taken as withdrawn. Only a folder with no .git entry in it or above it has no history.
func backlogRevisions(dir string, now time.Time) ([]backlogRevision, error) {
	if info, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("the plan source cannot be read: %w", err)
	} else if !info.IsDir() {
		return nil, errors.New("the plan source is not a folder")
	}
	// A linked source is judged by where it really is, so a .git entry above its target counts.
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("the plan source cannot be read: %w", err)
	}
	git := func(args ...string) ([]byte, error) {
		cmd := Git(append([]string{"-C", dir}, args...)...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return out, fmt.Errorf("git %s: %v %s", args[0], err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
	var revs []backlogRevision
	switch out, err := git("rev-parse", "--is-inside-work-tree"); {
	case !inRepository(real):
		// No .git entry in dir or above it, so its working tree is its only revision.
	case err != nil:
		return nil, err
	case strings.TrimSpace(string(out)) != "true":
		return nil, fmt.Errorf("git rev-parse: %s is not in a work tree", dir)
	default:
		log, err := git("log", "--reverse", "--format=%H %cI", "--", "backlog.md", "plan.md")
		if err != nil {
			// A newly initialized work tree has no commit history yet.
			ref, refErr := git("symbolic-ref", "-q", "HEAD")
			if refErr != nil {
				return nil, err
			}
			exists := Git("-C", dir, "show-ref", "--exists", strings.TrimSpace(string(ref))).Run()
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
			// Paths are relative to dir, which may be a folder inside a larger repository. A commit with
			// neither file holds no ideas, and so does one whose chosen entry is not a regular file.
			tree, err := git("ls-tree", "-z", h, "--", "backlog.md", "plan.md")
			if err != nil {
				return nil, err
			}
			modes := map[string]string{}
			for item := range strings.SplitSeq(string(tree), "\x00") {
				if meta, path, ok := strings.Cut(item, "\t"); ok {
					if f := strings.Fields(meta); len(f) > 0 {
						modes[path] = f[0]
					}
				}
			}
			var text []byte
			for _, name := range []string{"backlog.md", "plan.md"} {
				if mode, ok := modes[name]; ok {
					if regularBlob(mode) {
						if text, err = git("show", h+":./"+name); err != nil {
							return nil, fileError{filepath.Join(dir, name) + " in commit " + h, err}
						}
					}
					break
				}
			}
			revs = append(revs, backlogRevision{Time: t, Ideas: parseIdeas(string(text))})
		}
	}
	// A missing backlog file, or one that is not a regular file inside dir, holds no ideas. An unusable
	// backlog.md never falls back to plan.md.
	name, work, err := readBacklog(dir, func(name string) ([]byte, error) { return readInside(dir, name) })
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fileError{filepath.Join(dir, name), err}
	}
	revs = append(revs, backlogRevision{Time: now, Ideas: parseIdeas(string(work))})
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

// BacklogEntries returns the backlog entries of the source repo, an absolute path: each wording and
// withdrawal, dated. An error names the file that failed to read, or else the working tree's backlog file.
func BacklogEntries(repo string, now time.Time) ([]Entry, error) {
	dir := repo
	revs, err := backlogRevisions(dir, now)
	if _, named := errors.AsType[fileError](err); named {
		return nil, err
	} else if err != nil {
		name, _ := ideaFile(dir)
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, name), err)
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
func ideaEntries(repo string, revs []backlogRevision) []Entry {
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
				Text: id + " was removed from the backlog", Hash: textHash("")})
			latest[id] = last{KindWithdrawal, "", r.Time}
		}
	}
	return out
}
