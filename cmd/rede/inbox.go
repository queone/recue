package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/queone/rede/internal/notes"
	"github.com/queone/rede/internal/watch"
)

// Only one small file per recipient is on the prompt path. Work on the vector
// index, including its process lock, is independent of this receipt.
type turnReceipt struct {
	Repo, Client, Session, Key, Status, PromptTurn, Notice string
	Stop, Prompt, Ready                                    time.Time
	Note                                                   string
	Sources                                                []string
}

func privateJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".writing-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if ce := f.Close(); err == nil {
		err = ce
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
func (p pilot) inboxDir() string { return filepath.Join(p.disk.Dir, "turns") }
func (p pilot) receipt(client, id string, change func(*turnReceipt) error) error {
	dir := p.inboxDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "receipt.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	path := filepath.Join(dir, notes.RootKey(client+"\x00"+id)+".json")
	var rec turnReceipt
	b, err := os.ReadFile(path)
	if err == nil {
		if err = json.Unmarshal(b, &rec); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = change(&rec); err != nil {
		return err
	}
	return privateJSON(path, rec)
}
func (p pilot) optPath(repo string) string {
	return filepath.Join(p.disk.Dir, "opt-in", notes.RootKey(repo))
}
func (p pilot) opted(repo string) bool {
	b, err := os.ReadFile(p.optPath(repo))
	var name string
	return err == nil && json.Unmarshal(b, &name) == nil && name == repo
}
func (p pilot) setOpt(path string, enable bool) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return err
	}
	scope, err := p.scope()
	if err != nil {
		return err
	}
	repo := scope.RepoOf(p.root, abs)
	if !scope.Allows(repo) || abs != filepath.Join(p.root, repo) {
		return errors.New("choose an allowed Git work tree")
	}
	if st, err := os.Lstat(filepath.Join(abs, ".git")); err != nil || !(st.IsDir() || st.Mode().IsRegular()) {
		return errors.New("choose a Git work tree")
	}
	if enable {
		return privateJSON(p.optPath(repo), repo)
	}
	err = os.Remove(p.optPath(repo))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
func turnKey(sig watch.Signal) string {
	if sig.Hook.Turn != "" {
		return sig.Hook.Turn
	}
	if sig.Receipt != "" {
		return sig.Receipt
	}
	return sig.At.Format(time.RFC3339Nano)
}
func (p pilot) recordHook(sig watch.Signal, scope watch.Scope) (string, error) {
	repo := scope.RepoOf(p.root, sig.Hook.Cwd)
	if !scope.Allows(repo) || !scope.Allows(sig.Writer) {
		return "", nil
	}
	if sig.Hook.Event == "Stop" && sig.Hook.Turn == "" {
		// Claude supplies no turn ID. A retry over the same transcript boundary
		// identifies the same completed reply.
		if st, err := os.Stat(sig.Hook.Path); err == nil {
			sig.Receipt = notes.RootKey(fmt.Sprintf("%s/%d/%s", sig.Hook.ID, st.Size(), sig.Hook.Last))
		}
	}
	if sig.Hook.Event != "Stop" && sig.Hook.Event != "UserPromptSubmit" {
		return "", p.enqueue(sig)
	}
	return p.acceptTurn(sig, scope, repo)
}

