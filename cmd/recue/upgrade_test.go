package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/watch"
)

func TestRetrySessionStoreUpgrade(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	state := t.TempDir()
	must(t, privateJSON(filepath.Join(state, watch.ScopeFile), map[string]string{"allRoot": root}))
	old := pilot{state: state, root: root, disk: watch.LiveStore{Dir: filepath.Join(state, "watch", notes.RootKey(root))}}
	must(t, os.MkdirAll(filepath.Join(root, "web", ".git"), 0700))
	must(t, privateJSON(old.optPath("web"), "web"))
	now := time.Now()
	must(t, old.disk.Update(func(d *watch.LiveData) error {
		d.Paired = true
		d.Claims["call"] = now
		d.Compass = []watch.Entry{{Repo: "web", Kind: watch.KindMessage, Text: "transcript gone", Time: now}}
		d.Notices["W"] = watch.Notice{Repo: "web", GoalRepo: "web", Opened: now, Reason: "useful"}
		return nil
	}))
	receipt := turnReceipt{Client: "claude", Session: "id", Repo: "web", Sources: []string{"web"}, Status: "delivered", Stop: now}
	must(t, old.receipt("claude", "id", func(r *turnReceipt) error { *r = receipt; return nil }))
	must(t, old.enqueue(watch.Signal{Client: "claude", At: now, Notice: "W", Outcome: "delivered"}))
	// Interrupt after staging the absolute opt-in but before switching the manifest.
	bad := filepath.Join(old.inboxDir(), "unreadable.json")
	must(t, os.WriteFile(bad, []byte("{"), 0600))
	ws := setup{root: "/", state: state}
	if _, err = activePilot(ws); err == nil {
		t.Fatal("corrupt receipt did not interrupt migration")
	}
	if _, err = os.Stat(filepath.Join(state, "watch", "active.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	must(t, os.Remove(bad))
	for i := range 2 {
		p, err := activePilot(ws)
		must(t, err)
		t.Cleanup(func() { os.RemoveAll(filepath.Dir(p.socket)) })
		d, err := p.disk.Read()
		must(t, err)
		repo := filepath.Join(root, "web")
		if d.Schema != 2 || len(d.Compass) != 1 || d.Compass[0].Repo != repo || !d.Claims["call"].Equal(now) || d.Notices["W"].Reason != "useful" || !p.opted(repo) {
			t.Fatal("upgrade lost retained state")
		}
		must(t, p.receipt("claude", "id", func(r *turnReceipt) error {
			if r.Status != "delivered" || r.Repo != repo || len(r.Sources) != 1 || r.Sources[0] != repo {
				t.Fatal(r)
			}
			return nil
		}))
		files, err := filepath.Glob(filepath.Join(p.disk.Dir, "events", "*.json"))
		if err != nil || len(files) != 1 {
			t.Fatal(files, err)
		}
		if i == 0 {
			// Resume after publishing schema 2 but before publishing its active marker.
			must(t, os.Remove(filepath.Join(state, "watch", "active.json")))
		}
	}
}

func TestSavedAllStartsOneWatcherAfterUpgrade(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	l.start()
	oldRoot := l.root
	oldSocket := l.socket
	l.root = filepath.Join(l.base, "moved")
	must(t, os.Rename(oldRoot, l.root))
	must(t, privateJSON(filepath.Join(l.state, watch.ScopeFile), map[string]string{"allRoot": oldRoot}))
	l.socket = serviceSocket(filepath.Join(l.state, "watch", "sessions"))
	exe, err := os.Executable()
	must(t, err)
	payload, err := json.Marshal(watch.Hook{ID: "outside", Event: "UserPromptSubmit", Cwd: l.root})
	must(t, err)
	var hooks []*exec.Cmd
	for range 2 {
		cmd := exec.Command(exe, "hook", "claude")
		cmd.Dir = l.root
		cmd.Env = append(append(append([]string{}, l.env...), l.extra...), "RECUE_TEST_ROLE=recue", "RECUE_RESCAN=200ms")
		cmd.Stdin = bytes.NewReader(payload)
		cmd.Stderr = os.Stderr
		must(t, cmd.Start())
		hooks = append(hooks, cmd)
	}
	for _, cmd := range hooks {
		must(t, cmd.Wait())
	}
	until(t, func() bool { _, e := os.Stat(l.socket); return e == nil })
	lock, err := os.Open(filepath.Join(filepath.Dir(oldSocket), "owner"))
	must(t, err)
	defer lock.Close()
	must(t, syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	ac := filepath.Join(l.root, "alpha", "gavel", "ac7-upgrade.md")
	now := time.Now().Format(time.RFC3339Nano)
	write(t, ac, "@ac check this")
	l.claudeTurn("outside", ".", ".", "record this after upgrade", "Finished.", toolUse(now, "w", "Write", rec{"file_path": ac, "content": "@ac check this"}), toolResult(now, "w", false))
	until(t, func() bool {
		d, e := l.disk.Read()
		for _, item := range d.Compass {
			if e == nil && d.Schema == 2 && item.Repo == l.root && item.Text == "record this after upgrade" {
				return true
			}
		}
		return false
	})
	out, errs, code := l.run(nil, "backtest")
	if !strings.Contains(out, ac) {
		t.Fatalf("backtest (%d): %s %s", code, out, errs)
	}
}
