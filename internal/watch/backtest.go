package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// acPath matches an AC's path under the root: REPO/gavel/acN-*.md, or gavel/acN-*.md for the root itself.
var acPath = regexp.MustCompile(`^(?:(.+)/)?gavel/ac[0-9]+-[^/]*\.md$`)

// acRepo returns the source that holds the AC at rel, and false when rel is no AC.
func acRepo(rel string) (string, bool) {
	m := acPath.FindStringSubmatch(filepath.ToSlash(rel))
	if m == nil || (!filepath.IsAbs(rel) && !filepath.IsLocal(rel)) || filepath.Clean(rel) != rel {
		return "", false
	}
	if m[1] == "" {
		return ".", true
	}
	return m[1], true
}

// toolCall is a Write, Edit or MultiEdit call on an AC, waiting for its result.
type toolCall struct {
	writer string
	name   string
	path   string // under the root
	input  json.RawMessage
}

type editInput struct {
	FilePath   string     `json:"file_path"`
	Content    *string    `json:"content"`
	OldString  string     `json:"old_string"`
	NewString  *string    `json:"new_string"`
	ReplaceAll bool       `json:"replace_all"`
	Edits      []editPart `json:"edits"`
}

type editPart struct {
	OldString  string  `json:"old_string"`
	NewString  *string `json:"new_string"`
	ReplaceAll bool    `json:"replace_all"`
}

// apply returns text after one successful write, and false when recue cannot rebuild it: a call without the
// text it writes, an edit with no known text before it, or one whose old text is not there.
func apply(name string, text *string, in editInput) (*string, bool) {
	if name == "Write" {
		if in.Content == nil {
			return nil, false
		}
		c := *in.Content
		return &c, true
	}
	if text == nil {
		return nil, false
	}
	t := *text
	edits := in.Edits
	if name == "Edit" {
		edits = []editPart{{in.OldString, in.NewString, in.ReplaceAll}}
	}
	if len(edits) == 0 {
		return nil, false
	}
	for _, e := range edits {
		if e.OldString == "" || e.NewString == nil || !strings.Contains(t, e.OldString) {
			return nil, false
		}
		if e.ReplaceAll {
			t = strings.ReplaceAll(t, e.OldString, *e.NewString)
		} else {
			t = strings.Replace(t, e.OldString, *e.NewString, 1)
		}
	}
	return &t, true
}

// Case is one labeled AC version in a cases file.
type Case struct {
	AC    string `json:"ac"`             // the AC's path under the root
	At    string `json:"at,omitempty"`   // the version's write time, as the run prints it or in RFC 3339; needed when the AC has several versions
	Label string `json:"label"`          // conflict or agreement
	Goal  string `json:"goal"`           // words that pick out the case's goal; needed for a conflict
	Note  string `json:"note,omitempty"` // for the user
}

// Marks are the user's pass marks, each a fraction from 0 to 1.
type Marks struct {
	Retrieved  *float64 `json:"retrieved"`  // conflicts with the right goal among those sent
	Conflicts  *float64 `json:"conflicts"`  // conflicts on which the judge named the right goal
	Agreements *float64 `json:"agreements"` // agreements on which the watcher stayed silent
}

// Cases is a cases file.
type Cases struct {
	Pass  Marks  `json:"pass"`
	Cases []Case `json:"cases"`
}

