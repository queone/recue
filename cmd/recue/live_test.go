package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/watch"
)

type liveWorld struct {
	*watchWorld
	disk    watch.LiveStore
	socket  string
	locks   map[string]*os.File
	paths   map[string]string
	items   int
	service *exec.Cmd
}

// startLive starts the service with session a running in the root. RECUE_RESCAN is 2s unless an option sets it.
func startLive(t *testing.T, options ...string) *liveWorld {
	t.Helper()
	l := newLive(t)
	l.start(options...)
	return l
}

// newLive makes the world, with session a running in the root, and starts no service.
func newLive(t *testing.T) *liveWorld {
	t.Helper()
	w := newWatchWorld(t, ".", "alpha")
	dir := filepath.Join(w.state, "watch", notes.RootKey(w.root))
	l := &liveWorld{watchWorld: w, disk: watch.LiveStore{Dir: dir}, socket: filepath.Join("/tmp", fmt.Sprintf("recue-%d-%s", os.Getuid(), notes.RootKey(dir)), "live.sock"), locks: map[string]*os.File{}, paths: map[string]string{}}
	write(t, filepath.Join(w.root, "plan.md"), "- IE1: @s98 keep manifest\n")
	write(t, filepath.Join(w.root, "alpha", "plan.md"), "- IE1: @s99 same-repo decoy\n")
	for _, d := range []string{filepath.Join(l.codex, "sessions", time.Now().Format("2006/01/02")), filepath.Join(l.codex, "thread-writer-locks"), filepath.Join(l.claude, "projects"), filepath.Join(l.claude, "sessions")} {
		must(t, os.MkdirAll(d, 0o700))
	}
	l.thread("a")
	// A prompt hook starts a service of its own; stop any that holds the owner lock after the test's own ends.
	t.Cleanup(func() {
		owner := filepath.Join(filepath.Dir(l.socket), "owner")
		for range 50 {
			if f, err := os.Open(owner); err == nil {
				if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
					b, _ := io.ReadAll(f)
					if pid, _ := strconv.Atoi(strings.TrimSpace(string(b))); pid > 1 {
						_ = syscall.Kill(pid, syscall.SIGKILL)
					}
				}
				f.Close()
			}
			time.Sleep(20 * time.Millisecond)
		}
		os.RemoveAll(filepath.Dir(l.socket))
	})
	t.Cleanup(func() {
		if t.Failed() {
			b, _ := os.ReadFile(filepath.Join(l.disk.Dir, "timings"))
			d, _ := l.disk.Read()
			t.Logf("timings:\n%s\nturns: %s\nincomplete: %q paused: %q counts: %v", b, l.turns(), d.Incomplete, l.disk.Paused(), d.Counts)
			out, _ := exec.Command("lsof", filepath.Join(l.state, "event.lock")).CombinedOutput()
			lock, _ := os.ReadFile(filepath.Join(l.state, "event.lock"))
			ledger, _ := os.ReadFile(filepath.Join(l.state, "log.jsonl"))
			files, _ := filepath.Glob(filepath.Join(l.fakeLog, "*"))
			t.Logf("DEBUG lock holders:\n%s\n%s\nledger:\n%s\nfake: %v", out, lock, ledger, files)
		}
	})
	return l
}

// start starts the service and waits until its first scan is done.
func (l *liveWorld) start(options ...string) {
	l.t.Helper()
	if scope, err := watch.LoadScope(l.state, l.root); err == nil && scope.AllRoot != "" {
		l.socket = serviceSocket(filepath.Join(l.state, "watch", "sessions"))
	}
	exe, e := os.Executable()
	must(l.t, e)
	cmd := exec.Command(exe, "watch-service")
	cmd.Env = append(append(append([]string{}, l.env...), l.extra...), "RECUE_RESCAN=2s")
	cmd.Env = append(append(cmd.Env, options...), "RECUE_TEST_ROLE=recue")
	cmd.Dir = l.root
	must(l.t, cmd.Start())
	l.service = cmd
	l.t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait(); os.RemoveAll(filepath.Dir(l.socket)) })
	until(l.t, func() bool { _, e := os.Stat(l.socket); return e == nil })
}

