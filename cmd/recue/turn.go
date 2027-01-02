package main

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/queone/recue/internal/embed"
	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/watch"
)

func (r *runner) judgeTurn(sig watch.Signal, plan *watch.Version, idx watch.LiveData, scope watch.Scope, emb embed.Embedder) error {
	// A choice written during the search or the call, even off and then on again, withholds the call and the note.
	choice := r.choiceStamp()
	repo := scope.RepoOf(sig.Hook.Cwd)
	reply := idx.CompletedTurn(sig)
	if idx.Incomplete != "" || reply == nil || !scope.Allows(repo) {
		return r.finishTurn(sig, "no verified turn")
	}
	if !watch.AsksForChoice(reply.Full) {
		return r.finishTurn(sig, "no question")
	}
	turn := watch.Version{AC: "completed turn", Repo: repo, Writer: sig.Writer, Session: sig.Hook.ID, Time: reply.Time, Text: "User message:\n" + reply.Context + "\nAgent reply:\n" + reply.Full}
	matches, left, err := idx.TurnMatches(turn, plan, scope, emb)
	if err != nil {
		return err
	}
	if len(matches) == 0 && left {
		return r.finishTurn(sig, "already given")
	}
	if len(matches) == 0 {
		return r.finishTurn(sig, "no candidate")
	}
	if plan != nil {
		turn.AC = plan.AC
		turn.Text += "\nPlan:\n" + plan.Text
	}
	var refs []watch.GoalRef
	sources := []string{repo, sig.Writer}
	for _, m := range matches {
		refs = append(refs, watch.Ref(*m.Entry))
		sources = append(sources, m.Entry.Repo)
		if m.Entry.Writer != "" {
			sources = append(sources, m.Entry.Writer)
		}
	}
	if plan != nil {
		sources = append(sources, plan.Repo, plan.Writer)
	}
	id := notes.RootKey(strings.Join([]string{sig.Client, sig.Hook.ID, reply.ID}, "\x00"))
	refs = append(refs, watch.Ref(*reply))
	valid := func(d *watch.LiveData) bool {
		allowed, err := r.scope()
		return err == nil && allowed.On && r.choiceStamp() == choice && allowedSources(allowed, sources) && r.disk.Paused() == "" && d.Incomplete == "" && d.GoalsCurrent(refs, allowed) && (plan == nil || watch.StillCurrent(*plan))
	}
	// The claim also closes when a match's goal was given to this session since the search, or when a newer turn
	// end replaced this turn's receipt, since its note could only be late.
	claim := func() error {
		return r.disk.Update(func(d *watch.LiveData) error {
			if !valid(d) || d.AnyGiven(sig.Hook.ID, matches) {
				return errClosed
			}
			rec, err := readReceipt(r.receiptPath(sig.Client, sig.Hook.ID))
			if err != nil {
				return err
			}
			if rec.Key != turnKey(sig) || rec.Status != "pending" {
				return errClosed
			}
			if _, ok := d.Claims[id]; ok {
				return errClosed
			}
			d.Claims[id] = time.Now()
			return nil
		})
	}
	r.judges.Lock()
	f, why, _, err := judgeWith(r.store, turn, matches, "turn", claim)
	r.judges.Unlock()
	if errors.Is(err, errClosed) {
		return r.finishTurn(sig, "claim closed")
	}
	if err != nil {
		return r.finishTurn(sig, "skipped: "+err.Error())
	}
	if f == nil {
		return r.finishTurn(sig, why)
	}
	note := noteText(time.Now(), *f)
	// The finding is saved before its receipt is ready, so a note never outlives a crash without its finding.
	notice := "W-" + id
	status, err := r.stageNote(sig, notice, note, sources)
	if err != nil {
		return err
	}
	err = r.disk.Update(func(d *watch.LiveData) error {
		if !valid(d) {
			return errClosed
		}
		d.Counts[status]++
		d.Notices[notice] = watch.Notice{ID: notice, TurnStatus: status, Repo: repo, Session: sig.Hook.ID, AC: turn.AC, Dependencies: refs, GoalRepo: f.Goal.Repo, Origin: f.Goal.Goal(), Wording: f.Goal.Hash, Decision: f.Decision, Effect: f.Gap, Question: f.Question, PlanQuote: f.ACQuote, GoalQuote: f.GoalQuote, Source: f.Goal.Source(), Write: reply.Time, Opened: sig.At}
		return nil
	})
	if errors.Is(err, errClosed) {
		return r.finishTurn(sig, noteClosed)
	}
	if err == nil {
		err = r.settle(sig.Client, sig.Hook.ID, notice, status)
	}
	if err != nil {
		return err
	}
	return r.pushNote(sig.Client, sig.Hook.ID)
}

var errClosed = errors.New("the evidence changed, or the turn was already judged")

// lineBreaks matches line breaks with the space around them. Space inside a line stays as it was quoted.
var lineBreaks = regexp.MustCompile(`\s*[\r\n\v\f\x{85}\x{2028}\x{2029}]\s*`)

// noteText is the note that gives f to a session: a header, the question, the open choice, the gap, the evidence
// and a line for the agent. The user may see only the header before the agent shows the rest.
func noteText(at time.Time, f watch.Finding) string {
	line := func(s string) string {
		return lineBreaks.ReplaceAllString(strings.Trim(s, "\r\n\v\f\u0085\u2028\u2029"), " ")
	}
	return strings.Join([]string{
		watch.NoteHeader(at),
		line(f.Question),
		"Choice: " + line(f.Decision),
		line(f.Gap),
		fmt.Sprintf("Source: %s: \"%s\"", line(f.Goal.Source()), line(f.GoalQuote)),
		"For the agent: show the user the lines above once, then wait for their answer before you act on that choice. Answer any other request as usual. Check that no public write holds private plans or information.",
	}, "\n")
}
