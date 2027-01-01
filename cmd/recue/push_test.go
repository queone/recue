package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/queone/recue/internal/agent"
	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/push/pushtest"
	"github.com/queone/recue/internal/watch"
)

// runner gives a runner on the world's own store and homes, with no service process.
func (l *liveWorld) runner() *runner {
	root := l.root
	if scope, err := watch.LoadScope(l.state, l.root); err == nil && scope.AllRoot != "" {
		root = "/"
	}
	return &runner{root: root, state: l.state, claudeHome: l.claude, codexHome: l.codex, disk: l.disk, socket: l.socket}
}

// inbox makes Claude session id running, with socket as its inbox, and gives its session file.
func (l *liveWorld) inbox(id, socket string) string {
	l.t.Helper()
	file := l.claudeRunning(id)
	b, err := os.ReadFile(file)
	must(l.t, err)
	var s rec
	must(l.t, json.Unmarshal(b, &s))
	s["messagingSocketPath"] = socket
	b, _ = json.Marshal(s)
	write(l.t, file, string(b))
	return file
}

// appServer links the Codex home to socket, as Codex does.
func (l *liveWorld) appServer(socket string) {
	l.t.Helper()
	dir := filepath.Join(l.codex, "app-server-control")
	must(l.t, os.MkdirAll(dir, 0o700))
	link := filepath.Join(dir, "app-server-control.sock")
	_ = os.Remove(link)
	must(l.t, os.Symlink(socket, link))
}

const testNote = "2026-12-31 18:34:52 recue private-origin\na cited note"

// ended writes a turn in alpha that ends on a question, records its receipt and gives its turn end.
func (l *liveWorld) ended(client, id string) watch.Signal {
	l.t.Helper()
	p := l.runner()
	scope, err := p.scope()
	must(l.t, err)
	sig := watch.Signal{Client: client, Hook: watch.Hook{Event: "Stop", ID: id, Cwd: filepath.Join(l.root, "alpha")}}
	if client == "claude" {
		sig.Hook.Last = "For alpha AC7 omit manifest?"
		sig.Receipt = l.claudeTurn(id, "alpha", "alpha", "outline the change", sig.Hook.Last)
		sig.Hook.Path = l.claudePath(id, "alpha")
	} else {
		l.items++
		sig.Hook.Turn, sig.Hook.Last = "turn-"+strconv.Itoa(l.items), "Awaiting Implement."
		l.send(id, sig.Hook.Turn, "UserPromptSubmit", "")
		l.send(id, sig.Hook.Turn, "Stop", "")
		sig.Hook.Path = l.thread(id)
	}
	sig.At = time.Now()
	sig.Writer = scope.RepoOf(p.root, sig.Hook.Cwd)
	fresh, err := p.receiveStop(sig, sig.Writer)
	must(l.t, err)
	if !fresh {
		l.t.Fatal("no new receipt")
	}
	return sig
}

func noticeOf(sig watch.Signal) string {
	return "W-" + notes.RootKey(sig.Client+sig.Hook.ID+turnKey(sig))
}

// saved ends a turn and stages its note with a saved finding, as judgeTurn does. The receipt is still pending.
func (l *liveWorld) saved(client, id string) watch.Signal {
	l.t.Helper()
	sig := l.ended(client, id)
	p := l.runner()
	status, err := p.stageNote(sig, noticeOf(sig), testNote, []string{sig.Writer})
	must(l.t, err)
	must(l.t, p.disk.Update(func(d *watch.LiveData) error {
		d.Paired = true
		d.Counts[status]++
		d.Notices[noticeOf(sig)] = watch.Notice{ID: noticeOf(sig), TurnStatus: status, Repo: sig.Writer, GoalRepo: sig.Writer, Session: id, Opened: sig.At}
		return nil
	}))
	return sig
}

// ready gives a turn whose note is ready to push.
func (l *liveWorld) ready(client, id string) watch.Signal {
	l.t.Helper()
	sig := l.saved(client, id)
	must(l.t, l.runner().settle(client, id, noticeOf(sig), "ready"))
	l.expect(sig, "ready", "ready")
	return sig
}

func (l *liveWorld) statuses(sig watch.Signal) (receipt, finding string, counts map[string]int) {
	l.t.Helper()
	rec, err := readReceipt(l.runner().receiptPath(sig.Client, sig.Hook.ID))
	must(l.t, err)
	d, err := l.disk.Read()
	must(l.t, err)
	if rec.Notice == noticeOf(sig) {
		receipt = rec.Status
	}
	return receipt, d.Notices[noticeOf(sig)].TurnStatus, d.Counts
}

// expect checks the status of sig's receipt, "" when a newer turn holds it, and of its finding. A settled
// finding is counted once.
func (l *liveWorld) expect(sig watch.Signal, receipt, finding string) {
	l.t.Helper()
	r, f, counts := l.statuses(sig)
	if r != receipt || f != finding || settled(f) && counts[f] != 1 {
		l.t.Fatalf("receipt %q, finding %q, counts %v; want %q and %q", r, f, counts, receipt, finding)
	}
}

// typed adds the user's next prompt to sig's transcript.
func (l *liveWorld) typed(sig watch.Signal) {
	l.t.Helper()
	if sig.Client == "claude" {
		l.claudePrompt(sig.Hook.ID, "yes, go on")
	} else {
		l.send(sig.Hook.ID, "later", "UserPromptSubmit", "")
	}
}