// crash kills the service as a crash would, leaving its store and receipts as they were.
func (l *liveWorld) crash() {
	l.t.Helper()
	_ = l.service.Process.Kill()
	_ = l.service.Wait()
	os.Remove(l.socket)
}

func until(t *testing.T, ready func() bool) {
	t.Helper()
	end := time.Now().Add(12 * time.Second)
	for time.Now().Before(end) {
		if ready() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for live state")
}

// thread starts a running Codex session id in the root: its rollout and its held writer lock.
func (l *liveWorld) thread(id string) string {
	if path, ok := l.paths[id]; ok {
		return path
	}
	path := filepath.Join(l.codex, "sessions", time.Now().Format("2006/01/02"), "rollout-2026-12-29T00-00-00-"+id+".jsonl")
	meta, _ := json.Marshal(rec{"type": "session_meta", "timestamp": time.Now().Format(time.RFC3339Nano), "payload": rec{"id": id,
		"cwd": l.root, "originator": "codex-tui", "source": "cli", "thread_source": "user"}})
	write(l.t, path, string(meta)+"\n")
	l.paths[id] = path
	l.hold(id)
	return path
}

// hold takes session id's writer lock, as Codex does while the session is loaded.
func (l *liveWorld) hold(id string) {
	f, e := os.OpenFile(filepath.Join(l.codex, "thread-writer-locks", id+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	must(l.t, e)
	must(l.t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX))
	l.locks[id] = f
	l.t.Cleanup(func() { f.Close() })
}

// end unloads session id: Codex releases and removes its writer lock.
func (l *liveWorld) end(id string) {
	if f, ok := l.locks[id]; ok {
		must(l.t, os.Remove(f.Name()))
		f.Close()
		delete(l.locks, id)
	}
}

// send appends to session id's rollout the lines Codex writes for event: a prompt, a write of the AC with the
// text plan, or a turn end with the reply "Awaiting Implement.".
func (l *liveWorld) send(id, turn, event, plan string) {
	l.t.Helper()
	path := l.thread(id)
	cwd := filepath.Join(l.root, "alpha")
	now := func() string { return time.Now().Format(time.RFC3339Nano) }
	var lines []rec
	switch event {
	case "UserPromptSubmit":
		lines = []rec{
			{"type": "event_msg", "timestamp": now(), "payload": rec{"type": "task_started", "turn_id": turn}},
			{"type": "turn_context", "timestamp": now(), "payload": rec{"turn_id": turn, "cwd": cwd}},
			{"type": "response_item", "timestamp": now(), "payload": rec{"type": "message", "role": "user", "content": []rec{{"type": "input_text", "text": "prompt " + turn}}}},
			{"type": "event_msg", "timestamp": now(), "payload": rec{"type": "item_completed", "turn_id": turn, "item": rec{"type": "UserMessage", "id": "user-" + turn}}},
		}
	case "PostToolUse":
		file := filepath.Join(cwd, "gavel", "ac7-manifest.md")
		write(l.t, file, plan+"\n")
		l.items++
		lines = []rec{{"type": "event_msg", "timestamp": now(), "payload": rec{"type": "item_completed", "turn_id": turn, "item": rec{
			"type": "FileChange", "id": fmt.Sprintf("patch-%d", l.items), "status": "completed", "changes": rec{file: rec{"type": "add", "content": plan + "\n"}}}}}}
	case "Stop":
		lines = []rec{
			{"type": "response_item", "timestamp": now(), "payload": rec{"type": "message", "role": "assistant", "phase": "final_answer", "content": []rec{{"type": "output_text", "text": "Awaiting Implement."}}}},
			{"type": "event_msg", "timestamp": now(), "payload": rec{"type": "task_complete", "turn_id": turn, "last_agent_message": "Awaiting Implement."}},
		}
	}
	var b strings.Builder
	for _, line := range lines {
		raw, _ := json.Marshal(line)
		b.Write(append(raw, '\n'))
	}
	appendTo(l.t, path, b.String())
}
func (l *liveWorld) plan(turn string) {
	p := pilot{root: l.root, state: l.state, disk: l.disk}
	must(l.t, p.setOpt(filepath.Join(l.root, "alpha"), true))
	l.send("a", turn, "UserPromptSubmit", "")
	l.send("a", turn, "PostToolUse", "@ac omit manifest "+turn)
	l.send("a", turn, "Stop", "")
}

const conflict = `RECUE_FAKE_ANSWER={"finding":{"decision":"Approve this export","goal":"G1","ac_quote":"omit manifest","goal_quote":"keep manifest","gap":"the manifest would be absent","question":"Is the manifest still required?"}}`

// turns gives the turn receipts as recue log lists them.
func (l *liveWorld) turns() string {
	var b bytes.Buffer
	_ = pilot{root: l.root, state: l.state, disk: l.disk}.listTurns(&b)
	return b.String()
}

// hook runs recue hook client with payload on its input and gives its output.
func (l *liveWorld) hook(client string, h watch.Hook) string {
	l.t.Helper()
	exe, err := os.Executable()
	must(l.t, err)
	payload, err := json.Marshal(h)
	must(l.t, err)
	cmd := exec.Command(exe, "hook", client)
	cmd.Dir = l.root
	cmd.Env = append(append(append([]string{}, l.env...), l.extra...), "RECUE_TEST_ROLE=recue")
	cmd.Stdin = bytes.NewReader(payload)
	out, err := cmd.Output()
	must(l.t, err)
	return string(out)
}

// prompt runs the prompt hook of session a's turn in alpha and gives the note it collected.
func (l *liveWorld) prompt(turn string) string {
	return l.hook("codex", watch.Hook{Event: "UserPromptSubmit", ID: "a", Turn: turn, Cwd: filepath.Join(l.root, "alpha"), Path: l.thread("a")})
}

func TestPendingCodexFolderBlocksJudge(t *testing.T) {
	t.Parallel()
	l := startLive(t, conflict)
	file := filepath.Join(l.codex, "sessions", "pending.jsonl")
	header := fmt.Sprintf(`{"type":"session_meta","timestamp":%q,"payload":{"id":"pending","cwd":%q,"originator":"codex-tui","source":"cli","thread_source":"user"}}`, time.Now().Format(time.RFC3339Nano), l.root) + "\n"
	task := `{"type":"event_msg","payload":{"type":"task_started","turn_id":"pending"}}` + "\n"
	word := fmt.Sprintf(`{"type":"response_item","timestamp":%q,"payload":{"type":"message","role":"user","content":"private pending goal"}}`, time.Now().Format(time.RFC3339Nano)) + "\n"
	write(t, file, header+task+word)
	l.plan("one")
	until(t, func() bool { return strings.Contains(l.turns(), "turn one no verified turn") })
	d, err := l.disk.Read()
	must(t, err)
	if d.Incomplete == "" || len(l.calls()) != 0 {
		t.Fatal("judged incomplete scope")
	}
	ctx := fmt.Sprintf(`{"type":"turn_context","payload":{"turn_id":"pending","cwd":%q}}`, filepath.Join(l.root, "excluded")) + "\n"
	write(t, file, header+task+word+ctx)
	l.plan("two")
	until(t, func() bool { d, _ := l.disk.Read(); return len(d.Notices) == 1 })
	if len(l.calls()) != 1 || strings.Contains(l.lastInput(), "private pending goal") {
		t.Fatal("wrong recovery or scope")
	}
}

type interruptedTerminal int

func (w interruptedTerminal) Write([]byte) (int, error) { return int(w), io.ErrClosedPipe }

// localPlan sends session a's turn with a plan write in alpha, which is not opted in.
func (l *liveWorld) localPlan(turn string) {
	l.send("a", turn, "UserPromptSubmit", "")
	l.send("a", turn, "PostToolUse", "@ac omit manifest "+turn)
	l.send("a", turn, "Stop", "")
}

func TestReconnectAfterFailedTerminalWrite(t *testing.T) {
	t.Parallel()
	for _, count := range []int{0, 1} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			l := startLive(t, conflict)
			l.localPlan("one")
			until(t, func() bool { d, _ := l.disk.Read(); return len(d.Notices) == 1 })
			p := pilot{root: l.root, state: l.state, disk: l.disk}
			if p.show(interruptedTerminal(count)) == nil {
				t.Fatal("terminal failure hidden")
			}
			var after bytes.Buffer
			must(t, p.show(&after))
			must(t, p.show(&after))
			want := 0
			if count == 0 {
				want = 1
			}
			if strings.Count(after.String(), "Local matches") != want || len(l.calls()) != 0 {
				t.Fatalf("reconnect after %d bytes: %q, %d calls", count, after.String(), len(l.calls()))
			}
		})
	}
}

