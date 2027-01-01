package main

import (
	"bufio"
	"encoding/json"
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
	"github.com/queone/recue/internal/push/pushtest"
	"github.com/queone/recue/internal/watch"
)

// client is a running recue mcp process, as a client starts one.
type client struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

// mcp starts a recue mcp process in the world, whose services rescan and end fast.
func (l *liveWorld) mcp(options ...string) *client {
	l.t.Helper()
	exe, err := os.Executable()
	must(l.t, err)
	cmd := exec.Command(exe, "mcp")
	cmd.Dir = l.root
	cmd.Env = append(append(append([]string{}, l.env...), l.extra...), "RECUE_TEST_ROLE=recue", "RECUE_RESCAN=300ms", "RECUE_GRACE=2s")
	cmd.Env = append(cmd.Env, options...)
	in, err := cmd.StdinPipe()
	must(l.t, err)
	out, err := cmd.StdoutPipe()
	must(l.t, err)
	must(l.t, cmd.Start())
	l.t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return &client{cmd, in, bufio.NewReader(out)}
}

// owner gives the process that the lock's file names, or 0.
func (l *liveWorld) owner() int {
	b, _ := os.ReadFile(filepath.Join(filepath.Dir(l.socket), "owner"))
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}

// logged counts the service's log lines that hold text.
func (l *liveWorld) logged(text string) int {
	b, _ := os.ReadFile(filepath.Join(l.disk.Dir, "timings"))
	return strings.Count(string(b), text)
}

func (l *liveWorld) serving() bool { _, err := os.Stat(l.socket); return err == nil }

// AT1: recue mcp answers what a client asks, prints nothing else, and ends with its input, also with no service.
func TestMCPAnswers(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	for name, option := range map[string]string{"service": "", "no service": "RECUE_ROOT=" + filepath.Join(l.base, "missing")} {
		c := l.mcp(option)
		ask := func(line, want string) {
			t.Helper()
			_, err := io.WriteString(c.in, line+"\n")
			must(t, err)
			got, err := c.out.ReadString('\n')
			must(t, err)
			if strings.TrimSpace(got) != want {
				t.Fatalf("%s: %s gave %s, want %s", name, line, got, want)
			}
		}
		ask(`{"jsonrpc":"2.0","id":0,"method":"server/discover"}`, `{"error":{"code":-32601,"message":"recue offers no server/discover"},"id":0,"jsonrpc":"2.0"}`)
		ask(`{"jsonrpc":"2.0","id":"a","method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{}}}`,
			`{"id":"a","jsonrpc":"2.0","result":{"capabilities":{},"protocolVersion":"2025-06-18","serverInfo":{"name":"recue","version":"`+programVersion+`"}}}`)
		// These take no answer, so the next one belongs to ping.
		for _, line := range []string{`{"jsonrpc":"2.0","method":"notifications/initialized"}`, "", "not JSON", `{"jsonrpc":"2.0","id":9,"result":{}}`} {
			_, err := io.WriteString(c.in, line+"\n")
			must(t, err)
		}
		ask(`{"jsonrpc":"2.0","id":2,"method":"ping"}`, `{"id":2,"jsonrpc":"2.0","result":{}}`)
		ask(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, `{"id":3,"jsonrpc":"2.0","result":{"tools":[]}}`)
		if name == "service" {
			until(t, func() bool { return l.logged("recue mcp connected: ") > 0 })
		}
		must(t, c.in.Close())
		rest, err := io.ReadAll(c.out)
		must(t, err)
		if err = c.cmd.Wait(); err != nil || len(rest) != 0 {
			t.Fatalf("%s: %v, then printed %q", name, err, rest)
		}
	}
}

// AT2: ten sessions that open at once share one service.
func TestMCPStartsOneService(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	parents := map[string]bool{}
	for range 10 {
		parents[strconv.Itoa(l.mcp().cmd.Process.Pid)] = true
	}
	until(t, func() bool { return l.logged("recue mcp connected: 10") == 1 })
	// The services that lost the lock end by themselves.
	until(t, func() bool {
		out, err := exec.Command("ps", "-axo", "ppid=,pid=,stat=,command=").Output()
		must(t, err)
		n := 0
		for line := range strings.SplitSeq(string(out), "\n") {
			if f := strings.Fields(line); len(f) > 3 && parents[f[0]] && !strings.HasPrefix(f[2], "Z") && f[len(f)-1] == "watch-service" {
				if n++; f[1] != strconv.Itoa(l.owner()) {
					return false
				}
			}
		}
		return n == 1
	})
	if l.logged("recue mcp left") != 0 {
		t.Fatal("a program lost its connection")
	}
}

