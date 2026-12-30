package notes

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// EventLock is the judge lock: it keeps a second judge call out while one runs. The call inherits it, so a
// call that outlives a killed recue still holds it. Its file keeps the name event.lock.
type EventLock struct{ f *os.File }

// lockRecord names the call that holds the lock and when its time is up.
type lockRecord struct {
	PGID     int       `json:"pgid"`
	Path     string    `json:"path"`
	Deadline time.Time `json:"deadline"`
}

// ErrBusy means another judge call holds the lock.
var ErrBusy = errors.New("another recue judge call is running")

// LockEvent takes the judge lock. When a call holds it past its deadline, and the call's group leader is
// still the recorded program, it kills that group first.
func (s Store) LockEvent(now time.Time) (*EventLock, error) {
	f, err := os.OpenFile(filepath.Join(s.Dir, "event.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot open the judge lock in %s: %w", s.Dir, err)
	}
	l := &EventLock{f: f}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		return l, l.Clear()
	}
	var rec lockRecord
	b, _ := io.ReadAll(io.NewSectionReader(f, 0, 1<<16))
	if json.Unmarshal(b, &rec) != nil || rec.PGID <= 1 {
		f.Close()
		return nil, fmt.Errorf("%w; rerun when it ends", ErrBusy)
	}
	if now.Before(rec.Deadline) {
		f.Close()
		return nil, fmt.Errorf("%w; its call may run until %s, so rerun after that",
			ErrBusy, rec.Deadline.Local().Format("15:04:05"))
	}
	if startsWith(leader(rec.PGID), rec.Path) {
		syscall.Kill(-rec.PGID, syscall.SIGKILL)
	}
	for range 100 {
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			return l, l.Clear()
		}
		time.Sleep(100 * time.Millisecond)
	}
	f.Close()
	return nil, fmt.Errorf("%w: its call, process group %d, passed its deadline and still holds the lock; "+
		"end it with: kill -9 -%d", ErrBusy, rec.PGID, rec.PGID)
}

// leader returns process pid's command line, or "".
func leader(pid int) string {
	out, err := exec.Command("ps", "-o", "command=", "-p", fmt.Sprint(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// startsWith reports whether command line cmd starts with the program path, whole, spaces and all.
func startsWith(cmd, path string) bool {
	return path != "" && (cmd == path || strings.HasPrefix(cmd, path+" "))
}

// File returns the lock's file, for the call to inherit.
func (l *EventLock) File() *os.File { return l.f }

// Record names the call that holds the lock.
func (l *EventLock) Record(pgid int, path string, deadline time.Time) error {
	b, _ := json.Marshal(lockRecord{PGID: pgid, Path: path, Deadline: deadline})
	if err := l.f.Truncate(0); err != nil {
		return err
	}
	_, err := l.f.WriteAt(b, 0)
	return err
}

// Clear removes the call's record.
func (l *EventLock) Clear() error { return l.f.Truncate(0) }

// Release clears the record and frees the lock.
func (l *EventLock) Release() {
	l.Clear()
	syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	l.f.Close()
}

// CallsDir returns the folder that holds each running call's own folder, creating it.
func (s Store) CallsDir() string {
	dir := filepath.Join(s.Dir, "calls")
	os.MkdirAll(dir, 0o700)
	return dir
}

// Tidy removes the folders of calls that stopped before they cleaned up. The caller holds the judge lock, so
// no call is running. It reads, changes and logs nothing else.
func (s Store) Tidy() error {
	return os.RemoveAll(filepath.Join(s.Dir, "calls"))
}
