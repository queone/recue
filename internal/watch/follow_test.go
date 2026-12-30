package watch

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// jsonl joins records as transcript lines.
func jsonl(t *testing.T, recs ...map[string]any) string {
	t.Helper()
	var b strings.Builder
	for _, r := range recs {
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(append(line, '\n'))
	}
	return b.String()
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func stamp(i int) string {
	return time.Date(2026, 12, 29, 10, 0, i, 0, time.UTC).Format(time.RFC3339Nano)
}

// claudeLine copies the shape of a Claude Code transcript record.
func claudeLine(kind, cwd, entrypoint string, sidechain bool, i int, message map[string]any) map[string]any {
	r := map[string]any{"type": kind, "sessionId": "s1", "cwd": cwd, "isSidechain": sidechain, "timestamp": stamp(i), "uuid": "u" + string(rune('a'+i)), "userType": "external", "version": "2.1.358"}
	if entrypoint != "" {
		r["entrypoint"] = entrypoint
	}
	if message != nil {
		r["message"] = message
	}
	return r
}

// AT1: the follower follows a Claude cli transcript and a Codex interactive rollout, and no -p run, Claude
// subagent, Codex subagent or Codex exec review run.
func TestFollowHeaderShapes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	prompt := map[string]any{"role": "user", "content": "hello"}
	meta := func(originator string, source any, thread any) string {
		return jsonl(t, map[string]any{"type": "session_meta", "timestamp": stamp(0), "payload": map[string]any{"id": "c1", "cwd": dir, "originator": originator, "source": source, "thread_source": thread, "timestamp": stamp(0)}},
			map[string]any{"type": "event_msg", "timestamp": stamp(1), "payload": map[string]any{"type": "task_started", "turn_id": "t1"}})
	}
	subagent := map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": "p1", "depth": 1, "agent_path": "/root/audit", "agent_nickname": "Ampere", "agent_role": nil}}}
	for _, tc := range []struct {
		name, text, client string
	}{
		{"claude cli", jsonl(t, map[string]any{"type": "system", "subtype": "bridge_status", "entrypoint": "cli", "isSidechain": false, "sessionId": "s1", "cwd": dir, "timestamp": stamp(0)}, claudeLine("user", dir, "cli", false, 1, prompt)), "claude"},
		{"codex cli", meta("codex-tui", "cli", "user"), "codex"},
		{"codex vscode", meta("codex-tui", "vscode", nil), "codex"},
		{"claude -p", jsonl(t, claudeLine("user", dir, "sdk-cli", false, 1, prompt)), ""},
		{"claude subagent", jsonl(t, claudeLine("user", dir, "cli", true, 1, prompt)), ""},
		{"codex subagent", meta("codex-tui", subagent, "subagent"), ""},
		{"codex exec review", meta("codex_exec", "exec", "user"), ""},
	} {
		path := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "-")+".jsonl")
		writeFile(t, path, tc.text)
		p, _, _, err := ReadNew(path, FollowPoint{}, nil)
		if err != nil {
			t.Fatal(tc.name, err)
		}
		if p.Client != tc.client || (tc.client == "") != p.Skip {
			t.Errorf("%s: client %q skip %v", tc.name, p.Client, p.Skip)
		}
	}
}