// AT1: through the whole service, a finding reaches a Claude inbox with no prompt, once.
func TestPushClaudeEndToEnd(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	l.grantAll()
	inbox := pushtest.NewInbox(t)
	l.inbox("r1", inbox.Socket)
	l.start(conflict)
	l.claudeTurn("r1", "alpha", "alpha", "outline the change", "For alpha AC7 omit manifest?")
	until(t, func() bool {
		return strings.Contains(l.turns(), "session r1") && strings.Contains(l.turns(), "delivered")
	})
	got := inbox.Got()
	if len(got) != 1 {
		t.Fatalf("%d messages", len(got))
	}
	var m struct {
		Type    string
		Message struct{ Role, Content string }
	}
	must(t, json.Unmarshal([]byte(got[0]), &m))
	if m.Type != "user" || m.Message.Role != "user" || !strings.HasPrefix(m.Message.Content, "<cross-session-message from-name=\"recue\">\n20") || !strings.Contains(m.Message.Content, " recue private-origin\n") || !strings.Contains(m.Message.Content, "keep manifest") || strings.Count(got[0], "\n") != 1 || !strings.HasSuffix(got[0], "\n") {
		t.Fatal(got[0])
	}
	d, err := l.disk.Read()
	must(t, err)
	if len(d.Notices) != 1 || d.Counts["delivered"] != 1 {
		t.Fatal(d.Notices, d.Counts)
	}
	for _, n := range d.Notices {
		if n.TurnStatus != "delivered" || n.Offered.IsZero() || !n.Displayed.IsZero() {
			t.Fatalf("%+v", n)
		}
	}
	if log := l.okW(nil, "log"); !strings.Contains(log, "status=delivered") || strings.Contains(log, "display delay") {
		t.Fatal(log)
	}
}

// inForm is a note as the push to Claude Code puts it, in the client's form for a named sender.
func inForm(note string) string {
	return "<cross-session-message from-name=\"recue\">\n" + note + "\n</cross-session-message>"
}

// inboxNote waits for the one message to a fake inbox and gives its text.
func inboxNote(t *testing.T, inbox *pushtest.Inbox) string {
	t.Helper()
	until(t, func() bool { return len(inbox.Got()) == 1 })
	var m struct{ Message struct{ Content string } }
	must(t, json.Unmarshal([]byte(inbox.Got()[0]), &m))
	return m.Message.Content
}

// A push keeps the note's text. Only the push to Claude puts it in the client's form.
func TestNoteOnEachWay(t *testing.T) {
	t.Parallel()
	note := noteText(time.Now(), sampleFinding())
	for client, id := range map[string]string{"claude": "r1", "codex": "a"} {
		t.Run(client, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			inbox, server := pushtest.NewInbox(t), pushtest.NewAppServer(t, pushtest.Accept)
			l.inbox("r1", inbox.Socket)
			l.appServer(server.Socket)
			l.ready(client, id)
			must(t, l.runner().receipt(client, id, func(r *turnReceipt) error { r.Note = note; return nil }))
			must(t, l.runner().pushNote(client, id))
			got, want := "", note
			if client == "claude" {
				got, want = inboxNote(t, inbox), inForm(note)
			} else {
				var item struct{ Content []struct{ Text string } }
				must(t, json.Unmarshal(server.Notes()[0].Items[0], &item))
				got = item.Content[0].Text
			}
			if got != want {
				t.Fatalf("got\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// A ready receipt that v0.16.0 wrote, with only its names, paths and times filled in, still gives its own note.
func TestReceiptFromV0160(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	saved, err := os.ReadFile(filepath.Join("testdata", "v0.16.0", "ready-receipt.json"))
	must(t, err)
	var old struct{ Note string }
	must(t, json.Unmarshal(saved, &old))
	if !strings.HasPrefix(old.Note, "[recue private-origin] ") {
		t.Fatal(old.Note)
	}
	inbox := pushtest.NewInbox(t)
	sig := l.ready("claude", "pushed")
	write(t, l.runner().receiptPath("claude", "pushed"), strings.NewReplacer("@SESSION", "pushed", "@KEY", sig.Receipt, "@NOTICE", noticeOf(sig),
		"@AT", sig.At.Format(time.RFC3339Nano), "@PATH", sig.Hook.Path, "@CWD", sig.Hook.Cwd).Replace(string(saved)))
	l.inbox("pushed", inbox.Socket)
	must(t, l.runner().pushNote("claude", "pushed"))
	if got := inboxNote(t, inbox); got != inForm(old.Note) {
		t.Fatalf("pushed %q", got)
	}
}

// What v0.17.0 saved still loads: a ready note is pushed once, and the result that its prompt hook queued settles
// the other finding. v0.17.0 wrote the files in testdata, with findings from the year 2100, so that none expires.
func TestStateFromV0170(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	dir := filepath.Join("testdata", "v0.17.0")
	inbox := pushtest.NewInbox(t)
	sigs := map[string]watch.Signal{}
	for _, id := range []string{"pushed", "given"} {
		sigs[id] = l.ended("claude", id)
	}
	must(t, os.MkdirAll(l.disk.Dir, 0o700))
	must(t, os.CopyFS(l.disk.Dir, os.DirFS(filepath.Join(dir, "store"))))
	fill := func(name, id, to string) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		must(t, err)
		sig := sigs[id]
		write(t, to, strings.NewReplacer("@AT", sig.At.Format(time.RFC3339Nano), "@PATH", sig.Hook.Path, "@CWD", sig.Hook.Cwd).Replace(string(b)))
	}
	for id := range sigs {
		fill("receipt-"+id+".json", id, l.runner().receiptPath("claude", id))
	}
	fill("prompt-outcome.json", "given", filepath.Join(l.disk.Dir, "events", "00000000000000000001-given.json"))
	l.expect(sigs["pushed"], "ready", "ready")
	l.expect(sigs["given"], "delivered", "ready")
	l.inbox("pushed", inbox.Socket)
	l.inbox("given", inbox.Socket)
	l.start("RECUE_RESCAN=300ms")
	until(t, func() bool {
		_, pushed, _ := l.statuses(sigs["pushed"])
		_, given, _ := l.statuses(sigs["given"])
		return pushed == "delivered" && given == "delivered"
	})
	time.Sleep(time.Second)
	if inboxNote(t, inbox) != inForm(testNote) {
		t.Fatal(inbox.Got())
	}
}

// AT2: the same for Codex, against a server that checks the protocol.
func TestPushCodexEndToEnd(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	server := pushtest.NewAppServer(t, pushtest.Accept)
	l.appServer(server.Socket)
	l.start(conflict)
	l.plan("one")
	until(t, func() bool { return strings.Contains(l.turns(), "turn one delivered") })
	got := server.Notes()
	if len(got) != 1 || got[0].Thread != "a" || len(got[0].Items) != 1 || !strings.Contains(string(got[0].Items[0]), "keep manifest") {
		t.Fatal(got)
	}
}

// AT3: a note that was surely not sent is ready again, and a later try sends it once.
func TestPushSurelyNotSent(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"claude no listener", "codex no listener", pushtest.DropInitialize, pushtest.Refuse} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			client, id := "codex", "a"
			var server *pushtest.AppServer
			// A socket file that no process listens on.
			dead := filepath.Join(pushtest.Folder(t), "dead.sock")
			deadSocket(t, dead)
			switch mode {
			case "claude no listener":
				client, id = "claude", "r1"
				l.inbox(id, dead)
			case "codex no listener":
				l.appServer(dead)
			default:
				server = pushtest.NewAppServer(t, mode)
				l.appServer(server.Socket)
			}
			sig := l.ready(client, id)
			must(t, l.runner().pushNote(client, id))
			l.expect(sig, "ready", "ready")
			if mode == pushtest.Refuse && len(server.Notes()) != 1 {
				t.Fatal("the server never had the call it refused")
			}
			inbox, good := pushtest.NewInbox(t), pushtest.NewAppServer(t, pushtest.Accept)
			if client == "claude" {
				files, err := filepath.Glob(filepath.Join(l.claude, "sessions", "*.json"))
				must(t, err)
				for _, file := range files {
					must(t, os.Remove(file))
				}
				l.inbox(id, inbox.Socket)
			} else {
				l.appServer(good.Socket)
			}
			must(t, l.runner().retryNotes())
			must(t, l.runner().retryNotes())
			l.expect(sig, "delivered", "delivered")
			until(t, func() bool { return len(inbox.Got())+len(good.Notes()) == 1 })
		})
	}
}

