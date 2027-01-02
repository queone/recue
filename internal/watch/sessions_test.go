package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSessionSourceSurvivesTranscriptReplacement(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(base, "project")
	if out, e := Git("init", "-q", tree).CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	cwd := filepath.Join(tree, "work")
	if err = os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "client")
	dir := filepath.Join(home, "projects", claudeDirName(cwd))
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "id.jsonl")
	now := time.Now()
	line := func(cwd, word string) string {
		return fmt.Sprintf("{\"entrypoint\":\"cli\",\"type\":\"user\",\"sessionId\":\"id\",\"timestamp\":%q,\"cwd\":%q,\"message\":{\"role\":\"user\",\"content\":%q}}\n", now.Format(time.RFC3339Nano), cwd, word)
	}
	plain := filepath.Join(base, "notes")
	if err = os.Mkdir(plain, 0700); err != nil {
		t.Fatal(err)
	}
	unseen := filepath.Join(base, "unseen")
	if out, e := Git("init", "-q", unseen).CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	for _, r := range []string{tree, unseen} {
		if err = os.WriteFile(filepath.Join(r, "plan.md"), []byte("- IE1: an idea from this tree\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	original := line(cwd, "remember the original") + line(plain, "remember plain work")
	if err = os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	refresh := func(d LiveData) LiveData {
		t.Helper()
		d, err = Refresh(d, home, home, NewScope(true), new(countingEmbed), now)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := refresh(freshLive())
	if len(d.Compass) != 2 || !slices.Equal(d.Sources, []string{tree}) || !slices.ContainsFunc(d.TrailEntries, func(e Entry) bool { return e.Kind == KindIdea && e.Repo == tree }) {
		t.Fatal(d.Compass, d.Sources, d.TrailEntries)
	}
	if err = os.Remove(plain); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(tree, tree+"-moved"); err != nil {
		t.Fatal(err)
	}
	// Prepending a record invalidates the byte checkpoint and replays the unchanged suffix.
	if err = os.WriteFile(path, []byte(line(cwd, "new evidence")+original), 0600); err != nil {
		t.Fatal(err)
	}
	d = refresh(d)
	found := map[string]string{}
	for _, e := range d.Compass {
		found[e.Text] = e.Repo
	}
	if found["remember the original"] != tree || found["new evidence"] != cwd || found["remember plain work"] != plain {
		t.Fatal(found)
	}
	in := readAll(t, NewScope(true), home, home, nil)
	if len(in.Problems) > 0 || len(in.Messages) != 3 || in.Messages[0].Repo != cwd || in.Messages[1].Repo != cwd || in.Messages[2].Repo != plain {
		t.Fatal(in)
	}
}

func TestAllSessionCasesAndCitations(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	one := filepath.Join(base, "a", "web")
	two := filepath.Join(base, "b", "web")
	for _, r := range []string{one, two} {
		if out, e := Git("init", "-q", r).CombinedOutput(); e != nil {
			t.Fatal(e, string(out))
		}
	}
	if out, e := Git("-C", one, "-c", "user.name=fixture", "-c", "user.email=fixture@invalid", "commit", "--allow-empty", "-qm", "fixture").CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	linked := filepath.Join(base, "linked")
	if out, e := Git("-C", one, "worktree", "add", "--detach", linked, "HEAD").CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	scope := NewScope(true)
	if !scope.sameRepository(one, linked) || scope.sameRepository(one, two) {
		t.Fatal("incorrect Git identity")
	}
	versions := []Version{{Repo: one, AC: filepath.Join(one, "gavel/ac1-x.md")}, {Repo: two, AC: filepath.Join(two, "gavel/ac1-x.md")}}
	if _, why := (Case{AC: "web/gavel/ac1-x.md"}).Pick(versions); !strings.Contains(why, versions[0].AC) || !strings.Contains(why, versions[1].AC) {
		t.Fatal(why)
	}
	if v, why := (Case{AC: versions[1].AC}).Pick(versions); why != "" || v.Repo != two {
		t.Fatal(v, why)
	}
	crossTree := versions[0]
	crossTree.Repo = two
	input := string(JudgeInput(crossTree, []Scored{{Entry: &Entry{Repo: two, Kind: KindIdea, Idea: "IE2"}}}))
	if strings.Contains(input, base) || !strings.Contains(input, "web-1/gavel/ac1-x.md") || !strings.Contains(input, "web-2 backlog IE2") {
		t.Fatal(input)
	}
}

func TestReplayCrossTreeWriteFromPlainFolder(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(root, "team")
	if out, e := Git("init", "-q", tree).CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	plain := filepath.Join(root, "notes")
	if err = os.Mkdir(plain, 0700); err != nil {
		t.Fatal(err)
	}
	ac := filepath.Join(tree, "gavel", "ac1-scope.md")
	archive := filepath.Join(root, "archive")
	if err = os.Mkdir(archive, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(archive, "id.jsonl")
	data := fmt.Sprintf(`{"type":"user","entrypoint":"cli","sessionId":"id","cwd":%q,"timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"start in the tree"}}
{"type":"assistant","entrypoint":"cli","sessionId":"id","cwd":%q,"timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","name":"Write","id":"w","input":{"file_path":%q,"content":"confirmed text"}}]}}
{"type":"user","entrypoint":"cli","sessionId":"id","cwd":%q,"timestamp":"2026-01-01T00:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"w","content":"ok"}]}}
`, tree, plain, ac, plain)
	if err = os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	in := readAll(t, NewScope(true), root, root, []string{archive})
	if len(in.Problems) > 0 || len(in.Versions) != 1 {
		t.Fatal(in)
	}
	v := in.Versions[0]
	if v.Repo != tree || v.Writer != plain || v.AC != ac || v.Text != "confirmed text" {
		t.Fatal(v)
	}
}

// AT1: a session of each client that moves between unrelated folders gives evidence under its own session ID.
func TestBothClientsMoveBetweenUnrelatedFolders(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dirs := []string{filepath.Join(base, "a", "web"), filepath.Join(base, "b", "web"), filepath.Join(base, "plain")}
	for _, tree := range dirs[:2] {
		if out, e := Git("init", "-q", tree).CombinedOutput(); e != nil {
			t.Fatal(e, string(out))
		}
	}
	if err = os.Mkdir(dirs[2], 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var claude, codex strings.Builder
	fmt.Fprintf(&codex, `{"type":"session_meta","timestamp":%q,"payload":{"id":"c","source":"cli","originator":"codex-tui","cwd":%q}}`+"\n", now.Format(time.RFC3339Nano), dirs[0])
	want := map[string]string{}
	for i, dir := range dirs {
		stamp := now.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano)
		for _, client := range []string{"claude", "codex"} {
			goal, reply := fmt.Sprintf("%s goal %d", client, i), fmt.Sprintf("%s reply %d", client, i)
			want[goal], want[reply] = dir, dir
			if client == "claude" {
				fmt.Fprintf(&claude, `{"type":"user","entrypoint":"cli","sessionId":"a","timestamp":%q,"cwd":%q,"message":{"role":"user","content":%q}}
{"type":"assistant","entrypoint":"cli","sessionId":"a","timestamp":%q,"cwd":%q,"message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":%q}]}}
`, stamp, dir, goal, stamp, dir, reply)
			} else {
				fmt.Fprintf(&codex, `{"type":"turn_context","payload":{"turn_id":"t%d","cwd":%q}}
{"type":"response_item","timestamp":%q,"payload":{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}}
{"type":"response_item","timestamp":%q,"payload":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":%q}]}}
`, i, dir, stamp, goal, stamp, reply)
			}
		}
	}
	for path, body := range map[string]string{
		filepath.Join(base, "projects", claudeDirName(dirs[0]), "a.jsonl"): claude.String(),
		filepath.Join(base, "sessions", "rollout-c.jsonl"):                 codex.String(),
	} {
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	d, err := Refresh(freshLive(), base, base, NewScope(true), new(countingEmbed), now)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range append(slices.Clone(d.Compass), d.TrailEntries...) {
		if dir, ok := want[entry.Text]; ok {
			if dir != entry.Repo {
				t.Fatalf("%q: %s, want %s", entry.Text, entry.Repo, dir)
			}
			delete(want, entry.Text)
		}
	}
	if len(want) != 0 {
		t.Fatal("missing entries", want)
	}
}

// readAll reads every input with observation staying on.
func readAll(t *testing.T, scope Scope, claudeHome, codexHome string, archives []string) Inputs {
	t.Helper()
	in, err := ReadInputs(scope, func() error { return nil }, claudeHome, codexHome, archives)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

// AT6: turning observation off after the first transcript stops the reading before the next one.
func TestReadingStopsWhenObservationEnds(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "p")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one", "two"} {
		line := fmt.Sprintf(`{"type":"user","entrypoint":"cli","sessionId":%q,"cwd":%q,"timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"goal %s"}}`+"\n", name, home, name)
		if err := os.WriteFile(filepath.Join(dir, name+".jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if in := readAll(t, NewScope(true), home, home, nil); len(in.Messages) != 2 {
		t.Fatalf("both transcripts: %+v", in)
	}
	// At the first check, the second transcript becomes a pipe with no writer, so opening it blocks. A reader
	// that opened it after observation ended would not return.
	two := filepath.Join(dir, "two.jsonl")
	off := fmt.Errorf("observation is off")
	checks := 0
	type result struct {
		in  Inputs
		err error
	}
	done := make(chan result, 1)
	go func() {
		in, err := ReadInputs(NewScope(true), func() error {
			checks++
			if checks == 1 {
				if err := os.Remove(two); err != nil {
					return err
				}
				if err := syscall.Mkfifo(two, 0o600); err != nil {
					return err
				}
				return nil
			}
			return off
		}, home, home, nil)
		done <- result{in, err}
	}()
	select {
	case r := <-done:
		if r.err != off || checks != 2 || len(r.in.Messages) != 0 {
			t.Fatalf("err %v after %d checks: %+v", r.err, checks, r.in)
		}
	case <-time.After(5 * time.Second):
		if f, err := os.OpenFile(two, os.O_WRONLY, 0); err == nil {
			f.Close()
		}
		<-done
		t.Fatal("the second transcript was opened after observation ended")
	}
}
