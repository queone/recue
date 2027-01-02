package watch

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// AT1: with observation on, sessions in and outside Git, at any depth and through a link, are read under their own
// source, in live reading and in replay.
func TestEverySessionThroughLiveAndReplay(t *testing.T) {
	t.Parallel()
	base, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	root := filepath.Join(base, "root")
	home := filepath.Join(base, "client")
	outside := filepath.Join(base, "outside")
	initRepo := func(dir string) {
		t.Helper()
		if b, e := exec.Command("git", "init", "-q", dir).CombinedOutput(); e != nil {
			t.Fatal(e, string(b))
		}
	}
	initRepo(root)
	initRepo(filepath.Join(root, "team"))
	initRepo(outside)
	if e = os.WriteFile(filepath.Join(base, ChoiceFile), []byte(`{"on":true}`), 0600); e != nil {
		t.Fatal(e)
	}
	load := func() Scope {
		s, e := LoadScope(base)
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	initRepo(filepath.Join(root, "team", "app"))
	if e = os.Symlink(outside, filepath.Join(root, "link")); e != nil {
		t.Fatal(e)
	}
	now := time.Now()
	if _, e := BacklogEntries(filepath.Join(root, "team", "app"), now); e != nil {
		t.Fatal("unborn repo:", e)
	}
	for label, dir := range map[string]string{"root": root, "child": filepath.Join(root, "team"), "grandchild": filepath.Join(root, "team", "app"), "outside": outside, "link": filepath.Join(root, "link")} {
		cwd := filepath.Join(dir, "docs")
		if e = os.MkdirAll(cwd, 0700); e != nil {
			t.Fatal(e)
		}
		path := filepath.Join(home, "projects", claudeDirName(cwd))
		if e = os.MkdirAll(path, 0700); e != nil {
			t.Fatal(e)
		}
		line := fmt.Sprintf(`{"type":"user","entrypoint":"cli","timestamp":%q,"cwd":%q,"sessionId":%q,"message":{"role":"user","content":%q}}`, now.Format(time.RFC3339Nano), cwd, label, label)
		if e = os.WriteFile(filepath.Join(path, label+".jsonl"), []byte(line+"\n"), 0600); e != nil {
			t.Fatal(e)
		}
	}
	want := map[string]string{"root": root, "child": filepath.Join(root, "team"), "grandchild": filepath.Join(root, "team/app"), "outside": outside, "link": outside}
	check := func(entries []Entry) {
		t.Helper()
		got := map[string]string{}
		for _, e := range entries {
			got[e.Text] = e.Repo
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v; want %v", got, want)
		}
	}
	in := readAll(t, load(), home, home, nil)
	if len(in.Problems) > 0 {
		t.Fatal(in.Problems)
	}
	check(in.Messages)
	live, e := Refresh(freshLive(), home, home, load(), new(countingEmbed), now)
	if e != nil {
		t.Fatal(e)
	}
	check(live.Compass)
}

// The saved choice is on or off. A missing file is off; anything else, older forms included, is an error.
func TestLoadScope(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if s, e := LoadScope(dir); e != nil || s.On {
		t.Fatal("a missing choice must be off with no error", s, e)
	}
	for text, on := range map[string]bool{`{"on":true}`: true, `{"on":false}`: false, "{\"on\": true}\n": true} {
		if e := os.WriteFile(filepath.Join(dir, ChoiceFile), []byte(text), 0600); e != nil {
			t.Fatal(e)
		}
		if s, e := LoadScope(dir); e != nil || s.On != on {
			t.Fatal(text, s, e)
		}
	}
	for _, text := range []string{`{"allRoot":"/x"}`, `{"sources":[]}`, `{}`, `{"on":"yes"}`, `on`, `{"on":true,"sources":["a"]}`, `{"on":true}junk`, `{"on":true}{}`, `{"on":true} {"on":false}`, `{"on":false,"on":true}`, `{"on":true,"on":true}`, `[true]`, `{"on":null}`, ``} {
		if e := os.WriteFile(filepath.Join(dir, ChoiceFile), []byte(text), 0600); e != nil {
			t.Fatal(e)
		}
		if s, e := LoadScope(dir); e == nil || s.On || !strings.Contains(e.Error(), "recue install") {
			t.Fatal(text, s, e)
		}
	}
}

func TestReplayWaitsForCodexTurnRepository(t *testing.T) {
	t.Parallel()
	root, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	if out, e := exec.Command("git", "init", "-q", root).CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	path := filepath.Join(root, "session.jsonl")
	header := fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-01-01T00:00:00Z","payload":{"id":"id","cwd":%q,"originator":"codex-tui","source":"cli","thread_source":"user"}}`, root)
	turn := func(id, cwd, text string) string {
		return fmt.Sprintf("\n"+`{"type":"event_msg","payload":{"type":"task_started","turn_id":%q}}`+"\n"+`{"type":"response_item","timestamp":"2026-01-01T00:00:00Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}}`+"\n"+`{"type":"turn_context","payload":{"turn_id":%q,"cwd":%q}}`, id, text, id, cwd)
	}
	data := header + turn("1", root, "allowed") + turn("2", filepath.Dir(root), "outside") + "\n"
	if e = os.WriteFile(path, []byte(data), 0600); e != nil {
		t.Fatal(e)
	}
	result := readTranscript(path, true, NewScope(true))
	if len(result.problems) > 0 || len(result.messages) != 2 || result.messages[0].Text != "allowed" || result.messages[1].Repo != filepath.Dir(root) {
		t.Fatal(result.problems, result.messages)
	}
}
