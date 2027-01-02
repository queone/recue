package watch

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/queone/recue/internal/embed"
)

func TestTurnBranchPairing(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Minute)
	var rows []string
	var users []Entry
	add := func(kind, id, parent, text string) {
		stamp := at.Add(time.Duration(len(rows)) * time.Second)
		row := map[string]any{"type": kind, "uuid": id, "parentUuid": parent, "cwd": root, "sessionId": "s", "timestamp": stamp, "message": map[string]string{"role": kind, "content": text, "stop_reason": "end_turn"}}
		b, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, string(b))
		if kind == "user" {
			users = append(users, messageEntries(root, "s", text, "", stamp)...)
		}
	}
	add("user", "u", "", "choose")
	add("assistant", "a", "u", "keep the preview?")
	add("assistant", "fork", "u", "remove the preview?")
	add("user", "choice", "a", "yes")
	add("assistant", "done", "choice", "kept it")
	add("assistant", "relay", "done", NoteHeader(at)+"\nprivate citation")
	data := []byte(strings.Join(rows, "\n") + "\n")
	file := filepath.Join(root, "session.jsonl")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(data)
	agents, err := conversation(file, "claude", root, "s", NewScope(true), int64(len(data)), hex.EncodeToString(hash[:]), time.Time{}, users)
	if err != nil || len(agents) != 3 || users[1].Context != "keep the preview?" || agents[2].Context != "yes" {
		t.Fatalf("pairing: %v %#v %#v", err, users, agents)
	}
}

// A turn that no user words started never borrows an older reply with the same words, also at the same time.
func TestCompletedTurnIsItsOwn(t *testing.T) {
	t.Parallel()
	at := time.Now()
	sig := Signal{Client: "claude", At: at.Add(time.Second), Hook: Hook{ID: "s", Last: "Which one?"}}
	reply := func(context string, at time.Time) Entry {
		return Entry{Kind: KindAgent, Final: true, Session: "s", Time: at, Full: "Which one?", Context: context}
	}
	old, peer := reply("outline it", at), reply("", at)
	for name, entries := range map[string][]Entry{"old first": {old, peer}, "peer first": {peer, old}, "peer later": {old, reply("", at.Add(time.Millisecond))}} {
		if got := (LiveData{TrailEntries: entries}).CompletedTurn(sig); got != nil {
			t.Errorf("%s: %+v", name, *got)
		}
	}
	if got := (LiveData{TrailEntries: []Entry{peer, reply("again", at.Add(time.Millisecond))}}).CompletedTurn(sig); got == nil || got.Context != "again" {
		t.Error("the user's own turn gives nothing")
	}
}