func TestLiveQuestionAndFeedback(t *testing.T) {
	t.Parallel()
	l := startLive(t, conflict)
	l.plan("one")
	var id string
	until(t, func() bool {
		d, e := l.disk.Read()
		if e != nil {
			return false
		}
		for k := range d.Notices {
			id = k
		}
		return id != "" && strings.Contains(l.turns(), "turn one ready")
	})
	note := l.prompt("two")
	if !strings.Contains(note, "keep manifest") || !strings.Contains(note, watch.PrivateOrigin) {
		t.Fatal(note)
	}
	if again := l.prompt("three"); again != "" {
		t.Fatal("note delivered twice")
	}
	// recue close still closes a watcher finding.
	l.okW(nil, "close", id, "useful", "already settled")
	if _, errs, code := l.run(nil, "close", id, "wrong", "again"); code != 1 || !strings.Contains(errs, "already has a verdict") {
		t.Fatalf("a second close: %d %q", code, errs)
	}
	l.okW(nil, "missed", "alpha/gavel/ac7-manifest.md", ".", "prior evidence")
	until(t, func() bool { return strings.Contains(l.okW(nil, "log"), "display delay=") })
	log := l.okW(nil, "log")
	for _, s := range []string{"verdict=useful", "already settled", "prior evidence", "status=delivered"} {
		if !strings.Contains(log, s) {
			t.Fatal(log)
		}
	}
	if n := len(l.calls()); n != 1 || strings.Contains(l.lastInput(), "same-repo decoy") {
		t.Fatalf("%d calls, or own plan reached judge", n)
	}
}

