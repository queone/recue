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
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/queone/rede/internal/notes"
	"github.com/queone/rede/internal/watch"
)

type liveWorld struct {
	*watchWorld
	disk   watch.LiveStore
	socket string
	pid    int
	stamp  string
}

func startLive(t *testing.T, options ...string) *liveWorld {
	t.Helper()
	w := newWatchWorld(t, ".", "alpha")
	dir := filepath.Join(w.state, "watch", notes.RootKey(w.root))
	l := &liveWorld{watchWorld: w, disk: watch.LiveStore{Dir: dir}, socket: filepath.Join("/tmp", fmt.Sprintf("rede-%d-%s", os.Getuid(), notes.RootKey(dir)), "live.sock"), pid: os.Getpid()}
	_, _, l.stamp = procInfo(l.pid)
	write(t, filepath.Join(w.root, "plan.md"), "- IE1: @s98 keep manifest\n")
	write(t, filepath.Join(w.root, "alpha", "plan.md"), "- IE1: @s99 same-repo decoy\n")
	exe, e := os.Executable()
	must(t, e)
	cmd := exec.Command(exe, "watch-service")
	cmd.Env = append(append(append([]string{}, w.env...), w.extra...), options...)
	cmd.Env = append(cmd.Env, "REDE_TEST_ROLE=rede")
	cmd.Dir = w.root
	must(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait(); os.RemoveAll(filepath.Dir(l.socket)) })
	until(t, func() bool { _, e := os.Stat(l.socket); return e == nil })
	return l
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
func (l *liveWorld) send(id, turn, event, plan string) {
	l.t.Helper()
	h := watch.Hook{ID: id, Turn: turn, Cwd: filepath.Join(l.root, "alpha"), Path: filepath.Join(l.base, "synthetic.jsonl"), Event: event, Last: "Awaiting Implement."}
	write(l.t, h.Path, fmt.Sprintf(`{"type":"turn_context","payload":{"turn_id":%q,"cwd":%q}}
{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":%q}]}}
`, turn, h.Cwd, h.Last))
	if event == "PostToolUse" {
		path := "gavel/ac7-manifest.md"
		h.Tool = "apply_patch"
		h.ToolID = "inner"
		h.Input, _ = json.Marshal(map[string]string{"command": "*** Begin Patch\n*** Add File: " + path + "\n+" + plan + "\n*** End Patch"})
		h.Output, _ = json.Marshal("Exit code: 0\nSuccess. Updated the following files:\nA " + path + "\n")
		write(l.t, filepath.Join(h.Cwd, path), plan+"\n")
	}
	c, e := net.DialTimeout("unix", l.socket, time.Second)
	must(l.t, e)
	var ack [1]byte
	_, e = io.ReadFull(c, ack[:])
	must(l.t, e)
	must(l.t, json.NewEncoder(c).Encode(watch.Signal{Hook: h, Client: "codex", PID: l.pid, Process: l.stamp, At: time.Now()}))
	_, e = io.ReadFull(c, ack[:])
	must(l.t, e)
	c.Close()
}
func (l *liveWorld) plan(turn string) {
	p := pilot{root: l.root, state: l.state, disk: l.disk}
	must(l.t, p.setOpt(filepath.Join(l.root, "alpha"), true))
	l.send("a", turn, "UserPromptSubmit", "")
	l.send("a", turn, "PostToolUse", "@ac omit manifest "+turn)
	l.send("a", turn, "Stop", "")
}

const conflict = `REDE_FAKE_ANSWER={"finding":{"decision":"Approve this export","goal":"G1","ac_quote":"omit manifest","goal_quote":"keep manifest","gap":"the manifest would be absent","question":"Is the manifest still required?"}}`

