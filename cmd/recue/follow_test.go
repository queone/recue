package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/watch"
)

// grantAll grants the whole root, opts alpha in, and writes an earlier root session that wants a manifest.
func (l *liveWorld) grantAll() {
	l.t.Helper()
	must(l.t, os.Remove(filepath.Join(l.root, "beta", "plan.md")))
	l.git(l.root, "init", "-q")
	must(l.t, privateJSON(filepath.Join(l.state, watch.ScopeFile), map[string]string{"allRoot": l.root}))
	l.okW(nil, "opt-in", filepath.Join(l.root, "alpha"))
	at := time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
	l.claudeSession("source", ".", "cli", user(at, "remember this"), reply(at, "For alpha AC7 keep manifest"))
}

// claudeTurn appends to Claude session id, in folder cwd under the root, one turn: a prompt, the records
// between, a final reply and the turn end. It gives the turn end's key.
func (l *liveWorld) claudeTurn(id, launch, cwd, prompt, final string, between ...rec) string {
	l.t.Helper()
	l.items++
	key := "end-" + strconv.Itoa(l.items)
	now := func() string { return time.Now().Format(time.RFC3339Nano) }
	recs := append([]rec{user(now(), prompt)}, between...)
	last := reply(now(), final)
	last["message"].(rec)["stop_reason"] = "end_turn"
	recs = append(recs, last, rec{"type": "system", "subtype": "turn_duration", "uuid": key, "timestamp": now()})
	var b strings.Builder
	for _, r := range recs {
		r["sessionId"], r["cwd"], r["entrypoint"], r["isSidechain"] = id, filepath.Join(l.root, cwd), "cli", false
		if _, ok := r["timestamp"]; !ok {
			r["timestamp"] = now()
		}
		line, _ := json.Marshal(r)
		b.Write(append(line, '\n'))
	}
	path := l.claudePath(id, launch)
	if _, err := os.Stat(path); err != nil {
		write(l.t, path, "")
	}
	appendTo(l.t, path, b.String())
	return key
}

// claudeRunning writes a Claude session file for id that names a live process with its recorded start, and
// gives the file's path.
func (l *liveWorld) claudeRunning(id string) string {
	l.t.Helper()
	cmd := exec.Command("sleep", "120")
	must(l.t, cmd.Start())
	l.t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ps := exec.Command("ps", "-p", strconv.Itoa(cmd.Process.Pid), "-o", "lstart=")
	ps.Env = append(os.Environ(), "TZ=UTC")
	out, err := ps.Output()
	must(l.t, err)
	b, _ := json.Marshal(rec{"pid": cmd.Process.Pid, "sessionId": id, "procStart": strings.TrimSpace(string(out)), "kind": "interactive", "entrypoint": "cli", "status": "busy"})
	file := filepath.Join(l.claude, "sessions", strconv.Itoa(cmd.Process.Pid)+".json")
	write(l.t, file, string(b))
	return file
}

// claudePrompt appends a prompt in alpha to Claude session id's transcript.
func (l *liveWorld) claudePrompt(id, text string) {
	l.t.Helper()
	r := user(time.Now().Format(time.RFC3339Nano), text)
	r["sessionId"], r["cwd"], r["entrypoint"], r["isSidechain"] = id, filepath.Join(l.root, "alpha"), "cli", false
	line, _ := json.Marshal(r)
	path := l.claudePath(id, "alpha")
	if _, err := os.Stat(path); err != nil {
		write(l.t, path, "")
	}
	appendTo(l.t, path, string(line)+"\n")
}

// An event the store fails to record pauses it, as a failed hook did, and the next prompt recovers.
func TestFollowFailedEventPauses(t *testing.T) {
	t.Parallel()
	l := startLive(t)
	l.send("a", "1", "UserPromptSubmit", "")
	until(t, func() bool { d, _ := l.disk.Read(); return d.Clients["a"].Turn == "1" })
	// A file change that the store cannot read.
	line, _ := json.Marshal(rec{"type": "event_msg", "timestamp": time.Now().Format(time.RFC3339Nano), "payload": rec{"type": "item_completed", "turn_id": "1", "item": rec{
		"type": "FileChange", "id": "broken", "status": "completed", "changes": []string{}}}})
	appendTo(t, l.thread("a"), string(line)+"\n")
	until(t, func() bool { return l.disk.Paused() != "" })
	l.send("a", "2", "UserPromptSubmit", "")
	until(t, func() bool { d, _ := l.disk.Read(); return d.Clients["a"].Turn == "2" && l.disk.Paused() == "" })
}

