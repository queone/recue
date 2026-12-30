package watch

import (
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/queone/recue/internal/embed"
)

// DefaultMatchMin is the score threshold when $RECUE_MATCH_MIN is unset.
const DefaultMatchMin = 0.80

// TopN is the most entries a version sends to the judge.
const TopN = 5

// MatchMin returns the score threshold: $RECUE_MATCH_MIN, else DefaultMatchMin.
func MatchMin() float32 {
	if f, err := strconv.ParseFloat(os.Getenv("RECUE_MATCH_MIN"), 32); err == nil && f > 0 {
		return float32(f)
	}
	return DefaultMatchMin
}

// Version is one AC version: its text when the write that made it succeeded.
type Version struct {
	SourceRecord string      `json:",omitempty"`
	Order        uint64      `json:",omitempty"` // transcript order among writes sharing a timestamp
	ToolID       string      `json:",omitempty"`
	Model        embed.Info  `json:",omitzero"`
	Vectors      [][]float32 `json:",omitempty"`
	AC           string      // the AC's path under the root
	Repo         string
	Session      string
	Writer       string    // the source of the session that wrote it
	Time         time.Time // the time of the write that made it
	Text         string
	Rebuilt      bool // false when recue could not rebuild the text
	Native       bool `json:",omitempty"` // Codex hook evidence independent of a transcript
}

// Scored is one entry and its score against a version.
type Scored struct {
	Entry *Entry
	Score float32
}

// Match returns the entries at or above min that were known before v was written, best first, one for each
// goal, at most TopN goals:
// leaving out v's own session, v's own repository's plan ideas, any entry whose source the scope no longer
// allows, and any idea wording not in force at v's time. vecs are the vectors of v's chunks and their windows;
// an entry's score is its best over every pair of windows.
func Match(entries []Entry, scope Scope, v Version, vecs [][]float32, min float32) []Scored {
	inForce := wordingsInForce(entries, v.Time)
	var out []Scored
	for i := range entries {
		e := &entries[i]
		if !scope.Allows(e.Repo) || !e.Time.Before(v.Time) || e.Kind == KindWithdrawal {
			continue
		}
		switch e.Kind {
		case KindMessage:
			if e.Session == v.Session {
				continue
			}
		case KindIdea:
			if scope.sameRepository(e.Repo, v.Repo) || !inForce[ideaKey{e.Repo, e.Idea, e.Time, e.Hash}] {
				continue
			}
		}
		var best float32 = -1
		for _, c := range vecs {
			for _, g := range e.Vecs {
				if s := embed.Cosine(c, g); s > best {
					best = s
				}
			}
		}
		if best >= min {
			out = append(out, Scored{Entry: e, Score: best})
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Score > out[b].Score })
	// A goal's best chunk stands for it, so one long message cannot fill every place.
	seen := map[string]bool{}
	kept := out[:0]
	for _, sc := range out {
		if g := sc.Entry.Goal(); !seen[g] {
			seen[g] = true
			kept = append(kept, sc)
		}
	}
	out = kept
	if len(out) > TopN {
		out = out[:TopN]
	}
	return out
}

type ideaKey struct {
	repo, idea string
	time       time.Time
	hash       string
}

// wordingsInForce returns, for each idea, the key of its wording in force at t: its latest revision before t,
// unless that revision is a withdrawal. Of two revisions with the same time, the later in the index wins, since
// entries are added in the order of their revisions.
func wordingsInForce(entries []Entry, t time.Time) map[ideaKey]bool {
	type rev struct {
		kind, hash string
		time       time.Time
	}
	latest := map[[2]string]rev{}
	for _, e := range entries {
		if (e.Kind != KindIdea && e.Kind != KindWithdrawal) || !e.Time.Before(t) {
			continue
		}
		k := [2]string{e.Repo, e.Idea}
		if l, ok := latest[k]; !ok || !e.Time.Before(l.time) {
			latest[k] = rev{e.Kind, e.Hash, e.Time}
		}
	}
	out := map[ideaKey]bool{}
	for k, l := range latest {
		if l.kind == KindIdea {
			out[ideaKey{k[0], k[1], l.time, l.hash}] = true
		}
	}
	return out
}
