package watch

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/queone/recue/internal/embed"
)

var workID = regexp.MustCompile(`(?i)\b(AC|IE)[0-9]+\b`)
var workPath = regexp.MustCompile(`[[:alnum:]_.-]+(?:/[[:alnum:]_.-]+)+`)

// A bare work number belongs to the speaking repository. An immediately
// preceding repository name or a repository-qualified path sets its owner.
func identifiers(text, repo string, repos []string, validPath func(string) bool) map[string]bool {
	ids := map[string]bool{}
	resolve := func(name string) string {
		var found string
		for _, r := range repos {
			if r == name {
				return r
			}
			if filepath.IsAbs(r) && filepath.Base(r) == name {
				if found != "" {
					return ""
				}
				found = r
			}
		}
		return found
	}
	for _, loc := range workID.FindAllStringIndex(text, -1) {
		prefix := strings.TrimRight(text[:loc[0]], " /:#")
		words := strings.Fields(prefix)
		owner := repo
		if len(words) > 0 {
			p := strings.Trim(words[len(words)-1], "`(\"")
			if tree := resolve(p); tree != "" {
				owner = tree
			}
		}
		ids[path.Join(owner, strings.ToUpper(text[loc[0]:loc[1]]))] = true
	}
	for _, p := range workPath.FindAllString(text, -1) {
		p = strings.TrimRight(p, ".")
		first, _, _ := strings.Cut(p, "/")
		if tree := resolve(first); tree != "" {
			p = path.Join(tree, strings.TrimPrefix(p, first+"/"))
		} else {
			p = path.Join(repo, p)
		}
		if validPath(p) {
			ids[p] = true
		}
	}
	return ids
}

// CompletedTurn gives the reply that ended the turn which sig closes: the session's latest final reply by then,
// with sig's words. An older turn that ended with the same words never stands in for it. A reply to no user
// words, such as one to a message from another session, gives nothing, and neither do two replies with the same
// time and words when either one answers no user words.
func (d LiveData) CompletedTurn(sig Signal) *Entry {
	var own time.Time
	unprompted := false
	var best *Entry
	for i := range d.TrailEntries {
		e := &d.TrailEntries[i]
		if e.Kind != KindAgent || !e.Final || e.Session != sig.Hook.ID || e.Time.After(sig.At) || e.Time.Before(own) {
			continue
		}
		if sig.Client == "codex" && (sig.Hook.Turn == "" || sig.Hook.Turn != e.Turn) {
			continue
		}
		if e.Time.After(own) {
			own, best, unprompted = e.Time, nil, false
		}
		if strings.TrimSpace(e.Full) != strings.TrimSpace(sig.Hook.Last) {
			continue
		}
		best, unprompted = e, unprompted || e.Context == ""
	}
	if unprompted {
		return nil
	}
	return best
}

// TurnMatches uses the completed conversation for trail and, at a plan stop,
// the plan for compass and effective plan-file wordings. Rank the union once.
func (d LiveData) TurnMatches(root string, turn Version, plan *Version, scope Scope, emb embed.Embedder) ([]Scored, error) {
	type ranked struct {
		Scored
		exact bool
	}
	var results []ranked
	tree, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer tree.Close()
	paths := map[string]bool{}
	validPath := func(p string) bool {
		if scope.AllRoot != "" && filepath.IsAbs(p) {
			p = strings.TrimPrefix(p, "/")
		}
		if !filepath.IsLocal(p) {
			return false
		}
		if ext := filepath.Ext(p); len(ext) > 1 && ext != filepath.Base(p) {
			return true
		}
		if valid, ok := paths[p]; ok {
			return valid
		}
		_, err := tree.Stat(p)
		paths[p] = err == nil
		return paths[p]
	}
	query := func(v Version, entries []Entry) error {
		windows, err := VersionVectors(d, v, scope, emb)
		if err != nil {
			return err
		}
		ids := identifiers(v.Text+" "+v.AC, v.Repo, d.Sources, validPath)
		active := wordingsInForce(entries, v.Time)
		for i := range entries {
			e := &entries[i]
			if e.Session == v.Session || !e.Time.Before(v.Time) || !scope.Allows(e.Repo) || e.Writer != "" && !scope.Allows(e.Writer) || e.Kind == KindWithdrawal {
				continue
			}
			if e.Kind == KindIdea && (scope.sameRepository(e.Repo, v.Repo) || !active[ideaKey{e.Repo, e.Idea, e.Time, e.Hash}]) {
				continue
			}
			exact := false
			if len(ids) > 0 {
				for id := range identifiers(e.Text+" "+e.Idea, e.Repo, d.Sources, validPath) {
					if ids[id] {
						exact = true
						break
					}
				}
			}
			best := float32(-1)
			for _, a := range windows {
				for _, b := range e.Vecs {
					if score := embed.Cosine(a, b); score > best {
						best = score
					}
				}
			}
			results = append(results, ranked{Scored{e, best}, exact})
		}
		return nil
	}
	var trail, ideas []Entry
	for _, e := range d.TrailEntries {
		if e.Kind == KindIdea || e.Kind == KindWithdrawal {
			ideas = append(ideas, e)
		}
		if plan == nil || e.Kind != KindIdea && e.Kind != KindWithdrawal {
			trail = append(trail, e)
		}
	}
	if err := query(turn, trail); err != nil {
		return nil, err
	}
	if plan != nil {
		if err := query(*plan, append(slices.Clone(d.Compass), ideas...)); err != nil {
			return nil, err
		}
	}
	slices.SortStableFunc(results, func(a, b ranked) int {
		if a.Score > b.Score {
			return -1
		}
		if a.Score < b.Score {
			return 1
		}
		return strings.Compare(a.Entry.ID, b.Entry.ID)
	})
	var out []Scored
	seen := map[string]bool{}
	// Give shared work at most two distinct goals: the newest exact hit and
	// the strongest remaining exact hit. Other goals compete by similarity.
	exactGoals := map[string]bool{}
	var newest *ranked
	for i := range results {
		r := &results[i]
		if r.exact {
			exactGoals[r.Entry.Goal()] = true
			if newest == nil || r.Entry.Time.After(newest.Entry.Time) {
				newest = r
			}
		}
	}
	if newest != nil {
		out = append(out, newest.Scored)
		seen[newest.Entry.Goal()] = true
		for _, r := range results {
			if r.exact && !seen[r.Entry.Goal()] {
				out = append(out, r.Scored)
				seen[r.Entry.Goal()] = true
				break
			}
		}
	}
	for _, r := range results {
		goal := r.Entry.Goal()
		if exactGoals[goal] || seen[goal] {
			continue
		}
		seen[goal] = true
		out = append(out, r.Scored)
		if len(out) == TopN {
			break
		}
	}
	return out, nil
}

func acEntries(versions []Version, since time.Time) []Entry {
	var entries []Entry
	for _, v := range versions {
		if !v.Rebuilt || v.Time.Before(since) {
			continue
		}
		for _, e := range messageEntries(v.Repo, v.Session, v.Text, "", v.Time) {
			e.Kind = KindAC
			e.Idea = v.AC
			e.Writer = v.Writer
			e.ID = entryID(KindAC, e.ID, v.AC)
			entries = append(entries, e)
		}
	}
	return entries
}