// A narrower grant removes from saved points the write calls and reply text it no longer admits, before a
// new turn end can copy them.
func TestFollowNarrowedGrantPrunesPoints(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	l.start()
	ac := filepath.Join(l.root, "alpha", "gavel", "ac1-x.md")
	now := time.Now().Format(time.RFC3339Nano)
	line := func(r rec, cwd string) string {
		r["sessionId"], r["cwd"], r["entrypoint"], r["isSidechain"] = "p1", cwd, "cli", false
		b, _ := json.Marshal(r)
		return string(b) + "\n"
	}
	alpha := filepath.Join(l.root, "alpha")
	// A session started in the root works in alpha: reply text and a write call with no result yet; then a
	// tool-only line in the root.
	path := l.claudePath("p1", ".")
	write(t, path, line(user(now, "@s84 start"), alpha)+line(reply(now, "alpha reply body"), alpha)+line(toolUse(now, "w1", "Write", rec{"file_path": ac, "content": "@ac pending body\n"}), alpha)+
		line(toolUse(now, "r1", "Read", rec{"file_path": filepath.Join(l.root, "plan.md")}), l.root))
	saved := func() string {
		d, err := l.disk.Read()
		must(t, err)
		b, err := json.Marshal(d.Follow)
		must(t, err)
		return string(b)
	}
	until(t, func() bool {
		return strings.Contains(saved(), "pending body") && strings.Contains(saved(), "alpha reply body")
	})
	l.scope(".")
	// The turn ends in the root before the next scan.
	appendTo(t, path, line(rec{"type": "system", "subtype": "turn_duration", "uuid": "end-p1", "timestamp": time.Now().Format(time.RFC3339Nano)}, l.root))
	until(t, func() bool {
		s := saved()
		return !strings.Contains(s, "pending body") && !strings.Contains(s, "alpha reply body") && strings.Contains(l.turns(), "session p1")
	})
	files, err := filepath.Glob(filepath.Join(pilot{root: l.root, state: l.state, disk: l.disk}.inboxDir(), "*.json"))
	must(t, err)
	for _, file := range files {
		b, err := os.ReadFile(file)
		must(t, err)
		if strings.Contains(string(b), "alpha reply body") {
			t.Fatalf("a receipt kept revoked text: %s", b)
		}
	}
}

// AT3: with file events off, a session that starts, ends a turn and ends between two scans is read to its
// last line and judged. A turn that ended before the first scan is history.
func TestFollowShortSessionBetweenScans(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	l.grantAll()
	l.claudeTurn("early", "alpha", "alpha", "@s88 an earlier unrelated turn", "Which colour?")
	l.start(conflict, "RECUE_FILE_EVENTS=off", "RECUE_RESCAN=1s")
	l.claudeTurn("short", "alpha", "alpha", "outline the change", "For alpha AC7 omit manifest?")
	until(t, func() bool { return strings.Contains(l.turns(), "session short turn end-2 ready") })
	if len(l.calls()) != 1 || strings.Contains(l.turns(), "early") {
		t.Fatalf("%d calls; turns %s", len(l.calls()), l.turns())
	}
}

