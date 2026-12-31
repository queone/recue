package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/watch"
)

func TestHookDeadlineIndependentOfIndex(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	p := pilot{disk: watch.LiveStore{Dir: t.TempDir()},
		root:  root,
		state: t.TempDir()}
	scope := watch.Scope{Sources: []string{"a", "b"}}
	must(t, privateJSON(filepath.Join(p.state, watch.ScopeFile), scope))
	must(t, os.MkdirAll(filepath.Join(p.root, "a", ".git"), 0700))
	for _, size := range []string{"small", "near limit"} {
		err := p.disk.Update(func(d *watch.LiveData) error {
			d.Paired = true
			if size == "near limit" {
				// One valid generation occupies almost half the budget, leaving room for
				// the next atomic generation. Its raw vector data occupies 124 MiB.
				vector := make([]float32, 1024)
				windows := make([][]float32, 31*1024)
				for i := range windows {
					windows[i] = vector
				}
				d.TrailEntries = []watch.Entry{{Kind: watch.KindAgent, Repo: "b", Vecs: windows}}
			}
			return nil
		})
		must(t, err)
		t.Run(size, func(t *testing.T) {
			lock, err := os.Open(filepath.Join(p.disk.Dir, "lock"))
			must(t, err)
			defer lock.Close()
			must(t, syscall.Flock(int(lock.Fd()), syscall.LOCK_EX))
			for _, client := range []string{"claude", "codex"} {
				session := client + size
				stop := watch.Signal{Client: client, Writer: "a", At: time.Now(), Hook: watch.Hook{Event: "Stop", ID: session, Cwd: filepath.Join(p.root, "a"), Turn: "first"}}
				record := func(s watch.Signal) string {
					t.Helper()
					start := time.Now()
					out, err := p.recordHook(s, scope)
					must(t, err)
					if elapsed := time.Since(start); elapsed >= time.Second {
						t.Fatalf("%s %s took %v", client, s.Hook.Event, elapsed)
					}
					return out
				}
				_, err := p.receiveStop(stop, "a")
				must(t, err)
				note := watch.NoteHeader(time.Now()) + "\nsource session cited"
				readyNote(t, p, stop, note, "b")
				prompt := stop
				prompt.At = time.Now()
				prompt.Hook.Event = "UserPromptSubmit"
				prompt.Hook.Turn = "second"
				other := prompt
				other.Hook.ID += "other"
				if record(other) != "" {
					t.Fatal("wrong session received note")
				}
				got := record(prompt)
				var out bytes.Buffer
				must(t, hookContext(&out, got))
				var result struct {
					HookSpecificOutput struct{ HookEventName, AdditionalContext string }
				}
				must(t, json.Unmarshal(out.Bytes(), &result))
				if result.HookSpecificOutput.AdditionalContext != note || result.HookSpecificOutput.HookEventName != "UserPromptSubmit" || record(prompt) != "" {
					t.Fatal("prompt receipt", out.String())
				}
				stop.Hook.Turn = "second"
				stop.At = time.Now()
				_, err = p.receiveStop(stop, "a")
				must(t, err)
				prompt.Hook.Turn = "third"
				prompt.At = time.Now()
				if record(prompt) != "" {
					t.Fatal("unfinished note delivered")
				}
				readyNote(t, p, stop, note, "b")
				prompt.Hook.Turn = "fourth"
				prompt.At = time.Now()
				if record(prompt) != "" {
					t.Fatal("late note carried forward")
				}
				var log bytes.Buffer
				must(t, p.listTurns(&log))
				if !strings.Contains(log.String(), "session "+session+" turn second late") {
					t.Fatal(log.String())
				}
			}
		})
	}
}

// readyNote gives stop's receipt a ready note that has no saved finding.
func readyNote(t *testing.T, p pilot, stop watch.Signal, note string, sources ...string) {
	t.Helper()
	status, err := p.stageNote(stop, "W-"+stop.Hook.ID+turnKey(stop), note, sources)
	must(t, err)
	_, err = p.settleReceipt(stop.Client, stop.Hook.ID, "W-"+stop.Hook.ID+turnKey(stop), status)
	must(t, err)
}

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
		{"codex", ".", "alpha", "revoked"},
		{"codex", ".", "alpha", "no question"},
		{"codex", ".", "alpha", "no verified turn"},
		{"codex", ".", "alpha", "daily cap"},
	} {
		name := tc.client + "-" + strings.ReplaceAll(tc.outcome, " ", "-")
		t.Run(name, func(t *testing.T) {
			args := []string{conflict}
			if tc.outcome == "revoked" {
				args = append(args, "RECUE_FAKE_REVOKE_ON_QUERY=1")
			}
			l := newLive(t)
			// This fixture tests a valid whole-directory grant. Other tests cover linked plans.
			must(t, os.Remove(filepath.Join(l.root, "beta", "plan.md")))
			l.git(l.root, "init", "-q")
			oldRoot := filepath.Join(l.base, "removed-root")
			grant := watch.Scope{AllRoot: oldRoot}
			l.disk.Dir = filepath.Join(l.state, "watch", notes.RootKey(oldRoot))
			must(t, privateJSON(filepath.Join(l.state, watch.ScopeFile), map[string]string{"allRoot": oldRoot}))
			l.start(args...)
			p := pilot{root: "/", state: l.state, disk: l.disk}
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
			stop := watch.Signal{Client: tc.client, Writer: tc.dest, At: time.Now(), Hook: watch.Hook{Event: "Stop", Last: final, Turn: "one", Cwd: cwd, Path: file, ID: "recipient"}}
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
			if tc.outcome == "revoked" {
				// Revoking every source ends the service only after its active jobs finish.
				until(t, func() bool {
					b, err := os.ReadFile(filepath.Join(l.state, watch.ScopeFile))
					if err != nil || string(b) != `{"sources":[]}` {
						return false
					}
					_, err = os.Stat(l.socket)
					return os.IsNotExist(err)
				})
				if len(l.calls()) != 0 {
					t.Fatal("revoked evidence reached the judge")
				}
				return
			}
			until(t, func() bool { d, e := l.disk.Read(); return e == nil && len(d.Notices) == 1 })
			if len(l.calls()) != 1 || !strings.Contains(l.lastInput(), "keep manifest") || !strings.Contains(l.lastInput(), "outline the change") {
				t.Fatal(l.lastInput())
			}
			until(t, func() bool { return strings.Contains(l.turns(), " ready") })
			prompt := stop
			prompt.Hook.Event = "UserPromptSubmit"
			prompt.Hook.Turn = "two"
			prompt.At = time.Now()
			out, err := p.recordHook(prompt, grant)
			must(t, err)
			if !strings.Contains(out, " recue private-origin\n") || !strings.Contains(out, "source") || !strings.Contains(out, "keep manifest") {
				t.Fatalf("the hook gave %q", out)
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