func TestPendingCodexFolderBlocksJudge(t *testing.T) {
	t.Parallel()
	l := startLive(t, conflict)
	file := filepath.Join(l.codex, "sessions", "pending.jsonl")
	header := fmt.Sprintf(`{"type":"session_meta","timestamp":%q,"payload":{"id":"pending","cwd":%q,"originator":"codex-tui","source":"cli","thread_source":"user"}}`, time.Now().Format(time.RFC3339Nano), l.root) + "\n"
	task := `{"type":"event_msg","payload":{"type":"task_started","turn_id":"pending"}}` + "\n"
	word := fmt.Sprintf(`{"type":"response_item","timestamp":%q,"payload":{"type":"message","role":"user","content":"private pending goal"}}`, time.Now().Format(time.RFC3339Nano)) + "\n"
	write(t, file, header+task+word)
	l.plan("one")
	until(t, func() bool { d, _ := l.disk.Read(); return d.Counts["incomplete coverage"] > 0 })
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

func TestReconnectAfterFailedTerminalWrite(t *testing.T) {
	t.Parallel()
	for _, count := range []int{0, 1} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			l := startLive(t, conflict)
			l.plan("one")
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
			if strings.Count(after.String(), "Earlier goal (") != want || len(l.calls()) != 1 {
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
		return id != ""
	})
	p := pilot{root: l.root, state: l.state, disk: l.disk}
	var out bytes.Buffer
	l.send("a", "one", "UserPromptSubmit", "")
	l.send("a", "one", "PostToolUse", "@ac omit manifest one")
	l.send("a", "one", "Stop", "")
	must(t, p.show(&out))
	if !strings.Contains(out.String(), id) || !strings.Contains(out.String(), "keep manifest") {
		t.Fatal(out.String())
	}
	must(t, p.show(&out))
	if strings.Count(out.String(), id) != 1 {
		t.Fatal("display repeated")
	}
	// AT5: rede close still closes a watcher finding.
	l.okW(nil, "close", id, "useful", "already settled")
	if _, errs, code := l.run(nil, "close", id, "wrong", "again"); code != 1 || !strings.Contains(errs, "already has a verdict") {
		t.Fatalf("a second close: %d %q", code, errs)
	}
	l.okW(nil, "missed", "alpha/gavel/ac7-manifest.md", ".", "prior evidence")
	l.plan("two")
	until(t, func() bool { d, _ := l.disk.Read(); return d.Counts["no candidate"] > 0 })
	if n := len(l.calls()); n != 1 {
		t.Fatalf("%d calls after unchanged goal", n)
	}
	log := l.okW(nil, "log")
	for _, s := range []string{"verdict=useful", "already settled", "prior evidence", "display delay="} {
		if !strings.Contains(log, s) {
			t.Fatal(log)
		}
	}
	if strings.Contains(l.lastInput(), "same-repo decoy") {
		t.Fatal("own plan reached judge")
	}
}
func TestLiveSilentOrRevoked(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"silence", "bad quote", "revoke", "late", "lost prompt hook"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var opts []string
			if mode == "bad quote" {
				opts = []string{strings.Replace(conflict, "omit manifest", "unknown quote", 1)}
			}
			if mode == "lost prompt hook" || mode == "late" || mode == "revoke" {
				opts = []string{conflict, "REDE_FAKE_WAIT_GATE=1"}
			}
			l := startLive(t, opts...)
			l.plan("one")
			until(t, func() bool { return len(l.calls()) > 0 })
			if mode == "revoke" {
				l.scope("alpha")
			}
			if mode == "lost prompt hook" {
				write(t, filepath.Join(l.base, "synthetic.jsonl"), fmt.Sprintf(`{"type":"response_item","timestamp":"%s","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Implement"}]}}`, time.Now().Format(time.RFC3339Nano))+"\n")
			}
			if mode == "late" {
				l.send("a", "two", "UserPromptSubmit", "")
				until(t, func() bool { d, _ := l.disk.Read(); return d.Clients["a"].Opened.IsZero() })
			}
			write(t, filepath.Join(l.fakeLog, "judge-go"), "ok")
			until(t, func() bool { return l.countLog(notes.KindCallEnd) > 0 })
			until(t, func() bool {
				d, _ := l.disk.Read()
				if len(d.Notices) != 0 {
					return false
				}
				switch mode {
				case "revoke":
					for _, g := range d.Compass {
						if g.Repo == "." {
							return false
						}
					}
					return true
				case "late", "lost prompt hook":
					return d.Counts["judged after close"] == 1
				case "silence":
					return d.Counts["no finding"] == 1
				}
				for k := range d.Counts {
					if strings.Contains(k, "quote") {
						return true
					}
				}
				return false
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
	until(t, func() bool {
		d, _ := l.disk.Read()
		for k := range d.Counts {
			if strings.Contains(k, "another rede judge call") {
				return true
			}
		}
		return false
	})
	lock.Release()
	l.plan("two")
	until(t, func() bool { return l.countLog(notes.KindCallEnd) == 1 })
	l.plan("two")
	l.send("a", "two", "Stop", "")
	l.send("a", "three", "UserPromptSubmit", "")
	until(t, func() bool { d, _ := l.disk.Read(); return d.Clients["a"].Turn == "three" })
	if len(l.calls()) != 1 {
		t.Fatal("duplicate call")
	}
}
func TestLiveServiceLifetime(t *testing.T) {
	t.Parallel()
	l := startLive(t)
	l.send("a", "1", "UserPromptSubmit", "")
	l.send("b", "2", "UserPromptSubmit", "")
	until(t, func() bool { d, _ := l.disk.Read(); return len(d.Clients) == 2 })
	l.send("a", "", "SessionEnd", "")
	until(t, func() bool { d, _ := l.disk.Read(); return len(d.Clients) == 1 })
	// Make b's PID generation stale, as when the client dies without a final hook.
	must(t, l.disk.Update(func(d *watch.LiveData) error {
		c := d.Clients["b"]
		c.Process = strconv.Itoa(-1)
		d.Clients["b"] = c
		return nil
	}))
	until(t, func() bool { _, e := os.Stat(l.socket); return os.IsNotExist(e) })
}

func TestLiveAndABacktestShareLastSlot(t *testing.T) {
	t.Parallel()
	l := startLive(t, conflict, "REDE_FAKE_WAIT_GATE=1")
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
	wh := watch.Hook{Event: "SessionStart", ID: "outside", Cwd: w.root, Path: "does-not-exist"}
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
	l.plan("one")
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
			l := startLive(t, conflict, "REDE_FAKE_WAIT_GATE=1")
			l.plan("one")
			until(t, func() bool { return len(l.calls()) == 1 })
			switch loss {
			case "truncated":
				write(t, filepath.Join(l.base, "synthetic.jsonl"), "")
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
			until(t, func() bool {
				d, _ := l.disk.Read()
				return d.Counts["judged after close"] > 0 || d.Counts["incomplete"] > 0
			})
			d, e := l.disk.Read()
			must(t, e)
			if len(d.Notices) != 0 {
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
	dir, e := os.MkdirTemp("/tmp", "rede-deliver-")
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

func TestTimingLogSplitsAHookReply(t *testing.T) {
	t.Parallel()
	l := startLive(t)
	l.send("a", "1", "UserPromptSubmit", "")
	must(t, l.disk.Pause("alpha", errors.New("test gap")))
	l.send("a", "2", "UserPromptSubmit", "")
	if d, e := l.disk.Read(); e != nil || l.disk.Paused() != "" || d.Clients["a"].Turn != "2" {
		t.Fatalf("paused prompt was not recorded or left the pause: %v %q", e, l.disk.Paused())
	}
	must(t, l.disk.Pause("alpha", errors.New("test gap")))
	l.send("b", "3", "SessionStart", "")
	if d, e := l.disk.Read(); e != nil || l.disk.Paused() != "" || d.Clients["b"].Transcript == "" {
		t.Fatalf("paused session start was not recorded or left the pause: %v %q", e, l.disk.Paused())
	}
	path := filepath.Join(l.disk.Dir, "timings")
	var lines []string
	until(t, func() bool {
		b, _ := os.ReadFile(path)
		lines = strings.Split(strings.TrimSpace(string(b)), "\n")
		return len(lines) >= 3 && strings.Contains(lines[len(lines)-1], "SessionStart")
	})
	first, second, start := lines[len(lines)-3], lines[len(lines)-2], lines[len(lines)-1]
	if strings.Count(start, " wait ") != 1 || strings.Contains(start, "recover") {
		t.Fatalf("paused session start line %q", start)
	}
	if !strings.Contains(first, `UserPromptSubmit codex session a turn "1": read `) || !strings.Contains(first, "; record wait ") || strings.Contains(first, "recover") || !strings.Contains(first, "; replied after ") {
		t.Fatalf("first reply line %q", first)
	}
	// A paused prompt recovers and records in one transaction.
	if !strings.Contains(second, `turn "2"`) || strings.Count(second, " wait ") != 1 || !strings.Contains(second, "; record wait ") || strings.Contains(second, "recover") {
		t.Fatalf("paused reply line %q", second)
	}
	for _, line := range []string{first, second} {
		if !regexp.MustCompile(`; replied after \S+, \S+ since the hook built the event$`).MatchString(line) {
			t.Fatalf("reply line lacks the hook's own wait: %q", line)
		}
	}
	if l.disk.Paused() != "" {
		t.Fatal("paused prompt left the pause")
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

// A record the service cannot make is answered with the failure byte, after the service pauses.
func TestServiceRefusesAnUnrecordedEvent(t *testing.T) {
	t.Parallel()
	l := startLive(t)
	l.send("a", "1", "UserPromptSubmit", "")
	// The event must postdate the prompt's write fence, yet be built well before accept.
	time.Sleep(700 * time.Millisecond)
	h := watch.Hook{ID: "a", Turn: "1", Cwd: filepath.Join(l.root, "alpha"), Path: filepath.Join(l.base, "synthetic.jsonl"), Event: "PostToolUse", Tool: "apply_patch", ToolID: "bad", Input: json.RawMessage(`7`), Output: json.RawMessage(`7`)}
	c, e := net.DialTimeout("unix", l.socket, time.Second)
	must(t, e)
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	var answer [1]byte
	_, e = io.ReadFull(c, answer[:])
	must(t, e)
	// The hook built this event 400 ms ago, so its timing line must count that wait.
	must(t, json.NewEncoder(c).Encode(watch.Signal{Hook: h, Client: "codex", PID: l.pid, Process: l.stamp, At: time.Now().Add(-400 * time.Millisecond)}))
	_, e = io.ReadFull(c, answer[:])
	must(t, e)
	if answer[0] != 0 || !strings.Contains(l.disk.Paused(), "unreadable patch hook") {
		t.Fatalf("got answer %d, pause %q", answer[0], l.disk.Paused())
	}
	// The service replies before it logs, so wait for the line.
	refusal := regexp.MustCompile(`PostToolUse codex session a .*; refused after \S+, (\S+) since the hook built the event`)
	var m []string
	until(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(l.disk.Dir, "timings"))
		m = refusal.FindStringSubmatch(string(b))
		return m != nil
	})
	if d, e := time.ParseDuration(m[1]); e != nil || d < 400*time.Millisecond {
		t.Fatalf("refusal line counts %s since the hook built the event", m[1])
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
	dir, e := os.MkdirTemp("/tmp", "rede-refuse-")
	must(t, e)
	t.Cleanup(func() { os.RemoveAll(dir) })
	blocked := filepath.Join(dir, "file")
	must(t, os.WriteFile(blocked, nil, 0600))
	for i, tc := range []struct {
		answer    byte
		store     string
		want, gap string
	}{
		{replyRefused, filepath.Join(dir, "paused-by-service"), "could not record UserPromptSubmit; see rede watch", ""},
		{replyRefusedUnpaused, filepath.Join(dir, "paused-by-hook"), "could not record UserPromptSubmit; see rede watch", "could not record"},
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
	l.send("a", "one", "UserPromptSubmit", "")
	l.send("a", "one", "PostToolUse", "@ac omit manifest one")
	l.send("a", "one", "Stop", "")
	until(t, func() bool { d, err := l.disk.Read(); return err == nil && len(d.Notices) > 0 })
	p := pilot{root: l.root, state: l.state, disk: l.disk}
	var terminal bytes.Buffer
	must(t, p.show(&terminal))
	if len(l.calls()) != 0 || !strings.Contains(terminal.String(), "Local matches") || !strings.Contains(terminal.String(), "keep manifest") {
		t.Fatal(terminal.String())
	}
}
