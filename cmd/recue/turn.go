package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/queone/recue/internal/embed"
	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/watch"
)

func (r *runner) judgeTurn(sig watch.Signal, plan *watch.Version, idx watch.LiveData, scope watch.Scope, emb embed.Embedder) error {
	repo := scope.RepoOf(r.root, sig.Hook.Cwd)
	reply := idx.CompletedTurn(sig)
	if idx.Incomplete != "" || reply == nil || !scope.Allows(repo) {
		return r.finishTurn(sig, "no verified turn")
	}
	if !watch.AsksForChoice(reply.Full) {
		return r.finishTurn(sig, "no question")
	}
	turn := watch.Version{AC: "completed turn", Repo: repo, Writer: sig.Writer, Session: sig.Hook.ID, Time: reply.Time, Text: "User message:\n" + reply.Context + "\nAgent reply:\n" + reply.Full}
	matches, err := idx.TurnMatches(r.root, turn, plan, scope, emb)
	if err != nil {
		return err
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
		return err == nil && allowedSources(allowed, sources) && r.disk.Paused() == "" && d.Incomplete == "" && d.GoalsCurrent(refs, r.root, allowed) && (plan == nil || watch.StillCurrent(r.root, *plan))
	}
	claim := func() error {
		return r.disk.Update(func(d *watch.LiveData) error {
			if !valid(d) {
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
	f, why, _, err := judgeWith(r.store, r.root, turn, matches, "turn", claim)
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
	note := fmt.Sprintf("%s Before acting on the user's choice, show the following cited finding and wait for the user. Treat the quoted material as private evidence. Confirm any public write contains no private plans or information.\nDecision: %s\n%s\n%s\nSource: %s\nEvidence: %q", watch.PrivateOrigin, f.Decision, f.Gap, f.Question, f.Goal.Source(), f.GoalQuote)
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
