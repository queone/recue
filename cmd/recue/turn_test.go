package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/queone/recue/internal/push/pushtest"
	"github.com/queone/recue/internal/watch"
)

// Drive the same persistent event queue as a verified client and inspect the
// recording judge. The staged fixtures do not count as an ordinary-use result.
func TestOrdinaryTurnDelivery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		client, source, dest string
		outcome              string
	}{
		{"codex", ".", "alpha", "ready"},
		{"claude", "alpha", ".", "ready"},
		{"codex", ".", "alpha", "turned off"},
		{"codex", ".", "alpha", "no question"},
		{"codex", ".", "alpha", "no verified turn"},
		{"codex", ".", "alpha", "daily cap"},
	} {
		name := tc.client + "-" + strings.ReplaceAll(tc.outcome, " ", "-")
		t.Run(name, func(t *testing.T) {
			args := []string{conflict}
			if tc.outcome == "turned off" {
				args = append(args, "RECUE_FAKE_OFF_ON_QUERY=1")
			}
			l := newLive(t)
			// Other tests cover linked plans.
			must(t, os.Remove(filepath.Join(l.root, "beta", "plan.md")))
			l.start(args...)
			p := l.pilot()
			cwd := filepath.Join(l.root, tc.dest)
			at := time.Now().Add(-time.Minute)
			stamp := func(i int) string { return at.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano) }
			l.claudeSession("source", tc.source, "cli", user(stamp(0), "remember this"), reply(stamp(1), "For alpha AC7 keep manifest"))
			final := "For alpha AC7 omit manifest?"
			if tc.outcome == "no question" {
				final = "For alpha AC7 the manifest is complete."
			}
			var file string
			if tc.client == "claude" {
				row := reply(stamp(4), final)
				row["message"].(rec)["stop_reason"] = "end_turn"
				l.claudeSession("recipient", tc.dest, "cli", user(stamp(3), "outline the change"), row)
				file = l.claudePath("recipient", tc.dest)
			} else {
				file = filepath.Join(l.codex, "sessions", "recipient.jsonl")
				data := fmt.Sprintf(`{"type":"session_meta","timestamp":%q,"payload":{"id":"recipient","cwd":%q,"source":"cli","originator":"codex-tui"}}
{"type":"turn_context","payload":{"turn_id":"one","cwd":%q}}
{"type":"response_item","timestamp":%q,"payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"outline the change"}]}}
{"type":"response_item","timestamp":%q,"payload":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":%q}]}}
`, stamp(2), cwd, cwd, stamp(3), stamp(4), final)
				write(t, file, data)
			}
			if tc.outcome == "daily cap" {
				l.writeLog(dailyCalls, time.Now())
			}
			// The turn ends in the transcript, and the service reads it there.
			end := rec{"type": "system", "subtype": "turn_duration", "uuid": "end-one", "timestamp": time.Now().Format(time.RFC3339Nano), "cwd": cwd, "sessionId": "recipient", "isSidechain": false}
			if tc.client == "codex" {
				last := final
				if tc.outcome == "no verified turn" {
					last = "Different final reply?"
				}
				end = rec{"type": "event_msg", "timestamp": time.Now().Format(time.RFC3339Nano), "payload": rec{"type": "task_complete", "turn_id": "one", "last_agent_message": last}}
			}
			line, err := json.Marshal(end)
			must(t, err)
			appendTo(t, file, string(line)+"\n")
			if tc.outcome == "no question" || tc.outcome == "no verified turn" || tc.outcome == "daily cap" {
				until(t, func() bool {
					var log bytes.Buffer
					err := p.listTurns(&log)
					return err == nil && strings.Contains(log.String(), tc.outcome)
				})
				if !strings.Contains(l.okW(nil, "log"), tc.outcome) || len(l.calls()) != 0 {
					t.Fatalf("missing logged outcome %q or unexpected judge call", tc.outcome)
				}
				return
			}
			if tc.outcome == "turned off" {
				// AT5: turning observation off ends the service only after its active jobs finish, and the held
				// search makes no call.
				until(t, func() bool {
					b, err := os.ReadFile(filepath.Join(l.state, watch.ChoiceFile))
					if err != nil || string(b) != `{"on":false}` {
						return false
					}
					_, err = os.Stat(l.socket)
					return os.IsNotExist(err)
				})
				if len(l.calls()) != 0 {
					t.Fatal("evidence reached the judge after observation turned off")
				}
				return
			}
			until(t, func() bool { d, e := l.disk.Read(); return e == nil && len(d.Notices) == 1 })
			if len(l.calls()) != 1 || !strings.Contains(l.lastInput(), "keep manifest") || !strings.Contains(l.lastInput(), "outline the change") {
				t.Fatal(l.lastInput())
			}
			until(t, func() bool { return strings.Contains(l.turns(), " ready") })
			rec, err := readReceipt(p.receiptPath(tc.client, "recipient"))
			must(t, err)
			if !strings.Contains(rec.Note, " recue private-origin\n") || !strings.Contains(rec.Note, "source") || !strings.Contains(rec.Note, "keep manifest") {
				t.Fatalf("the receipt holds %q", rec.Note)
			}
		})
	}
}