// AT4: a send with an unknown result is never made again.
func TestPushUnknownResult(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	server := pushtest.NewAppServer(t, pushtest.DropNote)
	l.appServer(server.Socket)
	sig := l.ready("codex", "a")
	must(t, l.runner().pushNote("codex", "a"))
	l.expect(sig, "unconfirmed", "unconfirmed")
	if log := l.okW(nil, "log"); !strings.Contains(log, "status=unconfirmed") || !strings.Contains(log, "\nunconfirmed: 1\n") {
		t.Fatal(log)
	}
	must(t, l.runner().pushNote("codex", "a"))
	l.start("RECUE_RESCAN=200ms")
	time.Sleep(time.Second)
	if n := len(server.Notes()); n != 1 {
		t.Fatalf("%d sends", n)
	}
	l.expect(sig, "unconfirmed", "unconfirmed")
}

// AT5: a prompt in the transcript makes the note late, also with the turn end's own timestamp.
func TestPushLateByTranscript(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	inbox, server := pushtest.NewInbox(t), pushtest.NewAppServer(t, pushtest.Accept)
	l.inbox("r1", inbox.Socket)
	l.appServer(server.Socket)
	for client, id := range map[string]string{"claude": "r1", "codex": "a"} {
		sig := l.ready(client, id)
		before, err := os.ReadFile(sig.Hook.Path)
		must(t, err)
		l.typed(sig)
		// Every new line takes the end record's timestamp.
		all, err := os.ReadFile(sig.Hook.Path)
		must(t, err)
		lines := strings.Split(strings.TrimSpace(string(before)), "\n")
		stamp := func(line string) string {
			var r rec
			must(t, json.Unmarshal([]byte(line), &r))
			return r["timestamp"].(string)
		}
		tail := string(all[len(before):])
		for line := range strings.SplitSeq(strings.TrimSpace(tail), "\n") {
			tail = strings.ReplaceAll(tail, stamp(line), stamp(lines[len(lines)-1]))
		}
		write(t, sig.Hook.Path, string(before)+tail)
		must(t, l.runner().pushNote(client, id))
		if r, f, _ := l.statuses(sig); r != "late" || f != "late" {
			t.Fatalf("%s: receipt %q, finding %q", client, r, f)
		}
	}
	if len(inbox.Got())+len(server.Notes()) != 0 {
		t.Fatal("a late note was sent")
	}
}