// A session outside a work tree can write another work tree's AC. The AC belongs to that tree, and its writer
// keeps its own source.
func TestWriteIntoAnotherWorkTree(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(root, "child")
	if out, e := Git("init", "-q", child).CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	target := filepath.Join(child, probeAC)
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	scope := NewScope(true)
	data := func(path string, failed bool) string {
		return claudeRecord(root, "user", `"write the plan"`, "") + claudeRecord(root, "assistant", fmt.Sprintf(`[{"type":"tool_use","id":"w","name":"Write","input":{"file_path":%q,"content":"draft"}}]`, path), "") + claudeRecord(root, "user", fmt.Sprintf(`[{"type":"tool_result","tool_use_id":"w","is_error":%t}]`, failed), "")
	}
	link := filepath.Join(root, "child", "gavel/ac99-link.md")
	if err := os.Symlink(filepath.Join(t.TempDir(), "outside"), link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		fail bool
		want int
	}{{target, false, 1}, {target, true, 0}, {link, false, 0}, {filepath.Join(root, "other", probeAC), false, 0}} {
		got, err := replayTrail(strings.NewReader(data(tc.path, tc.fail)), root, "s", time.Time{}, scope)
		if err != nil || len(got) != tc.want {
			t.Fatalf("replay: %+v %v", got, err)
		}
		if len(got) > 0 && (got[0].Writer != root || got[0].Repo != child) {
			t.Fatal(got)
		}
	}
	// The same write crosses the boundary on a native successful patch receipt.
	path := filepath.Join("child", probeAC)
	command, _ := json.Marshal(map[string]string{"command": "*** Begin Patch\n*** Add File: " + path + "\n+draft\n*** End Patch"})
	output, _ := json.Marshal("Exit code: 0\nSuccess. Updated the following files:\nA " + path)
	d := freshLive()
	sig := Signal{Client: "codex", Writer: root, At: time.Now(), Hook: Hook{ID: "s", Turn: "1", Event: "PostToolUse", Cwd: root, Tool: "apply_patch", ToolID: "w", Input: command, Output: output}}
	if _, err := d.Observe(scope, sig); err != nil || len(d.Trail) != 1 || d.Trail[0].Repo != child || d.Trail[0].Writer != root {
		t.Fatal(d.Trail, err)
	}
}
func TestTurnSearch(t *testing.T) {
	t.Parallel()
	now := time.Now()
	entry := func(kind, repo, session, text string, vec []float32) Entry {
		return Entry{Kind: kind, ID: session + text, Hash: text, Repo: repo, Session: session, Idea: "IE1", Text: text, Time: now.Add(-time.Minute), Vecs: [][]float32{vec}}
	}
	a, b := "/work/a", "/work/b"
	exact := entry(KindAgent, a, "one", "AC7 keep preview", []float32{0, 1})
	wrong := entry(KindAgent, b, "two", "AC7 unrelated", []float32{1, 0})
	shared := entry(KindAgent, a, "three", "see docs/guide.md", []float32{0, 1})
	semantic := entry(KindAgent, a, "four", "retain the records", []float32{1, 0})
	future := exact
	future.Time = now
	future.Session = "later"
	own := exact
	own.Session = "current"
	idea := entry(KindIdea, a, "", "- IE1: keep the preview", []float32{1, 0})
	old := idea
	old.Hash = "old"
	old.Time = old.Time.Add(-time.Hour)
	direction := entry(KindMessage, a, "choice", "keep previews", []float32{1, 0})
	scope := NewScope(true)
	d := LiveData{Info: embed.Info{Model: "test"}, Sources: []string{a, b}, TrailEntries: []Entry{wrong, semantic, future, own, shared, exact, old, idea}, Compass: []Entry{direction}}
	turn := Version{Repo: b, Session: "current", Time: now, Text: "a AC7 and a/docs/guide.md. " + strings.Repeat("Separate work. ", 200)}
	got, _, err := d.TurnMatches(turn, nil, scope, new(countingEmbed))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) < 3 || !(got[0].Entry.ID == exact.ID || got[1].Entry.ID == exact.ID) || !(got[0].Entry.ID == shared.ID || got[1].Entry.ID == shared.ID) {
		t.Fatalf("qualified ranking: %v", got)
	}
	for _, g := range got {
		if g.Entry.Session == "current" || g.Entry.Session == "later" || g.Entry.Kind == KindMessage || g.Entry.Hash == "old" {
			t.Fatal(g.Entry)
		}
	}
	d.TrailEntries = []Entry{old, idea, semantic}
	got, _, err = d.TurnMatches(turn, &turn, scope, new(countingEmbed))
	for _, want := range []string{direction.ID, idea.ID, semantic.ID} {
		if err != nil || !slices.ContainsFunc(got, func(s Scored) bool { return s.Entry.ID == want }) {
			t.Fatalf("missing %s: %v", want, err)
		}
	}
}

func TestReplayCodexPatchIntoAnotherWorkTree(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(root, "child")
	if out, e := Git("init", "-q", child).CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	if err = os.MkdirAll(filepath.Join(child, "gavel"), 0700); err != nil {
		t.Fatal(err)
	}
	input := fmt.Sprintf(`{"type":"session_meta","payload":{"cwd":%q,"id":"writer","source":"cli","originator":"codex-tui"}}
{"type":"turn_context","payload":{"turn_id":"one","cwd":%q}}
{"type":"event_msg","timestamp":"2026-01-01T00:00:00Z","payload":{"type":"patch_apply_end","call_id":"w","turn_id":"one","success":true,"changes":{"child/gavel/ac1-example.md":{"type":"add","content":"first\n"}}}}
{"type":"event_msg","timestamp":"2026-01-01T00:01:00Z","payload":{"type":"patch_apply_end","call_id":"fail","turn_id":"one","success":false,"changes":{"child/gavel/ac1-example.md":{"type":"add","content":"never"}}}}
`, root, root)
	versions, err := replayTrail(strings.NewReader(input), root, "writer", time.Time{}, NewScope(true))
	if err != nil || len(versions) != 1 || versions[0].Writer != root || versions[0].Repo != child || versions[0].Text != "first\n" {
		t.Fatal(versions, err)
	}
}