// AT4: a judged turn is not judged again after a restart; a turn recorded but not judged is judged once after
// it; a turn whose call started before a crash gets no second call.
func TestFollowRestartJudgesOnce(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	l.grantAll()
	l.start(conflict)
	first := l.claudeTurn("r1", "alpha", "alpha", "outline the change", "For alpha AC7 omit manifest?")
	until(t, func() bool { return strings.Contains(l.turns(), "turn "+first+" ready") })
	// The ready receipt keeps its status and note.
	receipts := func() string {
		files, err := filepath.Glob(filepath.Join(pilot{root: l.root, state: l.state, disk: l.disk}.inboxDir(), "*.json"))
		must(t, err)
		var b strings.Builder
		for _, file := range files {
			text, err := os.ReadFile(file)
			must(t, err)
			b.Write(text)
		}
		return b.String()
	}
	before := receipts()
	if !strings.Contains(before, "keep manifest") {
		t.Fatalf("no note in the receipt: %s", before)
	}
	l.crash()
	l.start(conflict)
	time.Sleep(3 * time.Second)
	if n := len(l.calls()); n != 1 || strings.Count(l.turns(), "session r1 ") != 1 || !strings.Contains(l.turns(), "turn "+first+" ready") || receipts() != before {
		t.Fatalf("after restart: %d calls, turns %s", n, l.turns())
	}
	// Recorded while the service was down, not judged.
	l.crash()
	second := l.claudeTurn("r1", "alpha", "alpha", "outline it again", "For alpha AC7 omit manifest now?")
	p := pilot{root: l.root, state: l.state, disk: l.disk}
	stop := watch.Signal{Client: "claude", Writer: filepath.Join(l.root, "alpha"), Receipt: second, At: time.Now(), Hook: watch.Hook{Event: "Stop", ID: "r1", Path: l.claudePath("r1", "alpha"), Cwd: filepath.Join(l.root, "alpha"), Last: "For alpha AC7 omit manifest now?"}}
	fresh, err := p.receiveStop(stop, filepath.Join(l.root, "alpha"))
	must(t, err)
	if !fresh {
		t.Fatal("receipt not recorded")
	}
	l.start(conflict)
	until(t, func() bool { return strings.Contains(l.turns(), "turn "+second+" ready") })
	if n := len(l.calls()); n != 2 {
		t.Fatalf("%d calls after the recorded turn", n)
	}
	// A crash during a call: its start is in the ledger and its claim is stored.
	l.crash()
	l.start(conflict, "RECUE_FAKE_WAIT_GATE=1")
	third := l.claudeTurn("r1", "alpha", "alpha", "and once more", "For alpha AC7 omit manifest again?")
	until(t, func() bool { return l.countLog(notes.KindCallStart) == 3 })
	l.crash()
	// The call ends after the crash, so the restarted service finds the lock free and the claim stored.
	write(t, filepath.Join(l.fakeLog, "judge-go"), "ok")
	until(t, func() bool {
		lock, err := notes.Store{Dir: l.state}.LockEvent(time.Now())
		if err != nil {
			return false
		}
		lock.Release()
		return true
	})
	l.start(conflict)
	until(t, func() bool { return strings.Contains(l.turns(), "turn "+third+" claim closed") })
	if l.countLog(notes.KindCallStart) != 3 || l.countLog(notes.KindCallEnd) != 2 {
		t.Fatalf("%d call starts, %d ends", l.countLog(notes.KindCallStart), l.countLog(notes.KindCallEnd))
	}
}

// AT5: a successful write gives a plan version and no judgement; the reply "Awaiting Implement." gives one.
// A failed write gives no version. A Codex patch to an AC and a write to plan.md each give a version.
func TestFollowWritesAndPlanStop(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	l.grantAll()
	l.start(conflict)
	ac := filepath.Join(l.root, "alpha", "gavel", "ac1-x.md")
	writeAC := func(id, text string, failed bool) []rec {
		write(t, ac, text)
		if failed {
			write(t, ac, "")
		}
		return []rec{toolUse(time.Now().Format(time.RFC3339Nano), id, "Write", rec{"file_path": ac, "content": text}), toolResult(time.Now().Format(time.RFC3339Nano), id, failed)}
	}
	versions := func() int {
		d, _ := l.disk.Read()
		n := 0
		for _, v := range d.Trail {
			if v.AC == filepath.Join(l.root, "alpha/gavel/ac1-x.md") {
				n++
			}
		}
		return n
	}
	l.claudeTurn("w", "alpha", "alpha", "draft it", "Drafted.", writeAC("t1", "@ac omit manifest\n", false)...)
	until(t, func() bool { return versions() == 1 && strings.Contains(l.turns(), "local match only") })
	if len(l.calls()) != 0 {
		t.Fatal("a write was judged")
	}
	l.claudeTurn("w", "alpha", "alpha", "fix it", "Not written.", writeAC("t2", "@ac broken\n", true)...)
	until(t, func() bool {
		return strings.Count(l.turns(), "session w ") == 1 && !strings.Contains(l.turns(), "pending")
	})
	time.Sleep(500 * time.Millisecond)
	if versions() != 1 {
		t.Fatalf("a failed write gave a version: %d", versions())
	}
	key := l.claudeTurn("w", "alpha", "alpha", "write the plan", "Awaiting Implement.", writeAC("t3", "@ac omit manifest entirely\n", false)...)
	until(t, func() bool { return strings.Contains(l.turns(), "turn "+key+" ready") })
	if versions() != 2 || len(l.calls()) != 1 || !strings.Contains(l.lastInput(), "omit manifest entirely") {
		t.Fatalf("plan stop: %d versions, %d calls", versions(), len(l.calls()))
	}
	// Codex: a patch to an AC, and a write to plan.md.
	l.send("a", "c1", "UserPromptSubmit", "")
	l.send("a", "c1", "PostToolUse", "@ac codex plan")
	planFile := filepath.Join(l.root, "alpha", "plan.md")
	write(t, planFile, "- IE1: @s99 same-repo decoy\n- IE2: @s95 a new idea\n")
	l.items++
	line, _ := json.Marshal(rec{"type": "event_msg", "timestamp": time.Now().Format(time.RFC3339Nano), "payload": rec{"type": "item_completed", "turn_id": "c1", "item": rec{
		"type": "FileChange", "id": "plan-" + strconv.Itoa(l.items), "status": "completed", "changes": rec{planFile: rec{"type": "update", "unified_diff": "@@ -1 +1,2 @@\n - IE1: @s99 same-repo decoy\n+- IE2: @s95 a new idea\n"}}}}})
	appendTo(t, l.thread("a"), string(line)+"\n")
	l.send("a", "c1", "Stop", "")
	until(t, func() bool {
		d, _ := l.disk.Read()
		patched, idea := false, false
		for _, v := range d.Trail {
			patched = patched || v.AC == filepath.Join(l.root, "alpha/gavel/ac7-manifest.md") && v.Text == "@ac codex plan\n"
		}
		for _, e := range d.TrailEntries {
			idea = idea || e.Kind == watch.KindIdea && e.Repo == filepath.Join(l.root, "alpha") && strings.Contains(e.Text, "a new idea")
		}
		return patched && idea
	})
}