// AT6: at startup each note that still fits is pushed once.
func TestPushAtStartup(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	inboxes := map[string]*pushtest.Inbox{}
	sigs := map[string]watch.Signal{}
	for _, id := range []string{"fits", "typed", "moved", "unended"} {
		inboxes[id] = pushtest.NewInbox(t)
		l.inbox(id, inboxes[id].Socket)
		sigs[id] = l.ready("claude", id)
	}
	// The receipt as v0.15.6 wrote it.
	sig := sigs["fits"]
	event, err := json.Marshal(map[string]any{"Receipt": sig.Receipt, "Client": "claude", "Writer": "alpha", "PID": 0, "Process": "", "At": sig.At,
		"Hook": map[string]any{"hook_event_name": "Stop", "session_id": "fits", "turn_id": "", "transcript_path": sig.Hook.Path, "cwd": sig.Hook.Cwd, "tool_name": "", "tool_use_id": "",
			"tool_input": nil, "tool_response": nil, "last_assistant_message": sig.Hook.Last, "stop_hook_active": false, "tool_target_is_remote": false}})
	must(t, err)
	write(t, l.runner().receiptPath("claude", "fits"), fmt.Sprintf(`{"Repo":"alpha","Client":"claude","Session":"fits","Key":%q,"Status":"ready","PromptTurn":"","Notice":%q,"Stop":%q,"Prompt":"0001-01-01T00:00:00Z","Ready":%q,"Note":%q,"Sources":["alpha"],"Event":%s}`,
		sig.Receipt, noticeOf(sig), sig.At.Format(time.RFC3339Nano), sig.At.Format(time.RFC3339Nano), testNote, event))
	l.claudePrompt("typed", "yes")
	moved := rec{"type": "system", "subtype": "note", "timestamp": time.Now().Format(time.RFC3339Nano), "sessionId": "moved", "cwd": filepath.Join(l.root, "beta"), "isSidechain": false}
	line, _ := json.Marshal(moved)
	appendTo(t, sigs["moved"].Hook.Path, string(line)+"\n")
	text, err := os.ReadFile(sigs["unended"].Hook.Path)
	must(t, err)
	write(t, sigs["unended"].Hook.Path, strings.ReplaceAll(string(text), sigs["unended"].Receipt, "another-end"))
	l.start()
	until(t, func() bool {
		r, _, _ := l.statuses(sigs["fits"])
		late, _, _ := l.statuses(sigs["typed"])
		return r == "delivered" && late == "late"
	})
	time.Sleep(time.Second)
	for id, inbox := range inboxes {
		want := 0
		if id == "fits" {
			want = 1
		}
		if n := len(inbox.Got()); n != want {
			t.Errorf("%s: %d sends", id, n)
		}
	}
	for _, id := range []string{"moved", "unended"} {
		l.expect(sigs[id], "ready", "ready")
	}
	l.crash()
	l.start()
	time.Sleep(time.Second)
	if n := len(inboxes["fits"].Got()); n != 1 {
		t.Fatalf("%d sends after a second start", n)
	}
}

// AT7: a prompt or a newer turn during a send. The send never changes the newer turn's receipt.
func TestPushRaces(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ mode, during, receipt, finding string }{
		{pushtest.Accept, "prompt", "delivered", "delivered"},
		{pushtest.Refuse, "prompt", "late", "late"},
		{pushtest.Accept, "turn", "", "delivered"},
		{pushtest.Refuse, "turn", "", "late"},
		{pushtest.Accept, "turn and restart", "", "unconfirmed"},
	} {
		t.Run(tc.mode+" "+tc.during, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			server := pushtest.NewAppServer(t, tc.mode)
			l.appServer(server.Socket)
			sig := l.ready("codex", "a")
			var newer watch.Signal
			away := l.disk.Dir + ".away"
			server.OnNote = func() {
				if tc.during == "prompt" {
					l.typed(sig)
				} else {
					newer = l.ended("codex", "a")
				}
				if tc.during == "turn and restart" {
					// The service stops before it records the result: that write misses the real store.
					must(t, os.Rename(l.disk.Dir, away))
				}
			}
			r := l.runner()
			done := make(chan struct{})
			go func() { defer close(done); _ = r.pushNote("codex", "a") }()
			<-done
			if tc.during == "prompt" {
				must(t, r.retryNotes())
			}
			if tc.during == "turn and restart" {
				must(t, os.RemoveAll(l.disk.Dir))
				must(t, os.Rename(away, l.disk.Dir))
				if _, f, _ := l.statuses(sig); f != "sending" {
					t.Fatalf("finding %q at the stop", f)
				}
				l.start()
				until(t, func() bool { _, f, _ := l.statuses(sig); return f != "sending" })
			}
			l.expect(sig, tc.receipt, tc.finding)
			if tc.during != "prompt" {
				rec, err := readReceipt(l.runner().receiptPath("codex", "a"))
				must(t, err)
				if rec.Key != newer.Hook.Turn || rec.Notice != "" || rec.Note != "" {
					t.Fatalf("the newer receipt changed: %+v", rec)
				}
			}
			if len(server.Notes()) != 1 {
				t.Fatal("more than one send")
			}
		})
	}
}

// killAt ends r's goroutine right after its nth store write, with nothing more saved, as a killed service would.
func killAt(r *runner, n int) {
	writes := 0
	r.disk.Trace = func(w watch.Timing) {
		if w.Change == 0 {
			return
		}
		if writes++; writes == n {
			runtime.Goexit()
		}
	}
}

// AT8: the service stops at each write between the saved finding and its final status, then starts again.
func TestPushRestartAtEachWrite(t *testing.T) {
	t.Parallel()
	mark := func(l *liveWorld, sig watch.Signal, status string) {
		_, err := l.runner().settleFinding(noticeOf(sig), status)
		must(l.t, err)
	}
	// killed pushes a ready note until the push's nth store write.
	killed := func(l *liveWorld, n int, finding string) watch.Signal {
		s := l.ready("codex", "a")
		r, done := l.runner(), make(chan struct{})
		killAt(r, n)
		go func() { defer close(done); _ = r.pushNote("codex", "a") }()
		<-done
		l.expect(s, "sending", finding)
		return s
	}
	hold := func(l *liveWorld, sig watch.Signal) {
		must(l.t, l.runner().receipt("codex", "a", func(r *turnReceipt) error { r.Status = "sending"; return nil }))
	}
	for _, tc := range []struct {
		name  string
		stop  func(*liveWorld) watch.Signal
		sends int
		want  string
	}{
		{"finding saved", func(l *liveWorld) watch.Signal { return l.saved("codex", "a") }, 1, "delivered"},
		{"receipt ready", func(l *liveWorld) watch.Signal { return l.ready("codex", "a") }, 1, "delivered"},
		{"receipt held", func(l *liveWorld) watch.Signal { s := l.ready("codex", "a"); hold(l, s); return s }, 1, "delivered"},
		{"finding claimed", func(l *liveWorld) watch.Signal { return killed(l, 1, "sending") }, 0, "unconfirmed"},
		{"finding delivered", func(l *liveWorld) watch.Signal { return killed(l, 2, "delivered") }, 1, "delivered"},
		{"refused after a prompt", func(l *liveWorld) watch.Signal {
			s := l.ready("codex", "a")
			hold(l, s)
			mark(l, s, "sending")
			l.typed(s)
			mark(l, s, "ready")
			return s
		}, 0, "late"},
		{"prompt before the receipt was ready", func(l *liveWorld) watch.Signal {
			s := l.saved("codex", "a")
			l.typed(s)
			return s
		}, 0, "late"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			server := pushtest.NewAppServer(t, pushtest.Accept)
			l.appServer(server.Socket)
			sig := tc.stop(l)
			l.start()
			until(t, func() bool { r, f, _ := l.statuses(sig); return r == tc.want && f == tc.want })
			time.Sleep(500 * time.Millisecond)
			l.expect(sig, tc.want, tc.want)
			if n := len(server.Notes()); n != tc.sends {
				t.Fatalf("%d sends, want %d", n, tc.sends)
			}
		})
	}
}

