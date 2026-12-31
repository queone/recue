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
			users = append(users, messageEntries(".", "s", text, "", stamp)...)
		}
	}
	add("user", "u", "", "choose")
	add("assistant", "a", "u", "keep the preview?")
	add("assistant", "fork", "u", "remove the preview?")
	add("user", "choice", "a", "yes")
	add("assistant", "done", "choice", "kept it")
	add("assistant", "relay", "done", PrivateOrigin+" private citation")
	data := []byte(strings.Join(rows, "\n") + "\n")
	file := filepath.Join(root, "session.jsonl")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(data)
	agents, err := conversation(file, "claude", ".", "s", root, Scope{Sources: []string{"."}}, int64(len(data)), hex.EncodeToString(hash[:]), time.Time{}, users)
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

func TestRootPlanOwner(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "child", probeAC)
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	scope := Scope{Sources: []string{".", "child"}}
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
		got, err := replayTrail(strings.NewReader(data(tc.path, tc.fail)), root, ".", "s", time.Time{}, scope)
		if err != nil || len(got) != tc.want {
			t.Fatalf("replay: %+v %v", got, err)
		}
		if len(got) > 0 && (got[0].Writer != "." || got[0].Repo != "child") {
			t.Fatal(got)
		}
	}
	// The same write crosses the boundary on a native successful patch receipt.
	path := filepath.Join("child", probeAC)
	command, _ := json.Marshal(map[string]string{"command": "*** Begin Patch\n*** Add File: " + path + "\n+draft\n*** End Patch"})
	output, _ := json.Marshal("Exit code: 0\nSuccess. Updated the following files:\nA " + path)
	d := freshLive()
	sig := Signal{Client: "codex", Writer: ".", At: time.Now(), Hook: Hook{ID: "s", Turn: "1", Event: "PostToolUse", Cwd: root, Tool: "apply_patch", ToolID: "w", Input: command, Output: output}}
	if _, err := d.Observe(root, scope, sig); err != nil || len(d.Trail) != 1 || d.Trail[0].Repo != "child" || d.Trail[0].Writer != "." {
		t.Fatal(d.Trail, err)
	}
}
func TestTurnSearch(t *testing.T) {
	t.Parallel()
	now := time.Now()
	entry := func(kind, repo, session, text string, vec []float32) Entry {
		return Entry{Kind: kind, ID: session + text, Hash: text, Repo: repo, Session: session, Idea: "IE1", Text: text, Time: now.Add(-time.Minute), Vecs: [][]float32{vec}}
	}
	exact := entry(KindAgent, "a", "one", "AC7 keep preview", []float32{0, 1})
	wrong := entry(KindAgent, "b", "two", "AC7 unrelated", []float32{1, 0})
	shared := entry(KindAgent, "a", "three", "see docs/guide.md", []float32{0, 1})
	semantic := entry(KindAgent, "a", "four", "retain the records", []float32{1, 0})
	future := exact
	future.Time = now
	future.Session = "later"
	own := exact
	own.Session = "current"
	idea := entry(KindIdea, "a", "", "- IE1: keep the preview", []float32{1, 0})
	old := idea
	old.Hash = "old"
	old.Time = old.Time.Add(-time.Hour)
	direction := entry(KindMessage, "a", "choice", "keep previews", []float32{1, 0})
	scope := Scope{Sources: []string{"a", "b"}}
	d := LiveData{Info: embed.Info{Model: "test"}, Sources: scope.Sources, TrailEntries: []Entry{wrong, semantic, future, own, shared, exact, old, idea}, Compass: []Entry{direction}}
	turn := Version{Repo: "b", Session: "current", Time: now, Text: "a AC7 and a/docs/guide.md. " + strings.Repeat("Separate work. ", 200)}
	got, err := d.TurnMatches(t.TempDir(), turn, nil, scope, new(countingEmbed))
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
	got, err = d.TurnMatches(t.TempDir(), turn, &turn, scope, new(countingEmbed))
	for _, want := range []string{direction.ID, idea.ID, semantic.ID} {
		if err != nil || !slices.ContainsFunc(got, func(s Scored) bool { return s.Entry.ID == want }) {
			t.Fatalf("missing %s: %v", want, err)
		}
	}
}

func TestPilotResetGuard(t *testing.T) {
	t.Parallel()
	d := freshLive()
	d.Stops["kept"] = LiveStop{}
	if d.StartPilot() == nil || len(d.Stops) != 1 {
		t.Fatal("reset discarded a decision")
	}
	delete(d.Stops, "kept")
	d.Trail = []Version{{AC: "old"}}
	if err := d.StartPilot(); err != nil || !d.Paired || len(d.Trail) != 0 {
		t.Fatal("empty pilot reset", err)
	}
	d.Stops["new"] = LiveStop{}
	if err := d.StartPilot(); err != nil || len(d.Stops) != 1 {
		t.Fatal("second reset", err)
	}
}

func TestReplayCodexPatchFromRoot(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(root, "child", "gavel"), 0700); err != nil {
		t.Fatal(err)
	}
	input := fmt.Sprintf(`{"type":"session_meta","payload":{"cwd":%q,"id":"writer","source":"cli","originator":"codex-tui"}}
{"type":"turn_context","payload":{"turn_id":"one","cwd":%q}}
{"type":"event_msg","timestamp":"2026-01-01T00:00:00Z","payload":{"type":"patch_apply_end","call_id":"w","turn_id":"one","success":true,"changes":{"child/gavel/ac1-example.md":{"type":"add","content":"first\n"}}}}
{"type":"event_msg","timestamp":"2026-01-01T00:01:00Z","payload":{"type":"patch_apply_end","call_id":"fail","turn_id":"one","success":false,"changes":{"child/gavel/ac1-example.md":{"type":"add","content":"never"}}}}
`, root, root)
	versions, err := replayTrail(strings.NewReader(input), root, ".", "writer", time.Time{}, Scope{Sources: []string{".", "child"}})
	if err != nil || len(versions) != 1 || versions[0].Writer != "." || versions[0].Repo != "child" || versions[0].Text != "first\n" {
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
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "docs", "setup"), 0700); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	scope := Scope{Sources: []string{"a", "b"}}
	d := LiveData{Info: embed.Info{Model: "test"}, Sources: scope.Sources}
	add := func(repo, sid, text string, vec []float32, seconds int) {
		d.TrailEntries = append(d.TrailEntries, Entry{Kind: KindAgent, ID: sid, Session: sid, Repo: repo, Text: text, Hash: text, Time: before.Add(time.Duration(seconds) * time.Second), Vecs: [][]float32{vec}})
	}
	add("a", "latest", "docs/setup", []float32{0, 1}, -1)
	add("a", "strongest", "AC7", []float32{1, 0}, -2)
	add("a", "third", "docs/spec.md", []float32{1, 0}, -3)
	add("a", "noise", "yes/no", []float32{-1, 0}, -1)
	for _, sid := range []string{"semantic1", "semantic2", "semantic3"} {
		add("b", sid, "keep preview", []float32{1, 0}, -1)
	}
	got, err := d.TurnMatches(root, Version{Session: "current", Repo: "a", Time: before, Text: "AC7 docs/setup docs/spec.md yes/no"}, nil, scope, new(countingEmbed))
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