func TestLiveSilentOrRevoked(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"silence", "bad quote", "revoke", "late"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var opts []string
			if mode == "bad quote" {
				opts = []string{strings.Replace(conflict, "omit manifest", "unknown quote", 1)}
			}
			if mode == "late" || mode == "revoke" {
				opts = []string{conflict, "RECUE_FAKE_WAIT_GATE=1"}
			}
			l := startLive(t, opts...)
			l.plan("one")
			until(t, func() bool { return len(l.calls()) > 0 })
			if mode == "revoke" {
				l.scope("alpha")
			}
			if mode == "late" {
				l.prompt("two")
			}
			write(t, filepath.Join(l.fakeLog, "judge-go"), "ok")
			until(t, func() bool { return l.countLog(notes.KindCallEnd) > 0 })
			until(t, func() bool {
				d, _ := l.disk.Read()
				turns := l.turns()
				switch mode {
				case "revoke":
					for _, g := range d.Compass {
						if g.Repo == "." {
							return false
						}
					}
					return len(d.Notices) == 0
				case "late":
					return strings.Contains(turns, "turn one late") && l.prompt("three") == ""
				case "silence":
					return len(d.Notices) == 0 && strings.Contains(turns, "turn one no finding")
				}
				return len(d.Notices) == 0 && strings.Contains(turns, "turn one") && strings.Contains(turns, "quote")
			})
		})
	}
}
func TestLiveClaimsAndBusyLock(t *testing.T) {
	t.Parallel()
	l := startLive(t)
	store := notes.Store{Dir: l.state}
	lock, e := store.LockEvent(time.Now())
	must(t, e)
	l.plan("one")
	until(t, func() bool { return strings.Contains(l.turns(), "another recue judge call") })
	lock.Release()
	l.plan("two")
	until(t, func() bool { return l.countLog(notes.KindCallEnd) == 1 })
	// The same turn again: its reply was seen, so it gets no second call.
	l.plan("two")
	l.send("a", "three", "UserPromptSubmit", "")
	until(t, func() bool { d, _ := l.disk.Read(); return d.Clients["a"].Turn == "three" })
	if len(l.calls()) != 1 {
		t.Fatal("duplicate call")
	}
}