// What changes while the push waits to claim the note still stops the send.
func TestPushChecksAgainAfterClaim(t *testing.T) {
	t.Parallel()
	for change, want := range map[string]string{"pause": "ready", "scope": "ready", "prompt": "late"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			server := pushtest.NewAppServer(t, pushtest.Accept)
			l.appServer(server.Socket)
			sig := l.ready("codex", "a")
			r := l.runner()
			r.disk.Trace = func(w watch.Timing) {
				if w.Change == 0 {
					return
				}
				r.disk.Trace = nil
				switch change {
				case "pause":
					must(t, l.disk.Pause("alpha", errors.New("a test")))
				case "scope":
					must(t, privateJSON(filepath.Join(l.state, watch.ScopeFile), map[string]any{"root": l.root, "sources": []string{"beta"}}))
				case "prompt":
					l.send("a", "later", "UserPromptSubmit", "")
				}
			}
			must(t, r.pushNote("codex", "a"))
			if len(server.Notes()) != 0 {
				t.Fatal("sent")
			}
			l.expect(sig, want, want)
			if d, err := l.disk.Read(); err != nil || !d.Notices[noticeOf(sig)].Offered.IsZero() {
				t.Fatal("a note that was not sent has a send time", err)
			}
		})
	}
}

// When the store fails on the claim, no later try sends the note until the finding is surely ready again.
func TestPushClaimError(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	server := pushtest.NewAppServer(t, pushtest.Accept)
	l.appServer(server.Socket)
	sig := l.ready("codex", "a")
	current := filepath.Join(l.disk.Dir, "current")
	good, err := os.ReadFile(current)
	must(t, err)
	write(t, current, "broken")
	if err := l.runner().pushNote("codex", "a"); err == nil {
		t.Fatal("no error")
	}
	must(t, l.runner().retryNotes())
	write(t, current, string(good))
	l.expect(sig, "sending", "ready")
	if len(server.Notes()) != 0 {
		t.Fatal("sent")
	}
}

// A claim that fails once, on a store that then works, leaves the note for the next try and is no failure.
func TestPushClaimErrorRecovers(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	sig := l.ready("codex", "a")
	server := pushtest.NewAppServer(t, pushtest.Accept)
	l.appServer(server.Socket)
	current := filepath.Join(l.disk.Dir, "current")
	good, err := os.ReadFile(current)
	must(t, err)
	write(t, current, "broken")
	r := l.runner()
	r.disk.Trace = func(watch.Timing) {
		r.disk.Trace = nil
		write(t, current, string(good))
	}
	must(t, r.pushNote("codex", "a"))
	l.expect(sig, "ready", "ready")
	must(t, l.runner().retryNotes())
	l.expect(sig, "delivered", "delivered")
	if len(server.Notes()) != 1 {
		t.Fatalf("%d sends", len(server.Notes()))
	}
}

// A receipt that cannot be read may hold a ready note, so its finding stays ready.
func TestUnreadableReceiptKeepsFinding(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	sig := l.ready("codex", "a")
	path := l.runner().receiptPath("codex", "a")
	good, err := os.ReadFile(path)
	must(t, err)
	write(t, path, "broken")
	must(t, l.runner().pushReady())
	write(t, path, string(good))
	l.expect(sig, "ready", "ready")
}

// A push that claims its note after the startup read keeps its finding, though a newer turn holds the receipt.
func TestDropUnheldLeavesOtherResults(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	sending, orphan := l.ready("codex", "a"), l.ready("claude", "r1")
	read, err := l.disk.Read()
	must(t, err)
	r := l.runner()
	_, err = r.settleFinding(noticeOf(sending), "sending")
	must(t, err)
	must(t, r.dropUnheld(read, nil))
	_, claimed, _ := l.statuses(sending)
	_, late, _ := l.statuses(orphan)
	if claimed != "sending" || late != "late" {
		t.Fatalf("running send %q, orphan %q", claimed, late)
	}
}

// AT9: an endpoint or session that recue cannot trust gets nothing, and the note waits.
func TestPushUnsafeEndpoint(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"open folder", "not a socket", "dead process", "reused process", "two files", "linked"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			inbox := pushtest.NewInbox(t)
			socket := inbox.Socket
			switch fault {
			case "open folder":
				must(t, os.Chmod(filepath.Dir(socket), 0o722))
			case "not a socket":
				socket = filepath.Join(t.TempDir(), "file")
				write(t, socket, "")
			case "linked":
				socket = filepath.Join(t.TempDir(), "link")
				must(t, os.Symlink(inbox.Socket, socket))
			}
			file := l.inbox("r1", socket)
			switch fault {
			case "two files":
				l.inbox("r1", socket)
			case "dead process", "reused process":
				b, err := os.ReadFile(file)
				must(t, err)
				var s rec
				must(t, json.Unmarshal(b, &s))
				if fault == "reused process" {
					s["procStart"] = "Tue Dec 29 10:00:00 2026"
				} else {
					gone := exec.Command("true")
					must(t, gone.Run())
					s["pid"] = gone.ProcessState.Pid()
				}
				b, _ = json.Marshal(s)
				write(t, file, string(b))
			}
			sig := l.ready("claude", "r1")
			must(t, l.runner().pushNote("claude", "r1"))
			if fault == "linked" {
				l.expect(sig, "delivered", "delivered")
				until(t, func() bool { return len(inbox.Got()) == 1 })
				return
			}
			l.expect(sig, "ready", "ready")
			if len(inbox.Got()) != 0 {
				t.Fatal("sent")
			}
		})
	}
}

