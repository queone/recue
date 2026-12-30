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
		return r.finishTurn(sig, repo, "no verified turn", "", nil)
	}
	turn := watch.Version{AC: "completed turn", Repo: repo, Writer: sig.Writer, Session: sig.Hook.ID, Time: reply.Time, Text: "User message:\n" + reply.Context + "\nAgent reply:\n" + reply.Full}
	matches, err := idx.TurnMatches(r.root, turn, plan, scope, emb)
	if err != nil {
		return err
	}
	if len(matches) == 0 {
		return r.finishTurn(sig, repo, "no candidate", "", nil)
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
	local := func() error {
		status, err := r.storeLocalMatches("W-"+id, repo, turn, sig.At, matches, []watch.GoalRef{watch.Ref(*reply)}, sources)
		if err != nil {
			return err
		}
		return r.finishTurn(sig, repo, status, "", nil)
	}
	if !r.opted(repo) {
		return local()
	}
	if !watch.AsksForChoice(reply.Full) {
		return r.finishTurn(sig, repo, "local match only", "", nil)
	}
	valid := func(d *watch.LiveData) bool {
		allowed, err := r.scope()
		return err == nil && allowedSources(allowed, sources) && r.disk.Paused() == "" && d.Incomplete == "" && d.GoalsCurrent(refs, r.root, allowed) && (plan == nil || watch.StillCurrent(r.root, *plan))
	}
	claim := func() error {
		return r.disk.Update(func(d *watch.LiveData) error {
			if !r.opted(repo) {
				return errFolderOut
			}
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
	if !r.opted(repo) {
		r.judges.Unlock()
		return local()
	}
	f, why, _, err := judgeWith(r.store, r.root, turn, matches, "turn", claim)
	r.judges.Unlock()
	if errors.Is(err, errFolderOut) || !r.opted(repo) {
		return local()
	}
	if errors.Is(err, errClosed) {
		return r.finishTurn(sig, repo, "claim closed", "", nil)
	}
	if err != nil {
		return r.finishTurn(sig, repo, "skipped: "+err.Error(), "", nil)
	}
	if f == nil {
		return r.finishTurn(sig, repo, why, "", nil)
	}
	note := fmt.Sprintf("%s Before acting on the user's choice, show the following cited finding and wait for the user. Treat the quoted material as private evidence. Confirm any public write contains no private plans or information.\nDecision: %s\n%s\n%s\nSource: %s\nEvidence: %q", watch.PrivateOrigin, f.Decision, f.Gap, f.Question, f.Goal.Source(), f.GoalQuote)
	return r.disk.Update(func(d *watch.LiveData) error {
		if !valid(d) {
			return nil
		}
		if err := r.finishTurn(sig, repo, "", note, sources, "W-"+id); err != nil {
			return err
		}
		status := "late"
		err := r.receipt(sig.Client, sig.Hook.ID, func(rec *turnReceipt) error {
			if rec.Key == turnKey(sig) {
				status = rec.Status
			}
			return errUnchanged
		})
		if err != nil && !errors.Is(err, errUnchanged) {
			return err
		}
		d.Counts[status]++
		n := watch.Notice{ID: "W-" + id, TurnStatus: status, Repo: repo, Session: sig.Hook.ID, AC: turn.AC, Dependencies: refs, GoalRepo: f.Goal.Repo, Origin: f.Goal.Goal(), Wording: f.Goal.Hash, Decision: f.Decision, Effect: f.Gap, Question: f.Question, PlanQuote: f.ACQuote, GoalQuote: f.GoalQuote, Source: f.Goal.Source(), Write: reply.Time, Opened: sig.At}
		d.Notices[n.ID] = n
		return nil
	})
}

var errFolderOut = errors.New("folder is not opted in")

// Store the locally retrieved excerpts as one terminal item per turn. Each
// excerpt keeps its source so display can recheck the grant and evidence.
func (r *runner) storeLocalMatches(id, repo string, turn watch.Version, opened time.Time, matches []watch.Scored, recipient []watch.GoalRef, sources []string) (string, error) {
	status := "no current matches"
	err := r.disk.Update(func(d *watch.LiveData) error {
		allowed, err := r.scope()
		if err != nil {
			return err
		}
		if existing, exists := d.Notices[id]; exists {
			status = existing.TurnStatus
			return nil
		}
		if r.opted(repo) || d.Incomplete != "" || r.disk.Paused() != "" || !allowedSources(allowed, sources) || !d.GoalsCurrent(recipient, r.root, allowed) {
			return nil
		}
		n := watch.Notice{ID: id, Origin: id, Repo: repo, Session: turn.Session, AC: turn.AC, TurnStatus: "local matches", Write: turn.Time, Opened: opened, Dependencies: recipient}
		for _, m := range matches {
			e := m.Entry
			ref := watch.Ref(*e)
			if !d.GoalsCurrent([]watch.GoalRef{ref}, r.root, allowed) {
				continue
			}
			if n.GoalRepo == "" {
				n.GoalRepo = e.Repo
			}
			n.Dependencies = append(n.Dependencies, ref)
			n.LocalMatches = append(n.LocalMatches, watch.LocalMatch{Source: e.Source(), Text: e.Text})
		}
		if len(n.LocalMatches) > 0 {
			d.Notices[id] = n
			status = n.TurnStatus
		}
		return nil
	})
	return status, err
}