// AT2: a Claude session runs while its session file names a live process with the recorded start; a Codex
// session runs while its writer lock exists and is held, and its rollout shows one the user types in.
func TestRunningSessions(t *testing.T) {
	t.Parallel()
	claude, codex := t.TempDir(), t.TempDir()
	// Claude Code records the start as ps prints it in UTC, such as "Tue Dec 29 10:04:05 2026".
	cmd := exec.Command("sleep", "30")
	before := time.Now().UTC().Truncate(time.Second)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	after := time.Now().UTC()
	pid := cmd.Process.Pid
	start := ""
	for at := before; !at.After(after); at = at.Add(time.Second) {
		if s := at.Format("Mon Jan 2 15:04:05 2006"); processStart(pid) == s {
			start = s
		}
	}
	if start == "" {
		t.Fatalf("start %q is not in the client's form between %v and %v", processStart(pid), before, after)
	}
	session := func(name string, pid int, start, entrypoint string) {
		b, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": name, "procStart": start, "kind": "interactive", "entrypoint": entrypoint, "status": "idle", "cwd": claude})
		writeFile(t, filepath.Join(claude, "sessions", name+".json"), string(b))
	}
	session("live", pid, start, "cli")
	session("restarted", pid, "Mon Jan 5 10:00:00 2026", "cli")
	session("gone", 999999, start, "cli")
	session("print", pid, start, "sdk-cli")
	locks := filepath.Join(codex, "thread-writer-locks")
	rollout := func(id, originator, source string) {
		writeFile(t, filepath.Join(codex, "sessions", "2026", "12", "29", "rollout-2026-12-29T10-00-00-"+id+".jsonl"), jsonl(t,
			map[string]any{"type": "session_meta", "timestamp": stamp(0), "payload": map[string]any{"id": id, "cwd": codex, "originator": originator, "source": source}}))
	}
	for _, id := range []string{"loaded", "stale", "bare", "review"} {
		writeFile(t, filepath.Join(locks, id+".lock"), "")
	}
	rollout("loaded", "codex-tui", "cli")
	rollout("stale", "codex-tui", "cli")
	rollout("review", "codex_exec", "exec")
	for _, id := range []string{"loaded", "bare", "review"} {
		f, err := os.Open(filepath.Join(locks, id+".lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for _, r := range RunningSessions(claude, codex) {
		got = append(got, r.Client+" "+r.ID)
	}
	if strings.Join(got, ",") != "claude live,codex loaded" {
		t.Fatalf("running: %v", got)
	}
	// The stale lock was free and stays free: the check took and released it.
	if !held(filepath.Join(locks, "loaded.lock")) || held(filepath.Join(locks, "stale.lock")) {
		t.Fatal("lock check changed a lock")
	}
}

// The follower gives a Claude prompt, a successful write and a turn end with its final reply; a failed write
// gives nothing.
func TestFollowClaudeEvents(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s1.jsonl")
	write := func(id, file string) map[string]any {
		return map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": id, "name": "Write", "input": map[string]any{"file_path": file, "content": "x\n"}}}}
	}
	result := func(id string, failed bool) map[string]any {
		return map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": failed, "content": "done"}}}
	}
	end := claudeLine("system", dir, "cli", false, 7, nil)
	end["subtype"] = "turn_duration"
	writeFile(t, path, jsonl(t,
		claudeLine("user", dir, "cli", false, 1, map[string]any{"role": "user", "content": "write it"}),
		claudeLine("assistant", dir, "cli", false, 2, write("w1", "gavel/ac1-x.md")),
		claudeLine("user", dir, "cli", false, 3, result("w1", false)),
		claudeLine("assistant", dir, "cli", false, 4, write("w2", "gavel/ac1-x.md")),
		claudeLine("user", dir, "cli", false, 5, result("w2", true)),
		claudeLine("assistant", dir, "cli", false, 6, map[string]any{"role": "assistant", "stop_reason": "end_turn", "content": []any{map[string]any{"type": "text", "text": "Awaiting Implement."}}}),
		end)+`{"type":"us`)
	p, events, _, err := ReadNew(path, FollowPoint{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range events {
		got = append(got, e.Hook.Event+":"+e.Hook.ToolID+":"+e.Hook.Last)
	}
	if strings.Join(got, ",") != "UserPromptSubmit::,PostToolUse:w1:,Stop::Awaiting Implement." || events[2].Receipt == "" {
		t.Fatalf("events %v", got)
	}
	// The cut last line is read once it is whole.
	b, _ := os.ReadFile(path)
	writeFile(t, path, string(b)+`er","sessionId":"s1","cwd":"`+dir+`","timestamp":"`+stamp(9)+`","message":{"role":"user","content":"next"}}`+"\n")
	if _, more, _, err := ReadNew(path, p, nil); err != nil || len(more) != 1 || more[0].Hook.Event != "UserPromptSubmit" {
		t.Fatalf("next events %v %v", more, err)
	}
}

// AT7 and AT8: a Codex turn's events wait for its folder; a turn with none gives nothing; a replaced
// transcript is read again from its start.
func TestFollowCodexFolderAndReplacement(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout-c1.jsonl")
	ev := func(i int, payload map[string]any) map[string]any {
		return map[string]any{"type": "event_msg", "timestamp": stamp(i), "payload": payload}
	}
	user := func(i int, turn string) map[string]any {
		return ev(i, map[string]any{"type": "item_completed", "turn_id": turn, "item": map[string]any{"type": "UserMessage", "id": "m" + turn}})
	}
	done := func(i int, turn string) map[string]any {
		return ev(i, map[string]any{"type": "task_complete", "turn_id": turn, "last_agent_message": "done " + turn})
	}
	alpha := filepath.Join(dir, "alpha")
	writeFile(t, path, jsonl(t,
		map[string]any{"type": "session_meta", "timestamp": stamp(0), "payload": map[string]any{"id": "c1", "cwd": dir, "originator": "codex-tui", "source": "cli", "thread_source": "user"}},
		ev(1, map[string]any{"type": "task_started", "turn_id": "late"}),
		user(2, "late"),
		map[string]any{"type": "turn_context", "timestamp": stamp(3), "payload": map[string]any{"turn_id": "late", "cwd": alpha}},
		done(4, "late"),
		ev(5, map[string]any{"type": "task_started", "turn_id": "none"}),
		user(6, "none"),
		done(7, "none"),
		ev(8, map[string]any{"type": "task_started", "turn_id": "own"}),
		map[string]any{"type": "turn_context", "timestamp": stamp(9), "payload": map[string]any{"turn_id": "own", "cwd": dir}},
		user(10, "own"),
	))
	p, events, _, err := ReadNew(path, FollowPoint{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range events {
		got = append(got, e.Hook.Event+":"+e.Hook.Turn+":"+e.Hook.Cwd)
	}
	want := "UserPromptSubmit:late:" + alpha + ",Stop:late:" + alpha + ",UserPromptSubmit:own:" + dir
	if strings.Join(got, ",") != want || p.Folder != dir {
		t.Fatalf("events %v", got)
	}
	// A shorter file in its place is read from its start.
	replaced := path + ".new"
	writeFile(t, replaced, jsonl(t,
		map[string]any{"type": "session_meta", "timestamp": stamp(0), "payload": map[string]any{"id": "c1", "cwd": dir, "originator": "codex-tui", "source": "cli", "thread_source": "user"}},
		ev(1, map[string]any{"type": "task_started", "turn_id": "fresh"}),
		map[string]any{"type": "turn_context", "timestamp": stamp(2), "payload": map[string]any{"turn_id": "fresh", "cwd": dir}},
		user(3, "fresh")))
	if err = os.Rename(replaced, path); err != nil {
		t.Fatal(err)
	}
	_, events, restarted, err := ReadNew(path, p, nil)
	if err != nil || !restarted || len(events) != 1 || events[0].Hook.Turn != "fresh" {
		t.Fatalf("replacement: %v %v %v", events, restarted, err)
	}
}

// A point keeps no write call or reply text from a folder outside the allowed repositories, and a waiting
// Codex write keeps only its files inside them.
func TestFollowKeepsOnlyAllowedText(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	alpha, other := filepath.Join(dir, "alpha"), filepath.Join(dir, "other")
	allowed := func(folder string) bool { return folder == alpha || strings.HasPrefix(folder, alpha+"/") }
	write := func(id, file, text string) map[string]any {
		return map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": text}, map[string]any{"type": "tool_use", "id": id, "name": "Write", "input": map[string]any{"file_path": file, "content": "body-" + id}}}}
	}
	path := filepath.Join(dir, "s1.jsonl")
	writeFile(t, path, jsonl(t,
		claudeLine("user", alpha, "cli", false, 1, map[string]any{"role": "user", "content": "go"}),
		claudeLine("assistant", alpha, "cli", false, 2, write("in", filepath.Join(alpha, "gavel/ac1-x.md"), "kept reply")),
		claudeLine("assistant", alpha, "cli", false, 3, write("out-file", filepath.Join(other, "notes.md"), "kept reply")),
		claudeLine("assistant", other, "cli", false, 4, write("out-folder", filepath.Join(alpha, "gavel/ac2-y.md"), "SECRET-reply")),
	))
	p, _, _, err := ReadNew(path, FollowPoint{}, allowed)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Tools["in"]; !ok || len(p.Tools) != 1 || p.Last != "" {
		t.Fatalf("tools %v last %q", p.Tools, p.Last)
	}
	ev := func(i int, payload map[string]any) map[string]any {
		return map[string]any{"type": "event_msg", "timestamp": stamp(i), "payload": payload}
	}
	rollout := filepath.Join(dir, "rollout-c1.jsonl")
	writeFile(t, rollout, jsonl(t,
		map[string]any{"type": "session_meta", "timestamp": stamp(0), "payload": map[string]any{"id": "c1", "cwd": dir, "originator": "codex-tui", "source": "cli"}},
		ev(1, map[string]any{"type": "task_started", "turn_id": "t1"}),
		ev(2, map[string]any{"type": "item_completed", "turn_id": "t1", "item": map[string]any{"type": "FileChange", "id": "f1", "status": "completed", "changes": map[string]any{
			filepath.Join(alpha, "plan.md"): map[string]any{"type": "add", "content": "kept"},
			filepath.Join(other, "plan.md"): map[string]any{"type": "add", "content": "SECRET-codex"}}}}),
		ev(3, map[string]any{"type": "item_completed", "turn_id": "t1", "item": map[string]any{"type": "FileChange", "id": "f2", "status": "completed", "changes": map[string]any{
			filepath.Join(other, "a.md"): map[string]any{"type": "add", "content": "SECRET-codex"}}}}),
	))
	c, _, _, err := ReadNew(rollout, FollowPoint{}, allowed)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Waiting) != 1 || c.Waiting[0].Hook.ToolID != "f1" {
		t.Fatalf("waiting %v", c.Waiting)
	}
	for _, point := range []FollowPoint{p, c} {
		b, _ := json.Marshal(point)
		if strings.Contains(string(b), "SECRET") || strings.Contains(string(b), "body-out") {
			t.Fatalf("point keeps text from outside: %s", b)
		}
	}
}

// A skipped transcript replaced by an interactive one, and a header rewritten in place with the same length
// and tail, are read again from their start.
func TestFollowRereadsReplacedHeaders(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s1.jsonl")
	prompt := map[string]any{"role": "user", "content": "hello"}
	writeFile(t, path, jsonl(t, claudeLine("user", dir, "sdk-cli", false, 1, prompt)))
	p, _, _, err := ReadNew(path, FollowPoint{}, nil)
	if err != nil || !p.Skip {
		t.Fatalf("skip %v %v", p.Skip, err)
	}
	fresh := path + ".new"
	writeFile(t, fresh, jsonl(t, claudeLine("user", dir, "cli", false, 1, prompt)))
	if err = os.Rename(fresh, path); err != nil {
		t.Fatal(err)
	}
	p, events, restarted, err := ReadNew(path, p, nil)
	if err != nil || !restarted || p.Client != "claude" || len(events) != 1 {
		t.Fatalf("replaced skip: %v %v %v %v", p.Client, events, restarted, err)
	}
	// Enough lines that the tail digest does not reach the header.
	lines := []map[string]any{claudeLine("user", dir, "cli", false, 1, prompt)}
	for i := range 60 {
		lines = append(lines, claudeLine("assistant", dir, "cli", false, 2, map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": strings.Repeat("x", 100) + string(rune('a'+i%26))}}}))
	}
	writeFile(t, path, jsonl(t, lines...))
	p, _, _, err = ReadNew(path, FollowPoint{}, nil)
	if err != nil || p.Client != "claude" {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The same length: "hello" becomes "HELLO" in the header line.
	i := strings.Index(string(b), "hello")
	if _, err = f.WriteAt([]byte("HELLO"), int64(i)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, _, restarted, err = ReadNew(path, p, nil); err != nil || !restarted {
		t.Fatalf("rewritten header: %v %v", restarted, err)
	}
}

// Reading stops before an invalid line, or one missing a required field, and the checkpoint never passes it.
func TestFollowStopsAtInvalidLine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s1.jsonl")
	prompt := map[string]any{"role": "user", "content": "hello"}
	good := jsonl(t, claudeLine("user", dir, "cli", false, 1, prompt))
	missing := claudeLine("user", dir, "", false, 2, prompt)
	delete(missing, "timestamp")
	for _, bad := range []string{"{not json\n", jsonl(t, missing)} {
		writeFile(t, path, good+bad+jsonl(t, claudeLine("user", dir, "", false, 3, prompt)))
		p, events, _, err := ReadNew(path, FollowPoint{}, nil)
		if !errors.Is(err, ErrInvalidLine) || len(events) != 1 || p.Offset != int64(len(good)) {
			t.Fatalf("%q: events %d offset %d err %v", bad, len(events), p.Offset, err)
		}
		if _, more, _, err := ReadNew(path, p, nil); !errors.Is(err, ErrInvalidLine) || len(more) != 0 {
			t.Fatalf("%q: again %v %v", bad, more, err)
		}
	}
}