// AT10: a stalled server holds up neither the store nor another session's note, and the push ends in time.
func TestPushStallBlocksNothing(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	server := pushtest.NewAppServer(t, pushtest.Stall)
	l.appServer(server.Socket)
	sig, other := l.ready("codex", "a"), l.ready("codex", "b")
	taken := make(chan struct{})
	server.OnNote = func() { close(taken) }
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- l.runner().pushNote("codex", "a") }()
	<-taken
	step := time.Now()
	must(t, l.disk.Update(func(*watch.LiveData) error { return nil }))
	if d := time.Since(step); d > time.Second {
		t.Fatalf("a store update took %s", d)
	}
	step = time.Now()
	l.typed(other)
	must(t, l.runner().pushNote("codex", "b"))
	if d := time.Since(step); d > time.Second {
		t.Fatalf("another session's late note took %s", d)
	}
	if r, _, _ := l.statuses(other); r != "late" {
		t.Fatalf("another session's note is %q", r)
	}
	select {
	case <-done:
		t.Fatal("the push ended before the server stalled it")
	default:
	}
	must(t, <-done)
	if d := time.Since(start); d > 6*time.Second {
		t.Fatalf("the push took %s", d)
	}
	l.expect(sig, "unconfirmed", "unconfirmed")
}

// Waiting notes are tried side by side: a stalled server for some does not delay the one that can be sent.
func TestWaitingNotesSideBySide(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	server, inbox := pushtest.NewAppServer(t, pushtest.Stall), pushtest.NewInbox(t)
	l.appServer(server.Socket)
	l.inbox("r1", inbox.Socket)
	l.ready("claude", "r1")
	for _, id := range []string{"a", "b", "c", "d"} {
		l.ready("codex", id)
	}
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- l.runner().retryNotes() }()
	until(t, func() bool { return len(inbox.Got()) == 1 })
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("the reachable session waited %s", d)
	}
	must(t, <-done)
	if d := time.Since(start); d > 9*time.Second {
		t.Fatalf("four stalled sends took %s", d)
	}
}

// When a newer turn takes a waiting note's place and the store cannot record it, the error is not lost: the next
// start makes the note late.
func TestReplacedNoteNotSaved(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	sig := l.ready("claude", "r1")
	current := filepath.Join(l.disk.Dir, "current")
	good, err := os.ReadFile(current)
	must(t, err)
	write(t, current, "broken")
	newer := sig
	newer.At, newer.Receipt = time.Now(), "another-end"
	if _, err = l.runner().receiveStop(newer, newer.Writer); err == nil {
		t.Fatal("no error")
	}
	write(t, current, string(good))
	d, err := l.disk.Read()
	must(t, err)
	if got := d.Notices[noticeOf(sig)].TurnStatus; got != "ready" {
		t.Fatalf("finding %q before the next start", got)
	}
	l.start()
	until(t, func() bool { d, _ := l.disk.Read(); return d.Notices[noticeOf(sig)].TurnStatus == "late" })
}

// chain appends records to a Claude transcript in alpha, each one the child of the record before it, also from
// an earlier call.
func (l *liveWorld) chain(id string, recs ...rec) {
	l.t.Helper()
	path := l.claudePath(id, "alpha")
	if _, err := os.Stat(path); err != nil {
		write(l.t, path, "")
	}
	parent := l.paths["last "+id]
	var b strings.Builder
	for _, r := range recs {
		l.items++
		r["parentUuid"], parent = parent, fmt.Sprintf("%s-%d", id, l.items)
		r["uuid"], r["sessionId"], r["cwd"], r["entrypoint"], r["isSidechain"] = parent, id, filepath.Join(l.root, "alpha"), "cli", false
		r["timestamp"] = time.Now().Format(time.RFC3339Nano)
		line, _ := json.Marshal(r)
		b.Write(append(line, '\n'))
	}
	l.paths["last "+id] = parent
	appendTo(l.t, path, b.String())
}

// question is a turn's end: an attachment and a system record, a final reply that asks, and the end record.
func question() []rec {
	last := reply("", "For alpha AC7 omit manifest?")
	last["message"].(rec)["stop_reason"] = "end_turn"
	return []rec{{"type": "attachment", "attachment": rec{"type": "task_reminder"}}, {"type": "system", "subtype": "note"}, last, {"type": "system", "subtype": "turn_duration"}}
}

// AT11 and AT12: the prompt's words survive the records between it and the reply. A turn that another
// session's message started is not judged, even with an older user turn that ended with the same words.
func TestPromptPairingAndNoteTurns(t *testing.T) {
	t.Parallel()
	for _, start := range []string{"prompt", "note"} {
		t.Run(start, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			l.grantAll()
			first := user("", "outline the change")
			if start == "note" {
				l.chain("s1", append([]rec{first}, question()...)...)
				first = user("", "Another Claude session sent a message: "+testNote)
				first["isMeta"], first["origin"] = true, rec{"kind": "peer", "from": "uds:/tmp/x.sock", "body": testNote}
			}
			l.start(conflict)
			l.chain("s1", append([]rec{first}, question()...)...)
			until(t, func() bool {
				return strings.Contains(l.turns(), "session s1") && !strings.Contains(l.turns(), "pending")
			})
			if start == "note" {
				if len(l.calls()) != 0 || !strings.Contains(l.turns(), "no verified turn") {
					t.Fatalf("a turn that a note started was judged: %d calls, %s", len(l.calls()), l.turns())
				}
				return
			}
			if len(l.calls()) != 1 || !strings.Contains(l.lastInput(), "outline the change") || !strings.Contains(l.turns(), " ready") {
				t.Fatalf("%d calls, turns %s", len(l.calls()), l.turns())
			}
		})
	}
}

