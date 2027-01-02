package watch

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/queone/recue/internal/embed"
)

const probeAC = "gavel/ac1-probe.md"
const addProbe = "*** Begin Patch\n*** Add File: gavel/ac1-probe.md\n+# AC1 Label the preview\n+Use the label Preview.\n*** End Patch"
const updateProbe = "*** Begin Patch\n*** Update File: gavel/ac1-probe.md\n@@\n-Use the label Preview.\n+Use the label Draft preview.\n*** End Patch"

// workTree gives a temporary folder by its real path, and work, a Git work tree in it.
func workTree(t *testing.T) (root, work string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work = filepath.Join(root, "work")
	if out, e := Git("init", "-q", work).CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	return root, work
}

func probeSignal(t *testing.T, d *LiveData, root, id, turn, event, command, response string) *Version {
	t.Helper()
	h := Hook{Cwd: filepath.Join(root, "work"), ID: id, Turn: turn, Event: event, Path: filepath.Join(root, "fixture"), Last: "Review this plan.\n\nAwaiting Implement."}
	if event == "PostToolUse" {
		h.Tool = "apply_patch"
		h.ToolID = "exec-inner"
		h.Input, _ = json.Marshal(map[string]string{"command": command})
		h.Output, _ = json.Marshal(response)
	}
	if err := os.WriteFile(h.Path, []byte(probeReply(h.Cwd, turn, h.Last)), 0600); err != nil {
		t.Fatal(err)
	}
	v, e := d.Observe(NewScope(true), Signal{Hook: h, Client: "codex", At: time.Now()})
	if e != nil {
		t.Fatal(e)
	}
	return v
}

func probeReply(cwd, turn, last string) string {
	return fmt.Sprintf("{\"type\":\"turn_context\",\"payload\":{\"turn_id\":%q,\"cwd\":%q}}\n", turn, cwd) +
		fmt.Sprintf(`{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":%q}]}}`, last) + "\n"
}

func TestDelayedStopAfterInput(t *testing.T) {
	t.Parallel()
	for _, client := range []string{"codex", "claude"} {
		t.Run(client, func(t *testing.T) {
			root, work := workTree(t)
			path := filepath.Join(root, "session.jsonl")
			h := Hook{Cwd: work, Path: path, ID: "s", Turn: "current", Last: "Awaiting Implement.", Event: "Stop"}
			c := Client{Repo: work, Client: client, Turn: h.Turn, Transcript: path, Pending: filepath.Join(work, probeAC), WriteTool: "w"}
			reply := probeReply(h.Cwd, h.Turn, h.Last)
			user := `{"type":"response_item","timestamp":"2026-01-01T00:00:00Z","payload":{"type":"message","role":"user","content":"Implement"}}` + "\n"
			if client == "claude" {
				body := "plan"
				in := editInput{FilePath: filepath.Join(h.Cwd, probeAC), Content: &body}
				input, _ := json.Marshal(in)
				c.Pending = filepath.Join(work, probeAC)
				c.WriteHash = writeHash("Write", h.Cwd, in)
				reply = claudeRecord(h.Cwd, "assistant", fmt.Sprintf(`[{"type":"tool_use","name":"Write","id":"w","input":%s}]`, input), "") +
					claudeRecord(h.Cwd, "user", `[{"type":"tool_result","tool_use_id":"w"}]`, "") +
					claudeRecord(h.Cwd, "assistant", `"Awaiting Implement."`, "end_turn")
				user = claudeRecord(h.Cwd, "user", `"Implement"`, "")
			}
			for _, delayed := range []bool{true, false} {
				d := freshLive()
				d.Clients[h.ID] = c
				d.Trail = []Version{{AC: c.Pending, ToolID: c.WriteTool, Session: h.ID, Rebuilt: true, Time: time.Now()}}
				data := " \t\n" + reply + " \n"
				if delayed {
					data += user
				}
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				v, err := d.Observe(NewScope(true), Signal{Client: client, Hook: h, At: time.Now()})
				if err != nil || (v == nil) != delayed {
					t.Fatalf("delayed=%t, version=%v, err=%v", delayed, v, err)
				}
				if delayed && d.Counts["unverified transcript: later user input"] != 1 {
					t.Fatal("expected the approval to close the stop", d.Counts)
				}
				if !delayed {
					f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
					if err != nil {
						t.Fatal(err)
					}
					_, err = f.WriteString(user)
					if ce := f.Close(); err != nil || ce != nil {
						t.Fatal(err, ce)
					}
					if reason := laterInputReason(d.Clients[h.ID]); reason != "later user input" {
						t.Fatalf("approval after Stop: %q", reason)
					}
				}
			}
		})
	}
}
func TestNativeCodexPlanStop(t *testing.T) {
	t.Parallel()
	root, _ := workTree(t)
	d := freshLive()
	post := func(id, turn, cmd, status string) { probeSignal(t, &d, root, id, turn, "PostToolUse", cmd, status) }
	next := func(id, turn string) { probeSignal(t, &d, root, id, turn, "UserPromptSubmit", "", "") }
	stop := func(id, turn string) *Version { return probeSignal(t, &d, root, id, turn, "Stop", "", "") }
	ok := "Exit code: 0\nWall time: 0 seconds\nOutput:\nSuccess. Updated the following files:\n"
	next("a", "1")
	post("a", "1", addProbe, ok+"A "+probeAC)
	first := stop("a", "1")
	if first == nil || !d.Open(*first) {
		t.Fatal("successful Add did not open")
	}
	next("a", "2")
	if d.Open(*first) {
		t.Fatal("old stop still open")
	}
	post("a", "2", updateProbe, ok+"M "+probeAC)
	v := stop("a", "2")
	if v == nil || v.Text != "# AC1 Label the preview\nUse the label Draft preview.\n" {
		t.Fatalf("wrong update: %+v", v)
	}
	if stop("a", "2") != nil {
		t.Fatal("duplicate stop")
	}
	next("b", "3")
	post("b", "3", updateProbe, ok+"M "+probeAC)
	if stop("b", "3") != nil || d.Open(*v) {
		t.Fatal("unknown writer reused a base")
	}
	next("a", "4")
	post("a", "4", addProbe, "Exit code: 1\n")
	if stop("a", "4") != nil {
		t.Fatal("failed patch opened")
	}
	next("a", "5")
	post("a", "5", addProbe, ok+"A "+probeAC)
	if stop("a", "6") != nil {
		t.Fatal("different turn opened")
	}
	if stop("a", "5") == nil {
		t.Fatal("stale stop consumed the current turn")
	}
	for _, s := range []string{"> Awaiting Implement.", "draft", "```\nAwaiting Implement."} {
		if LastMarker(s) {
			t.Fatalf("accepted %q", s)
		}
	}
}
func TestPatchAmbiguousBase(t *testing.T) {
	t.Parallel()
	files, e := splitPatch(updateProbe)
	if e != nil {
		t.Fatal(e)
	}
	base := "Use the label Preview.\nUse the label Preview.\n"
	if _, e = files[0].reconstruct(&base); !errors.Is(e, errUnknownPatch) {
		t.Fatal("ambiguous update")
	}
}