func TestChoiceOnlyInVisibleReply(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"Should I keep the preview?", "**Keep the preview?**\nI recommend keeping it.", "Awaiting Implement.", "Awaiting Package or rel."} {
		if !AsksForChoice(s) {
			t.Errorf("missed choice in %q", s)
		}
	}
	for _, s := range []string{"done", "> Keep the preview?\nDone.", "```sh\nAwaiting Implement.\n```", "~~~\nWhich one?\n~~~", "I checked example.md?view=raw."} {
		if AsksForChoice(s) {
			t.Errorf("unexpected choice in %q", s)
		}
	}
}
func TestExactMatchSlotsAndPaths(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "a", "docs", "setup"), 0700); err != nil {
		t.Fatal(err)
	}
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	before := time.Now()
	scope := NewScope(true)
	d := LiveData{Info: embed.Info{Model: "test"}, Sources: []string{a, b}}
	add := func(repo, sid, text string, vec []float32, seconds int) {
		d.TrailEntries = append(d.TrailEntries, Entry{Kind: KindAgent, ID: sid, Session: sid, Repo: repo, Text: text, Hash: text, Time: before.Add(time.Duration(seconds) * time.Second), Vecs: [][]float32{vec}})
	}
	add(a, "latest", "docs/setup", []float32{0, 1}, -1)
	add(a, "strongest", "AC7", []float32{1, 0}, -2)
	add(a, "third", "docs/spec.md", []float32{1, 0}, -3)
	add(a, "noise", "yes/no", []float32{-1, 0}, -1)
	for _, sid := range []string{"semantic1", "semantic2", "semantic3"} {
		add(b, sid, "keep preview", []float32{1, 0}, -1)
	}
	got, _, err := d.TurnMatches(Version{Session: "current", Repo: a, Time: before, Text: "AC7 docs/setup docs/spec.md yes/no"}, nil, scope, new(countingEmbed))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, sc := range got {
		ids = append(ids, sc.Entry.ID)
	}
	if !slices.Equal(ids, []string{"latest", "strongest", "semantic1", "semantic2", "semantic3"}) {
		t.Fatal(ids)
	}
}

// A user message or a reply that repeats a note is no evidence. Talk about the marker's words is.
func TestNoteIsNoEvidence(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 31, 18, 34, 52, 0, time.Local)
	for text, kept := range map[string]int{
		NoteHeader(at) + "\nShould the manifest stay?":                    0,
		"> `" + NoteHeader(at) + "`\n> Should the manifest stay?":         0,
		"[2026-12-31 18:34:52 recue private-origin] Should it stay?":      0,
		"[recue private-origin] Before acting on the user's choice, show": 0,
		"Should the manifest stay?":                                       1,
		"Why does recue private-origin open each note in the manifest?":   1,
		"2026-12-31 18:34:52 recue private-original is another name":      1,
		"2026-12-31 18:34:52 recue private-origin\u00e9 is another name":  1,
	} {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		read := func(rows ...string) (string, []byte) {
			var b []byte
			for i, words := range rows {
				kind := []string{"user", "assistant"}[i%2]
				row, err := json.Marshal(map[string]any{"type": kind, "uuid": fmt.Sprint("r", i), "parentUuid": fmt.Sprint("r", i-1), "cwd": root, "sessionId": "s", "timestamp": at,
					"message": map[string]string{"role": kind, "content": words, "stop_reason": "end_turn"}})
				if err != nil {
					t.Fatal(err)
				}
				b = append(append(b, row...), '\n')
			}
			file := filepath.Join(root, fmt.Sprint(len(rows), ".jsonl"))
			if err := os.WriteFile(file, b, 0o600); err != nil {
				t.Fatal(err)
			}
			return file, b
		}
		scope := NewScope(true)
		file, _ := read(text)
		var cursor goalCursor
		if _, _, goals, err := readGoals(file, "claude", root, "s", 0, "", time.Time{}, 99, &cursor, scope); err != nil || len(goals) != kept {
			t.Errorf("user message %q: %d entries, want %d, %v", text, len(goals), kept, err)
		}
		file, b := read("look at it", text)
		hash := sha256.Sum256(b)
		if agents, err := conversation(file, "claude", root, "s", scope, int64(len(b)), hex.EncodeToString(hash[:]), time.Time{}, nil); err != nil || len(agents) != kept {
			t.Errorf("reply %q: %d entries, want %d, %v", text, len(agents), kept, err)
		}
	}
}