// AT2: a session is tracked while its client reports it running, and the service ends when none in the root runs.
func TestLiveServiceLifetime(t *testing.T) {
	t.Parallel()
	l := startLive(t)
	l.send("a", "1", "UserPromptSubmit", "")
	l.send("b", "2", "UserPromptSubmit", "")
	until(t, func() bool { d, _ := l.disk.Read(); return len(d.Clients) == 2 })
	l.end("a")
	until(t, func() bool { d, _ := l.disk.Read(); return len(d.Clients) == 1 })
	l.end("b")
	until(t, func() bool { _, e := os.Stat(l.socket); return os.IsNotExist(e) })
}

func TestLiveAndABacktestShareLastSlot(t *testing.T) {
	t.Parallel()
	l := startLive(t, conflict, "RECUE_FAKE_WAIT_GATE=1")
	l.writeLog(dailyCalls-1, time.Now())
	l.plan("shared")
	until(t, func() bool { return len(l.calls()) == 1 })
	// Another judge, such as a backtest's, finds the lock held before it counts the cap.
	if _, _, _, err := judge(notes.Store{Dir: l.state}, l.root, watch.Version{AC: "alpha/gavel/ac9-x.md",
		Time: time.Now()}, nil); !errors.Is(err, notes.ErrBusy) {
		t.Fatalf("a second judge did not reach the shared lock: %v", err)
	}
	if n := l.countLog(notes.KindCallStart); n != dailyCalls {
		t.Fatalf("recorded %d reservations, want %d", n, dailyCalls)
	}
	write(t, filepath.Join(l.fakeLog, "judge-go"), "ok")
	until(t, func() bool { return l.countLog(notes.KindCallEnd) > 0 })
	if n := len(l.calls()); n != 1 {
		t.Fatalf("expected one shared call, got %d", n)
	}
}
func TestUnscopedHookDoesNoWork(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, "alpha")
	wh := watch.Hook{Event: "UserPromptSubmit", ID: "outside", Cwd: w.root, Path: "does-not-exist"}
	b, e := json.Marshal(wh)
	must(t, e)
	p := pilot{root: w.root, state: w.state, disk: watch.LiveStore{Dir: filepath.Join(w.state, "watch")}}
	must(t, p.hook("claude", bytes.NewReader(b)))
	if _, e = os.Stat(p.disk.Dir); !os.IsNotExist(e) || len(w.calls()) != 0 || w.embedRuns() != 0 {
		t.Fatal("outside hook created watcher state or started work")
	}
}

func TestUnsafeSocketDirectory(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "socket")
	must(t, os.Mkdir(dir, 0755))
	must(t, os.Chmod(dir, 0755))
	if e := privateEndpoint(filepath.Join(dir, "socket")); e == nil {
		t.Fatal("would send hook into publicly owned namespace")
	}
}
func TestLiveWithdrawnGoalBeforeDisplay(t *testing.T) {
	t.Parallel()
	l := startLive(t, conflict)
	l.localPlan("one")
	until(t, func() bool { d, _ := l.disk.Read(); return len(d.Notices) == 1 })
	write(t, filepath.Join(l.root, "plan.md"), "# No current goals\n")
	p := pilot{root: l.root, state: l.state, disk: l.disk}
	var out bytes.Buffer
	must(t, p.show(&out))
	if out.Len() != 0 {
		t.Fatal("displayed a withdrawn idea")
	}
}
func TestLiveRootMiss(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, ".")
	w.okW(nil, "missed", "gavel/ac1-test.md", ".", "root evidence")
	if !strings.Contains(w.okW(nil, "log"), "root evidence") {
		t.Fatal("lost root AC miss")
	}
}