// AT6: a session that moves from the root to alpha counts each message for its own folder, and a write to
// beta counts for beta, for both clients.
func TestFollowPerLineRepository(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	l.grantAll()
	l.start()
	beta := filepath.Join(l.root, "beta", "gavel", "ac1-x.md")
	write(t, beta, "@ac beta plan\n")
	now := time.Now().Format(time.RFC3339Nano)
	l.claudeTurn("mover", ".", ".", "@s91 root words of claude", "Noted.")
	l.claudeTurn("mover", ".", "alpha", "@s92 alpha words of claude", "Done.", toolUse(now, "b1", "Write", rec{"file_path": beta, "content": "@ac beta plan\n"}), toolResult(now, "b1", false))
	// Codex: a turn in the root, then one in alpha that writes beta's AC.
	path := l.thread("a")
	turn := func(id, cwd, words string, extra ...rec) {
		at := time.Now().Format(time.RFC3339Nano)
		lines := []rec{
			{"type": "event_msg", "timestamp": at, "payload": rec{"type": "task_started", "turn_id": id}},
			{"type": "turn_context", "timestamp": at, "payload": rec{"turn_id": id, "cwd": cwd}},
			{"type": "response_item", "timestamp": at, "payload": rec{"type": "message", "role": "user", "content": []rec{{"type": "input_text", "text": words}}}},
			{"type": "event_msg", "timestamp": at, "payload": rec{"type": "item_completed", "turn_id": id, "item": rec{"type": "UserMessage", "id": "u" + id}}},
		}
		lines = append(lines, extra...)
		lines = append(lines, rec{"type": "response_item", "timestamp": at, "payload": rec{"type": "message", "role": "assistant", "phase": "final_answer", "content": []rec{{"type": "output_text", "text": "ok " + id}}}},
			rec{"type": "event_msg", "timestamp": at, "payload": rec{"type": "task_complete", "turn_id": id, "last_agent_message": "ok " + id}})
		var b strings.Builder
		for _, r := range lines {
			line, _ := json.Marshal(r)
			b.Write(append(line, '\n'))
		}
		appendTo(t, path, b.String())
	}
	turn("x1", l.root, "@s93 root words of codex")
	turn("x2", filepath.Join(l.root, "alpha"), "@s94 alpha words of codex", rec{"type": "event_msg", "timestamp": now, "payload": rec{"type": "item_completed", "turn_id": "x2", "item": rec{
		"type": "FileChange", "id": "beta-1", "status": "completed", "changes": rec{beta: rec{"type": "add", "content": "@ac beta plan\n"}}}}})
	until(t, func() bool {
		d, _ := l.disk.Read()
		found := map[string]string{}
		for _, e := range d.Compass {
			for _, w := range []string{"root words of claude", "alpha words of claude", "root words of codex", "alpha words of codex"} {
				if strings.Contains(e.Text, w) {
					found[w] = e.Repo
				}
			}
		}
		agents := map[string]string{}
		for _, e := range d.TrailEntries {
			if e.Kind == watch.KindAgent && (e.Text == "Noted." || e.Text == "Done." || e.Text == "ok x1" || e.Text == "ok x2") {
				agents[e.Text] = e.Repo
			}
		}
		writes := map[string]bool{}
		for _, v := range d.Trail {
			if v.AC == filepath.Join(l.root, "beta/gavel/ac1-x.md") && v.Repo == filepath.Join(l.root, "beta") && v.Writer == filepath.Join(l.root, "alpha") {
				writes[v.Session] = true
			}
		}
		return found["root words of claude"] == filepath.Join(l.root, ".") && found["alpha words of claude"] == filepath.Join(l.root, "alpha") && found["root words of codex"] == filepath.Join(l.root, ".") && found["alpha words of codex"] == filepath.Join(l.root, "alpha") &&
			agents["Noted."] == filepath.Join(l.root, ".") && agents["Done."] == filepath.Join(l.root, "alpha") && agents["ok x1"] == filepath.Join(l.root, ".") && agents["ok x2"] == filepath.Join(l.root, "alpha") && writes["mover"] && writes["a"]
	})
}