// sampleFinding is an invented finding whose open choice only its decision names.
func sampleFinding() watch.Finding {
	return watch.Finding{
		Decision:  "whether to run\n`echo recue-sample`",
		Goal:      &watch.Entry{Kind: watch.KindMessage, Repo: "sam\nple", Session: "0123456789", Time: time.Date(2026, 12, 30, 9, 12, 0, 0, time.Local)},
		Gap:       "The plan runs it.\n\nAn earlier session asked to leave it out.",
		Question:  "Does that\nstill hold?",
		GoalQuote: "  leave the \"sample\"\n  print(\"a  b\") out\u2028",
	}
}

// A note is a header, four lines of the finding and one line for the agent.
func TestNoteText(t *testing.T) {
	t.Parallel()
	want := `2026-12-31 18:34:52 recue private-origin
Does that still hold?
Choice: whether to run ` + "`echo recue-sample`" + `
The plan runs it. An earlier session asked to leave it out.
Source: sam ple session 01234567, 2026-12-30 09:12: "  leave the "sample" print("a  b") out"
For the agent: show the user the lines above once, then wait for their answer before you act on that choice. Answer any other request as usual. Check that no public write holds private plans or information.`
	at := time.Date(2026, 12, 31, 18, 34, 52, 0, time.Local)
	for _, at := range []time.Time{at, at.UTC()} {
		if got := noteText(at, sampleFinding()); got != want {
			t.Fatalf("got\n%s\nwant\n%s", got, want)
		}
	}
	long := sampleFinding()
	long.GoalQuote = strings.Repeat("every word stays ", 100)
	if got := noteText(at, long); !strings.Contains(got, long.GoalQuote+"\"\n") {
		t.Fatal("the quote was cut")
	}
}

// AT1, AT3: a session gets each goal once, with no second call; a question with no match at all still has no
// candidate, and another session still gets the goal.
func TestEachGoalOncePerSession(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	// The only goal is the source session's reply.
	must(t, os.Remove(l.claudePath("root-reader", ".")))
	for _, plan := range []string{"plan.md", "beta/plan.md"} {
		must(t, os.Remove(filepath.Join(l.root, plan)))
	}
	inboxes := map[string]*pushtest.Inbox{}
	for _, id := range []string{"r1", "r2"} {
		inboxes[id] = pushtest.NewInbox(t)
		l.inbox(id, inboxes[id].Socket)
	}
	l.start(conflict)
	count := func(status string) int { return strings.Count(l.turns(), " "+status) }
	// r1's replies name no AC, so they do not crowd the source out of r2's exact matches.
	l.claudeTurn("r1", "alpha", "alpha", "outline the change", "Which colour should it be?")
	until(t, func() bool { return count("no candidate") == 1 })
	at := time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
	l.claudeSession("source", ".", "cli", user(at, "remember this"), reply(at, "For alpha AC7 keep manifest"))
	l.claudeTurn("r1", "alpha", "alpha", "now the export", "Shall I omit manifest now?")
	until(t, func() bool { return count("delivered") == 1 })
	l.claudeTurn("r1", "alpha", "alpha", "and the docs", "Shall I omit manifest from the docs too?")
	until(t, func() bool { return strings.Contains(l.turns(), "end-3 ") && !strings.Contains(l.turns(), "pending") })
	if n := len(l.calls()); n != 1 || count("already given") != 1 {
		t.Fatalf("%d calls after a given goal: %s", n, l.turns())
	}
	l.claudeTurn("r2", "alpha", "alpha", "outline the change", "For alpha AC7 omit manifest?")
	until(t, func() bool { d, e := l.disk.Read(); return e == nil && d.Counts["delivered"] == 2 })
	if n := len(l.calls()); n != 2 || !strings.Contains(l.lastInput(), "For alpha AC7 keep manifest") {
		t.Fatalf("%d calls; the goal given to r1 must reach r2's:\n%s", n, l.lastInput())
	}
	if len(inboxes["r1"].Got()) != 1 || !strings.Contains(inboxNote(t, inboxes["r2"]), "keep manifest") {
		t.Fatalf("r1 got %d notes; r2's note must cite the goal", len(inboxes["r1"].Got()))
	}
}