func TestLogCountsTrackedSessionsByClient(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, ".")
	disk := watch.LiveStore{Dir: filepath.Join(w.state, "watch", notes.RootKey(w.root))}
	must(t, disk.Update(func(d *watch.LiveData) error {
		d.Clients["a"] = watch.Client{Client: "codex", Repo: "."}
		d.Clients["b"] = watch.Client{Client: "codex", Repo: "."}
		d.Clients["c"] = watch.Client{Client: "claude", Repo: "."}
		d.Clients["excluded"] = watch.Client{Client: "claude", Repo: "other"}
		return nil
	}))
	if got := w.okW(nil, "log"); !strings.Contains(got, "tracked sessions: 3 (Claude Code: 1, Codex: 2)\n") {
		t.Fatal(got)
	}
}

func TestScopeRecoveryAndOfflineExpiry(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, ".")
	w.okW(nil, "missed", "gavel/ac1-test.md", ".", "keep my feedback")
	dir := filepath.Join(w.state, "watch", notes.RootKey(w.root))
	disk := watch.LiveStore{Dir: dir}
	must(t, disk.Update(func(d *watch.LiveData) error {
		d.Misses = append(d.Misses, watch.Miss{Plan: "expired", Repo: ".", Source: ".", Time: time.Now().Add(-31 * 24 * time.Hour), Evidence: "expired feedback"})
		return nil
	}))
	for _, invalid := range []string{"{", "{}", "null"} {
		write(t, filepath.Join(w.state, watch.ScopeFile), invalid)
		_, _, code := w.run(nil, "log")
		if code == 0 {
			t.Fatalf("accepted scope %s", invalid)
		}
	}
	w.scope(".")
	got := w.okW(nil, "log")
	if !strings.Contains(got, "keep my feedback") || strings.Contains(got, "expired feedback") {
		t.Fatal(got)
	}
}
func TestWatcherWithholdsAQuestionAfterLossOfProof(t *testing.T) {
	t.Parallel()
	for _, loss := range []string{"truncated", "incomplete", "scope"} {
		t.Run(loss, func(t *testing.T) {
			t.Parallel()
			l := startLive(t, conflict, "RECUE_FAKE_WAIT_GATE=1")
			l.plan("one")
			until(t, func() bool { return len(l.calls()) == 1 })
			switch loss {
			case "truncated":
				write(t, l.thread("a"), "")
			case "incomplete":
				must(t, l.disk.Update(func(d *watch.LiveData) error { d.Incomplete = "read failed"; return nil }))
			case "scope":
				write(t, filepath.Join(l.state, watch.ScopeFile), "{")
				_, _, code := l.run(nil, "log")
				if code == 0 {
					t.Fatal("accepted invalid scope")
				}
				l.scope(".", "alpha")
			}
			write(t, filepath.Join(l.fakeLog, "judge-go"), "ok")
			until(t, func() bool { return l.countLog(notes.KindCallEnd) > 0 })
			time.Sleep(time.Second)
			d, e := l.disk.Read()
			must(t, e)
			if len(d.Notices) != 0 || strings.Contains(l.turns(), "ready") {
				t.Fatal("lost proof produced notice")
			}
		})
	}
}

