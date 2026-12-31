package watch

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultMaxChunks bounds the chunks one backtest embeds when $RECUE_BACKTEST_MAX_CHUNKS is unset. It is a first
// guess until a real run gives a basis.
const DefaultMaxChunks = 50000

// MaxChunks returns the chunk limit: $RECUE_BACKTEST_MAX_CHUNKS, else DefaultMaxChunks.
func MaxChunks() int {
	if n, err := strconv.Atoi(os.Getenv("RECUE_BACKTEST_MAX_CHUNKS")); err == nil && n > 0 {
		return n
	}
	return DefaultMaxChunks
}

// The kinds of compass entries.
const (
	KindAgent      = "agent"
	KindAC         = "ac"
	KindMessage    = "message"    // words the user typed in a session
	KindIdea       = "idea"       // one wording of a plan.md idea
	KindWithdrawal = "withdrawal" // a plan.md idea that was removed
)

// noteMark matches the marker in recue's own notes: the header line's time and name, or the bracket that notes
// had up to v0.16.0.
var noteMark = regexp.MustCompile(`\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} recue private-origin(?:[^\p{L}\p{M}\p{N}_-]|$)|\[recue private-origin\]`)

// NoteHeader is the first line of a note made at a time. It names the source and says that the note holds
// private evidence.
func NoteHeader(at time.Time) string {
	return at.Local().Format(time.DateTime) + " recue private-origin"
}

// holdsNote reports whether text repeats a note from recue, which is never evidence.
func holdsNote(text string) bool { return noteMark.MatchString(text) }

// Entry is one compass entry, one chunk of a goal. Text is the user's own words or the idea's wording; Context
// is the agent reply a message answers, kept to read but never quotable as a goal. compass lives in memory for
// one run only.
type Entry struct {
	SourceRecord string `json:",omitempty"`
	Writer       string `json:",omitempty"`
	ID           string
	Kind         string
	Repo         string
	Session      string
	Idea         string
	Time         time.Time
	Text         string
	Full         string // on a goal's first chunk, the whole text of the message or wording
	Turn         string `json:",omitempty"`
	Final        bool   `json:",omitempty"`
	Context      string
	Hash         string
	// Vecs holds one vector per window of Text, each of length 1.
	Vecs [][]float32
}

// Goal names the goal an entry belongs to: one user message, whatever chunk, by its session, time and text; or
// one plan.md idea, whatever wording.
func (e Entry) Goal() string {
	if e.Session != "" {
		return e.Kind + " " + e.Session + " " + e.Time.UTC().Format(time.RFC3339Nano) + " " + e.Hash
	}
	return "idea " + e.Repo + " " + e.Idea
}

// Source names where an entry came from, for a person to read.
func (e Entry) Source() string {
	where := e.Repo
	if where == "." {
		where = "the root"
	}
	switch e.Kind {
	case KindIdea, KindWithdrawal:
		return fmt.Sprintf("%s plan.md %s, %s", where, e.Idea, e.Time.Local().Format("2006-01-02 15:04"))
	}
	return fmt.Sprintf("%s session %s, %s", where, short(e.Session), e.Time.Local().Format("2006-01-02 15:04"))
}

func short(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// entryID names an entry by its source and text, and for an idea wording its effective time too.
func entryID(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:8])
}

func textHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}