// AT8: with the rescan at 60 s, file events find an appended line and a new session within 2 s. With file
// events off, the rescan finds them. A replaced transcript keeps nothing of the old file.
func TestFollowLatencyAndReplacement(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"events", "rescan"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			// A running session whose transcript has been quiet for longer than retention.
			old := l.claudePath("old", "alpha")
			l.claudePrompt("old", "@s87 an old prompt")
			quiet := time.Now().Add(-watch.Retention - time.Hour)
			must(t, os.Chtimes(old, quiet, quiet))
			l.claudeRunning("old")
			if mode == "events" {
				l.start("RECUE_RESCAN=60s")
			} else {
				l.start("RECUE_RESCAN=1s", "RECUE_FILE_EVENTS=off")
			}
			soon := func(ready func() bool) {
				t.Helper()
				end := time.Now().Add(2 * time.Second)
				for time.Now().Before(end) {
					if ready() {
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
				t.Fatal("not found within 2 s")
			}
			if mode == "events" {
				// The first scan found the quiet transcript; its next line comes before any other event.
				d, err := l.disk.Read()
				must(t, err)
				seen := d.Clients["old"].LastSignal
				if seen.IsZero() {
					t.Fatal("the quiet session was not read")
				}
				l.claudePrompt("old", "@s86 a new prompt")
				soon(func() bool { d, _ := l.disk.Read(); return d.Clients["old"].LastSignal.After(seen) })
			}
			l.send("a", "one", "UserPromptSubmit", "")
			soon(func() bool { d, _ := l.disk.Read(); return d.Clients["a"].Turn == "one" })
			l.send("n", "two", "UserPromptSubmit", "")
			soon(func() bool { d, _ := l.disk.Read(); return d.Clients["n"].Turn == "two" })
			if mode == "rescan" {
				// A session file and its first prompt found by the same scan: the prompt has its source.
				file := l.claudeRunning("fresh")
				l.claudePrompt("fresh", "@s85 a fresh prompt")
				soon(func() bool { d, _ := l.disk.Read(); return d.Clients["fresh"].Source == file })
				return
			}
			// A new session with its first prompt.
			file := l.claudeRunning("fresh")
			l.claudePrompt("fresh", "@s85 a fresh prompt")
			soon(func() bool { d, _ := l.disk.Read(); return d.Clients["fresh"].Source == file })
			// A replaced transcript: its old message and version leave compass and trail.
			ac := filepath.Join(l.root, "alpha", "gavel", "ac2-y.md")
			write(t, ac, "@ac old version\n")
			now := time.Now().Format(time.RFC3339Nano)
			l.claudeTurn("rp", "alpha", "alpha", "@s90 old words only here", "Old reply.", toolUse(now, "o1", "Write", rec{"file_path": ac, "content": "@ac old version\n"}), toolResult(now, "o1", false))
			has := func(d watch.LiveData, text string) bool {
				for _, e := range append(append([]watch.Entry{}, d.Compass...), d.TrailEntries...) {
					if strings.Contains(e.Text, text) {
						return true
					}
				}
				for _, v := range d.Trail {
					if strings.Contains(v.Text, text) {
						return true
					}
				}
				return false
			}
			until(t, func() bool { d, _ := l.disk.Read(); return has(d, "old words only here") && has(d, "old version") })
			path := l.claudePath("rp", "alpha")
			must(t, os.Rename(path, path+".old"))
			l.claudeTurn("rp", "alpha", "alpha", "@s89 new words", "New reply.")
			until(t, func() bool {
				d, _ := l.disk.Read()
				return has(d, "new words") && !has(d, "old words only here") && !has(d, "old version")
			})
		})
	}
}