func TestStopRefreshRedactsInvalidTranscript(t *testing.T) {
	t.Parallel()
	l := startLive(t)
	l.codexSession("bad", "alpha")
	path := filepath.Join(l.codex, "sessions", "2026", "12", "01", "rollout-bad.jsonl")
	appendTo(t, path, `{"type":"response_item","timestamp":"private-fixture-timestamp","payload":{"type":"message","role":"user","content":"private-fixture-message"}}`+"\n")
	l.plan("one")
	until(t, func() bool { d, _ := l.disk.Read(); return strings.Contains(d.Incomplete, "invalid transcript record") })
	got := l.okW(nil, "log")
	if !strings.Contains(got, "invalid transcript record") || strings.Contains(got, "private-fixture") || len(l.calls()) != 0 {
		t.Fatal("unexpected ingestion diagnostic or judge call")
	}
}
func TestDeliverNamesTheFailedStep(t *testing.T) {
	t.Parallel()
	dir, e := os.MkdirTemp("/tmp", "recue-deliver-")
	must(t, e)
	t.Cleanup(func() { os.RemoveAll(dir) })
	cases := []struct {
		name, want string
		serve      func(net.Conn)
	}{
		{"silent", "no greeting, so the event was not sent", func(net.Conn) {}},
		{"late", "the event was sent but no reply came", func(c net.Conn) {
			_, _ = c.Write([]byte{1})
			var sig watch.Signal
			_ = json.NewDecoder(c).Decode(&sig)
		}},
		{"refused", "the watcher refused the event", func(c net.Conn) {
			_, _ = c.Write([]byte{1})
			var sig watch.Signal
			if json.NewDecoder(c).Decode(&sig) == nil {
				_, _ = c.Write([]byte{0})
			}
		}},
		{"prompt", "", func(c net.Conn) {
			_, _ = c.Write([]byte{1})
			var sig watch.Signal
			if json.NewDecoder(c).Decode(&sig) == nil && sig.Hook.ID == "s" {
				_, _ = c.Write([]byte{1})
			}
		}},
	}
	for _, tc := range cases {
		socket := filepath.Join(dir, tc.name+".sock")
		l, e := net.Listen("unix", socket)
		must(t, e)
		done := make(chan struct{})
		go func() {
			defer close(done)
			c, e := l.Accept()
			if e != nil {
				return
			}
			tc.serve(c)
			time.Sleep(300 * time.Millisecond)
			c.Close()
		}()
		e = deliver(socket, watch.Signal{Hook: watch.Hook{ID: "s"}}, time.Now().Add(200*time.Millisecond))
		<-done
		l.Close()
		if tc.want == "" && e != nil || tc.want != "" && (e == nil || !strings.Contains(e.Error(), tc.want)) {
			t.Fatalf("%s: got %v, want %q", tc.name, e, tc.want)
		}
	}
	if e := deliver(filepath.Join(dir, "absent.sock"), watch.Signal{}, time.Now().Add(time.Second)); e == nil || !strings.Contains(e.Error(), "could not connect") {
		t.Fatalf("absent socket: %v", e)
	}
}

// The follower logs the timing of each event it records. A paused prompt recovers and records in one transaction.
func TestTimingLogSplitsAFollowedEvent(t *testing.T) {
	t.Parallel()
	l := startLive(t)
	l.send("a", "1", "UserPromptSubmit", "")
	until(t, func() bool { d, _ := l.disk.Read(); return d.Clients["a"].Turn == "1" })
	must(t, l.disk.Pause("alpha", errors.New("test gap")))
	l.send("a", "2", "UserPromptSubmit", "")
	until(t, func() bool { d, _ := l.disk.Read(); return d.Clients["a"].Turn == "2" && l.disk.Paused() == "" })
	path := filepath.Join(l.disk.Dir, "timings")
	var lines []string
	until(t, func() bool {
		b, _ := os.ReadFile(path)
		lines = nil
		for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
			if strings.Contains(line, "UserPromptSubmit codex session a") {
				lines = append(lines, line)
			}
		}
		return len(lines) >= 2
	})
	first, second := lines[0], lines[1]
	if !strings.Contains(first, `turn "1": follow; record wait `) || strings.Contains(first, "recover") || !strings.Contains(first, "; done after ") {
		t.Fatalf("first line %q", first)
	}
	if !strings.Contains(second, `turn "2"`) || strings.Count(second, " wait ") != 1 || !strings.Contains(second, "; record wait ") {
		t.Fatalf("paused line %q", second)
	}
	if st, e := os.Stat(path); e != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("timing log mode: %v %v", st, e)
	}
}

