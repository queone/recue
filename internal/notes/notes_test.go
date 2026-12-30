package notes

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestATornLastLineJoinsNoEntry(t *testing.T) {
	t.Parallel()
	s := Store{Dir: t.TempDir()}
	if err := s.Append(Entry{Time: time.Now(), Kind: KindCallStart, Call: "c1"}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(s.logPath(), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"time":"2026-12-18T10:00:00Z","kind":"call st`)
	f.Close()
	if err := s.Append(Entry{Time: time.Now(), Kind: KindCallStart, Call: "c2"}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.CallsOn(time.Now()); n != 2 || err != nil {
		t.Errorf("calls %d, want 2: %v", n, err)
	}
}

func TestEveryLogWriterWaitsForTheLogLock(t *testing.T) {
	t.Parallel()
	s := Store{Dir: t.TempDir()}
	unlock, err := s.flock("log.lock", true)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Append(Entry{Time: time.Now(), Kind: KindRefusal}) }()
	select {
	case <-done:
		t.Fatal("Append wrote without the log lock")
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestAnUnreadableLogStopsTheCount(t *testing.T) {
	t.Parallel()
	s := Store{Dir: t.TempDir()}
	if n, err := s.CallsOn(time.Now()); n != 0 || err != nil {
		t.Errorf("no log: %d %v", n, err)
	}
	if err := s.Append(Entry{Time: time.Now(), Kind: KindCallStart}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.CallsOn(time.Now()); n != 1 || err != nil {
		t.Errorf("one call: %d %v", n, err)
	}
	// A directory in the log's place cannot be read as a log.
	os.Remove(s.logPath())
	os.Mkdir(s.logPath(), 0o700)
	if _, err := s.CallsOn(time.Now()); err == nil || !strings.Contains(err.Error(), "cannot read the log") {
		t.Errorf("unreadable log: %v", err)
	}
	if _, err := s.Sum(); err == nil {
		t.Error("Sum read an unreadable log")
	}
}

// AT6: Tidy under the judge lock removes only the calls folder. An old event folder that no log line names
// and a .tmp- folder stay as they are, and Tidy logs nothing.
func TestTidyRemovesOnlyTheCallsFolder(t *testing.T) {
	t.Parallel()
	s := Store{Dir: t.TempDir()}
	events := filepath.Join(s.Dir, "events", RootKey("/root"))
	kept := map[string]string{filepath.Join(events, "gavel@v1.4.0", "3f2a9c1b0d4e.json"): `{"state":"open"}`,
		filepath.Join(events, ".tmp-1", "x.json"): "{}"}
	for p, text := range kept {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stale := filepath.Join(s.CallsDir(), "call-1")
	if err := os.Mkdir(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := s.LockEvent(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if err := s.Tidy(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "calls")); !os.IsNotExist(err) {
		t.Errorf("the calls folder remains: %v", err)
	}
	for p, text := range kept {
		if b, err := os.ReadFile(p); err != nil || string(b) != text {
			t.Errorf("%s changed: %q %v", p, b, err)
		}
	}
	if es, err := s.Entries(); len(es) != 0 || err != nil {
		t.Errorf("Tidy logged %v %v", es, err)
	}
}