// AT2, AT4, AT6: the search leaves out each goal given to the turn's session, by its origin and wording.
func TestGivenGoalsLeftOut(t *testing.T) {
	t.Parallel()
	now := time.Now()
	a, b := "/work/a", "/work/b"
	scope := NewScope(true)
	turn := Version{Repo: a, Session: "current", Time: now, Text: "which way now"}
	agent := func(sid string, x float32) Entry {
		return Entry{Kind: KindAgent, ID: sid, Session: sid, Repo: b, Text: "words of " + sid, Hash: "h-" + sid, Time: now.Add(-time.Minute), Vecs: [][]float32{{x, 1 - x}}}
	}
	give := func(d *LiveData, session, status string, e Entry) {
		d.Notices["W-"+session+e.ID+status] = Notice{ID: "W-" + e.ID, Session: session, AC: "/work/a/gavel/ac1-x.md", TurnStatus: status, Origin: e.Goal(), Wording: e.Hash}
	}
	ids := func(got []Scored) []string {
		var out []string
		for _, s := range got {
			out = append(out, s.Entry.ID)
		}
		return out
	}
	// AT4: the best of six goals was given, so the sixth takes its place.
	d := LiveData{Info: embed.Info{Model: "test"}, Sources: []string{a, b}, Notices: map[string]Notice{}}
	for i, sid := range []string{"s1", "s2", "s3", "s4", "s5", "s6"} {
		d.TrailEntries = append(d.TrailEntries, agent(sid, 1-float32(i)*0.1))
	}
	give(&d, "current", "delivered", d.TrailEntries[0])
	got, left, err := d.TurnMatches(turn, nil, scope, new(countingEmbed))
	if err != nil || !left || !slices.Equal(ids(got), []string{"s2", "s3", "s4", "s5", "s6"}) {
		t.Fatalf("backfill: %v %v %v", ids(got), left, err)
	}
	if input := string(JudgeInput(turn, got)); !strings.Contains(input, "words of s6") || strings.Contains(input, "words of s1") {
		t.Fatalf("judge input:\n%s", input)
	}
	// Given to another session only, the goal stays in.
	d.Notices = map[string]Notice{}
	give(&d, "other", "delivered", d.TrailEntries[0])
	if got, left, _ := d.TurnMatches(turn, nil, scope, new(countingEmbed)); left || ids(got)[0] != "s1" {
		t.Fatalf("other session: %v %v", ids(got), left)
	}
	// AT2: a note that was sent, or may have been, blocks the goal; a ready, late or closed one does not.
	one := agent("s1", 1)
	for status, blocks := range map[string]bool{"ready": false, "sending": true, "delivered": true, "unconfirmed": true, "late": false, "closed": false} {
		d := LiveData{Info: embed.Info{Model: "test"}, Sources: []string{a, b}, TrailEntries: []Entry{one}, Notices: map[string]Notice{}}
		give(&d, "current", status, one)
		got, left, err := d.TurnMatches(turn, nil, scope, new(countingEmbed))
		if err != nil || left != blocks || (len(got) == 0) != blocks {
			t.Errorf("%s: %v %v %v", status, ids(got), left, err)
		}
	}
	// AT6: the same wording stays out for a turn with another plan; a changed wording of an idea comes back.
	d = LiveData{Info: embed.Info{Model: "test"}, Sources: []string{a, b}, TrailEntries: []Entry{one}, Notices: map[string]Notice{}}
	give(&d, "current", "delivered", one)
	plan := Version{AC: "/work/a/gavel/ac2-y.md", Repo: a, Session: "current", Time: now, Text: "another plan"}
	if got, left, _ := d.TurnMatches(turn, &plan, scope, new(countingEmbed)); !left || len(got) != 0 {
		t.Fatalf("another plan: %v %v", ids(got), left)
	}
	idea := Entry{Kind: KindIdea, ID: "idea-old", Repo: b, Idea: "IE1", Text: "- IE1: keep it", Hash: "old", Time: now.Add(-time.Hour), Vecs: [][]float32{{1, 0}}}
	changed := idea
	changed.ID, changed.Text, changed.Hash, changed.Time = "idea-new", "- IE1: keep it all", "new", now.Add(-time.Minute)
	d = LiveData{Info: embed.Info{Model: "test"}, Sources: []string{a, b}, TrailEntries: []Entry{idea, changed}, Notices: map[string]Notice{}}
	give(&d, "current", "delivered", idea)
	if got, _, _ := d.TurnMatches(turn, nil, scope, new(countingEmbed)); !slices.Equal(ids(got), []string{"idea-new"}) {
		t.Fatalf("changed wording: %v", ids(got))
	}
	give(&d, "current", "delivered", changed)
	if got, left, _ := d.TurnMatches(turn, nil, scope, new(countingEmbed)); !left || len(got) != 0 {
		t.Fatalf("given wording: %v %v", ids(got), left)
	}
}

