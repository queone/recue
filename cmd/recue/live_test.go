package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/push/pushtest"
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

// startLive starts the service with session a running in the root. RECUE_RESCAN is 2s and RECUE_GRACE 5s unless
// an option sets them.
func startLive(t *testing.T, options ...string) *liveWorld {
	t.Helper()
	l := newLive(t)
	l.start(options...)
	return l
}

// newLive makes the world, with session a running in the root, and starts no service.
func newLive(t *testing.T) *liveWorld {
	t.Helper()
	w := newWatchWorld(t, true)
	dir := filepath.Join(w.state, "watch", "store")
	l := &liveWorld{watchWorld: w, disk: watch.LiveStore{Dir: dir}, socket: serviceSocket(dir), locks: map[string]*os.File{}, paths: map[string]string{}}
	// The root is a work tree, and an earlier session's reply there makes its plan a source.
	w.git(w.root, "init", "-q")
	write(t, filepath.Join(w.root, "plan.md"), "- IE1: @s98 keep manifest\n")
	w.claudeSession("root-reader", ".", "cli", reply(time.Now().Add(-time.Hour).Format(time.RFC3339Nano), "@s10 noted"))
	write(t, filepath.Join(w.root, "alpha", "plan.md"), "- IE1: @s99 same-repo decoy\n")
	for _, d := range []string{filepath.Join(l.codex, "sessions", time.Now().Format("2006/01/02")), filepath.Join(l.codex, "thread-writer-locks"), filepath.Join(l.claude, "projects"), filepath.Join(l.claude, "sessions")} {
		must(t, os.MkdirAll(d, 0o700))
	}
	l.thread("a")
	// A recue mcp program or an old hook starts a service of its own; stop any that holds the owner lock after the test's own ends.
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
	exe, e := os.Executable()
	must(l.t, e)
	cmd := exec.Command(exe, "watch-service")
	cmd.Env = append(append(append([]string{}, l.env...), l.extra...), "RECUE_RESCAN=2s", "RECUE_GRACE=5s")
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
	l.send("a", turn, "UserPromptSubmit", "")
	l.send("a", turn, "PostToolUse", "@ac omit manifest "+turn)
	l.send("a", turn, "Stop", "")
}

const conflict = `RECUE_FAKE_ANSWER={"finding":{"decision":"Approve this export","goal":"G1","ac_quote":"omit manifest","goal_quote":"keep manifest","gap":"the manifest would be absent","question":"Is the manifest still required?"}}`

// turns gives the turn receipts as recue log lists them.
func (l *liveWorld) turns() string {
	var b bytes.Buffer
	_ = l.pilot().listTurns(&b)
	return b.String()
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
	// Once the turn names its folder, any folder, the goal is evidence.
	ctx := fmt.Sprintf(`{"type":"turn_context","payload":{"turn_id":"pending","cwd":%q}}`, filepath.Join(l.root, "elsewhere")) + "\n"
	write(t, file, header+task+word+ctx)
	l.plan("two")
	until(t, func() bool { d, _ := l.disk.Read(); return len(d.Notices) == 1 })
	if len(l.calls()) != 1 || !strings.Contains(l.lastInput(), "private pending goal") {
		t.Fatal("wrong recovery")
	}
}

// AT1: in a work tree with no commits, a live finding cites an uncommitted backlog.md idea as a backlog idea.
func TestLiveFindingCitesABacklogIdea(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	must(t, os.Rename(filepath.Join(l.root, "plan.md"), filepath.Join(l.root, "backlog.md")))
	l.start(conflict)
	l.plan("one")
	until(t, func() bool { d, _ := l.disk.Read(); return len(d.Notices) == 1 })
	d, err := l.disk.Read()
	must(t, err)
	for _, n := range d.Notices {
		if !strings.HasPrefix(n.Source, l.root+" backlog IE1, ") {
			t.Fatalf("source: %q", n.Source)
		}
	}
}

// AT2: with both files, the live search reads only backlog.md.
func TestLiveSearchReadsOnlyTheBacklog(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	must(t, os.Rename(filepath.Join(l.root, "plan.md"), filepath.Join(l.root, "backlog.md")))
	write(t, filepath.Join(l.root, "plan.md"), "- IE2: @s97 PLAN-ONLY\n")
	l.start(conflict)
	l.plan("one")
	until(t, func() bool { d, _ := l.disk.Read(); return len(d.Notices) == 1 })
	if in := l.lastInput(); !strings.Contains(in, "keep manifest") || strings.Contains(in, "PLAN-ONLY") {
		t.Fatalf("judge input:\n%s", in)
	}
}