// AT3: a program starts a new service after a crash, and when it connects to one that is stopping.
func TestMCPReplacesService(t *testing.T) {
	t.Parallel()
	t.Run("crash", func(t *testing.T) {
		t.Parallel()
		l := newLive(t)
		l.mcp()
		until(t, func() bool { return l.logged("recue mcp connected: 1") == 1 })
		first := l.owner()
		must(t, syscall.Kill(first, syscall.SIGKILL))
		until(t, func() bool { return l.logged("recue mcp connected: 1") == 2 })
		if pid := l.owner(); pid == first || pid < 2 {
			t.Fatalf("owner %d after %d", pid, first)
		}
	})
	t.Run("stopping", func(t *testing.T) {
		t.Parallel()
		l := newLive(t)
		// A service that has decided to stop: it holds the lock, and closes what the system accepted for it.
		must(t, privateEndpoint(l.socket))
		lock, err := os.OpenFile(filepath.Join(filepath.Dir(l.socket), "owner"), os.O_CREATE|os.O_RDWR, 0600)
		must(t, err)
		defer lock.Close()
		must(t, syscall.Flock(int(lock.Fd()), syscall.LOCK_EX))
		ln, err := net.Listen("unix", l.socket)
		must(t, err)
		l.mcp()
		con, err := ln.Accept()
		must(t, err)
		must(t, con.Close())
		must(t, ln.Close())
		// A service that the program starts now finds the lock taken and exits.
		time.Sleep(500 * time.Millisecond)
		must(t, syscall.Flock(int(lock.Fd()), syscall.LOCK_UN))
		until(t, func() bool { return l.logged("recue mcp connected: 1") == 1 })
	})
}

// AT4: a connected program, a followed session and a judge call each keep the service. Without them it ends after
// the grace time. A session is tracked while its client reports it running.
func TestServiceLifetime(t *testing.T) {
	t.Parallel()
	const grace = 2 * time.Second
	stays := func(t *testing.T, l *liveWorld, what string) {
		t.Helper()
		for end := time.Now().Add(2 * grace); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if !l.serving() {
				t.Fatal("the service ended with " + what)
			}
		}
	}
	ends := func(t *testing.T, l *liveWorld) {
		t.Helper()
		start := time.Now()
		until(t, func() bool { return !l.serving() })
		if d := time.Since(start); d < grace/2 {
			t.Fatalf("the service ended after %s", d)
		}
	}
	t.Run("program", func(t *testing.T) {
		t.Parallel()
		l := newLive(t)
		l.end("a")
		c := l.mcp()
		until(t, l.serving)
		stays(t, l, "a program connected")
		must(t, c.in.Close())
		ends(t, l)
	})
	t.Run("session", func(t *testing.T) {
		t.Parallel()
		l := startLive(t, "RECUE_GRACE=2s", "RECUE_RESCAN=300ms")
		l.send("a", "1", "UserPromptSubmit", "")
		l.send("b", "2", "UserPromptSubmit", "")
		until(t, func() bool { d, _ := l.disk.Read(); return len(d.Clients) == 2 })
		l.end("a")
		until(t, func() bool { d, _ := l.disk.Read(); return len(d.Clients) == 1 })
		stays(t, l, "a session running")
		l.end("b")
		ends(t, l)
	})
	t.Run("judge call", func(t *testing.T) {
		t.Parallel()
		l := startLive(t, conflict, "RECUE_FAKE_WAIT_GATE=1", "RECUE_GRACE=2s", "RECUE_RESCAN=300ms")
		l.plan("one")
		until(t, func() bool { return len(l.calls()) == 1 })
		l.end("a")
		stays(t, l, "a judge call running")
		write(t, filepath.Join(l.fakeLog, "judge-go"), "ok")
		until(t, func() bool { return l.countLog(notes.KindCallEnd) == 1 })
		ends(t, l)
	})
}