// AT1, AT2, AT3: the records of one Claude reply, which share a message ID, are read together: when one shows a
// note's header, none is evidence or context, in either order. Records of two replies stay apart.
func TestSplitNoteReply(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Minute)
	body := "Is the manifest still required?"
	type row struct{ kind, id, parent, msg, text string }
	read := func(rows []row, users []Entry) ([]Entry, []Entry) {
		t.Helper()
		var lines []string
		for i, r := range rows {
			stamp := at.Add(time.Duration(i) * time.Second)
			m := map[string]any{"type": r.kind, "uuid": r.id, "parentUuid": r.parent, "cwd": root, "sessionId": "s", "timestamp": stamp, "message": map[string]string{"role": r.kind, "content": r.text, "id": r.msg}}
			b, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			lines = append(lines, string(b))
		}
		data := []byte(strings.Join(lines, "\n") + "\n")
		file := filepath.Join(root, "session.jsonl")
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
		if users == nil {
			for i, r := range rows {
				if r.kind == "user" {
					users = append(users, messageEntries(root, "s", r.text, "", at.Add(time.Duration(i)*time.Second))...)
				}
			}
		}
		hash := sha256.Sum256(data)
		agents, err := conversation(file, "claude", root, "s", NewScope(true), int64(len(data)), hex.EncodeToString(hash[:]), time.Time{}, users)
		if err != nil {
			t.Fatal(err)
		}
		return agents, users
	}
	holds := func(entries []Entry, text string, context bool) bool {
		return slices.ContainsFunc(entries, func(e Entry) bool {
			return strings.Contains(e.Text, text) || context && strings.Contains(e.Context, text)
		})
	}
	header := NoteHeader(at) + "\nThe note from recue:"
	// AT1: the header's record first.
	agents, users := read([]row{
		{"user", "u1", "", "", "choose"},
		{"assistant", "a1", "u1", "m1", header},
		{"assistant", "a2", "a1", "m1", body},
		{"user", "u2", "a2", "", "yes"},
	}, nil)
	if holds(agents, body, false) || holds(users, body, true) {
		t.Fatalf("header first: %#v %#v", agents, users)
	}
	// AT2: the question's record is evidence and context until the header's record comes.
	rows := []row{
		{"user", "u1", "", "", "choose"},
		{"assistant", "a2", "u1", "m1", body},
		{"user", "u2", "a2", "", "yes"},
	}
	agents, users = read(rows, nil)
	if !holds(agents, body, false) || !holds(users, body, true) {
		t.Fatalf("before the header: %#v %#v", agents, users)
	}
	agents, users = read(append(rows, row{"assistant", "a1", "u2", "m1", header}), users)
	if holds(agents, body, false) || holds(users, body, true) {
		t.Fatalf("after the header: %#v %#v", agents, users)
	}
	// AT3: two replies stay apart; the question stays evidence and the header stays out.
	agents, _ = read([]row{
		{"user", "u1", "", "", "choose"},
		{"assistant", "a1", "u1", "m1", header},
		{"assistant", "a2", "a1", "m2", body},
	}, nil)
	if !holds(agents, body, false) || holds(agents, "recue private-origin", false) {
		t.Fatalf("two replies: %#v", agents)
	}
}