func TestTimingLogKeepsTwoBoundedFiles(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "timings")
	log := timingLog{path: path}
	long := strings.Repeat("x", 2000)
	for range 2 * timingLimit / 1000 {
		log.add("%s", long)
	}
	for _, p := range []string{path, path + ".1"} {
		st, e := os.Stat(p)
		if e != nil || st.Size() > timingLimit+1100 {
			t.Fatalf("%s: %v %v", p, st, e)
		}
	}
	b, _ := os.ReadFile(path)
	for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		if len(line) > 1024 {
			t.Fatalf("line of %d bytes", len(line))
		}
	}
}

// refusingService answers every event on socket with the reply byte answer and counts accepts.
func refusingService(t *testing.T, socket string, answer byte) chan int {
	t.Helper()
	ln, e := net.Listen("unix", socket)
	must(t, e)
	t.Cleanup(func() { ln.Close() })
	accepts := make(chan int, 1)
	go func() {
		n := 0
		defer func() { accepts <- n }()
		ln.(*net.UnixListener).SetDeadline(time.Now().Add(1500 * time.Millisecond))
		for {
			c, e := ln.Accept()
			if e != nil {
				return
			}
			n++
			_, _ = c.Write([]byte{1})
			var sig watch.Signal
			if json.NewDecoder(c).Decode(&sig) == nil {
				_, _ = c.Write([]byte{answer})
			}
			c.Close()
		}
	}()
	return accepts
}

// A refused hook warns once and neither retries nor starts the service. It pauses only
// when the service says its own pause failed, and says when its pause fails too.
func TestHookRefusalWarnsOnce(t *testing.T) {
	t.Parallel()
	dir, e := os.MkdirTemp("/tmp", "recue-refuse-")
	must(t, e)
	t.Cleanup(func() { os.RemoveAll(dir) })
	blocked := filepath.Join(dir, "file")
	must(t, os.WriteFile(blocked, nil, 0600))
	for i, tc := range []struct {
		answer    byte
		store     string
		want, gap string
	}{
		{replyRefused, filepath.Join(dir, "paused-by-service"), "could not record UserPromptSubmit; see recue watch", ""},
		{replyRefusedUnpaused, filepath.Join(dir, "paused-by-hook"), "could not record UserPromptSubmit; see recue watch", "could not record"},
		{replyRefusedUnpaused, filepath.Join(blocked, "store"), "and could not pause observation", ""},
	} {
		socket := filepath.Join(dir, fmt.Sprintf("%d.sock", i))
		accepts := refusingService(t, socket, tc.answer)
		p := pilot{socket: socket, disk: watch.LiveStore{Dir: tc.store}}
		launched := 0
		e := p.send(watch.Signal{Hook: watch.Hook{ID: "s", Event: "UserPromptSubmit"}}, "alpha", time.Now().Add(time.Second), func() error { launched++; return nil })
		if e == nil || !strings.Contains(e.Error(), tc.want) {
			t.Fatalf("case %d: got %v", i, e)
		}
		if n := <-accepts; n != 1 || launched != 0 {
			t.Fatalf("case %d: hook connected %d times and started the service %d times", i, n, launched)
		}
		if gap := p.disk.Paused(); tc.gap == "" && gap != "" && !strings.Contains(gap, "not a directory") || tc.gap != "" && !strings.Contains(gap, tc.gap) {
			t.Fatalf("case %d: pause %q", i, gap)
		}
	}
}

func TestPlanStopOutsideOptInStaysLocal(t *testing.T) {
	t.Parallel()
	l := startLive(t, conflict)
	l.localPlan("one")
	until(t, func() bool { d, err := l.disk.Read(); return err == nil && len(d.Notices) > 0 })
	p := pilot{root: l.root, state: l.state, disk: l.disk}
	var terminal bytes.Buffer
	must(t, p.show(&terminal))
	if len(l.calls()) != 0 || !strings.Contains(terminal.String(), "Local matches") || !strings.Contains(terminal.String(), "keep manifest") {
		t.Fatal(terminal.String())
	}
}