func TestLiveQuestionAndFeedback(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	server := pushtest.NewAppServer(t, pushtest.Accept)
	l.appServer(server.Socket)
	l.start(conflict)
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
		return id != "" && strings.Contains(l.turns(), "turn one delivered")
	})
	if got := server.Notes(); len(got) != 1 || !strings.Contains(string(got[0].Items[0]), " recue private-origin") {
		t.Fatal(got)
	}
	// recue close still closes a watcher finding.
	l.okW(nil, "close", id, "useful", "already settled")
	if _, errs, code := l.run(nil, "close", id, "wrong", "again"); code != 1 || !strings.Contains(errs, "already has a verdict") {
		t.Fatalf("a second close: %d %q", code, errs)
	}
	l.okW(nil, "missed", "alpha/gavel/ac7-manifest.md", ".", "prior evidence")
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

func TestLiveSilentOrOff(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"silence", "bad quote", "off", "late"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var opts []string
			if mode == "bad quote" {
				opts = []string{strings.Replace(conflict, "omit manifest", "unknown quote", 1)}
			}
			if mode == "late" || mode == "off" {
				opts = []string{conflict, "RECUE_FAKE_WAIT_GATE=1"}
			}
			l := startLive(t, opts...)
			l.plan("one")
			until(t, func() bool { return len(l.calls()) > 0 })
			if mode == "off" {
				l.choose(false)
			}
			if mode == "late" {
				l.send("a", "two", "UserPromptSubmit", "")
			}
			write(t, filepath.Join(l.fakeLog, "judge-go"), "ok")
			until(t, func() bool { return l.countLog(notes.KindCallEnd) > 0 })
			until(t, func() bool {
				d, _ := l.disk.Read()
				turns := l.turns()
				switch mode {
				case "off":
					// AT5: turning observation off during a held call gives no note, ends the service after the
					// call, and keeps the saved data.
					_, e := os.Stat(l.socket)
					return len(d.Notices) == 0 && len(d.Trail) > 0 && !strings.Contains(turns, "ready") && os.IsNotExist(e)
				case "late":
					return strings.Contains(turns, "turn one late")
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

func TestLiveAndABacktestShareLastSlot(t *testing.T) {
	t.Parallel()
	l := startLive(t, conflict, "RECUE_FAKE_WAIT_GATE=1")
	l.writeLog(dailyCalls-1, time.Now())
	l.plan("shared")
	until(t, func() bool { return len(l.calls()) == 1 })
	// Another judge, such as a backtest's, finds the lock held before it counts the cap.
	if _, _, _, err := judge(notes.Store{Dir: l.state}, watch.Version{AC: filepath.Join(l.root, "alpha/gavel/ac9-x.md"),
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
func TestUnsafeSocketDirectory(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "socket")
	must(t, os.Mkdir(dir, 0755))
	must(t, os.Chmod(dir, 0755))
	if e := privateEndpoint(filepath.Join(dir, "socket")); e == nil {
		t.Fatal("would connect in a publicly owned folder")
	}
}
func TestLiveRootMiss(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.okW(nil, "missed", "gavel/ac1-test.md", ".", "root evidence")
	if !strings.Contains(w.okW(nil, "log"), "root evidence") {
		t.Fatal("lost root AC miss")
	}
}

func TestLogCountsTrackedSessionsByClient(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	disk := watch.LiveStore{Dir: filepath.Join(w.state, "watch", "store")}
	must(t, disk.Update(func(d *watch.LiveData) error {
		d.Clients["a"] = watch.Client{Client: "codex", Repo: w.root}
		d.Clients["b"] = watch.Client{Client: "codex", Repo: w.root}
		d.Clients["c"] = watch.Client{Client: "claude", Repo: w.root}
		d.Clients["d"] = watch.Client{Client: "claude", Repo: filepath.Join(w.base, "elsewhere")}
		return nil
	}))
	if got := w.okW(nil, "log"); !strings.Contains(got, "tracked sessions: 4 (Claude Code: 2, Codex: 2)\n") {
		t.Fatal(got)
	}
}

// AT3: while observation is off, missed, close and log still work. Log says that observation is off, names a saved
// choice that it cannot read, and shows the records that the 30-day limit keeps.
func TestLogWhileOff(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, false)
	w.okW(nil, "missed", "gavel/ac1-test.md", ".", "keep my feedback")
	disk := watch.LiveStore{Dir: filepath.Join(w.state, "watch", "store")}
	must(t, disk.Update(func(d *watch.LiveData) error {
		d.Misses = append(d.Misses, watch.Miss{Plan: "expired", Repo: w.root, Source: w.root, Time: time.Now().Add(-31 * 24 * time.Hour), Evidence: "expired feedback"})
		d.Notices["W-sent"] = watch.Notice{ID: "W-sent", Repo: w.root, GoalRepo: w.root, Opened: time.Now(), Offered: time.Now(), TurnStatus: "delivered"}
		return nil
	}))
	w.okW(nil, "close", "W-sent", "useful", "closed while off")
	kept := func(got string) {
		t.Helper()
		if !strings.Contains(got, "keep my feedback") || !strings.Contains(got, "verdict=useful") || !strings.Contains(got, "closed while off") ||
			strings.Contains(got, "expired feedback") {
			t.Fatal(got)
		}
	}
	off := "observation is off; run recue install and answer on to start it"
	got := w.okW(nil, "log")
	if !strings.Contains(got, off) {
		t.Fatal(got)
	}
	kept(got)
	choice := filepath.Join(w.state, watch.ChoiceFile)
	for _, invalid := range []string{"{", "{}", "null", `{"on":true,"sources":[]}`} {
		write(t, choice, invalid)
		got = w.okW(nil, "log")
		if !strings.Contains(got, "observation is off: "+choice+" is not valid; run recue install to choose on or off") {
			t.Fatalf("choice %s:\n%s", invalid, got)
		}
		kept(got)
	}
	w.choose(false)
	if got = w.okW(nil, "log"); !strings.Contains(got, off) {
		t.Fatal(got)
	}
	w.choose(true)
	got = w.okW(nil, "log")
	if strings.Contains(got, "observation is off") {
		t.Fatal(got)
	}
	kept(got)
}

func TestWatcherWithholdsAQuestionAfterLossOfProof(t *testing.T) {
	t.Parallel()
	for _, loss := range []string{"truncated", "incomplete", "choice", "off and on"} {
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
			case "choice":
				// AT4 and AT5: a choice that cannot be read is off. The held call gives no note, the service ends
				// after it, and log names the cause.
				choice := filepath.Join(l.state, watch.ChoiceFile)
				write(t, choice, "{")
				if log := l.okW(nil, "log"); !strings.Contains(log, "observation is off: "+choice+" is not valid") {
					t.Fatal(log)
				}
			case "off and on":
				// AT5: observation turned off and on again while the call is held gives no note.
				l.choose(false)
				l.choose(true)
			}
			write(t, filepath.Join(l.fakeLog, "judge-go"), "ok")
			until(t, func() bool { return l.countLog(notes.KindCallEnd) > 0 })
			time.Sleep(time.Second)
			d, e := l.disk.Read()
			must(t, e)
			if len(d.Notices) != 0 || strings.Contains(l.turns(), "ready") {
				t.Fatal("lost proof produced notice")
			}
			if loss == "choice" {
				until(t, func() bool { _, e := os.Stat(l.socket); return os.IsNotExist(e) })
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

// TestExpirySavesOnlyChanges checks that the service's expiry pass rewrites the store only when it ends a
// session or ages something out.
// AT1 (AC23): the service's expiry pass, with no ended session on a store where nothing expires, succeeds and
// leaves the generation as it was, with the service's evidence cache and an evidence part in place.
func TestExpirySavesOnlyChanges(t *testing.T) {
	t.Parallel()
	s := watch.LiveStore{Dir: t.TempDir(), Cache: watch.NewEvidenceCache()}
	if err := s.Update(func(d *watch.LiveData) error {
		d.Compass = []watch.Entry{{Kind: watch.KindMessage, Text: "kept goal", Time: time.Now(), Vecs: [][]float32{{1, 0}}}}
		d.Clients["gone"] = watch.Client{Client: "claude"}
		d.Misses = append(d.Misses, watch.Miss{Plan: "recent", Time: time.Now()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current := func() string {
		b, _ := os.ReadFile(filepath.Join(s.Dir, "current"))
		return string(b)
	}
	before := current()
	if err := ignoreUnchanged(s.Update(expiry(nil))); err != nil || current() != before {
		t.Fatalf("expiry with nothing to do saved the store: %v", err)
	}
	if err := ignoreUnchanged(s.Update(expiry([]string{"gone"}))); err != nil || current() == before {
		t.Fatalf("expiry did not save an ended session: %v", err)
	}
	if err := s.Update(func(d *watch.LiveData) error {
		d.Misses = append(d.Misses, watch.Miss{Plan: "old", Time: time.Now().Add(-31 * 24 * time.Hour)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before = current()
	if err := ignoreUnchanged(s.Update(expiry(nil))); err != nil || current() == before {
		t.Fatalf("expiry did not save an aged-out miss: %v", err)
	}
	d, err := s.Read()
	if err != nil || len(d.Clients) != 0 || len(d.Misses) != 1 || d.Misses[0].Plan != "recent" {
		t.Fatalf("wrong store after expiry: %+v %v", d, err)
	}
}
