package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// JudgePrompt tells the judge what to do with an AC and the earlier goals sent with it.
const JudgePrompt = `You are recue's judge. You get one AC, a written plan for a change that a user is about to approve, and a
few goals the user stated earlier in other sessions or plans, each with an ID such as G2. Decide whether the AC
promises more or less than one of those goals, in a way the user would want to hear before approving it.

Rules:
- Use only the AC and the goals. A goal is the user's own words; its context, the agent reply it answered, only
  helps you read it and is never a goal.
- A goal may no longer hold: the user may have changed their mind. So a finding is a question, not a verdict.
- Report a finding only for a specific gap between what the AC promises and what the goal asks. Topic overlap
  alone, or an AC that fulfills the goal, is no finding.
- goal: the ID of the goal. ac_quote: words copied exactly from the AC. goal_quote: words copied exactly from
  the goal's own words. gap: in plain words, what the AC promises more or less than the goal. question: one
  question that asks the user whether that earlier goal still holds.
- Answer with finding null when there is no such gap.`

// JudgeSchema is the judge's answer schema.
const JudgeSchema = `{"type":"object","additionalProperties":false,"required":["finding"],"properties":{"finding":` +
	`{"anyOf":[{"type":"null"},{"type":"object","additionalProperties":false,"required":["goal","ac_quote",` +
	`"goal_quote","gap","question"],"properties":{"goal":{"type":"string"},"ac_quote":{"type":"string"},` +
	`"goal_quote":{"type":"string"},"gap":{"type":"string"},"question":{"type":"string"}}}]}}}`

// The live judge must name the open decision the cited evidence could still change.
var LiveJudgeSchema = func() string {
	return strings.Replace(strings.Replace(JudgeSchema, `"required":["goal"`, `"required":["decision","goal"`, 1),
		`"properties":{"goal":`, `"properties":{"decision":{"type":"string"},"goal":`, 1)
}()

// MaxACBytes bounds the AC text sent to the judge; a longer AC is not judged.
const MaxACBytes = 48 << 10

// Finding is a judge's finding that passed the check.
type Finding struct {
	Decision  string `json:"decision,omitempty"`
	Goal      *Entry
	ACQuote   string `json:"ac_quote"`
	GoalQuote string `json:"goal_quote"`
	Gap       string `json:"gap"`
	Question  string `json:"question"`
}

// JudgeInput returns the text the judge gets for v and the entries sent, which the scope must still allow.
func JudgeInput(v Version, sent []Scored) []byte {
	var b strings.Builder
	labels := map[string]string{}
	label := func(repo string) string {
		if !filepath.IsAbs(repo) {
			return repo
		}
		if labels[repo] == "" {
			labels[repo] = fmt.Sprintf("%s-%d", filepath.Base(repo), len(labels)+1)
		}
		return labels[repo]
	}
	if filepath.IsAbs(v.AC) {
		target, ok := acRepo(v.AC)
		if ok {
			rel, _ := filepath.Rel(target, v.AC)
			v.AC = filepath.Join(label(target), rel)
		} else {
			v.AC = filepath.Base(v.AC)
		}
	}
	fmt.Fprintf(&b, "AC %s, written %s:\n\n%s\n\n", v.AC, v.Time.Local().Format("2006-01-02 15:04"),
		cut(v.Text, MaxACBytes))
	for i, s := range sent {
		e := *s.Entry
		e.Repo = label(e.Repo)
		label := "The user's own words"
		switch e.Kind {
		case KindAgent:
			label = "Agent message"
		case KindIdea, KindAC:
			label = "Written plan"
		}
		fmt.Fprintf(&b, "[G%d] %s\n%s:\n%s\n", i+1, e.Source(), label, e.Text)
		if e.Context != "" && e.Kind == KindMessage {
			fmt.Fprintf(&b, "Context, the agent reply it answered:\n%s\n", e.Context)
		}
		b.WriteString("\n")
	}
	return []byte(b.String())
}

// CheckFinding returns the finding in out, or nil for none, or the cause of a drop: a goal ID that was not
// sent, or a quote that is not word for word in the AC or the goal's own words.
func CheckFinding(out json.RawMessage, v Version, sent []Scored) (*Finding, string, error) {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(out, &keys); err != nil {
		return nil, "", fmt.Errorf("the judge's answer did not match its schema: %v", err)
	}
	if _, ok := keys["finding"]; !ok {
		return nil, "", errors.New("the judge's answer did not match its schema: it has no finding field")
	}
	var ans struct {
		Finding *struct {
			Goal      string `json:"goal"`
			ACQuote   string `json:"ac_quote"`
			GoalQuote string `json:"goal_quote"`
			Gap       string `json:"gap"`
			Question  string `json:"question"`
		} `json:"finding"`
	}
	if err := json.Unmarshal(out, &ans); err != nil {
		return nil, "", fmt.Errorf("the judge's answer did not match its schema: %v", err)
	}
	f := ans.Finding
	if f == nil {
		return nil, "", nil
	}
	n := 0
	if _, err := fmt.Sscanf(f.Goal, "G%d", &n); err != nil || n < 1 || n > len(sent) || f.Goal != fmt.Sprintf("G%d", n) {
		return nil, fmt.Sprintf("the finding names goal %q, which was not sent", f.Goal), nil
	}
	g := sent[n-1].Entry
	switch {
	case strings.TrimSpace(f.ACQuote) == "" || !strings.Contains(v.Text, f.ACQuote):
		return nil, "the finding's AC quote is not in the AC", nil
	case strings.TrimSpace(f.GoalQuote) == "" || !strings.Contains(g.Text, f.GoalQuote):
		return nil, "the finding's goal quote is not in the goal's own words", nil
	case strings.TrimSpace(f.Gap) == "":
		return nil, "the finding states no gap", nil
	case strings.TrimSpace(f.Question) == "":
		return nil, "the finding asks no question", nil
	}
	return &Finding{Goal: g, ACQuote: f.ACQuote, GoalQuote: f.GoalQuote, Gap: f.Gap, Question: f.Question}, "", nil
}

// CheckLiveFinding adds the live decision requirement to AC4's quote and goal checks.
func CheckLiveFinding(out json.RawMessage, v Version, sent []Scored) (*Finding, string, error) {
	f, drop, err := CheckFinding(out, v, sent)
	if f == nil || err != nil || drop != "" {
		return f, drop, err
	}
	var ans struct{ Finding struct{ Decision string } }
	if err = json.Unmarshal(out, &ans); err != nil {
		return nil, "", err
	}
	f.Decision = strings.TrimSpace(ans.Finding.Decision)
	if f.Decision == "" {
		return nil, "finding names no open decision", nil
	}
	return f, "", nil
}