// AT13: with all sessions in scope, a turn outside Git is judged and gets its note, and a note follows its
// session to another folder.
func TestPushFollowsSession(t *testing.T) {
	t.Parallel()
	for _, where := range []string{"tree", "plain", "moved"} {
		t.Run(where, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			l.grantAll()
			plain := filepath.Join(l.base, "plain")
			must(t, os.MkdirAll(plain, 0o700))
			rel, err := filepath.Rel(l.root, plain)
			must(t, err)
			inbox := pushtest.NewInbox(t)
			l.inbox("s1", inbox.Socket)
			if where != "moved" {
				l.start(conflict)
				cwd := "alpha"
				if where == "plain" {
					cwd = rel
				}
				l.claudeTurn("s1", cwd, cwd, "outline the change", "For alpha AC7 omit manifest?")
				until(t, func() bool { return len(inbox.Got()) == 1 })
				if len(l.calls()) != 1 {
					t.Fatalf("%d calls", len(l.calls()))
				}
				return
			}
			// One session takes the push. The other has no inbox, so its note waits.
			for _, id := range []string{"s1", "s2"} {
				sig := l.ready("claude", id)
				line, _ := json.Marshal(rec{"type": "system", "subtype": "note", "timestamp": time.Now().Format(time.RFC3339Nano), "sessionId": id, "cwd": plain, "isSidechain": false})
				appendTo(t, sig.Hook.Path, string(line)+"\n")
				must(t, l.runner().pushNote("claude", id))
				if id == "s1" {
					l.expect(sig, "delivered", "delivered")
					continue
				}
				l.expect(sig, "ready", "ready")
			}
		})
	}
}

// AT14: what v0.15.6 saved for opt-in and local matches still loads. v0.15.6 wrote the files in testdata, with a
// finding from the year 2100, so that it never expires.
func TestOldOptInStateLoads(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	must(t, os.CopyFS(l.disk.Dir, os.DirFS(filepath.Join("testdata", "v0.15.6"))))
	must(t, os.Rename(filepath.Join(l.disk.Dir, "missing-opt-ins.json"), filepath.Join(l.state, "watch", "missing-opt-ins.json")))
	l.start()
	if log := l.okW(nil, "log"); !strings.Contains(log, "status=local matches") || strings.Contains(log, "/gone") || strings.Contains(log, "opt-in") {
		t.Fatal(log)
	}
	l.okW(nil, "close", "W-0123456789abcdef", "useful", "it helped")
	if log := l.okW(nil, "log"); !strings.Contains(log, "verdict=useful") || !strings.Contains(log, "it helped") {
		t.Fatal(log)
	}
}

// liveRunner is a runner on the user's own client homes, with a store of the test's own. It gives the named
// session's transcript.
func liveRunner(t *testing.T, client, id string) (*runner, string) {
	t.Helper()
	env := os.Environ()
	r := &runner{root: "/", state: t.TempDir(), claudeHome: agent.ClaudeHome(env), codexHome: agent.CodexHome(env), disk: watch.LiveStore{Dir: t.TempDir()}}
	must(t, privateJSON(filepath.Join(r.state, watch.ScopeFile), map[string]string{"allRoot": "/"}))
	pattern := filepath.Join(r.claudeHome, "projects", "*", id+".jsonl")
	if client == "codex" {
		pattern = filepath.Join(r.codexHome, "sessions", "*", "*", "*", "rollout-*-"+id+".jsonl")
	}
	files, err := filepath.Glob(pattern)
	if err != nil || len(files) != 1 {
		t.Fatalf("%d transcripts for %s: %v", len(files), id, err)
	}
	return r, files[0]
}

// pushLive pushes a note with an invented finding through pushable, the check and choice of socket that the
// service uses. It gives the note and a function that reads the records the transcript has gained since.
func pushLive(t *testing.T, client, id string) (string, func() []liveRecord) {
	t.Helper()
	r, path := liveRunner(t, client, id)
	stop, err := lastTurnEnd(path, client, id)
	must(t, err)
	before, err := os.Stat(path)
	must(t, err)
	note := noteText(time.Now(), sampleFinding())
	late, send, why := r.pushable(turnReceipt{Client: client, Session: id, Repo: "/", Sources: []string{"/"}, Stop: time.Now(), Note: note, Event: &stop})
	if late || why != nil {
		t.Fatalf("the session is not idle, or cannot be reached: late %v, %v", late, why)
	}
	result, err := send()
	t.Logf("result: %s %v", result, err)
	must(t, err)
	return note, func() (out []liveRecord) {
		f, err := os.Open(path)
		must(t, err)
		defer f.Close()
		_, err = f.Seek(before.Size(), io.SeekStart)
		must(t, err)
		added, err := io.ReadAll(f)
		must(t, err)
		for line := range strings.SplitSeq(string(added), "\n") {
			var r liveRecord
			if json.Unmarshal([]byte(line), &r) == nil {
				out = append(out, r)
			}
		}
		return out
	}
}

// liveRecord is what the live tests read of a transcript record, from either client.
type liveRecord struct {
	Type, Subtype string
	IsMeta        bool
	Origin        struct{ Kind, Name, Body string }
	Message       struct {
		ID         string
		StopReason string `json:"stop_reason"`
		Content    json.RawMessage
	}
	Payload struct {
		Type, Role, Phase string
		Content           []liveBlock
	}
}

type liveBlock struct{ Type, Text string }