func (p pilot) acceptTurn(sig watch.Signal, scope watch.Scope, repo string) (string, error) {
	var context string
	err := p.receipt(sig.Client, sig.Hook.ID, func(r *turnReceipt) error {
		switch sig.Hook.Event {
		case "Stop":
			key := turnKey(sig)
			if key == r.Key || !sig.At.After(r.Stop) {
				return errUnchanged
			}
			if err := p.enqueue(sig); err != nil {
				return err
			}
			*r = turnReceipt{PromptTurn: r.PromptTurn, Client: sig.Client, Session: sig.Hook.ID, Repo: repo, Key: key, Stop: sig.At, Prompt: r.Prompt, Status: "pending"}
		case "UserPromptSubmit":
			if !sig.At.After(r.Prompt) || sig.Hook.Turn != "" && (sig.Hook.Turn == r.PromptTurn || sig.Hook.Turn == r.Key) {
				return errUnchanged
			}
			if r.Session == "" {
				r.Client, r.Session, r.Repo = sig.Client, sig.Hook.ID, repo
			}
			r.PromptTurn = sig.Hook.Turn
			r.Prompt = sig.At
			if r.Status == "ready" && sig.At.After(r.Stop) {
				if r.Ready.After(sig.At) {
					r.Status = "late"
				} else if r.Repo == repo && sig.At.Sub(r.Stop) < watch.Retention && p.opted(repo) && scope.Allows(repo) && allowedSources(scope, r.Sources) && p.disk.Paused() == "" {
					context = r.Note
					r.Status = "delivered"
				} else {
					r.Status = "closed"
				}
				sig.Notice, sig.Outcome = r.Notice, r.Status
				r.Note = ""
			}
			return p.enqueue(sig)
		default:
			return errUnchanged
		}
		return nil
	})
	if errors.Is(err, errUnchanged) {
		err = nil
	}
	return context, err
}
func allowedSources(scope watch.Scope, sources []string) bool {
	for _, s := range sources {
		if !scope.Allows(s) {
			return false
		}
	}
	return true
}
func (p pilot) finishTurn(sig watch.Signal, repo, status, note string, sources []string, notice ...string) error {
	err := p.receipt(sig.Client, sig.Hook.ID, func(r *turnReceipt) error {
		if r.Key != turnKey(sig) || r.Status != "pending" {
			return errUnchanged
		}
		r.Status = status
		if note != "" {
			if len(notice) > 0 {
				r.Notice = notice[0]
			}
			r.Ready = time.Now()
			if r.Prompt.After(r.Stop) && p.opted(repo) {
				r.Status = "late"
			} else {
				r.Sources = sources
				if p.opted(repo) {
					r.Note = note
					r.Status = "ready"
				} else {
					r.Status = "closed"
				}
			}
		}
		return nil
	})
	if errors.Is(err, errUnchanged) {
		return nil
	}
	return err
}

// Expire a revoked or aged receipt under the same lock as prompt collection.
func (p pilot) expireTurns(scope watch.Scope, now time.Time) error {
	files, err := filepath.Glob(filepath.Join(p.inboxDir(), "*.json"))
	if err != nil {
		return err
	}
	for _, file := range files {
		b, err := os.ReadFile(file)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		var r turnReceipt
		if err = json.Unmarshal(b, &r); err != nil {
			return err
		}
		valid := func(r *turnReceipt) bool {
			return scope.Allows(r.Repo) && allowedSources(scope, r.Sources) &&
				(r.Stop.After(now.Add(-watch.Retention)) || r.Stop.IsZero() && r.Prompt.After(now.Add(-watch.Retention)))
		}
		if valid(&r) {
			continue
		}
		err = p.receipt(r.Client, r.Session, func(current *turnReceipt) error {
			if !valid(current) {
				if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
			return errUnchanged
		})
		if err != nil && !errors.Is(err, errUnchanged) {
			return err
		}
	}
	return nil
}

func (p pilot) listTurns(w io.Writer) error {
	files, err := filepath.Glob(filepath.Join(p.inboxDir(), "*.json"))
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	scope, err := p.scope()
	if err != nil {
		return err
	}
	for _, path := range files {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var rec turnReceipt
		if err = json.Unmarshal(b, &rec); err != nil {
			return err
		}
		if rec.Key == "" || !scope.Allows(rec.Repo) || !allowedSources(scope, rec.Sources) {
			continue
		}
		fmt.Fprintf(w, "%s session %s turn %s %s\n", rec.Repo, rec.Session, rec.Key, rec.Status)
	}
	return nil
}
func hookContext(w io.Writer, context string) error {
	if context == "" {
		return nil
	}
	return json.NewEncoder(w).Encode(map[string]any{"hookSpecificOutput": map[string]string{"hookEventName": "UserPromptSubmit", "additionalContext": context}})
}
func (p pilot) enqueue(sig watch.Signal) error {
	path := filepath.Join(p.disk.Dir, "events", fmt.Sprintf("%020d-%s.json", sig.At.UnixNano(), notes.RootKey(sig.Client+sig.Hook.ID+sig.Hook.Event)))
	return privateJSON(path, sig)
}
func (r *runner) drain() error {
	dir := filepath.Join(r.disk.Dir, "events")
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, f.Name())
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var sig watch.Signal
		if err = json.Unmarshal(b, &sig); err != nil {
			return err
		}
		if err = r.observe(sig, func(string) watch.LiveStore { return r.disk }); err != nil {
			return err
		}
		if err = os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}
