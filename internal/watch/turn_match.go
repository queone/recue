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

// givenStatuses are the statuses of a finding whose note was sent, or may have been: being sent, delivered, or
// sent with an unknown result. A late or closed note never reached the user, and a ready one never will once the
// session's next turn ends, since the user has typed.
var givenStatuses = []string{"sending", "delivered", "unconfirmed"}

// goalKey names a goal in its exact wording.
func goalKey(origin, wording string) string { return origin + "\x00" + wording }

// givenGoals gives the goals that a finding for session cites while its note was sent, or may have been.
func (d LiveData) givenGoals(session string) map[string]bool {
	given := map[string]bool{}
	for _, n := range d.Notices {
		if n.Session == session && n.Origin != "" && slices.Contains(givenStatuses, n.TurnStatus) {
			given[goalKey(n.Origin, n.Wording)] = true
		}
	}
	return given
}

// AnyGiven reports whether a finding for session cites the goal of any match.
func (d LiveData) AnyGiven(session string, matches []Scored) bool {
	given := d.givenGoals(session)
	for _, m := range matches {
		if given[goalKey(m.Entry.Goal(), m.Entry.Hash)] {
			return true
		}
	}
	return false
}

// TurnMatches uses the completed conversation for trail and, at a plan stop,
// the plan for compass and effective plan-file wordings. Rank the union once.
// Each goal already given to the turn's session is left out before ranking; left reports whether one was.
func (d LiveData) TurnMatches(turn Version, plan *Version, scope Scope, emb embed.Embedder) (matches []Scored, left bool, err error) {
	type ranked struct {
		Scored
		exact bool
	}
	var results []ranked
	given := d.givenGoals(turn.Session)
	tree, err := os.OpenRoot("/")
	if err != nil {
		return nil, false, err
	}
	defer tree.Close()
	paths := map[string]bool{}
	validPath := func(p string) bool {
		if filepath.IsAbs(p) {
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
			if given[goalKey(e.Goal(), e.Hash)] {
				left = true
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
		return nil, false, err
	}
	if plan != nil {
		if err := query(*plan, append(slices.Clone(d.Compass), ideas...)); err != nil {
			return nil, false, err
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
	return out, left, nil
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