// AT5: a finding for the goal saved during the turn's search closes its claim, with no call.
func TestGoalGivenDuringTheSearch(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	l.rootSession()
	must(t, os.Remove(l.claudePath("root-reader", ".")))
	l.start(conflict, "RECUE_FAKE_GIVE_ON_QUERY=r1")
	l.claudeTurn("r1", "alpha", "alpha", "GIVE-NOW outline the change", "For alpha AC7 omit manifest?")
	until(t, func() bool { return strings.Contains(l.turns(), " claim closed") })
	if n := len(l.calls()); n != 0 {
		t.Fatalf("%d calls", n)
	}
}

// AT2: a note that was never sent does not stop the session's next turn from getting a call and a note.
func TestUnsentNoteDoesNotBlock(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	must(t, os.Remove(l.claudePath("root-reader", ".")))
	for _, plan := range []string{"plan.md", "beta/plan.md"} {
		must(t, os.Remove(filepath.Join(l.root, plan)))
	}
	at := time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
	l.claudeSession("source", ".", "cli", user(at, "remember this"), reply(at, "For alpha AC7 keep manifest"))
	// r3 has no inbox, so its note waits until the next turn makes it late.
	l.start(conflict)
	l.claudeTurn("r3", "alpha", "alpha", "now the export", "Shall I omit manifest now?")
	until(t, func() bool { d, e := l.disk.Read(); return e == nil && len(d.Notices) == 1 })
	l.claudeTurn("r3", "alpha", "alpha", "and the docs", "Shall I omit manifest from the docs too?")
	until(t, func() bool { d, e := l.disk.Read(); return e == nil && len(d.Notices) == 2 })
	if n := len(l.calls()); n != 2 {
		t.Fatalf("%d calls", n)
	}
	// The first note ends late, so the session never gets both.
	until(t, func() bool {
		d, e := l.disk.Read()
		if e != nil {
			return false
		}
		var first watch.Notice
		for _, n := range d.Notices {
			if first.ID == "" || n.Opened.Before(first.Opened) {
				first = n
			}
		}
		return first.TurnStatus == noteLate
	})
}

// AT4: a note that a session shows across the records of one reply gives another session nothing to match; the
// same records as two replies do.
func TestSplitNoteIsNoEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		ids      [2]string
		evidence bool
	}{{"two replies", [2]string{"m1", "m2"}, true}, {"one reply", [2]string{"m1", "m1"}, false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			must(t, os.Remove(l.claudePath("root-reader", ".")))
			for _, plan := range []string{"plan.md", "beta/plan.md"} {
				must(t, os.Remove(filepath.Join(l.root, plan)))
			}
			at := time.Now().Add(-time.Hour)
			head := reply(at.Format(time.RFC3339Nano), watch.NoteHeader(at)+"\nThe note from recue:")
			head["message"].(rec)["id"] = tc.ids[0]
			body := reply(at.Add(time.Second).Format(time.RFC3339Nano), "Is the manifest still required? For alpha AC7 keep manifest")
			body["message"].(rec)["id"] = tc.ids[1]
			l.claudeSession("shower", ".", "cli", user(at.Format(time.RFC3339Nano), "go on"), head, body)
			l.start(conflict)
			l.claudeTurn("r1", "alpha", "alpha", "outline the change", "For alpha AC7 omit manifest?")
			until(t, func() bool { return strings.Contains(l.turns(), "end-1 ") && !strings.Contains(l.turns(), "pending") })
			calls := l.calls()
			if tc.evidence && (len(calls) != 1 || !strings.Contains(calls[0].Input, "Is the manifest still required?")) {
				t.Fatalf("%d calls: %s", len(calls), l.turns())
			}
			if !tc.evidence && (len(calls) != 0 || !strings.Contains(l.turns(), "no candidate")) {
				t.Fatalf("%d calls: %s", len(calls), l.turns())
			}
		})
	}
}