// AT5: with observation off, a program starts no service, and starts one once it is on.
func TestMCPWaitsForScope(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	l.scope()
	c := l.mcp()
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(filepath.Dir(l.socket)); !os.IsNotExist(err) {
		t.Fatal("a service ran with observation off", err)
	}
	l.scope(".", "alpha")
	until(t, func() bool { return l.logged("recue mcp connected: 1") == 1 })
	// Turning it off ends the service, also with the program connected.
	l.scope()
	until(t, func() bool { return !l.serving() })
	_, err := io.WriteString(c.in, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n")
	must(t, err)
	if got, err := c.out.ReadString('\n'); err != nil || !strings.Contains(got, `"id":1`) {
		t.Fatalf("the program gave %q %v", got, err)
	}
}

// A service for individual folders ends when an install moves their root, which also moves the next one's lock.
func TestServiceEndsWithItsRoot(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	must(t, privateJSON(filepath.Join(l.state, watch.ScopeFile), map[string]any{"root": l.root, "sources": []string{"alpha"}}))
	l.mcp()
	until(t, func() bool { return l.logged("recue mcp connected: 1") == 1 })
	must(t, privateJSON(filepath.Join(l.state, watch.ScopeFile), map[string]any{"root": l.base, "sources": []string{"alpha"}}))
	until(t, func() bool { return !l.serving() })
	time.Sleep(2 * time.Second)
	if l.serving() {
		t.Fatal("a session's program brought the old root's service back")
	}
}

// AT9 and AT7: the retired hook exits 0 and prints nothing, whatever it gets. It gives no note, and it starts a
// stopped service when observation is on.
func TestRetiredHook(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	// No inbox: a service cannot push the note.
	sig := l.ready("claude", "r1")
	hook := func(client, in string, extra ...string) {
		t.Helper()
		exe, err := os.Executable()
		must(t, err)
		cmd := exec.Command(exe, "hook", client)
		cmd.Dir = l.root
		cmd.Env = append(append(append(append([]string{}, l.env...), l.extra...), "RECUE_TEST_ROLE=recue", "RECUE_GRACE=5s"), extra...)
		cmd.Stdin = strings.NewReader(in)
		if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
			t.Fatalf("hook %s with %q %v: %v %s", client, in, extra, err, out)
		}
	}
	prompt, err := json.Marshal(watch.Hook{Event: "UserPromptSubmit", ID: "r1", Cwd: filepath.Join(l.root, "alpha"), Path: sig.Hook.Path})
	must(t, err)
	l.scope()
	hook("claude", string(prompt))
	time.Sleep(500 * time.Millisecond)
	if l.serving() {
		t.Fatal("a hook started a service with observation off")
	}
	l.scope(".", "alpha")
	locked := filepath.Join(l.base, "locked")
	must(t, os.MkdirAll(locked, 0o700))
	must(t, os.Chmod(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	for _, client := range []string{"claude", "codex"} {
		hook(client, "not JSON", "RECUE_STATE="+locked)
		hook(client, "", "RECUE_ROOT="+filepath.Join(l.base, "missing"))
	}
	hook("other", "")
	hook("claude", string(prompt))
	until(t, l.serving)
	hook("codex", "not JSON")
	l.expect(sig, "ready", "ready")
	// A caller that leaves the hook's input open does not hold it up.
	exe, err := os.Executable()
	must(t, err)
	cmd := exec.Command(exe, "hook", "claude")
	cmd.Dir = l.root
	cmd.Env = append(append(append([]string{}, l.env...), l.extra...), "RECUE_TEST_ROLE=recue")
	in, err := cmd.StdinPipe()
	must(t, err)
	must(t, cmd.Start())
	stuck := time.AfterFunc(5*time.Second, func() { _ = cmd.Process.Kill() })
	_, err = io.WriteString(in, "{")
	must(t, err)
	if err = cmd.Wait(); err != nil || !stuck.Stop() {
		t.Fatal("the hook waited for its input to close:", err)
	}
}

// AT10: a note that waits is sent once by the running service when its session can be reached, however busy another
// session is. It is late once the user types or a newer turn ends.
func TestWaitingNote(t *testing.T) {
	t.Parallel()
	for _, then := range []string{"reached", "typed", "newer turn"} {
		t.Run(then, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			sig := l.ready("claude", "r1")
			l.start("RECUE_RESCAN=3s")
			until(t, func() bool { return l.logged("waits for the next try") == 1 })
			// A file event in each scan interval moves the rescan clock for good.
			stop, stopped := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(stopped)
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					case <-time.After(500 * time.Millisecond):
						l.claudePrompt("busy", fmt.Sprintf("@s%d busy", 50+i%40))
					}
				}
			}()
			defer func() { close(stop); <-stopped }()
			inbox := pushtest.NewInbox(t)
			switch then {
			case "typed":
				l.typed(sig)
			case "newer turn":
				l.claudeTurn("r1", "alpha", "alpha", "go on", "All is done.")
				until(t, func() bool { _, f, _ := l.statuses(sig); return f == "late" })
			}
			l.inbox("r1", inbox.Socket)
			if then != "reached" {
				until(t, func() bool { _, f, _ := l.statuses(sig); return f == "late" })
				time.Sleep(4 * time.Second)
				if n := len(inbox.Got()); n != 0 {
					t.Fatalf("%d sends of a late note", n)
				}
				return
			}
			until(t, func() bool { return len(inbox.Got()) == 1 })
			time.Sleep(4 * time.Second)
			if n := len(inbox.Got()); n != 1 {
				t.Fatalf("%d sends", n)
			}
			l.expect(sig, "delivered", "delivered")
			if n := l.logged("waits for the next try"); n != 1 {
				t.Fatalf("%d log lines for one reason", n)
			}
		})
	}
}