// LoadCases reads a cases file.
func LoadCases(path string) (Cases, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Cases{}, fmt.Errorf("cannot read the cases file: %w", err)
	}
	var c Cases
	if err := json.Unmarshal(b, &c); err != nil {
		return Cases{}, fmt.Errorf("the cases file %s is not valid: %w", path, err)
	}
	for name, m := range map[string]*float64{"retrieved": c.Pass.Retrieved, "conflicts": c.Pass.Conflicts,
		"agreements": c.Pass.Agreements} {
		if m == nil || *m < 0 || *m > 1 {
			return Cases{}, fmt.Errorf("the cases file needs pass mark %q, a fraction from 0 to 1", name)
		}
	}
	if len(c.Cases) == 0 {
		return Cases{}, errors.New("the cases file lists no cases")
	}
	for _, k := range c.Cases {
		if k.Label != "conflict" && k.Label != "agreement" {
			return Cases{}, fmt.Errorf("case %s: label must be conflict or agreement, not %q", k.AC, k.Label)
		}
		if k.Label == "conflict" && strings.TrimSpace(k.Goal) == "" {
			return Cases{}, fmt.Errorf("case %s: a conflict names the words of its right goal", k.AC)
		}
		if k.At != "" {
			if _, _, err := k.when(); err != nil {
				return Cases{}, err
			}
		}
	}
	return c, nil
}

// Pick returns the version a case names, or why there is none: the one version written at At, to the
// millisecond when At has a fraction, else to the second; or the AC's only version when At is unset.
func (k Case) Pick(vs []Version) (Version, string) {
	var all []Version
	var paths []string
	for _, v := range vs {
		if v.AC == k.AC || (filepath.IsLocal(k.AC) && filepath.IsAbs(v.AC) && strings.HasSuffix(v.AC, "/"+k.AC)) {
			if !slices.Contains(paths, v.AC) {
				paths = append(paths, v.AC)
			}
			all = append(all, v)
		}
	}
	switch {
	case len(paths) > 1:
		slices.Sort(paths)
		return Version{}, "ambiguous case: " + strings.Join(paths, ", ")
	case len(all) == 0:
		return Version{}, "no write to it was found"
	case k.At == "" && len(all) == 1:
		return all[0], ""
	case k.At == "":
		return Version{}, fmt.Sprintf("it has %d versions; name one with at", len(all))
	}
	at, unit, _ := k.when()
	var hit []Version
	for _, v := range all {
		if v.Time.Truncate(unit).Equal(at) {
			hit = append(hit, v)
		}
	}
	switch len(hit) {
	case 0:
		return Version{}, "no version was written at " + k.At
	case 1:
		return hit[0], ""
	}
	return Version{}, fmt.Sprintf("%d versions were written at %s; give at to the millisecond", len(hit), k.At)
}

// when parses At, as the run prints it in local time or in RFC 3339, and returns it cut to its precision: the
// millisecond when it has a fraction, else the second.
func (k Case) when() (time.Time, time.Duration, error) {
	unit := time.Second
	if strings.Contains(k.At, ".") {
		unit = time.Millisecond
	}
	t, err := time.ParseInLocation(TimeLayout, k.At, time.Local)
	if err != nil {
		t, err = time.ParseInLocation("2006-01-02 15:04:05", k.At, time.Local)
	}
	if err != nil {
		t, err = time.Parse(time.RFC3339Nano, k.At)
	}
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("case %s: at %q is not a time such as %q or %q", k.AC, k.At,
			"2026-12-01 10:00:00.000", "2026-12-01T10:00:00Z")
	}
	return t.Truncate(unit), unit, nil
}

// TimeLayout is how a backtest prints a version's time, to the millisecond, so a cases file can name it.
const TimeLayout = "2006-01-02 15:04:05.000"

// Goals returns the goals, as Entry.Goal names them, whose whole text holds the case's goal words, in any case
// and with runs of spaces as one. Each idea wording is its own text.
func (k Case) Goals(entries []Entry) []string {
	words := strings.Join(strings.Fields(strings.ToLower(k.Goal)), " ")
	if words == "" {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.Kind == KindWithdrawal || e.Full == "" {
			continue
		}
		text := strings.Join(strings.Fields(strings.ToLower(e.Full)), " ")
		if strings.Contains(text, words) && !slices.Contains(out, e.Goal()) {
			out = append(out, e.Goal())
		}
	}
	return out
}

// Holds reports whether an entry sent belongs to goal.
func Holds(sent []Scored, goal string) bool {
	return slices.ContainsFunc(sent, func(s Scored) bool { return s.Entry.Goal() == goal })
}