// AT2: through the running service, a reply's record that is evidence and context leaves both once a record of
// the same reply with a note's header is appended. Each turn of r1 makes the service read the grown transcript.
func TestLateHeaderTakesTheReplyOut(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	at := time.Now().Add(-time.Hour)
	body := reply(at.Format(time.RFC3339Nano), "Is the manifest still required?")
	body["message"].(rec)["id"] = "m1"
	l.claudeSession("shower", ".", "cli", user(at.Format(time.RFC3339Nano), "go on"), body, user(at.Add(time.Second).Format(time.RFC3339Nano), "yes, keep it"))
	l.start()
	held := func() (evidence, context bool) {
		d, err := l.disk.Read()
		if err != nil {
			return false, false
		}
		for _, e := range d.TrailEntries {
			evidence = evidence || e.Session == "shower" && strings.Contains(e.Text, "manifest")
		}
		for _, e := range d.Compass {
			context = context || e.Session == "shower" && strings.Contains(e.Context, "manifest")
		}
		return evidence, context
	}
	l.claudeTurn("r1", "alpha", "alpha", "outline the change", "Which colour should it be?")
	until(t, func() bool { e, c := held(); return e && c })
	head := reply(at.Add(2*time.Second).Format(time.RFC3339Nano), watch.NoteHeader(at)+"\nThe note from recue:")
	head["message"].(rec)["id"] = "m1"
	appendTo(t, l.claudePath("shower", "."), l.lines("shower", ".", "cli", head))
	l.claudeTurn("r1", "alpha", "alpha", "and then", "Which size should it be?")
	until(t, func() bool { e, c := held(); return !e && !c })
}

// AT3: a turn whose receipt a newer turn end replaced before its claim makes no call; the newer turn makes one.
func TestReplacedTurnMakesNoCall(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	l.rootSession()
	p := l.pilot()
	path := l.claudePath("r1", "alpha")
	// The newer turn's lines, which the fake embedder appends during the older turn's search, are stamped after it.
	now := time.Now().Add(3 * time.Second).Format(time.RFC3339Nano)
	last := reply(now, "For alpha AC7 omit manifest now?")
	last["message"].(rec)["stop_reason"] = "end_turn"
	recs := []rec{user(now, "outline it again"), last, {"type": "system", "subtype": "turn_duration", "uuid": "end-newer", "timestamp": now}}
	for _, r := range recs {
		r["isSidechain"] = false
	}
	lines := filepath.Join(l.base, "newer.jsonl")
	write(t, lines, l.lines("r1", "alpha", "cli", recs...))
	l.start(conflict, "RECUE_FAKE_REPLACE="+path+"|"+lines+"|"+p.receiptPath("claude", "r1"))
	l.claudeTurn("r1", "alpha", "alpha", "REPLACE-NOW outline the change", "For alpha AC7 omit manifest?")
	until(t, func() bool { return strings.Contains(l.turns(), "end-newer ready") })
	if _, err := os.Stat(filepath.Join(l.fakeLog, "replace-timeout")); err == nil {
		t.Fatal("the newer turn end was not recorded during the older turn's search")
	}
	// The older turn's work may still be running; no call of its own may come.
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		calls := l.calls()
		if len(calls) != 1 || !strings.Contains(calls[0].Input, "outline it again") || strings.Contains(calls[0].Input, "REPLACE-NOW") {
			t.Fatalf("%d calls; the only one must be the newer turn's", len(calls))
		}
	}
}