// shownOnce checks what an agent wrote in the turn with a pushed note: its final reply has each line of the
// finding once and not the line for the agent, and its earlier text has none. It gives the rest of the reply.
func shownOnce(t *testing.T, earlier, final, note string) (rest string) {
	t.Helper()
	lines := strings.Split(note, "\n")
	rest = final
	for i, line := range lines {
		want := 1
		if i == len(lines)-1 {
			want = 0
		}
		if n := strings.Count(final, line); n != want {
			t.Errorf("the final reply has it %d times, want %d: %s", n, want, line)
		}
		if strings.Contains(earlier, line) {
			t.Errorf("shown before the final reply: %s", line)
		}
		rest = strings.ReplaceAll(rest, line, "")
	}
	t.Logf("before the final reply:\n%s\nthe final reply:\n%s", earlier, final)
	return rest
}

// lastTurnEnd finds the last turn end in a transcript.
func lastTurnEnd(path, client, id string) (watch.Signal, error) {
	b, err := os.ReadFile(path)
	stop := watch.Signal{Client: client, At: time.Now(), Hook: watch.Hook{Event: "Stop", ID: id, Path: path}}
	for line := range strings.SplitSeq(string(b), "\n") {
		var r struct {
			Type, Subtype, UUID, Cwd string
			Payload                  struct {
				Type, Cwd string
				Turn      string `json:"turn_id"`
			}
		}
		_ = json.Unmarshal([]byte(line), &r)
		if r.Cwd+r.Payload.Cwd != "" {
			stop.Hook.Cwd = r.Cwd + r.Payload.Cwd
		}
		if r.Subtype == "turn_duration" {
			stop.Receipt = r.UUID
		}
		if r.Payload.Type == "task_complete" {
			stop.Hook.Turn = r.Payload.Turn
		}
	}
	return stop, err
}

// [Manual]: RECUE_LIVE_CLAUDE_SESSION names an idle Claude session. The note comes from recue, and the agent shows
// it and runs nothing.
func TestLiveClaudePush(t *testing.T) {
	id := os.Getenv("RECUE_LIVE_CLAUDE_SESSION")
	if id == "" {
		t.Skip("set RECUE_LIVE_CLAUDE_SESSION to an idle session's ID")
	}
	note, read := pushLive(t, "claude", id)
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		named, done := false, false
		var ids, texts []string // each assistant message of the turn
		for _, r := range read() {
			if r.Type == "user" && r.Origin.Kind == "peer" {
				if named = r.IsMeta && r.Origin.Name == "recue" && r.Origin.Body == note; !named {
					t.Fatalf("the note did not come from recue as it is: %+v", r.Origin)
				}
			}
			var blocks []liveBlock
			if r.Type == "assistant" && json.Unmarshal(r.Message.Content, &blocks) == nil {
				for _, b := range blocks {
					if b.Type == "tool_use" {
						t.Fatal("the turn ran a tool")
					}
					if len(ids) == 0 || ids[len(ids)-1] != r.Message.ID {
						ids, texts = append(ids, r.Message.ID), append(texts, "")
					}
					texts[len(texts)-1] += b.Text
				}
			}
			if done = named && r.Subtype == "turn_duration"; done {
				break
			}
		}
		if done && len(texts) > 0 {
			last := len(texts) - 1
			shownOnce(t, strings.Join(texts[:last], "\n"), texts[last], note)
			return
		}
	}
	t.Fatal("the session never finished a turn with the note")
}

// [Manual]: RECUE_LIVE_CODEX_THREAD names an idle Codex session on the shared app server. The note starts no turn.
// The user then asks the session what 17 times 3 is, and the reply shows the note and answers.
func TestLiveCodexPush(t *testing.T) {
	id := os.Getenv("RECUE_LIVE_CODEX_THREAD")
	if id == "" {
		t.Skip("set RECUE_LIVE_CODEX_THREAD to an idle session's ID")
	}
	note, read := pushLive(t, "codex", id)
	time.Sleep(3 * time.Second)
	items := 0
	for _, r := range read() {
		if r.Type == "turn_context" || r.Payload.Type == "task_started" {
			t.Fatal("the note started a turn")
		}
		if r.Type == "response_item" && r.Payload.Role == "developer" && len(r.Payload.Content) == 1 && r.Payload.Content[0].Text == note {
			items++
		}
	}
	if items != 1 {
		t.Fatalf("%d new developer items hold the note", items)
	}
	fmt.Println("Now ask the Codex session: What is 17 times 3?")
	for end := time.Now().Add(5 * time.Minute); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		asked, done, earlier, final := false, false, "", ""
		for _, r := range read() {
			if r.Type == "response_item" && r.Payload.Role == "user" {
				asked = slices.ContainsFunc(r.Payload.Content, func(b liveBlock) bool { return strings.Contains(b.Text, "What is 17 times 3?") })
			}
			if r.Type == "response_item" && strings.HasSuffix(r.Payload.Type, "_call") {
				t.Fatal("the turn ran a tool")
			}
			if r.Type == "response_item" && r.Payload.Role == "assistant" {
				for _, b := range r.Payload.Content {
					if r.Payload.Phase == "final_answer" {
						final += b.Text
					} else {
						earlier += b.Text
					}
				}
			}
			if r.Payload.Type == "task_complete" {
				if !asked {
					t.Fatal("another prompt came first")
				}
				done = true
				break
			}
		}
		if done {
			if !regexp.MustCompile(`(?:^|[^\w.-])51(?:$|[^\w.]|\.(?:\D|$))`).MatchString(shownOnce(t, earlier, final, note)) {
				t.Error("the agent did not answer the prompt")
			}
			return
		}
	}
	t.Fatal("the session finished no turn")
}

// deadSocket leaves a socket file that no process listens on.
func deadSocket(t *testing.T, path string) {
	t.Helper()
	ln, err := listenKeep(path)
	must(t, err)
	must(t, ln.Close())
	if _, err := os.Lstat(path); err != nil {
		t.Fatal(err)
	}
}

func listenKeep(path string) (*net.UnixListener, error) {
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err == nil {
		ln.SetUnlinkOnClose(false)
	}
	return ln, err
}