func TestIdenticalPlansHaveSeparateDecisions(t *testing.T) {
	t.Parallel()
	root, work := workTree(t)
	cwd := work
	d := freshLive()
	at := time.Now()
	command, _ := json.Marshal(map[string]string{"command": addProbe})
	result, _ := json.Marshal("Exit code: 0\nSuccess. Updated the following files:\nA " + probeAC)
	send := func(id, event string) *Version {
		t.Helper()
		at = at.Add(time.Millisecond)
		h := Hook{Event: event, ID: id, Turn: "one", Path: filepath.Join(root, id), Cwd: cwd, Tool: "apply_patch", ToolID: "write", Input: command, Output: result, Last: "Awaiting Implement."}
		v, err := d.Observe(NewScope(true), Signal{Client: "codex", At: at, Hook: h})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, id := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(root, id), []byte(probeReply(cwd, "one", "Awaiting Implement.")), 0600); err != nil {
			t.Fatal(err)
		}
	}
	send("a", "PostToolUse")
	first := send("a", "Stop")
	if first == nil {
		t.Fatal("first writer failed")
	}
	file := first.AC
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(first.Text), 0600); err != nil {
		t.Fatal(err)
	}
	send("b", "PostToolUse")
	if send("b", "Stop") != nil || !d.Open(*first) {
		t.Fatal("unresolved writers displaced the first decision")
	}
	accepted := probeReply(cwd, "one", "Awaiting Implement.") + `{"type":"response_item","timestamp":"2026-01-01T00:00:00Z","payload":{"type":"message","role":"user","content":"Implement"}}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "a"), []byte(accepted), 0600); err != nil {
		t.Fatal(err)
	}
	second := send("b", "Stop")
	if second == nil || second.Session != "b" || d.Open(*first) || !d.Open(*second) {
		t.Fatal("answered decision blocked the other writer")
	}
	d.Expire(at.Add(retention + time.Second))
	if len(d.Stops) != 0 {
		t.Fatal("old detailed stops retained")
	}
	d.End("b", at)
	at = at.Add(retention + time.Hour)
	send("b", "PostToolUse")
	if send("b", "Stop") != nil || len(d.Stops) != 0 {
		t.Fatal("expired turn reserved again")
	}
}
func TestAtomicLiveStore(t *testing.T) {
	t.Parallel()
	s := LiveStore{Dir: t.TempDir()}
	if err := s.Update(func(d *LiveData) error {
		d.Positions["work\x00s"] = 89
		d.Trail = []Version{{Text: "known"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(s.Dir, "segment-interrupted"), []byte("truncated"), 0600)
	abort := errors.New("interrupt")
	err := s.Update(func(d *LiveData) error { d.Positions["work\x00s"] = 200; return abort })
	if !errors.Is(err, abort) {
		t.Fatal(err)
	}
	d, e := s.Read()
	if e != nil || d.Positions["work\x00s"] != 89 || d.Trail[0].Text != "known" {
		t.Fatalf("%+v %v", d, e)
	}
	s.Limit = 300
	if e = s.Update(func(d *LiveData) error { return nil }); e == nil {
		t.Fatal("rebuild space not counted")
	}
	d, e = s.Read()
	if e != nil || d.Positions["work\x00s"] != 89 {
		t.Fatal("limit lost previous state")
	}
	s.Limit = 0
	m, e := s.readManifest()
	if e != nil {
		t.Fatal(e)
	}
	d.Schema = 99
	writeSegment(t, filepath.Join(s.Dir, m.state), d)
	manifest, _ := os.ReadFile(filepath.Join(s.Dir, "current"))
	if e = s.Update(func(*LiveData) error { t.Fatal("unknown schema reached edit"); return nil }); e == nil {
		t.Fatal("unknown schema accepted")
	}
	after, _ := os.ReadFile(filepath.Join(s.Dir, "current"))
	if string(after) != string(manifest) {
		t.Fatal("replaced unknown schema")
	}
}

// writeSegment writes d as one segment file at path, as it is, schema included.
func writeSegment(t *testing.T, path string, d LiveData) {
	t.Helper()
	f, e := os.Create(path)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	bw := bufio.NewWriter(f)
	if e = encodeSegment(flushedAt{f, bw}, bw, d); e == nil {
		e = bw.Flush()
	}
	if e != nil {
		t.Fatal(e)
	}
}

func TestLiveRetention(t *testing.T) {
	t.Parallel()
	now := time.Now()
	old := now.Add(-retention - time.Second)
	d := freshLive()
	d.Compass = []Entry{{Repo: "/a", Kind: KindIdea, Time: old}, {Repo: "/a", Kind: KindMessage, Time: old}, {Repo: "/b", Kind: KindMessage, Text: "recent", Time: now}}
	d.Trail = []Version{{Repo: "/a", Writer: "/a", Time: old}}
	d.Misses = []Miss{{Source: "/b", Repo: "/a", Time: old}, {Source: "/b", Repo: "/a", Time: now}}
	d.Counts["useful"] = 1
	d.Notices["unsent"] = Notice{GoalRepo: "/b", Repo: "/a", Opened: old}
	d.Notices["recent"] = Notice{GoalRepo: "/b", Repo: "/a", Opened: now}
	d.Expire(now)
	if len(d.Compass) != 2 || d.Compass[0].Kind != KindIdea || d.Compass[1].Text != "recent" || len(d.Trail) != 0 ||
		len(d.Misses) != 1 || len(d.Notices) != 1 || d.Notices["recent"].Repo != "/a" || d.Counts["useful"] != 1 {
		t.Fatalf("wrong retention: %+v", d)
	}
}

// TestExpireReportsChange checks that Expire reports a change only when it made one, so a caller can skip
// rewriting the whole store.
func TestExpireReportsChange(t *testing.T) {
	t.Parallel()
	now := time.Now()
	old := now.Add(-retention - time.Second)
	d := freshLive()
	d.Compass = []Entry{{Repo: "/b", Kind: KindMessage, Text: "recent", Time: now}}
	d.Notices["recent"] = Notice{GoalRepo: "/b", Repo: "/a", Opened: now}
	if d.Expire(now) {
		t.Fatal("recent data reported as changed")
	}
	cases := map[string]func(*LiveData){
		"entry":     func(d *LiveData) { d.TrailEntries = append(d.TrailEntries, Entry{Kind: KindAgent, Time: old}) },
		"version":   func(d *LiveData) { d.Trail = append(d.Trail, Version{Time: old}) },
		"miss":      func(d *LiveData) { d.Misses = append(d.Misses, Miss{Time: old}) },
		"stop":      func(d *LiveData) { d.Stops["s"] = LiveStop{Opened: old} },
		"claim":     func(d *LiveData) { d.Claims["c"] = old },
		"mark":      func(d *LiveData) { d.Suppressed["k"] = Suppression{Until: now} },
		"unsent":    func(d *LiveData) { d.Notices["unsent"] = Notice{Opened: old} },
		"offered":   func(d *LiveData) { d.Notices["offered"] = Notice{Opened: now, Offered: now, Wording: "o"} },
		"aged sent": func(d *LiveData) { d.Notices["aged"] = Notice{Opened: old, Offered: old, Wording: "a", Reason: "why"} },
	}
	for name, add := range cases {
		add(&d)
		if !d.Expire(now) {
			t.Fatalf("%s: change not reported", name)
		}
		if d.Expire(now) {
			t.Fatalf("%s: second pass reported a change", name)
		}
	}
}

type countingEmbed struct{ count int }

func (e *countingEmbed) Embed(texts []string) (embed.Info, [][][]float32, error) {
	e.count += len(texts)
	v := make([][][]float32, len(texts))
	for i := range v {
		v[i] = [][]float32{{1, 0}}
	}
	return embed.Info{Model: "test"}, v, nil
}
func TestLiveRefreshRestart(t *testing.T) {
	t.Parallel()
	root, work := workTree(t)
	other := filepath.Join(root, "other")
	if out, err := Git("init", "-q", other).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	os.WriteFile(filepath.Join(other, "plan.md"), []byte("- IE1: Ask before removing the preview.\n"), 0600)
	home := t.TempDir()
	now := time.Now()
	e := new(countingEmbed)
	scope := NewScope(true)
	// A record in the other work tree makes its plan a source.
	seen := Version{Text: "other version", Time: now, Repo: other, Writer: other}
	start := freshLive()
	start.Trail = []Version{seen}
	d, err := Refresh(start, home, home, scope, e, now)
	if err != nil || e.count != 1 {
		t.Fatalf("first refresh: %v %d", err, e.count)
	}
	d.Trail = []Version{seen, {Text: "saved version", Time: now, Repo: work, Writer: work}}
	s := LiveStore{Dir: t.TempDir()}
	if err = s.Update(func(dst *LiveData) error { *dst = d; return nil }); err != nil {
		t.Fatal(err)
	}
	d, err = s.Read()
	if err != nil {
		t.Fatal(err)
	}
	d, err = Refresh(d, home, home, scope, e, now.Add(time.Second))
	if err != nil || e.count != 1 || len(d.Trail) != 2 {
		t.Fatalf("restart: %v %d", err, e.count)
	}
	if !strings.Contains(d.TrailEntries[0].Text, "preview") || d.TrailEntries[0].Repo != other {
		t.Fatal("lost provenance")
	}
}

func TestLiveSourceCheckpoint(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "log.jsonl")
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	record := func(s string) string {
		return `{"type":"response_item","timestamp":"` + stamp + `","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + s + `"}]}}` + "\n"
	}
	a, b := record("first goal"), record("second goal")
	if err := os.WriteFile(path, []byte(a+b[:12]), 0600); err != nil {
		t.Fatal(err)
	}
	cwd := goalCursor{"/allowed/src", "turn"}
	end, h, got, e := readGoals(path, "codex", "/allowed/src", "s", 0, "", time.Time{}, 99, &cwd, Scope{})
	if e != nil || end != int64(len(a)) || len(got) != 1 {
		t.Fatalf("partial line advanced cursor: %d %+v %v", end, got, e)
	}
	noTime := strings.Replace(b, `"timestamp":"`+stamp+`",`, "", 1)
	if err := os.WriteFile(path, []byte(a+noTime), 0600); err != nil {
		t.Fatal(err)
	}
	check, digest, _, err := readGoals(path, "codex", "/allowed/src", "s", end, h, time.Now().Add(-time.Hour), 99, &cwd, Scope{})
	if err == nil || !strings.Contains(err.Error(), "timestamp") || check != end || digest != h {
		t.Fatalf("bad record passed checkpoint: %d %s %v", check, digest, err)
	}
	b = strings.Replace(b, `[{"type":"input_text","text":"second goal"}]`, `"second goal"`, 1)
	badContext := "{\"type\":\"turn_context\",\"payload\":{}}\n"
	if err := os.WriteFile(path, []byte(a+badContext+b), 0600); err != nil {
		t.Fatal(err)
	}
	check, digest, _, err = readGoals(path, "codex", "/allowed/src", "s", end, h, time.Time{}, 99, &cwd, Scope{})
	if err == nil || !strings.Contains(err.Error(), "cwd") || check != end || digest != h {
		t.Fatal("invalid turn checkpoint", check, digest, err)
	}
	os.WriteFile(path, []byte(a+b), 0600)
	_, _, got, e = readGoals(path, "codex", "/allowed/src", "s", end, h, time.Time{}, 99, &cwd, Scope{})
	if e != nil || len(got) != 1 || got[0].Text != "second goal" {
		t.Fatalf("resume lost goal: %+v %v", got, e)
	}
	os.WriteFile(path, []byte(strings.Replace(a, "first", "other", 1)+b), 0600)
	if _, _, _, e = readGoals(path, "codex", "/allowed/src", "s", end, h, time.Time{}, 99, &cwd, Scope{}); e == nil {
		t.Fatal("same-size rewrite inherited cursor")
	}
}

func TestCodexGoalWaitsForItsTurnFolder(t *testing.T) {
	t.Parallel()
	root, _ := workTree(t)
	path := filepath.Join(root, "log")
	start := `{"type":"event_msg","payload":{"type":"task_started","turn_id":"next"}}` + "\n"
	words := `{"type":"response_item","timestamp":"2026-01-01T00:00:00Z","payload":{"type":"message","role":"user","content":"private words"}}` + "\n"
	for _, repo := range []string{"allowed", "excluded"} {
		cursor := goalCursor{filepath.Join(root, "allowed"), "old"}
		if err := os.WriteFile(path, []byte(start+words), 0600); err != nil {
			t.Fatal(err)
		}
		read := func(want error) (int64, []Entry) {
			end, _, goals, err := readGoals(path, "codex", filepath.Join(root, "allowed"), "s", 0, "", time.Time{}, 99, &cursor, Scope{})
			if !errors.Is(err, want) {
				t.Fatal(err)
			}
			return end, goals
		}
		if end, goals := read(errAwaitFolder); end != 0 || len(goals) != 0 {
			t.Fatal("unlocated turn advanced", end, goals)
		}
		ctx := fmt.Sprintf(`{"type":"turn_context","payload":{"turn_id":"next","cwd":%q}}`, filepath.Join(root, repo)) + "\n"
		data := start + words + strings.Repeat(" ", 8192) + "\n" + ctx + strings.Replace(words, "private words", "later words", 1)
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		end, goals := read(nil)
		want := 0
		if repo == "allowed" {
			want = 2
		}
		if end != int64(len(data)) || len(goals) != want {
			t.Fatalf("wrong turn scope: %q %d %+v", repo, end, goals)
		}
	}
}

// A Codex turn that ends with no folder, such as a shell command, drops its words and leaves no wait.
func TestCodexTurnWithoutFolderIsDropped(t *testing.T) {
	t.Parallel()
	root, _ := workTree(t)
	path := filepath.Join(root, "log")
	start := func(id string) string {
		return fmt.Sprintf(`{"type":"event_msg","payload":{"type":"task_started","turn_id":%q}}`, id) + "\n"
	}
	words := func(text string) string {
		return fmt.Sprintf(`{"type":"response_item","timestamp":"2026-01-01T00:00:00Z","payload":{"type":"message","role":"user","content":%q}}`, text) + "\n"
	}
	data := start("shell") + words("ls -la") + `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"shell"}}` + "\n" +
		start("next") + fmt.Sprintf(`{"type":"turn_context","payload":{"turn_id":"next","cwd":%q}}`, filepath.Join(root, "allowed")) + "\n" +
		words("later words")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cursor := goalCursor{}
	end, _, goals, err := readGoals(path, "codex", filepath.Join(root, "allowed"), "s", 0, "", time.Time{}, 99, &cursor, Scope{})
	if err != nil || end != int64(len(data)) || len(goals) != 1 || !strings.Contains(goals[0].Text, "later words") {
		t.Fatalf("turn without folder: end %d of %d, %+v, %v", end, len(data), goals, err)
	}
}

func TestClaudeSessionFolderIsItsSource(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	for _, repo := range []string{"work", "work-other"} {
		cwd := filepath.Join(root, repo, "src")
		if err := os.MkdirAll(cwd, 0700); err != nil {
			t.Fatal(err)
		}
		name := strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
				return r
			}
			return '-'
		}, cwd)
		dir := filepath.Join(home, "projects", name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		line := fmt.Sprintf(`{"type":"user","entrypoint":"cli","timestamp":%q,"cwd":%q,"sessionId":%q,"message":{"role":"user","content":%q}}`, time.Now().Format(time.RFC3339Nano), cwd, repo, "goal for "+repo)
		if err := os.WriteFile(filepath.Join(dir, "session.jsonl"), []byte(line+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if repo == "work-other" {
			if err := os.WriteFile(filepath.Join(dir, "bad.jsonl"), []byte("{broken\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Each session outside Git keeps its own folder as its source.
	d, err := Refresh(freshLive(), home, home, NewScope(true), new(countingEmbed), time.Now())
	if err != nil || len(d.Compass) != 2 {
		t.Fatalf("unexpected nested goals: %+v, %v", d.Compass, err)
	}
	for _, g := range d.Compass {
		if g.Text != "goal for "+g.Session || g.Repo != filepath.Join(root, g.Session, "src") {
			t.Fatalf("goal under the wrong source: %+v", g)
		}
	}
}

func TestReplacedTranscriptPreservesConcurrentWrites(t *testing.T) {
	t.Parallel()
	now := time.Now()
	root, work := workTree(t)
	old := Version{AC: filepath.Join(work, "gavel/a"), Session: "first", Repo: work, Writer: work, Time: now}
	native := old
	native.AC, native.Native = filepath.Join(work, "gavel/native"), true
	other := old
	other.AC, other.Session = filepath.Join(work, "gavel/b"), "second"
	fresh := old
	fresh.Native = true
	fresh.Time = now.Add(time.Second)
	snapshot := freshLive()
	snapshot.Trail = []Version{old, native, other}
	snapshot.invalidateTranscript(work, "first", now, nil)
	path := filepath.Join(root, "replacement")
	data := "{\"type\":\"metadata\"}\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	key := work + "\x00first"
	snapshot.SourcePaths[key], snapshot.Positions[key], snapshot.SourceHashes[key] = path, int64(len(data)), fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	snapshot.Replaced = map[string]bool{key: true}
	for _, concurrent := range []bool{true, false} {
		d := freshLive()
		d.Trail = []Version{old, native, other}
		d.Clients["first"] = Client{Pending: old.AC}
		d.Clients["second"] = Client{Pending: other.AC}
		if concurrent {
			d.Trail = append(d.Trail, fresh)
		}
		if err := d.PublishTrail(snapshot, now); err != nil {
			t.Fatal(err)
		}
		if d.Clients["second"].Pending != other.AC || latest(&d, other.AC) == nil || latest(&d, native.AC) == nil {
			t.Fatal("lost independent evidence")
		}
		if concurrent {
			v := latest(&d, old.AC)
			if v == nil || !v.Time.Equal(fresh.Time) || d.Clients["first"].Pending != old.AC {
				t.Fatal("lost concurrent write")
			}
		} else if latest(&d, old.AC) != nil || d.Clients["first"].Pending != "" {
			t.Fatal("stale write kept")
		}
	}
}

func TestClaudeWriteBeforeReplacementRefresh(t *testing.T) {
	t.Parallel()
	_, work := workTree(t)
	home := t.TempDir()
	cwd := work
	dir := filepath.Join(home, "projects", claudeDirName(cwd))
	for _, p := range []string{dir, filepath.Join(cwd, "gavel")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "s.jsonl")
	now := time.Now()
	header := fmt.Sprintf(`{"type":"user","entrypoint":"cli","sessionId":"s","timestamp":%q,"cwd":%q,"message":{"content":"start"}}`, now.Format(time.RFC3339Nano), cwd) + "\n"
	scope := NewScope(true)
	if err := os.WriteFile(path, []byte(header), 0600); err != nil {
		t.Fatal(err)
	}
	d, err := Refresh(freshLive(), home, home, scope, new(countingEmbed), now)
	if err != nil {
		t.Fatal(err)
	}
	input, _ := json.Marshal(map[string]string{"file_path": filepath.Join(cwd, probeAC), "content": "new plan"})
	record := func(kind, content string) string {
		return fmt.Sprintf(`{"type":%q,"sessionId":"s","timestamp":%q,"cwd":%q,"message":{"content":%s}}`, kind, now.Format(time.RFC3339Nano), cwd, content) + "\n"
	}
	replacement := strings.Replace(header, "start", "replacement", 1) + record("assistant", fmt.Sprintf(`[{"type":"tool_use","id":"w","name":"Write","input":%s}]`, input)) +
		record("user", `[{"type":"tool_result","tool_use_id":"w"}]`)
	replacement += record("assistant", `[{"type":"text","text":"Awaiting Implement."},{"type":"tool_use","name":"Read","id":"r","input":{}}]`) + record("user", `[{"type":"tool_result","tool_use_id":"r"}]`)
	if err := os.WriteFile(path, []byte(replacement), 0600); err != nil {
		t.Fatal(err)
	}
	h := Hook{ID: "s", Path: path, Cwd: cwd, Event: "PostToolUse", Tool: "Write", ToolID: "w", Input: input}
	_, err = d.Observe(scope, Signal{Client: "claude", Hook: h, At: now})
	if err != nil {
		t.Fatal(err)
	}
	h.Event, h.Last = "Stop", "Awaiting Implement."
	stale := h
	if got, err := d.Observe(scope, Signal{Client: "claude", Hook: stale, At: now.Add(time.Millisecond)}); err != nil || got != nil {
		t.Fatal("stale Claude stop opened", err)
	}
	replacement += strings.Replace(record("assistant", `"Awaiting Implement."`), `"message":{`, `"message":{"stop_reason":"end_turn",`, 1)
	if err := os.WriteFile(path, []byte(replacement), 0600); err != nil {
		t.Fatal(err)
	}
	v, err := d.Observe(scope, Signal{Client: "claude", Hook: h, At: now.Add(time.Second)})
	if err != nil || v == nil {
		t.Fatal("stop failed to open", err)
	}
	version := *v
	d, err = Refresh(d, home, home, scope, new(countingEmbed), now.Add(2*time.Second))
	if err != nil || !d.Open(version) {
		t.Fatal("catch-up closed a proved stop", err)
	}
	// A hook can commit after the snapshot. Only an exact proof can keep that edit base.
	for _, mismatch := range []string{"", "tool", "path", "text"} {
		store := freshLive()
		concurrent := version
		concurrent.Time = now.Add(3 * time.Second)
		switch mismatch {
		case "tool":
			concurrent.ToolID = "old"
		case "path":
			concurrent.AC += "x"
		case "text":
			concurrent.Text += "x"
		}
		store.Trail = []Version{concurrent}
		store.Clients["s"] = Client{Client: "claude", Pending: concurrent.AC, WriteTool: concurrent.ToolID}
		if err := store.PublishTrail(d, now); err != nil {
			t.Fatal(err)
		}
		kept := slices.ContainsFunc(store.Trail, func(v Version) bool {
			return v.ToolID == concurrent.ToolID && v.AC == concurrent.AC && v.Text == concurrent.Text
		})
		if kept != (mismatch == "") || (store.Clients["s"].Pending != "") != (mismatch == "") {
			t.Fatalf("mismatch %q kept=%t, pending=%q", mismatch, kept, store.Clients["s"].Pending)
		}
		if kept && !latest(&store, concurrent.AC).Time.Equal(version.Time) {
			t.Fatal("replacement did not restore the transcript time")
		}
	}
}

func claudeRecord(cwd, kind, content, reason string) string {
	return fmt.Sprintf(`{"type":%q,"cwd":%q,"sessionId":"s","timestamp":"2026-01-01T00:00:00Z","entrypoint":"cli","message":{"role":%q,"content":%s,"stop_reason":%q}}`, kind, cwd, kind, content, reason) + "\n"
}

// The persisted bytes describe the first version. Only the current transcript can
// supply the base of the second write or say whether the Director has replied.
func TestClaudeCurrentTranscriptAtStop(t *testing.T) {
	t.Parallel()
	root, work := workTree(t)
	cwd := work
	path := filepath.Join(root, "s.jsonl")
	ac := filepath.Join(cwd, probeAC)
	header := claudeRecord(cwd, "user", `"draft"`, "")
	write := claudeRecord(cwd, "assistant", fmt.Sprintf(`[{"type":"tool_use","id":"first","name":"Write","input":{"file_path":%q,"content":"before"}}]`, ac), "")
	first := claudeRecord(cwd, "user", `[{"type":"tool_result","tool_use_id":"first"}]`, "")
	edit := fmt.Sprintf(`{"file_path":%q,"old_string":"before","new_string":"after"}`, probeAC)
	call := claudeRecord(cwd, "assistant", fmt.Sprintf(`[{"type":"tool_use","id":"second","name":"Edit","input":%s}]`, edit), "")
	result := `{"type":"tool_result","tool_use_id":"second"}`
	done := claudeRecord(cwd, "assistant", `"Awaiting Implement."`, "end_turn")
	now := time.Now()
	for _, tc := range []struct {
		name, base, blocks string
		open               bool
	}{
		{"live base", write + first, "[" + result + "]", true},
		{"same checkpoint missing base", "", "[" + result + "]", false},
		{"follow-up beside result", write + first, "[" + result + `,{"type":"text","text":"Implement"}]`, false},
		{"follow-up before result block", write + first, `[{"type":"text","text":"Implement"},` + result + "]", false},
		{"user attachment beside result", write + first, "[" + result + `,{"type":"image","source":{"type":"url","url":"fixture"}}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(header+write+first), 0600); err != nil {
				t.Fatal(err)
			}
			prev, err := historicalTrail(path, work, "s", time.Time{})
			if err != nil || len(prev) != 1 {
				t.Fatal(prev, err)
			}
			d := freshLive()
			d.MergeTrail(prev)
			if err := os.WriteFile(path, []byte(header+tc.base+call+claudeRecord(cwd, "user", tc.blocks, "")+done), 0600); err != nil {
				t.Fatal(err)
			}
			h := Hook{ID: "s", Path: path, Cwd: cwd, Tool: "Edit", ToolID: "second", Event: "PostToolUse", Input: json.RawMessage(edit)}
			scope := NewScope(true)
			if _, err := d.Observe(scope, Signal{Client: "claude", Hook: h, At: now}); err != nil {
				t.Fatal(err)
			}
			h.Event, h.Last = "Stop", "Awaiting Implement."
			v, err := d.Observe(scope, Signal{Client: "claude", Hook: h, At: now.Add(time.Second)})
			if err != nil || (v != nil) != tc.open || v != nil && (v.Text != "after" || v.ToolID != "second") {
				t.Fatalf("unexpected stop: %+v, %v", v, err)
			}
			if !tc.open {
				reason := "later user input"
				if tc.base == "" {
					reason = "write result not eligible"
				}
				if d.Counts["unverified transcript: "+reason] != 1 {
					t.Fatal("missing safe diagnostic", d.Counts)
				}
			}
			if v != nil {
				want := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
				if !v.Time.Equal(want) {
					t.Fatalf("using receipt time %s", v.Time)
				}
				appendix := claudeRecord(cwd, "user", `[{"type":"image"}]`, "")
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.WriteString(appendix)
				if ce := f.Close(); err != nil || ce != nil {
					t.Fatal(err, ce)
				}
				if NoLaterInput(d.Clients["s"]) {
					t.Fatal("image reply left stop open")
				}
			}
		})
	}
}