// AT9: Stop and PostToolUse payloads change nothing and start no call; a prompt hook adds no second prompt
// record and collects its note; one from a session that started outside the root starts a stopped service.
func TestFollowHooksIgnoredButPrompt(t *testing.T) {
	t.Parallel()
	l := startLive(t, conflict)
	l.plan("one")
	until(t, func() bool { return strings.Contains(l.turns(), "turn one ready") })
	state := func() string {
		d, err := l.disk.Read()
		must(t, err)
		b, _ := json.Marshal(d)
		return string(b)
	}
	before := state()
	alpha := filepath.Join(l.root, "alpha")
	for _, h := range []watch.Hook{
		{Event: "Stop", ID: "a", Turn: "one", Cwd: alpha, Path: l.thread("a"), Last: "Awaiting Implement."},
		{Event: "PostToolUse", ID: "a", Turn: "one", Cwd: alpha, Path: l.thread("a"), Tool: "apply_patch", ToolID: "x", Input: json.RawMessage(`{"command":"*** Begin Patch\n*** Add File: gavel/ac7-manifest.md\n+@ac other\n*** End Patch"}`), Output: json.RawMessage(`"Exit code: 0\nA gavel/ac7-manifest.md\n"`)},
	} {
		if out := l.hook("codex", h); out != "" {
			t.Fatal(out)
		}
	}
	time.Sleep(time.Second)
	if state() != before || len(l.calls()) != 1 || strings.Count(l.turns(), "session a ") != 1 {
		t.Fatal("a hook payload changed the store or started a call")
	}
	// The prompt hook collects the note and records no prompt; the follower records it from the transcript.
	note := l.prompt("two")
	if !strings.Contains(note, "keep manifest") {
		t.Fatal(note)
	}
	time.Sleep(500 * time.Millisecond)
	if d, _ := l.disk.Read(); d.Clients["a"].Turn != "one" {
		t.Fatal("the prompt hook recorded a prompt")
	}
	// A session that started outside the root, now in alpha, starts a stopped service and collects its note.
	l.crash()
	p := pilot{root: l.root, state: l.state, disk: l.disk}
	stop := watch.Signal{Client: "claude", Writer: "alpha", Receipt: "end-out", At: time.Now(), Hook: watch.Hook{Event: "Stop", ID: "outside", Cwd: alpha}}
	_, err := p.receiveStop(stop, "alpha")
	must(t, err)
	must(t, p.finishTurn(stop, "alpha", "", watch.PrivateOrigin+" a note for outside", []string{"."}))
	out := l.hook("claude", watch.Hook{Event: "UserPromptSubmit", ID: "outside", Cwd: alpha, Path: filepath.Join(l.base, "elsewhere", "outside.jsonl")})
	if !strings.Contains(out, "a note for outside") {
		t.Fatal(out)
	}
	until(t, func() bool { _, e := os.Stat(l.socket); return e == nil })
	// The hook's service ends once no session in the root runs.
	l.end("a")
	until(t, func() bool { _, e := os.Stat(l.socket); return os.IsNotExist(e) })
}

// AT10 and AT2: a v0.11.0 store loads, and its hook-made session records end at the first scan. recue log lists
// each running session by client and session ID.
func TestFollowOldStoreAndLog(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	must(t, l.disk.Update(func(d *watch.LiveData) error {
		d.Paired = true
		d.Follow = nil
		d.Clients["hooked"] = watch.Client{Client: "claude", Repo: "alpha", PID: os.Getpid(), Process: "Tue Dec 29 10:00:00 2026", Transcript: "old.jsonl"}
		return nil
	}))
	l.start()
	d, err := l.disk.Read()
	must(t, err)
	if _, ok := d.Clients["hooked"]; ok {
		t.Fatal("a hook-made session record survived")
	}
	l.send("a", "one", "UserPromptSubmit", "")
	until(t, func() bool { d, _ := l.disk.Read(); return d.Clients["a"].Source != "" && len(d.Follow) > 0 })
	log := l.okW(nil, "log")
	if !strings.Contains(log, "running sessions: 1\n  codex a\n") {
		t.Fatal(log)
	}
	l.end("a")
	if log = l.okW(nil, "log"); !strings.Contains(log, "running sessions: 0\n") {
		t.Fatal(log)
	}
}