func TestStopDiagnosticDoesNotRecordTranscriptText(t *testing.T) {
	t.Parallel()
	root, work := workTree(t)
	h := Hook{ID: "s", Cwd: work, Path: filepath.Join(root, "private-session-path"), Event: "Stop", Turn: "turn", Last: "Awaiting Implement."}
	for _, tc := range []struct{ data, reason string }{
		{"", "no transcript boundary"},
		{"private words\n", "invalid transcript record"},
		{"private unfinished record", "incomplete transcript line"},
		{strings.Replace(probeReply(h.Cwd, "turn", h.Last), fmt.Sprintf(`{"type":"turn_context","payload":{"turn_id":"turn","cwd":%q}}`, h.Cwd), `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}`, 1), "turn_context not found"},
		{probeReply(filepath.Join(root, "other"), "turn", h.Last), "turn_context repository changed"},
		{strings.Replace(probeReply(h.Cwd, "turn", h.Last), fmt.Sprintf(`,"cwd":%q`, h.Cwd), "", 1), "turn_context missing absolute cwd"},
		{probeReply(h.Cwd, "turn", "private alternate reply"), "final reply text mismatch"},
		{probeReply(h.Cwd, "turn", h.Last) + `{"type":"response_item","timestamp":"2026-01-01T00:00:00Z","payload":{"type":"message","role":"user","content":"private approval"}}` + "\n", "later user input"},
		{probeReply(h.Cwd, "turn", h.Last) + `{"type":"response_item","timestamp":"2026-01-01T00:00:00Z","payload":{"type":"message","role":"user"}}` + "\n", "incomplete transcript tail: message content"},
		{probeReply(h.Cwd, "turn", h.Last) + `{"type":"turn_context","payload":{"turn_id":"turn"}}` + "\n", "turn_context missing absolute cwd"},
		{probeReply(h.Cwd, "turn", h.Last) + `{"type":"turn_context","payload":{"turn_id":"turn","cwd":"relative"}}` + "\n", "turn_context missing absolute cwd"},
		{probeReply(h.Cwd, "turn", h.Last) + fmt.Sprintf(`{"type":"turn_context","payload":{"turn_id":"turn","cwd":%q}}`, filepath.Join(root, "other")) + "\n", "turn_context repository changed"},
	} {
		if err := os.WriteFile(h.Path, []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
		d := freshLive()
		d.Clients["s"] = Client{Pending: probeAC, Turn: h.Turn}
		d.Trail = []Version{{AC: probeAC, Session: "s", Native: true, Rebuilt: true}}
		v, err := d.Observe(NewScope(true), Signal{Client: "codex", At: time.Now(), Hook: h})
		if err != nil || v != nil || len(d.Counts) != 2 || d.Counts["unverified transcript"] != 1 || d.Counts["unverified transcript: "+tc.reason] != 1 {
			t.Fatalf("reason %q: %v %v", tc.reason, d.Counts, err)
		}
	}
}

func TestClaudeTiedWritesKeepResultOrder(t *testing.T) {
	t.Parallel()
	root, work := workTree(t)
	cwd := work
	path := filepath.Join(root, "s.jsonl")
	block := func(id, text string) string {
		return fmt.Sprintf(`{"type":"tool_use","name":"Write","id":%q,"input":{"file_path":%q,"content":%q}}`, id, filepath.Join(cwd, probeAC), text)
	}
	calls := claudeRecord(cwd, "assistant", "["+block("z", "first")+","+block("a", "last")+"]", "")
	results := claudeRecord(cwd, "user", `[{"type":"tool_result","tool_use_id":"z"},{"type":"tool_result","tool_use_id":"a"}]`, "")
	if err := os.WriteFile(path, []byte(calls+results), 0600); err != nil {
		t.Fatal(err)
	}
	versions, err := historicalTrail(path, work, "s", time.Time{})
	if err != nil || len(versions) != 2 {
		t.Fatal(versions, err)
	}
	d := freshLive()
	d.MergeTrail(versions[1:])
	d.MergeTrail(versions)
	d.MergeTrail(versions)
	if len(d.Trail) != 2 || d.Trail[0].Text != "first" || latest(&d, filepath.Join(work, probeAC)).Text != "last" {
		t.Fatalf("wrong replay order: %+v", d.Trail)
	}
	pending := freshLive()
	placeholder := versions[1]
	placeholder.Text, placeholder.Rebuilt = "", false
	placeholder.Time = versions[0].Time.Add(time.Minute)
	pending.Clients["s"] = Client{Pending: placeholder.AC}
	pending.Trail = []Version{placeholder}
	pending.MergeTrail(versions)
	if len(pending.Trail) != 2 || !pending.Trail[1].Rebuilt || pending.Trail[1].Text != "last" || pending.Open(pending.Trail[1]) {
		t.Fatal("catch-up lost a draft or opened a historical stop")
	}
	if !pending.Trail[1].Time.Equal(versions[1].Time) {
		t.Fatal("receipt time hid transcript order")
	}
	h := Hook{ID: "s", Cwd: cwd, Path: path, Tool: "Write", ToolID: "a", Event: "PostToolUse", Input: json.RawMessage(fmt.Sprintf(`{"file_path":%q,"content":"last"}`, filepath.Join(cwd, probeAC)))}
	if _, err := d.Observe(NewScope(true), Signal{Client: "claude", Hook: h, At: time.Now()}); err != nil || len(d.Trail) != 2 {
		t.Fatal("hook duplicated caught-up write", err)
	}
	early, err := checkpointTrail(path, work, "s", time.Time{}, int64(len(calls)), fmt.Sprintf("%x", sha256.Sum256([]byte(calls))), Scope{})
	if err != nil || len(early) != 0 {
		t.Fatal("trail crossed checkpoint", early, err)
	}
	if _, err := checkpointTrail(path, work, "s", time.Time{}, int64(len(calls)), "wrong", Scope{}); !errors.Is(err, errPrefixChanged) {
		t.Fatal("different checkpoint accepted", err)
	}
	// The replacement checkpoint ends before either result. Even though the suffix
	// is readable now, it cannot prove an old draft during publication.
	snap := freshLive()
	key := work + "\x00s"
	snap.Replaced = map[string]bool{key: true}
	snap.SourcePaths[key], snap.Positions[key], snap.SourceHashes[key] = path, int64(len(calls)), fmt.Sprintf("%x", sha256.Sum256([]byte(calls)))
	stale := freshLive()
	stale.Trail = slices.Clone(versions)
	publicationTime := versions[0].Time.Add(time.Minute)
	if err := stale.PublishTrail(snap, publicationTime); err != nil || len(stale.Trail) != 0 {
		t.Fatal("suffix retained across replacement", err, stale.Trail)
	}

	// With no catch-up, both hooks arrive after the shared result timestamp.
	live := freshLive()
	at := time.Now()
	scope := NewScope(true)
	for i, v := range versions {
		h.ToolID = v.ToolID
		h.Input = json.RawMessage(fmt.Sprintf(`{"file_path":%q,"content":%q}`, filepath.Join(cwd, probeAC), v.Text))
		if _, err := live.Observe(scope, Signal{Client: "claude", Hook: h, At: at.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	h.Event, h.Last = "Stop", "Awaiting Implement."
	if err := os.WriteFile(path, []byte(calls+results+claudeRecord(cwd, "assistant", `"Awaiting Implement."`, "end_turn")), 0600); err != nil {
		t.Fatal(err)
	}
	if v, err := live.Observe(scope, Signal{Client: "claude", Hook: h, At: at.Add(2 * time.Second)}); err != nil || v == nil || v.Text != "last" || !live.Open(*v) {
		t.Fatal("missed final live version", v, err)
	}
	// Earlier paths no longer own a claim once Stop has selected the final path.
	client := live.Clients["s"]
	client.Writes["earlier-path"] = pendingWrite{"work/gavel/ac2-earlier.md", "hash"}
	if client.writesPath("work/gavel/ac2-earlier.md") {
		t.Fatal("open stop still claims an earlier path")
	}

	// A late hook for an already recorded write must leave a newer writer's stop open.
	live.MergeTrail(versions)
	newer := versions[1]
	newer.Session = "b"
	newer.Time = at
	newer.ToolID = "third"
	live.Trail = append(live.Trail, newer)
	live.Clients["b"] = Client{Pending: newer.AC, Opened: at, LastSignal: at, WriteTool: "third"}
	delete(live.Clients, "s") // Exercise the other-writer guard without a local duplicate receipt.
	h.Event, h.ToolID = "PostToolUse", "z"
	h.Input = json.RawMessage(fmt.Sprintf(`{"file_path":%q,"content":"first"}`, filepath.Join(cwd, probeAC)))
	if _, err := live.Observe(scope, Signal{Client: "claude", Hook: h, At: at.Add(3 * time.Second)}); err != nil || !live.Open(newer) {
		t.Fatal("late hook closed another writer", err)
	}

	for _, event := range []string{"replacement", "late hook", "late unindexed hook", "indexed newer hook", "indexed write after missing base", "changed result order", "stop before refresh", "incomplete at hook", "absent saved ID", "reversed receipt time", "late after open"} {
		t.Run(event, func(t *testing.T) {
			initial, final := versions[0], versions[1]
			d := freshLive()
			d.MergeTrail([]Version{initial})
			post := func(v Version, stamp time.Time) {
				t.Helper()
				h.Event, h.ToolID = "PostToolUse", v.ToolID
				h.Input = json.RawMessage(fmt.Sprintf(`{"file_path":%q,"content":%q}`, filepath.Join(cwd, probeAC), v.Text))
				if _, err := d.Observe(scope, Signal{Client: "claude", Hook: h, At: stamp}); err != nil {
					t.Fatal(err)
				}
			}
			switch event {
			case "absent saved ID":
				removed := initial
				removed.ToolID, removed.Time = "gone", at
				d.MergeTrail([]Version{removed})
				post(final, at)
			case "reversed receipt time":
				post(initial, at.Add(time.Second))
				post(final, at)
			case "late after open":
				post(final, at)
				h.Event, h.Last = "Stop", "Awaiting Implement."
				v, err := d.Observe(scope, Signal{Client: "claude", Hook: h, At: at.Add(time.Second)})
				if err != nil || v == nil || !d.Open(*v) {
					t.Fatal("first stop failed", v, err)
				}
				post(initial, at.Add(2*time.Second))
				h.Event = "Stop"
				again, err := d.Observe(scope, Signal{Client: "claude", Hook: h, At: at.Add(3 * time.Second)})
				if err != nil || again != nil || len(d.Stops) != 1 || !d.Open(*v) {
					t.Fatal("late hook closed or reopened a verified reply", again, err)
				}
				return
			case "stop before refresh":
				reversed := slices.Clone(versions)
				reversed[0].Order, reversed[1].Order = reversed[1].Order, reversed[0].Order
				d = freshLive()
				d.MergeTrail(reversed)
				post(initial, at)
				post(final, at.Add(time.Second))
			case "incomplete at hook":
				d = freshLive()
				full := calls + results + claudeRecord(cwd, "assistant", `"Awaiting Implement."`, "end_turn")
				if err := os.WriteFile(path, []byte(calls+results[:len(results)/2]), 0600); err != nil {
					t.Fatal(err)
				}
				post(final, at)
				post(initial, at.Add(time.Second))
				if err := os.WriteFile(path, []byte(full), 0600); err != nil {
					t.Fatal(err)
				}
			case "replacement":
				post(final, at)
				if err := d.PublishTrail(snap, publicationTime); err != nil {
					t.Fatal(err)
				}
				if len(d.Trail) != 0 {
					t.Fatal("replacement kept the old write")
				}
			case "late hook", "late unindexed hook":
				if event == "late unindexed hook" {
					d.Trail = nil
				}
				post(final, at)
				post(initial, at.Add(time.Second))
			case "indexed newer hook", "indexed write after missing base":
				if event == "indexed write after missing base" {
					edited := strings.Replace(calls, block("z", "first"), fmt.Sprintf(`{"type":"tool_use","name":"Edit","id":"z","input":{"file_path":%q,"old_string":"unknown","new_string":"x"}}`, filepath.Join(cwd, probeAC)), 1)
					full := edited + results + claudeRecord(cwd, "assistant", `"Awaiting Implement."`, "end_turn")
					if err := os.WriteFile(path, []byte(full), 0600); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() {
						if err := os.WriteFile(path, []byte(calls+results+claudeRecord(cwd, "assistant", `"Awaiting Implement."`, "end_turn")), 0600); err != nil {
							t.Error(err)
						}
					})
					// This earlier edit cannot supply plan bytes, but its result is present.
					h.Event, h.Tool, h.ToolID = "PostToolUse", "Edit", initial.ToolID
					h.Input = json.RawMessage(fmt.Sprintf(`{"file_path":%q,"old_string":"unknown","new_string":"x"}`, filepath.Join(cwd, probeAC)))
					if _, err := d.Observe(scope, Signal{Client: "claude", Hook: h, At: at}); err != nil {
						t.Fatal(err)
					}
					h.Tool = "Write"
				} else {
					post(initial, at)
				}
				d.MergeTrail(versions)
				post(final, at.Add(time.Second))
			case "changed result order":
				reversed := slices.Clone(versions)
				reversed[0].Order, reversed[1].Order = reversed[1].Order, reversed[0].Order
				d = freshLive()
				d.MergeTrail(reversed)
				full := calls + results + claudeRecord(cwd, "assistant", `"Awaiting Implement."`, "end_turn")
				checkpoint := freshLive()
				checkpoint.Replaced = map[string]bool{key: true}
				checkpoint.SourcePaths[key], checkpoint.Positions[key], checkpoint.SourceHashes[key] = path, int64(len(full)), fmt.Sprintf("%x", sha256.Sum256([]byte(full)))
				if err := d.PublishTrail(checkpoint, publicationTime); err != nil {
					t.Fatal(err)
				}
				post(final, at)
			}
			h.Event, h.Last = "Stop", "Awaiting Implement."
			v, err := d.Observe(scope, Signal{Client: "claude", Hook: h, At: at.Add(2 * time.Second)})
			if err != nil || v == nil || !d.Open(*v) || v.ToolID != final.ToolID {
				t.Fatal("missed pending write", v, err)
			}
		})
	}
}

func TestLiveRelayedNotice(t *testing.T) {
	t.Parallel()
	msg := "My own question.\nW-0123456789abcdef  work/gavel/ac7.md\nDecision: approve\nShould this change?\nPlan (today): words\nEarlier goal (yesterday): words\nKeep my own reply."
	if got := cleanGoal(msg); got != "My own question.\nKeep my own reply." {
		t.Fatal(got)
	}
}

// The same reply must survive old receipts, stale refresh snapshots, backward
// clocks and process restarts. Exercise the reducer with a persisted stop.
func TestVerifiedReplySurvivesEventOrder(t *testing.T) {
	t.Parallel()
	root, work := workTree(t)
	cwd := work
	path := filepath.Join(root, "claude.jsonl")
	ac := filepath.Join(cwd, probeAC)
	input := func(id string) string { return fmt.Sprintf(`{"file_path":%q,"content":%q}`, ac, id) }
	write := func(id string) string {
		return claudeRecord(cwd, "assistant", fmt.Sprintf(`[{"type":"tool_use","name":"Write","id":%q,"input":%s}]`, id, input(id)), "") +
			claudeRecord(cwd, "user", fmt.Sprintf(`[{"type":"tool_result","tool_use_id":%q}]`, id), "")
	}
	reply := claudeRecord(cwd, "assistant", `"Awaiting Implement."`, "end_turn")
	old := strings.ReplaceAll(write("old"), "2026-01-01", "2026-01-02")
	if err := os.WriteFile(path, []byte(old+claudeRecord(cwd, "user", `"next plan"`, "")+write("new")+reply), 0600); err != nil {
		t.Fatal(err)
	}
	versions, err := historicalTrail(path, work, "s", time.Time{})
	if err != nil || len(versions) != 2 || !versions[0].Time.After(versions[1].Time) {
		t.Fatalf("invalid backward-clock fixture: %+v %v", versions, err)
	}
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("old hook before stop %t", before), func(t *testing.T) {
			d := freshLive()
			d.MergeTrail(versions)
			at := time.Now()
			send := func(session, event, tool string) *Version {
				t.Helper()
				at = at.Add(time.Millisecond)
				h := Hook{ID: session, Event: event, Cwd: cwd, Path: path, Last: "Awaiting Implement.", Tool: "Write", ToolID: tool, Input: json.RawMessage(input(tool))}
				v, err := d.Observe(NewScope(true), Signal{Client: "claude", At: at, Hook: h})
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			snapshot := freshLive()
			gone := versions[0]
			gone.ToolID = "removed"
			snapshot.MergeTrail([]Version{gone})
			send("s", "PostToolUse", "new")
			if before {
				send("s", "PostToolUse", "old")
				at = at.Add(-2 * time.Millisecond) // Stop was sent before the delayed receipt.
			}
			selected := send("s", "Stop", "")
			if selected == nil || selected.ToolID != "new" || !d.Open(*selected) {
				t.Fatal("wrong decision with backward clock", selected)
			}
			send("s", "PostToolUse", "old")
			resume := Hook{ID: "s", Event: "SessionStart", Path: path, Cwd: cwd}
			if _, err := d.Observe(NewScope(true), Signal{Client: "claude", At: at.Add(time.Nanosecond), Hook: resume, PID: 23, Process: "resumed"}); err != nil {
				t.Fatal(err)
			}
			if d.Clients["s"].PID != 23 || !d.Open(*selected) {
				t.Fatal("resume lost the running client or verified reply")
			}
			send("other", "PostToolUse", "unindexed")
			if err := os.MkdirAll(filepath.Dir(ac), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(ac, []byte(selected.Text), 0600); err != nil {
				t.Fatal(err)
			}
			command, _ := json.Marshal(map[string]string{"command": addProbe})
			status, _ := json.Marshal("Exit code: 0\nSuccess. Updated the following files:\nA " + probeAC)
			patch := Hook{ID: "other-codex", Turn: "draft", Cwd: cwd, Path: filepath.Join(root, "other.jsonl"), Event: "PostToolUse", Tool: "apply_patch", ToolID: "native", Input: command, Output: status}
			if _, err := d.Observe(NewScope(true), Signal{Client: "codex", At: at, Hook: patch}); err != nil {
				t.Fatal(err)
			}
			if send("s", "Stop", "") != nil || !d.Open(*selected) || len(d.Stops) != 1 {
				t.Fatal("late receipt consumed or reopened the decision")
			}
			if err := d.PublishTrail(snapshot, at); !errors.Is(err, ErrStaleRefresh) || slices.ContainsFunc(d.Trail, func(v Version) bool { return v.ToolID == "removed" }) || !d.Open(*selected) {
				t.Fatalf("stale refresh displaced the decision: %v", err)
			}
			d.End("s", at)
			store := LiveStore{Dir: t.TempDir()}
			if err := store.Update(func(next *LiveData) error { *next = d; return nil }); err != nil {
				t.Fatal(err)
			}
			d, err = store.Read()
			if err != nil {
				t.Fatal(err)
			}
			send("s", "PostToolUse", "new")
			if send("s", "Stop", "") != nil || len(d.Stops) != 1 {
				t.Fatal("restart reopened the same reply")
			}
			previous, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.WriteFile(path, previous, 0600); err != nil {
					t.Error(err)
				}
			})
			followup := claudeRecord(cwd, "user", `"revise it"`, "") + write("next") + reply
			if err := os.WriteFile(path, append(previous, followup...), 0600); err != nil {
				t.Fatal(err)
			}
			send("s", "UserPromptSubmit", "")
			send("s", "PostToolUse", "next")
			next := send("s", "Stop", "")
			if next == nil || next.ToolID != "next" || !d.Open(*next) || len(d.Stops) != 2 {
				t.Fatal("a new decision with the same approval wording must open")
			}
		})
	}
}

func TestLiveTrailVectors(t *testing.T) {
	t.Parallel()
	emb := new(countingEmbed)
	d := freshLive()
	d.Info = embed.Info{Model: "test"}
	scope := NewScope(true)
	v := Version{Repo: fixedWork, Writer: fixedWork, Rebuilt: true, Text: "same plan"}
	vec, e := VersionVectors(d, v, scope, emb)
	if e != nil {
		t.Fatal(e)
	}
	v.Vectors = vec
	v.Model = d.Info
	d.Trail = append(d.Trail, v)
	s := LiveStore{Dir: t.TempDir()}
	if e = s.Update(func(dst *LiveData) error { *dst = d; return nil }); e != nil {
		t.Fatal(e)
	}
	again, e := s.Read()
	if e != nil {
		t.Fatal(e)
	}
	if _, e = VersionVectors(again, v, scope, emb); e != nil || emb.count != 1 {
		t.Fatalf("embedded unchanged trail twice: %v", e)
	}
	again.Trail[0].Model.Revision = "old"
	if _, e = VersionVectors(again, v, scope, emb); e != nil || emb.count != 2 {
		t.Fatal("reused vectors across model revisions")
	}
}

// AT3: past 30 days a sent finding keeps its ID and verdict and loses its quotes and reason, whether its own age
// or an aged dependency ages it. An aged unsent finding and an aged missed connection go.
func TestLiveGoalDependencies(t *testing.T) {
	t.Parallel()
	d := freshLive()
	now := time.Now()
	old := now.Add(-retention - time.Second)
	sent := func(id string, opened time.Time, deps []GoalRef) Notice {
		return Notice{ID: id, Repo: "/a", GoalRepo: "/a", Opened: opened, Offered: opened, PlanQuote: "plan words", GoalQuote: "earlier words",
			Reason: "why", Verdict: "useful", Origin: "unchanged", Dependencies: deps}
	}
	d.Notices["W-dep"] = sent("W-dep", now, []GoalRef{{Kind: KindMessage, Repo: "/b", At: old}})
	d.Notices["W-old"] = sent("W-old", old, nil)
	d.Notices["W-new"] = sent("W-new", now, nil)
	d.Notices["W-unsent"] = Notice{ID: "W-unsent", Repo: "/a", GoalRepo: "/a", Opened: old}
	d.Misses = []Miss{{Plan: "/a/gavel/ac1-x.md", Repo: "/a", Source: "/b", Time: old}, {Plan: "/a/gavel/ac1-x.md", Repo: "/a", Source: "/b", Time: now}}
	d.Expire(now)
	for _, id := range []string{"W-dep", "W-old"} {
		got, ok := d.Notices[id]
		if !ok || got.ID != id || got.PlanQuote != "" || got.GoalQuote != "" || got.Reason != "" || got.Origin != "unchanged" ||
			got.Verdict != "useful" {
			t.Fatal("an aged sent finding must lose its quotes and reason and keep its ID and verdict", id, got)
		}
	}
	if got := d.Notices["W-new"]; got.PlanQuote == "" || got.Reason == "" {
		t.Fatal("a recent finding lost its words", got)
	}
	if len(d.Suppressed) != 1 {
		t.Fatal("the sent findings, which cite the same goal for the same plan, keep their one repeat key", d.Suppressed)
	}
	if _, ok := d.Notices["W-unsent"]; ok || len(d.Misses) != 1 || !d.Misses[0].Time.Equal(now) {
		t.Fatal("an aged unsent finding and an aged missed connection must go")
	}
}
func TestAnotherPlanDoesNotCloseStop(t *testing.T) {
	t.Parallel()
	d := freshLive()
	root, _ := workTree(t)
	success := "Exit code: 0\nSuccess. Updated the following files:\nA "
	probeSignal(t, &d, root, "a", "1", "PostToolUse", addProbe, success+probeAC)
	probeSignal(t, &d, root, "a", "2", "UserPromptSubmit", "", "")
	nextPath := "gavel/ac2-next.md"
	probeSignal(t, &d, root, "a", "2", "PostToolUse", strings.ReplaceAll(addProbe, probeAC, nextPath), success+nextPath)
	v := probeSignal(t, &d, root, "a", "2", "Stop", "", "")
	if v == nil {
		t.Fatal("no open stop")
	}
	probeSignal(t, &d, root, "b", "3", "PostToolUse", addProbe, success+probeAC)
	if !d.Open(*v) {
		t.Fatal("another AC closed the open stop")
	}
}
func TestLivePausedStore(t *testing.T) {
	t.Parallel()
	s := LiveStore{Dir: t.TempDir()}
	if e := s.Update(func(d *LiveData) error { d.Counts["old"] = 1; return nil }); e != nil {
		t.Fatal(e)
	}
	s.Limit = 512
	e := s.Update(func(d *LiveData) error { d.Counts["new"] = 1; return nil })
	if e == nil {
		t.Fatal("expected cap")
	}
	if e = s.Pause("work", e); e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(s.Paused(), "work") {
		t.Fatal("lost gap reason")
	}
	s.Limit = LiveLimit
	if e = s.Recover(time.Now(), nil); e != nil {
		t.Fatal(e)
	}
	d, _ := s.Read()
	if s.Paused() != "" || d.Incomplete == "" || d.Counts["old"] != 1 || d.Counts["new"] != 0 {
		t.Fatal("invalid recovery")
	}
}

func TestLivePlanRequiresItsOwnFile(t *testing.T) {
	t.Parallel()
	root, work := workTree(t)
	home := t.TempDir()
	s := NewScope(true)
	plan := filepath.Join(work, "plan.md")
	other := filepath.Join(root, "another")
	if e := os.Mkdir(other, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(other, "plan.md"), []byte("- IE1: Other direction.\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(filepath.Join(other, "plan.md"), plan); e != nil {
		t.Fatal(e)
	}
	emb := new(countingEmbed)
	start := freshLive()
	start.Trail = []Version{{Text: "seen", Time: time.Now(), Repo: work, Writer: work}}
	_, err := Refresh(start, home, home, s, emb, time.Now())
	if err == nil || emb.count != 0 {
		t.Fatal("linked plan accepted")
	}
	if (GoalRef{Kind: KindIdea, Repo: work, Idea: "IE1", Hash: textHash("Other direction.")}).Current(s, time.Now()) {
		t.Fatal("linked plan allowed at delivery")
	}
}

func TestTraceSplitsEachTransaction(t *testing.T) {
	t.Parallel()
	var got []Timing
	s := LiveStore{Dir: t.TempDir(), Trace: func(x Timing) { got = append(got, x) }}
	if e := s.Update(func(d *LiveData) error { d.Counts["one"] = 1; return nil }); e != nil {
		t.Fatal(e)
	}
	if e := s.Update(func(*LiveData) error { return errors.New("refused") }); e == nil {
		t.Fatal("expected refusal")
	}
	if _, e := s.Read(); e != nil {
		t.Fatal(e)
	}
	if len(got) != 3 {
		t.Fatalf("got %d timings, want 3", len(got))
	}
	if ok := got[0]; ok.Load <= 0 || ok.Change <= 0 || ok.Save <= 0 {
		t.Fatalf("finished update lacks a step: %+v", ok)
	}
	if bad := got[1]; bad.Load <= 0 || bad.Change <= 0 || bad.Save != 0 {
		t.Fatalf("refused update reported a save: %+v", bad)
	}
	if read := got[2]; read.Load <= 0 || read.Change != 0 || read.Save != 0 {
		t.Fatalf("read reported a change or save: %+v", read)
	}
	if text := got[0].String(); !strings.HasPrefix(text, "wait ") || !strings.Contains(text, " save ") {
		t.Fatalf("timing text %q", text)
	}
}

func storeWithVectors(t *testing.T, s LiveStore) [][][]float32 {
	t.Helper()
	vecs := [][][]float32{{{0.6, 0.8, 0}, {0, 0, 1}}, nil, {{-0.6, 0, 0.8}}}
	at := time.Now().Add(-time.Hour)
	goal := func(text string, v [][]float32) Entry {
		return Entry{Kind: KindMessage, Repo: fixedWork, Session: "s1", Time: at, Text: text, Hash: text, Vecs: v}
	}
	if e := s.Update(func(d *LiveData) error {
		d.Info = embed.Pinned.Info
		d.Compass = []Entry{goal("first goal", vecs[0]), goal("no vectors", nil), goal("last goal", vecs[2])}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	return vecs
}
func sameVectors(t *testing.T, d LiveData, want [][][]float32) {
	t.Helper()
	if len(d.Compass) != len(want) {
		t.Fatalf("%d goals, want %d", len(d.Compass), len(want))
	}
	for i, e := range d.Compass {
		if len(e.Vecs) != len(want[i]) {
			t.Fatalf("goal %d has %d windows, want %d", i, len(e.Vecs), len(want[i]))
		}
		for j, v := range e.Vecs {
			if len(v) != len(want[i][j]) {
				t.Fatalf("goal %d window %d has %d values, want %d", i, j, len(v), len(want[i][j]))
			}
			for k, x := range v {
				if math.Float32bits(x) != math.Float32bits(want[i][j][k]) {
					t.Fatalf("goal %d window %d value %d is %v, want %v", i, j, k, x, want[i][j][k])
				}
			}
		}
	}
}

// evidenceName gives the evidence segment that s's manifest names.
func evidenceName(t *testing.T, s LiveStore) string {
	t.Helper()
	m, e := s.readManifest()
	if e != nil || m.evidence == "" {
		t.Fatalf("no evidence segment: %+v %v", m, e)
	}
	return m.evidence
}

func segmentJSONText(t *testing.T, s LiveStore) string {
	t.Helper()
	b, e := os.ReadFile(filepath.Join(s.Dir, evidenceName(t, s)))
	if e != nil {
		t.Fatal(e)
	}
	if !strings.HasPrefix(string(b), segmentMagic) {
		t.Fatal("segment is not in the raw-vector layout")
	}
	n := binary.LittleEndian.Uint64(b[len(segmentMagic):])
	z, e := gzip.NewReader(bytes.NewReader(b[len(segmentMagic)+8 : len(segmentMagic)+8+int(n)]))
	if e != nil {
		t.Fatal(e)
	}
	raw, e := io.ReadAll(z)
	if e != nil {
		t.Fatal(e)
	}
	return string(raw)
}

func TestSegmentKeepsGoalVectorsAsRawBytes(t *testing.T) {
	t.Parallel()
	s := LiveStore{Dir: t.TempDir()}
	want := storeWithVectors(t, s)
	text := segmentJSONText(t, s)
	var layout struct {
		Compass []struct{ Vecs json.RawMessage }
		Windows []int
		Length  int
	}
	if e := json.Unmarshal([]byte(text), &layout); e != nil {
		t.Fatal(e)
	}
	for i, e := range layout.Compass {
		if len(e.Vecs) != 0 && string(e.Vecs) != "null" {
			t.Fatalf("segment JSON holds goal %d's vectors: %s", i, e.Vecs)
		}
	}
	if !slices.Equal(layout.Windows, []int{2, 0, 1}) || layout.Length != 3 {
		t.Fatalf("segment JSON lacks the vector layout: %+v", layout)
	}
	d, e := s.Read()
	if e != nil {
		t.Fatal(e)
	}
	sameVectors(t, d, want)
	got := Match(d.Compass, NewScope(true), Version{Repo: fixedWork, Session: "s2", Time: time.Now()}, [][]float32{{-0.6, 0, 0.8}}, 0.99)
	if len(got) != 1 || got[0].Entry.Text != "last goal" {
		t.Fatalf("reloaded goal did not match its plan: %+v", got)
	}
	// Appending to one window cannot overwrite the next window's values.
	d.Compass[0].Vecs[0] = append(d.Compass[0].Vecs[0], 9)
	if d.Compass[0].Vecs[1][0] != 0 {
		t.Fatal("windows share backing storage")
	}
	if e = s.Update(func(d *LiveData) error {
		d.Compass[0].Vecs[1] = []float32{1}
		return nil
	}); e == nil || !strings.Contains(e.Error(), "differ in length") {
		t.Fatalf("uneven vectors were saved: %v", e)
	}
	// The vector block is little-endian float32 in compass order: 0.6 is 0x3f19999a.
	path := filepath.Join(s.Dir, evidenceName(t, s))
	b, _ := os.ReadFile(path)
	block := b[len(b)-4*3*3:]
	if !bytes.Equal(block[:4], []byte{0x9a, 0x99, 0x19, 0x3f}) {
		t.Fatalf("vector block starts with % x", block[:4])
	}
	block[5] ^= 1
	if e = os.WriteFile(path, b, 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Read(); e == nil {
		t.Fatal("a changed vector byte loaded")
	}
}

// Damaged vector metadata is refused without a large allocation.
func TestDamagedSegmentMetadataIsRefused(t *testing.T) {
	t.Parallel()
	// Each case has an empty vector block, so the byte count alone (0 = product, after
	// overflow where needed) would accept it and reach a huge or empty allocation.
	for _, seg := range []segmentJSON{
		{Windows: []int{1 << 40}, Length: 0},
		{Windows: []int{1}, Length: 0},
		{Windows: []int{1 << 62, 1 << 62}, Length: 1},
		{Windows: []int{1}, Length: 1 << 62},
	} {
		seg.LiveData = freshLive()
		seg.Compass = make([]Entry, len(seg.Windows))
		var gz bytes.Buffer
		z := gzip.NewWriter(&gz)
		if e := json.NewEncoder(z).Encode(seg); e != nil {
			t.Fatal(e)
		}
		z.Close()
		b := []byte(segmentMagic)
		b = binary.LittleEndian.AppendUint64(b, uint64(gz.Len()))
		b = append(b, gz.Bytes()...)
		d := freshLive()
		if e := decodeSegment(b, &d); e == nil {
			t.Fatalf("damaged metadata %v/%d loaded", seg.Windows, seg.Length)
		}
	}
}

var stopAt = time.Now().Truncate(time.Second)

// fixedWork is a repository path for fixtures that never touch the disk.
const fixedWork = "/work"

func recoveryFixture(t *testing.T) LiveStore {
	t.Helper()
	s := LiveStore{Dir: t.TempDir()}
	now := stopAt
	if e := s.Update(func(d *LiveData) error {
		d.Clients["a"] = Client{Repo: fixedWork, Opened: now, Turn: "1"}
		d.Stops[StopID("a", now)] = LiveStop{Repo: fixedWork, Session: "a", Opened: now}
		d.Trail = []Version{{AC: fixedWork + "/gavel/ac1.md", Repo: fixedWork, Writer: fixedWork, Text: "plan", Rebuilt: true, Time: now}}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	return s
}

func TestRecoveryRecordsInOneTransaction(t *testing.T) {
	t.Parallel()
	s := recoveryFixture(t)
	if e := s.Pause("work", errors.New("gap")); e != nil {
		t.Fatal(e)
	}
	before, _ := s.Read()
	generation := manifestOf(t, s)
	refused := errors.New("record failed")
	if e := s.Recover(time.Now(), func(*LiveData) error { return refused }); !errors.Is(e, refused) {
		t.Fatalf("got %v", e)
	}
	// AT7 (AC23): a refused recovery keeps the generation.
	if manifestOf(t, s) != generation {
		t.Fatal("a refused recovery replaced the generation")
	}
	after, _ := s.Read()
	if s.Paused() == "" || after.Incomplete != before.Incomplete || len(after.Trail) != len(before.Trail) {
		t.Fatal("a failed record committed its recovery or cleared the pause")
	}
	raw, _ := os.ReadFile(filepath.Join(s.Dir, "paused"))
	n := 0
	tracked := s
	tracked.Trace = func(Timing) { n++ }
	if e := tracked.Recover(time.Now(), func(d *LiveData) error { d.Counts["recorded"]++; return nil }); e != nil {
		t.Fatal(e)
	}
	// The recovery's version change and its session ends land in one generation, across both parts.
	if m := manifestOf(t, s); m.state == generation.state || m.evidence == generation.evidence {
		t.Fatalf("recovery did not publish both parts: %+v", m)
	}
	first, _ := s.Read()
	if n != 1 || s.Paused() != "" || first.Counts["recorded"] != 1 || len(first.Trail) != 2 || first.Trail[1].Rebuilt || !first.Clients["a"].Opened.IsZero() {
		t.Fatalf("recovery ran %d transactions or left state: %+v", n, first.Counts)
	}
	if st, ok := first.Stops[StopID("a", stopAt)]; !ok || st.Closed.IsZero() {
		t.Fatalf("recovery lost or left open the fixture's stop: %+v", first.Stops)
	}
	// A crash after the commit leaves the pause; recovering again changes nothing more.
	if e := os.WriteFile(filepath.Join(s.Dir, "paused"), raw, 0600); e != nil {
		t.Fatal(e)
	}
	if e := s.Recover(time.Now(), nil); e != nil {
		t.Fatal(e)
	}
	second, _ := s.Read()
	if s.Paused() != "" || !reflect.DeepEqual(second.Trail, first.Trail) || !reflect.DeepEqual(second.Stops, first.Stops) || !second.Clients["a"].Opened.IsZero() || second.Clients["a"].Pending != "" || len(second.Clients["a"].Writes) != 0 {
		t.Fatal("repeated recovery reopened or added state")
	}
}

func TestPauseDuringRecoverySurvives(t *testing.T) {
	t.Parallel()
	s := recoveryFixture(t)
	gap := errors.New("same reason")
	if e := s.Pause("work", gap); e != nil {
		t.Fatal(e)
	}
	if e := s.Recover(time.Now(), func(*LiveData) error { return s.Pause("work", gap) }); e != nil {
		t.Fatal(e)
	}
	if s.Paused() != "work: same reason" {
		t.Fatalf("newer pause with the same reason was erased: %q", s.Paused())
	}
	if e := s.Recover(time.Now(), nil); e != nil || s.Paused() != "" {
		t.Fatalf("next recovery left the pause: %v %q", e, s.Paused())
	}
}

// A window larger than the write buffer is split across flushes and reloads intact.
func TestLargeVectorWindowRoundTrips(t *testing.T) {
	t.Parallel()
	s := LiveStore{Dir: t.TempDir()}
	big := make([]float32, 40000)
	for i := range big {
		big[i] = float32(i) / 7
	}
	want := [][][]float32{{big, slices.Clone(big)}}
	if e := s.Update(func(d *LiveData) error {
		d.Compass = []Entry{{Kind: KindMessage, Text: "big", Vecs: want[0]}}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	d, e := s.Read()
	if e != nil {
		t.Fatal(e)
	}
	sameVectors(t, d, want)
}

// A send that has no result yet leaves no mark, since the client may still refuse the note.
func TestRunningSendLeavesNoMark(t *testing.T) {
	t.Parallel()
	now := time.Now()
	for status, want := range map[string]int{"sending": 0, "delivered": 1} {
		d := freshLive()
		d.Notices["W-1"] = Notice{ID: "W-1", TurnStatus: status, Repo: "alpha", GoalRepo: "alpha", Opened: now, Offered: now}
		d.Expire(now)
		if len(d.Suppressed) != want {
			t.Errorf("%s: %d marks", status, len(d.Suppressed))
		}
	}
}

// storeParts builds a schema 3 store whose evidence holds message goals, trail entries and an AC version,
// each with distinct vectors, and whose state holds follower places, claims and clients.
func storeParts(t *testing.T, s LiveStore) {
	t.Helper()
	at := time.Now().Truncate(time.Second)
	vec := func(x float32) [][]float32 { return [][]float32{{x, 1 - x, 0.5}} }
	if e := s.Update(func(d *LiveData) error {
		d.Info = embed.Pinned.Info
		d.Compass = []Entry{{Kind: KindMessage, Repo: fixedWork, Session: "s1", Time: at, Text: "goal one", Hash: "g1", Vecs: vec(0.1)},
			{Kind: KindMessage, Repo: fixedWork, Session: "s1", Time: at, Text: "goal two", Hash: "g2", Vecs: vec(0.2)}}
		d.TrailEntries = []Entry{{Kind: KindIdea, Repo: fixedWork, Idea: "IE1", Time: at, Text: "idea", Hash: "i1", Vecs: vec(0.3)},
			{Kind: KindAgent, Repo: fixedWork, Session: "s2", Time: at, Text: "agent", Hash: "a1", Vecs: vec(0.4)}}
		d.Trail = []Version{{AC: fixedWork + "/gavel/ac1-x.md", Repo: fixedWork, Writer: fixedWork, Time: at, Text: "plan", Rebuilt: true}}
		d.Follow["t1"] = FollowPoint{Offset: 10}
		d.Claims["c1"] = at
		d.Clients["a"] = Client{Repo: fixedWork, Client: "codex"}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
}

func manifestOf(t *testing.T, s LiveStore) manifest {
	t.Helper()
	m, e := s.readManifest()
	if e != nil {
		t.Fatal(e)
	}
	return m
}

// segments lists the folder's segment files.
func segments(t *testing.T, dir string) []string {
	t.Helper()
	files, e := os.ReadDir(dir)
	if e != nil {
		t.Fatal(e)
	}
	var out []string
	for _, f := range files {
		if strings.HasPrefix(f.Name(), "segment-") {
			out = append(out, f.Name())
		}
	}
	return out
}

// sameAsDisk fails unless d's evidence and its follower places equal what a new store value reads.
func sameAsDisk(t *testing.T, dir string, d LiveData) {
	t.Helper()
	disk, e := LiveStore{Dir: dir}.Read()
	if e != nil {
		t.Fatal(e)
	}
	if encoded(t, d) != encoded(t, disk) {
		t.Fatal("the read differs from the disk")
	}
}

// encoded gives d's evidence, follower places, claims and clients as JSON. The encoding ignores monotonic
// clock readings and location identity, which a disk read cannot keep.
func encoded(t *testing.T, d LiveData) string {
	t.Helper()
	b, e := json.Marshal([]any{evidenceOf(&d), d.Follow, d.Claims, d.Clients})
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}

// The comparison names every field of the evidence types, and a change to any one field counts.
func TestEvidenceComparisonCoversEveryField(t *testing.T) {
	t.Parallel()
	if n := reflect.TypeFor[Entry]().NumField(); n != entryFields {
		t.Fatalf("Entry has %d fields; sameEntry compares %d", n, entryFields)
	}
	if n := reflect.TypeFor[Version]().NumField(); n != versionFields {
		t.Fatalf("Version has %d fields; sameVersion compares %d", n, versionFields)
	}
	perturb := func(v reflect.Value) {
		switch v.Kind() {
		case reflect.String:
			v.SetString("changed")
		case reflect.Bool:
			v.SetBool(true)
		case reflect.Uint64:
			v.SetUint(1)
		case reflect.Slice:
			v.Set(reflect.ValueOf([][]float32{{1}}))
		case reflect.Struct:
			if v.Type() == reflect.TypeFor[time.Time]() {
				v.Set(reflect.ValueOf(time.Unix(1, 0)))
			} else {
				v.Field(0).SetString("changed")
			}
		default:
			t.Fatalf("no change for kind %s", v.Kind())
		}
	}
	for i := range entryFields {
		var x, y Entry
		perturb(reflect.ValueOf(&y).Elem().Field(i))
		if sameEntry(&x, &y) {
			t.Errorf("sameEntry misses Entry.%s", reflect.TypeFor[Entry]().Field(i).Name)
		}
	}
	for i := range versionFields {
		var x, y Version
		perturb(reflect.ValueOf(&y).Elem().Field(i))
		if sameVersion(&x, &y) {
			t.Errorf("sameVersion misses Version.%s", reflect.TypeFor[Version]().Field(i).Name)
		}
	}
}

// AT1: a follower checkpoint saves a new state segment and writes no evidence; an expiry with nothing to
// expire, on a warm cache, writes no segment and decodes no evidence.
func TestCheckpointWritesNoEvidence(t *testing.T) {
	t.Parallel()
	cache := NewEvidenceCache()
	s := LiveStore{Dir: t.TempDir(), Cache: cache}
	storeParts(t, s)
	before := manifestOf(t, s)
	info, e := os.Stat(filepath.Join(s.Dir, before.evidence))
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Update(func(d *LiveData) error { d.Follow["t1"] = FollowPoint{Offset: 20}; return nil }); e != nil {
		t.Fatal(e)
	}
	after := manifestOf(t, s)
	again, e := os.Stat(filepath.Join(s.Dir, after.evidence))
	if e != nil || after.state == before.state || after.evidence != before.evidence || !os.SameFile(info, again) ||
		!again.ModTime().Equal(info.ModTime()) || len(segments(t, s.Dir)) != 2 {
		t.Fatalf("a checkpoint wrote evidence: %+v -> %+v", before, after)
	}
	if d, e := (LiveStore{Dir: s.Dir}).Read(); e != nil || d.Follow["t1"].Offset != 20 || len(d.Compass) != 2 {
		t.Fatalf("the checkpoint did not read back: %v", e)
	}
	unchanged := errors.New("unchanged")
	current, _ := os.ReadFile(filepath.Join(s.Dir, "current"))
	decodes := cache.decodes
	if e = s.Update(func(d *LiveData) error {
		if !d.Expire(time.Now()) {
			return unchanged
		}
		return nil
	}); !errors.Is(e, unchanged) {
		t.Fatalf("expiry: %v", e)
	}
	now, _ := os.ReadFile(filepath.Join(s.Dir, "current"))
	if string(now) != string(current) || !slices.Equal(segments(t, s.Dir), []string{after.state, after.evidence}) &&
		!slices.Equal(segments(t, s.Dir), []string{after.evidence, after.state}) || cache.decodes != decodes {
		t.Fatal("an expiry with nothing to expire wrote a segment or decoded evidence")
	}
}

// AT2: each evidence change saves a new evidence segment, and a new store value reads it back.
func TestEachEvidenceChangeSavesEvidence(t *testing.T) {
	t.Parallel()
	s := LiveStore{Dir: t.TempDir(), Cache: NewEvidenceCache()}
	storeParts(t, s)
	for name, change := range map[string]func(*LiveData){
		"add a goal": func(d *LiveData) {
			// time.Now carries a monotonic clock reading, which a disk read cannot give.
			d.Compass = append(d.Compass, Entry{Kind: KindMessage, Text: "goal three", Hash: "g3", Time: time.Now(),
				Vecs: [][]float32{{1, 1, 1}}})
		},
		"delete a trail entry": func(d *LiveData) { d.TrailEntries = d.TrailEntries[:1] },
		"add an AC version":    func(d *LiveData) { d.Trail = append(d.Trail, Version{AC: "/work/gavel/ac2-y.md", Text: "next"}) },
		"change the model":     func(d *LiveData) { d.Info.Revision = "other" },
		// JSON turns each invalid byte into U+FFFD, files an idea with the trail entries, and gives a goal
		// with no vectors nil; a warm read must match.
		"add goals a disk read changes": func(d *LiveData) {
			d.Compass = append(d.Compass, Entry{Kind: KindMessage, Text: "bad \xff\xfe bytes", Hash: "bad", Vecs: [][]float32{}},
				Entry{Kind: KindIdea, Idea: "IE9", Text: "filed as a goal", Hash: "i9"})
		},
		"replace a vector": func(d *LiveData) { d.Compass[0].Vecs[0] = []float32{0.7, 0.7, 0.7} },
		"edit one float":   func(d *LiveData) { d.Compass[1].Vecs[0][2] = 0.25 },
	} {
		before := manifestOf(t, s)
		var want LiveData
		if e := s.Update(func(d *LiveData) error { change(d); want = *d; return nil }); e != nil {
			t.Fatalf("%s: %v", name, e)
		}
		after := manifestOf(t, s)
		if after.evidence == before.evidence {
			t.Fatalf("%s: no new evidence segment", name)
		}
		for _, n := range []string{after.state, after.evidence} {
			if !regexp.MustCompile(`^segment-[0-9a-f]{32}$`).MatchString(n) {
				t.Fatalf("%s: segment name %s is not 128-bit random", name, n)
			}
		}
		if name != "add goals a disk read changes" {
			sameAsDisk(t, s.Dir, want)
		}
		// The write stored its own copy, as a disk read gives it, so a warm read decodes nothing and equals a
		// cold read exactly.
		decodes := s.Cache.decodes
		warm, e := s.Read()
		if e != nil || s.Cache.decodes != decodes {
			t.Fatalf("%s: the warm read decoded evidence: %v", name, e)
		}
		cold, e := LiveStore{Dir: s.Dir}.Read()
		if e != nil || !reflect.DeepEqual(evidenceOf(&warm), evidenceOf(&cold)) {
			t.Fatalf("%s: a warm read differs from a cold one", name)
		}
	}
}

// AT3: the cache shares nothing and decodes once.
func TestEvidenceCacheSharesNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	storeParts(t, LiveStore{Dir: dir})
	// Traced and untraced copies share one cache and decode once.
	cache := NewEvidenceCache()
	s := LiveStore{Dir: dir, Cache: cache}
	traced := s
	traced.Trace = func(Timing) {}
	for _, store := range []LiveStore{s, traced, s} {
		if _, e := store.Read(); e != nil {
			t.Fatal(e)
		}
	}
	if cache.decodes != 1 {
		t.Fatalf("%d decodes", cache.decodes)
	}
	// Concurrent cold reads decode at most once, and each gets equal data.
	cold := LiveStore{Dir: dir, Cache: NewEvidenceCache()}
	got := make([]LiveData, 8)
	var wg sync.WaitGroup
	for i := range got {
		wg.Go(func() {
			var e error
			if got[i], e = cold.Read(); e != nil {
				t.Error(e)
			}
		})
	}
	wg.Wait()
	for _, d := range got {
		if !evidenceOf(&d).equal(evidenceOf(&got[0])) {
			t.Fatal("concurrent reads differ")
		}
	}
	if cold.Cache.decodes != 1 {
		t.Fatalf("%d concurrent decodes", cold.Cache.decodes)
	}
	// The client reload, from a cold cache, opens no evidence segment.
	m := manifestOf(t, s)
	evPath := filepath.Join(dir, m.evidence)
	if e := os.Rename(evPath, evPath+".aside"); e != nil {
		t.Fatal(e)
	}
	reload := LiveStore{Dir: dir, Cache: NewEvidenceCache()}
	if d, e := reload.ReadState(); e != nil || d.Clients["a"].Client != "codex" || len(d.Compass) != 0 || reload.Cache.decodes != 0 {
		t.Fatalf("state read: %v", e)
	}
	if _, e := reload.Read(); e == nil {
		t.Fatal("the missing evidence segment was not needed")
	}
	// A warm cache does not hide a missing evidence file from a write.
	if e := s.Update(func(d *LiveData) error { d.Follow["t1"] = FollowPoint{Offset: 12}; return nil }); e == nil ||
		manifestOf(t, s) != m {
		t.Fatal("a write published a generation whose evidence file is missing")
	}
	if e := os.Rename(evPath+".aside", evPath); e != nil {
		t.Fatal(e)
	}
	// A failed transaction that deleted entries and edited a float leaves the next read equal to the disk.
	refused := errors.New("refused")
	if e := s.Update(func(d *LiveData) error {
		d.Compass = d.Compass[:1]
		d.Compass[0].Vecs[0][0] = 9
		return refused
	}); !errors.Is(e, refused) {
		t.Fatal(e)
	}
	next, e := s.Read()
	if e != nil {
		t.Fatal(e)
	}
	sameAsDisk(t, dir, next)
	// Changing an earlier read, or the slices a committed write passed in, leaves later reads unchanged.
	next.Compass[0].Vecs[0][0] = 9
	next.Compass = next.Compass[:1]
	mine := []Entry{{Kind: KindMessage, Text: "mine", Hash: "m", Vecs: [][]float32{{0.9, 0.1, 0}}}}
	if e = s.Update(func(d *LiveData) error { d.Compass = mine; return nil }); e != nil {
		t.Fatal(e)
	}
	mine[0].Vecs[0][0] = 5
	mine[0].Text = "changed"
	later, e := s.Read()
	if e != nil || later.Compass[0].Text != "mine" || later.Compass[0].Vecs[0][0] != 0.9 {
		t.Fatal("a caller's change reached the cache")
	}
	sameAsDisk(t, dir, later)
	// A read held across a write that deletes entries and edits a float in place keeps its contents.
	held, _ := s.Read()
	want := evidenceOf(&held).clone()
	if e = s.Update(func(d *LiveData) error {
		d.Compass[0].Vecs[0][1] = 7
		d.TrailEntries = d.TrailEntries[:0]
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	if !evidenceOf(&held).equal(want) {
		t.Fatal("a held read changed")
	}
	// A write by a second store value, with its own cache, is seen by the first value's next read.
	other := LiveStore{Dir: dir, Cache: NewEvidenceCache()}
	if e = other.Update(func(d *LiveData) error { d.Compass[0].Text = "from another process"; return nil }); e != nil {
		t.Fatal(e)
	}
	if d, e := s.Read(); e != nil || d.Compass[0].Text != "from another process" {
		t.Fatal("the first value missed another value's write")
	}
	// A later write that reuses a retired evidence name is another file, and the cache misses it.
	warm := manifestOf(t, s)
	if e = other.Update(func(d *LiveData) error { d.Compass[0].Text = "under a reused name"; return nil }); e != nil {
		t.Fatal(e)
	}
	fresh := manifestOf(t, s)
	if e = os.Rename(filepath.Join(dir, fresh.evidence), filepath.Join(dir, warm.evidence)); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(dir, "current"), []byte(fresh.state+"\n"+warm.evidence+"\n"), 0o600); e != nil {
		t.Fatal(e)
	}
	if d, e := s.Read(); e != nil || d.Compass[0].Text != "under a reused name" {
		t.Fatal("the cache served a retired file under a reused name")
	}
}

// legacyStore writes a schema 2 store by hand, sharing no code with the store's codec: one segment that holds
// both parts, its goals and trail entries in one JSON list with their vectors left out, then the raw vectors.
func legacyStore(t *testing.T, dir string) LiveData {
	t.Helper()
	at := time.Now().UTC().Truncate(time.Second)
	vec := func(x float32) [][]float32 { return [][]float32{{x, 1 - x, 0.5}} }
	want := freshLive()
	want.Info = embed.Pinned.Info
	want.Compass = []Entry{{Kind: KindMessage, Repo: fixedWork, Session: "s1", Time: at, Text: "goal one", Hash: "g1", Vecs: vec(0.1)},
		{Kind: KindMessage, Repo: fixedWork, Session: "s1", Time: at, Text: "goal two", Hash: "g2", Vecs: vec(0.2)}}
	want.TrailEntries = []Entry{{Kind: KindIdea, Repo: fixedWork, Idea: "IE1", Time: at, Text: "idea", Hash: "i1", Vecs: vec(0.3)},
		{Kind: KindAgent, Repo: fixedWork, Session: "s2", Time: at, Text: "agent", Hash: "a1", Vecs: vec(0.4)}}
	want.Trail = []Version{{AC: fixedWork + "/gavel/ac1-x.md", Repo: fixedWork, Writer: fixedWork, Time: at, Text: "plan", Rebuilt: true}}
	want.Follow["t1"] = FollowPoint{Offset: 10}
	want.Claims["c1"] = at
	want.Clients["a"] = Client{Repo: fixedWork, Client: "codex"}
	want.Counts["calls"] = 3
	want.Stops[StopID("a", at)] = LiveStop{Repo: fixedWork, Session: "a", Opened: at}
	want.Notices["W-1"] = Notice{ID: "W-1", Repo: fixedWork, GoalRepo: fixedWork, Opened: at, TurnStatus: "delivered"}
	want.Suppressed["k"] = Suppression{Repo: fixedWork, GoalRepo: fixedWork, Until: at}
	want.ReplyKeys["r"] = true
	want.SourcePaths["p"] = "/work/t.jsonl"
	want.Positions["p"] = 42
	want.Misses = []Miss{{Plan: "plan", Repo: fixedWork, Time: at}}
	want.Sources = []string{fixedWork}
	want.Incomplete = "waiting"
	all := append(slices.Clone(want.Compass), want.TrailEntries...)
	var windows []int
	var raw []byte
	for i := range all {
		windows = append(windows, len(all[i].Vecs))
		for _, v := range all[i].Vecs {
			for _, x := range v {
				raw = binary.LittleEndian.AppendUint32(raw, math.Float32bits(x))
			}
		}
		all[i].Vecs = nil
	}
	// Every stored field under its schema 2 name, with the goals in one list and the vector layout.
	doc, e := json.Marshal(map[string]any{"Schema": 2, "ReplyKeys": want.ReplyKeys, "Suppressed": want.Suppressed,
		"Sources": want.Sources, "Compass": all, "Trail": want.Trail, "Info": want.Info,
		"SourcePaths": want.SourcePaths, "SourceDirs": want.SourceDirs, "SourceTurns": want.SourceTurns,
		"SourceHashes": want.SourceHashes, "Positions": want.Positions, "Clients": want.Clients,
		"Follow": want.Follow, "Claims": want.Claims, "Stops": want.Stops, "Notices": want.Notices,
		"Counts": want.Counts, "Misses": want.Misses, "Catchup": want.Catchup, "Incomplete": want.Incomplete,
		"Windows": windows, "Length": 3, "Sum": crc32.Checksum(raw, crc32.MakeTable(crc32.Castagnoli))})
	if e != nil {
		t.Fatal(e)
	}
	var gz bytes.Buffer
	z := gzip.NewWriter(&gz)
	z.Write(doc)
	z.Close()
	b := binary.LittleEndian.AppendUint64([]byte("recue-seg1"), uint64(gz.Len()))
	b = append(append(b, gz.Bytes()...), raw...)
	if e = os.MkdirAll(dir, 0o700); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(dir, "segment-legacy"), b, 0o600); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(dir, "current"), []byte("segment-legacy"), 0o600); e != nil {
		t.Fatal(e)
	}
	return want
}

// AT4: a schema 2 store migrates whole on its first write; a write that fails before the switch leaves it
// readable, and the next write migrates it.
func TestLegacyStoreMigrates(t *testing.T) {
	t.Parallel()
	s := LiveStore{Dir: t.TempDir(), Cache: NewEvidenceCache()}
	want := legacyStore(t, s.Dir)
	// A crash's leftovers and a write that fails before the switch leave the legacy segment readable.
	if e := os.WriteFile(filepath.Join(s.Dir, "segment-staged"), []byte("partial"), 0o600); e != nil {
		t.Fatal(e)
	}
	s.Limit = 9000
	if e := s.Update(func(d *LiveData) error { d.Follow["t1"] = FollowPoint{Offset: 11}; return nil }); e == nil {
		t.Fatal("the failing write succeeded")
	}
	if d, e := (LiveStore{Dir: s.Dir}).Read(); e != nil || d.Follow["t1"].Offset != 10 {
		t.Fatalf("the legacy store is not readable: %v", e)
	}
	s.Limit = 0
	if e := s.Update(func(d *LiveData) error { d.Follow["t1"] = FollowPoint{Offset: 11}; return nil }); e != nil {
		t.Fatal(e)
	}
	m := manifestOf(t, s)
	if m.legacy != "" || m.state == "" || m.evidence == "" || len(segments(t, s.Dir)) != 2 {
		t.Fatalf("not migrated: %+v %v", m, segments(t, s.Dir))
	}
	d, e := LiveStore{Dir: s.Dir}.Read()
	if e != nil {
		t.Fatal(e)
	}
	want.Follow["t1"] = FollowPoint{Offset: 11}
	want.Schema = schema
	whole := func(x LiveData) string {
		b, e := json.Marshal(x)
		if e != nil {
			t.Fatal(e)
		}
		return string(b)
	}
	if whole(d) != whole(want) {
		t.Fatalf("the migrated record differs:\n%s\n%s", whole(d), whole(want))
	}
	if encoded(t, d) != encoded(t, want) || d.Schema != schema {
		t.Fatalf("the migrated store differs from the legacy one by more than the one change:\n%s\n%s",
			encoded(t, d), encoded(t, want))
	}
}

// pairSize gives the bytes of the two segments the manifest names.
func pairSize(t *testing.T, s LiveStore) int64 {
	t.Helper()
	m := manifestOf(t, s)
	var n int64
	for _, name := range []string{m.state, m.evidence} {
		i, e := os.Stat(filepath.Join(s.Dir, name))
		if e != nil {
			t.Fatal(e)
		}
		n += i.Size()
	}
	return n
}

// stagePair puts into s's folder, under new names, a pair whose state and evidence both differ from s's,
// as a write that changed both parts would stage it.
func stagePair(t *testing.T, s LiveStore) manifest {
	t.Helper()
	src := LiveStore{Dir: t.TempDir()}
	storeParts(t, src)
	if e := src.Update(func(d *LiveData) error {
		d.Follow["t1"] = FollowPoint{Offset: 99}
		d.Compass[0].Text = "staged"
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	m := manifestOf(t, src)
	out := manifest{state: "segment-newstate", evidence: "segment-newevidence"}
	for from, to := range map[string]string{m.state: out.state, m.evidence: out.evidence} {
		b, e := os.ReadFile(filepath.Join(src.Dir, from))
		if e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(filepath.Join(s.Dir, to), b, 0o600); e != nil {
			t.Fatal(e)
		}
	}
	return out
}

// readsPair fails unless a new store value reads the whole pair with follower place offset and first goal text.
func readsPair(t *testing.T, dir string, offset int64, text string) {
	t.Helper()
	d, e := LiveStore{Dir: dir}.Read()
	if e != nil || d.Follow["t1"].Offset != offset || len(d.Compass) != 2 || d.Compass[0].Text != text {
		t.Fatalf("not the whole pair (%d, %q): %v", offset, text, e)
	}
}

// AT5: a crash on either side of the manifest switch, near the cap, leaves a complete generation, and the
// next write succeeds and removes only unnamed segments.
func TestCrashAroundTheSwitchNearTheCap(t *testing.T) {
	t.Parallel()
	for _, after := range []bool{false, true} {
		s := LiveStore{Dir: t.TempDir()}
		storeParts(t, s)
		old := manifestOf(t, s)
		p := pairSize(t, s)
		// One more generation fits, but not a third pair.
		s.Limit = 2*p + 8192 + 4096 + 4096
		for _, f := range []string{"paused", "pause.lock", "timings"} {
			if e := os.WriteFile(filepath.Join(s.Dir, f), []byte("kept"), 0o600); e != nil {
				t.Fatal(e)
			}
		}
		for _, f := range []string{"events/e1", "turns/r1"} {
			writeFile(t, filepath.Join(s.Dir, f), "kept")
		}
		staged := stagePair(t, s)
		if e := os.WriteFile(filepath.Join(s.Dir, "next"), []byte(staged.state+"\n"+staged.evidence+"\n"), 0o600); e != nil {
			t.Fatal(e)
		}
		want := old
		if after {
			// The rename landed, and the folder sync did not run.
			if e := os.Rename(filepath.Join(s.Dir, "next"), filepath.Join(s.Dir, "current")); e != nil {
				t.Fatal(e)
			}
			want = staged
			// A retry whose first folder sync fails returns an error and keeps both pairs.
			failing := s
			failing.syncFolder = func(string) error { return errors.New("sync failed") }
			if e := failing.Update(func(*LiveData) error { return nil }); e == nil {
				t.Fatal("a failed folder sync was ignored")
			}
			if len(segments(t, s.Dir)) != 4 {
				t.Fatalf("a failed sync removed a pair: %v", segments(t, s.Dir))
			}
		}
		if m := manifestOf(t, s); m != want {
			t.Fatalf("after=%v: reads %+v", after, m)
		}
		if after {
			readsPair(t, s.Dir, 99, "staged")
		} else {
			readsPair(t, s.Dir, 10, "goal one")
		}
		// The next write changes both parts.
		if e := s.Update(func(d *LiveData) error {
			d.Follow["t1"] = FollowPoint{Offset: 30}
			d.Compass[0].Text = "changed"
			return nil
		}); e != nil {
			t.Fatalf("after=%v: the next write failed: %v", after, e)
		}
		m := manifestOf(t, s)
		if got := segments(t, s.Dir); len(got) != 2 || !slices.Contains(got, m.state) || !slices.Contains(got, m.evidence) {
			t.Fatalf("after=%v: segments %v", after, got)
		}
		for _, f := range []string{"paused", "pause.lock", "timings", "events/e1", "turns/r1", "lock"} {
			if _, e := os.Stat(filepath.Join(s.Dir, f)); e != nil {
				t.Fatalf("after=%v: %s was removed", after, f)
			}
		}
	}
	// The writer syncs the folder after the switch and before it removes the old pair, and reports a failed
	// sync there.
	s := LiveStore{Dir: t.TempDir()}
	storeParts(t, s)
	old := manifestOf(t, s)
	calls := 0
	s.syncFolder = func(dir string) error {
		if calls++; calls == 2 {
			m := manifestOf(t, LiveStore{Dir: dir})
			if m.state == old.state || m.evidence == old.evidence || len(segments(t, dir)) != 4 {
				t.Errorf("at the second sync: manifest %+v, segments %v", m, segments(t, dir))
			}
			return errors.New("sync failed")
		}
		return syncDir(dir)
	}
	if e := s.Update(func(d *LiveData) error {
		d.Follow["t1"] = FollowPoint{Offset: 50}
		d.Compass[0].Text = "both parts"
		return nil
	}); e == nil || calls != 2 {
		t.Fatalf("the folder sync after the switch was skipped or ignored: %v, %d syncs", e, calls)
	}
	for _, name := range []string{old.state, old.evidence} {
		if _, e := os.Stat(filepath.Join(s.Dir, name)); e != nil {
			t.Fatalf("the failed sync removed %s", name)
		}
	}
	readsPair(t, s.Dir, 50, "both parts")
}

// AT6: the byte limit counts both parts.
func TestByteLimitCountsBothParts(t *testing.T) {
	t.Parallel()
	build := func(t *testing.T) (LiveStore, int64, int64) {
		s := LiveStore{Dir: t.TempDir()}
		storeParts(t, s)
		// A large evidence part, in raw vectors, and a smaller but sizable state part, so each part fits the cap
		// alone where the test needs it to.
		if e := s.Update(func(d *LiveData) error {
			for i := range 3000 {
				d.Counts[fmt.Sprintf("count-%d", i)] = i
			}
			big := make([][]float32, 10000)
			for i := range big {
				big[i] = []float32{float32(i%977) / 977, float32(i%13) / 13, 0.5}
			}
			d.Compass = append(d.Compass, Entry{Kind: KindMessage, Text: "big", Hash: "b", Vecs: big})
			return nil
		}); e != nil {
			t.Fatal(e)
		}
		m := manifestOf(t, s)
		st, _ := os.Stat(filepath.Join(s.Dir, m.state))
		ev, _ := os.Stat(filepath.Join(s.Dir, m.evidence))
		if st.Size() < 2*4096 || ev.Size() < 4*st.Size() {
			t.Fatalf("fixture parts are %d and %d bytes", st.Size(), ev.Size())
		}
		return s, st.Size(), ev.Size()
	}
	previous := func(t *testing.T, s LiveStore, want string) {
		t.Helper()
		if m, _ := s.readManifest(); m.state != want {
			t.Fatal("the failed write replaced the generation")
		}
		if _, e := (LiveStore{Dir: s.Dir}).Read(); e != nil {
			t.Fatal(e)
		}
	}
	t.Run("a state-only write near the cap", func(t *testing.T) {
		s, st, ev := build(t)
		s.Limit = 2*(st+ev+512) + 8192
		if e := s.Update(func(d *LiveData) error { d.Follow["t1"] = FollowPoint{Offset: 40}; return nil }); e != nil {
			t.Fatal(e)
		}
	})
	t.Run("parts that fit alone but not together", func(t *testing.T) {
		s, st, ev := build(t)
		before := manifestOf(t, s).state
		s.Limit = 2*(ev+st/2) + 8192
		if e := s.Update(func(d *LiveData) error { d.Compass[0].Text = "changed"; return nil }); e == nil {
			t.Fatal("the sum of the parts passed the cap")
		}
		previous(t, s, before)
		// Reused evidence counts too.
		if e := s.Update(func(d *LiveData) error { d.Follow["t1"] = FollowPoint{Offset: 41}; return nil }); e == nil {
			t.Fatal("a state-only write did not count the reused evidence")
		}
		previous(t, s, before)
	})
	t.Run("staged files and other files pass the limit", func(t *testing.T) {
		s, st, ev := build(t)
		before := manifestOf(t, s).state
		s.Limit = 2*(st+ev+512) + 8192
		if e := os.WriteFile(filepath.Join(s.Dir, "other"), make([]byte, int(st+ev)), 0o600); e != nil {
			t.Fatal(e)
		}
		if e := s.Update(func(d *LiveData) error { d.Compass[0].Text = "changed"; return nil }); e == nil {
			t.Fatal("the folder's files passed the limit")
		}
		if e := s.Pause("work", errors.New("full")); e != nil || s.Paused() == "" {
			t.Fatalf("no pause: %v", e)
		}
		previous(t, s, before)
	})
}
