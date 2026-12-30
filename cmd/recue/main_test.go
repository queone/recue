package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/queone/recue/internal/embed"
	"github.com/queone/recue/internal/notes"
)

// TestMain runs this test binary as a fake claude when started as claude, and as recue when RECUE_TEST_ROLE
// is recue.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "claude" {
		os.Exit(fakeClaude())
	}
	if filepath.Base(os.Args[0]) == "embed" {
		os.Exit(fakeEmbed())
	}
	if os.Getenv("RECUE_TEST_ROLE") == "recue" {
		// Only this test binary reads RECUE_TEST_PINS; the shipped recue always uses its release pins.
		if p := os.Getenv("RECUE_TEST_PINS"); p != "" {
			embed.UseTestPins(p)
		}
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// fakeRecord is what the fake claude saw.
type fakeRecord struct {
	Args  []string `json:"args"`
	Dir   string   `json:"dir"`
	Files []string `json:"files"`
	Env   []string `json:"env"`
	Input string   `json:"input"`
}

// idRef is a fact reference in a fake answer: {{id:TEXT}} becomes the ID of the first fact whose source
// line holds TEXT.
var idRef = regexp.MustCompile(`\{\{id:([^}]*)\}\}`)

// fakeClaude records its call in $RECUE_FAKE_LOG and answers as $RECUE_FAKE_MODE says.
func fakeClaude() int {
	dir, _ := os.Getwd()
	entries, _ := os.ReadDir(dir)
	var files []string
	for _, e := range entries {
		files = append(files, e.Name())
	}
	input := readAll(os.Stdin)
	rec, _ := json.Marshal(fakeRecord{Args: os.Args[1:], Dir: dir, Files: files, Env: os.Environ(), Input: input})
	log := os.Getenv("RECUE_FAKE_LOG")
	recordPath := filepath.Join(log, fmt.Sprintf("call-%d.json", time.Now().UnixNano()))
	if err := os.WriteFile(recordPath+".pending", rec, 0600); err != nil {
		return 1
	}
	if err := os.Rename(recordPath+".pending", recordPath); err != nil {
		return 1
	}
	// RECUE_FAKE_WRITE=PATH=TEXT writes TEXT to PATH during the call, as a user editing a file meanwhile.
	if pw := os.Getenv("RECUE_FAKE_WRITE"); pw != "" {
		p, text, _ := strings.Cut(pw, "=")
		os.WriteFile(p, []byte(text), 0o600)
	}
	if os.Getenv("RECUE_FAKE_WAIT_GATE") == "1" {
		until := time.Now().Add(8 * time.Second)
		for time.Now().Before(until) {
			if _, err := os.Stat(filepath.Join(log, "judge-go")); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	cost := os.Getenv("RECUE_FAKE_COST")
	if cost == "" {
		cost = "0.25"
	}
	switch os.Getenv("RECUE_FAKE_MODE") {
	case "exit":
		fmt.Fprintln(os.Stderr, "broke")
		return 4
	case "text":
		fmt.Println("hello")
		return 0
	case "error":
		fmt.Printf(`{"type":"result","subtype":"error_max_budget_usd","is_error":true,"total_cost_usd":%s}`+"\n", cost)
		return 1
	case "stall":
		child := exec.Command("sleep", "300")
		child.Start()
		os.WriteFile(filepath.Join(log, "stall.pids"), fmt.Appendf(nil, "%d %d", os.Getpid(), child.Process.Pid), 0o600)
		time.Sleep(300 * time.Second)
		return 0
	}
	answer := os.Getenv("RECUE_FAKE_ANSWER")
	// RECUE_FAKE_ANSWER_IF limits the answer to inputs that hold its text.
	if needle := os.Getenv("RECUE_FAKE_ANSWER_IF"); needle != "" && !strings.Contains(input, needle) {
		answer = ""
	}
	if answer == "" {
		answer = `{"notes":[]}`
		// The backtest's judge answers in its own schema.
		if slices.ContainsFunc(os.Args, func(a string) bool { return strings.Contains(a, `"finding"`) }) {
			answer = `{"finding":null}`
		}
	}
	answer = idRef.ReplaceAllStringFunc(answer, func(m string) string {
		want := idRef.FindStringSubmatch(m)[1]
		for line := range strings.SplitSeq(input, "\n") {
			if strings.HasPrefix(line, "[F") && strings.Contains(line, want) {
				return line[1:strings.Index(line, "]")]
			}
		}
		return "F-missing"
	})
	out := `{"type":"result","subtype":"success","is_error":false,"session_id":"fake-session",` +
		`"total_cost_usd":` + cost + `,"modelUsage":{"claude-opus-5-5":{}},"result":"",`
	if os.Getenv("RECUE_FAKE_MODE") == "prose" {
		fmt.Println(out + `"structured_output":null}`)
		return 0
	}
	fmt.Println(out + `"structured_output":` + answer + `}`)
	return 0
}

func readAll(f *os.File) string {
	var b strings.Builder
	buf := make([]byte, 32<<10)
	for {
		n, err := f.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return b.String()
		}
	}
}

// world is one isolated setup: a root of test repositories, a state folder, and the fake claude on PATH.
type world struct {
	t       *testing.T
	base    string
	root    string
	state   string
	fakeLog string
	env     []string
}

// supervisorVars is the documented set of session variables (arch.md Behavior), written out here apart from
// the production list.
var supervisorVars = []string{"CLAUDECODE", "CLAUDE_PID", "CLAUDE_EFFORT", "CLAUDE_CODE_SESSION_ID",
	"CLAUDE_CODE_CHILD_SESSION", "CLAUDE_CODE_CHILD_NOTES_DIR", "CLAUDE_CODE_MESSAGING_SOCKET",
	"CLAUDE_CODE_MESSAGING_TOKEN", "CLAUDE_CODE_BRIDGE_SESSION_ID", "CLAUDE_CODE_SESSION_ATTENDED",
	"CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_EXECPATH", "CLAUDE_CODE_STARTER_READS_FOLDER_SETTINGS", "CODEX_CI",
	"CODEX_PERMISSION_PROFILE", "CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED", "CODEX_SESSION_ID",
	"CODEX_THREAD_ID", "CODEX_TOOL_CALL_ID", "CODEX_VERSION", "CODEX_APPLY_PATCH_PRESERVE_LINE_ENDINGS"}

func newWorld(t *testing.T) *world {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	w := &world{t: t, base: base, root: filepath.Join(base, "root"), state: filepath.Join(base, "state"),
		fakeLog: filepath.Join(base, "fakelog")}
	// A space in claude's path must not hide a stalled call from the stale-lock check.
	bin := filepath.Join(base, "fake bin")
	for _, d := range []string{w.root, w.fakeLog, bin} {
		must(t, os.MkdirAll(d, 0o755))
	}
	exe, err := os.Executable()
	must(t, err)
	must(t, os.Symlink(exe, filepath.Join(bin, "claude")))
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(supervisorVars, k) && !strings.HasPrefix(k, "RECUE_") && !strings.HasPrefix(k, "GIT_") &&
			k != "PATH" {
			w.env = append(w.env, kv)
		}
	}
	w.env = append(w.env, "PATH="+bin+":"+os.Getenv("PATH"), "RECUE_ROOT="+w.root, "RECUE_STATE="+w.state,
		"RECUE_FAKE_LOG="+w.fakeLog, "NO_COLOR=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@example.invalid")
	buildRoot(t, w, w.root)
	t.Cleanup(func() {
		// Leave no stalled fake behind, and make the state folder removable again.
		if b, err := os.ReadFile(filepath.Join(w.fakeLog, "stall.pids")); err == nil {
			for f := range strings.FieldsSeq(string(b)) {
				if pid, err := strconv.Atoi(f); err == nil {
					syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
		filepath.WalkDir(w.state, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				os.Chmod(p, 0o700)
			}
			return nil
		})
	})
	return w
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, p, s string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte(s), 0o644))
}

// git runs git in dir with w's environment.
func (w *world) git(dir string, args ...string) string {
	w.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = w.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		w.t.Fatalf("git %v: %v %s", args, err, out)
	}
	return string(out)
}

func (w *world) commit(dir, msg string) {
	w.git(dir, "add", "-A")
	w.git(dir, "commit", "-q", "-m", msg)
}

// buildRoot makes the test repositories under root: gavel with three releases and a tag on a side branch,
// the adopters alpha and beta, the non-adopter gamma, the child delta, and loose, which is no repository.
func buildRoot(t *testing.T, w *world, root string) {
	g := filepath.Join(root, "gavel")
	w.git(root, "init", "-q", "-b", "main", g)
	write(t, filepath.Join(g, "CHANGELOG.md"), "| Version | Summary |\n|---|---|\n| 1.3.0 | first |\n")
	write(t, filepath.Join(g, "history.md"), "# gavel History\n\n## v1.3.0\n\nDecisions:\n- OLD-DECISION\n")
	w.commit(g, "first release")
	w.git(g, "tag", "v1.3.0")
	w.git(g, "checkout", "-q", "-b", "side")
	write(t, filepath.Join(g, "side.txt"), "side\n")
	w.commit(g, "SIDE-COMMIT")
	w.git(g, "tag", "v1.3.5")
	w.git(g, "checkout", "-q", "main")
	write(t, filepath.Join(g, "CHANGELOG.md"), "| Version | Summary |\n|---|---|\n| 1.4.0 | Check size limit |\n"+
		"| 1.3.0 | first |\n")
	write(t, filepath.Join(g, "history.md"), "# gavel History\n\n## v1.4.0\n\nDecisions:\n"+
		"- The build refuses a check.sh over 40 code lines.\n  It counts no comment.\n\nRisks:\n"+
		"- A long script fails its first build.\n\n## v1.3.0\n\nDecisions:\n- OLD-DECISION\n")
	write(t, filepath.Join(g, "check.go"), "package gavel\n")
	w.commit(g, "Limit check.sh size")
	w.git(g, "tag", "v1.4.0")
	write(t, filepath.Join(g, "CHANGELOG.md"), "| Version | Summary |\n|---|---|\n| 1.5.0 | Later |\n"+
		"| 1.4.0 | Check size limit |\n| 1.3.0 | first |\n")
	w.commit(g, "Later release")
	w.git(g, "tag", "v1.5.0")

	a := filepath.Join(root, "alpha")
	w.git(root, "init", "-q", a)
	write(t, filepath.Join(a, "AGENTS.md"), "# AGENTS.md\n\n`gavel` v1.3.0 owns the text above\n")
	write(t, filepath.Join(a, "build.sh"), "#!/bin/sh\n_build_pin=v1.3.0\n")
	write(t, filepath.Join(a, "go.mod"), "module alpha\n")
	write(t, filepath.Join(a, "gavel", "check.sh"), "#!/bin/sh\n")
	write(t, filepath.Join(a, "gavel", "ac3-grow-check.md"), "# AC3 Grow check.sh to 60 code lines\n\n"+
		"## Status\n\n`PENDING` - waiting\n")
	write(t, filepath.Join(a, "plan.md"), "# Plan\n\n### Deferred\n\n- IE1: DEFERRED-MARK\n\n### Open\n\n"+
		"- IE2: ALPHA-IDEA\n  more text\n")
	write(t, filepath.Join(a, "secret.txt"), "OTHER-MARK\n")
	w.commit(a, "alpha")
	// The latest tag is the highest version reachable from HEAD: not the nearer v0.1.0, nor v2.0.0 on a side
	// branch.
	w.git(a, "tag", "v0.9.0")
	w.git(a, "checkout", "-q", "-b", "side")
	w.git(a, "commit", "-q", "--allow-empty", "-m", "side")
	w.git(a, "tag", "v2.0.0")
	w.git(a, "checkout", "-q", "-")
	w.git(a, "commit", "-q", "--allow-empty", "-m", "next")
	w.git(a, "tag", "v0.1.0")

	b := filepath.Join(root, "beta")
	w.git(root, "init", "-q", b)
	write(t, filepath.Join(b, "AGENTS.md"), "`gavel` v1.2.0 owns the text above\n")
	outside := filepath.Join(filepath.Dir(root), "outside-plan.md")
	write(t, outside, "### Open\n\n- IE1: OUTSIDE-MARK\n")
	must(t, os.Symlink(outside, filepath.Join(b, "plan.md")))
	w.commit(b, "beta")

	c := filepath.Join(root, "gamma")
	w.git(root, "init", "-q", c)
	write(t, filepath.Join(c, "AGENTS.md"), "No gavel line here.\n")
	write(t, filepath.Join(c, "plan.md"), "### Open\n\n- GAMMA-MARK\n")
	w.commit(c, "gamma")

	d := filepath.Join(root, "delta")
	w.git(root, "init", "-q", d)
	write(t, filepath.Join(d, "AGENTS.md"), "This repository is a gavel child repository. DELTA-MARK\n")
	write(t, filepath.Join(d, "build.sh"), "_build_pin=v1.3.0\n")
	w.commit(d, "delta")

	write(t, filepath.Join(root, "loose", "AGENTS.md"), "`gavel` v1.3.0 owns LOOSE-MARK\n")
	// broken has a .git entry but is no work tree.
	write(t, filepath.Join(root, "broken", ".git"), "")
	write(t, filepath.Join(root, "broken", "AGENTS.md"), "`gavel` v1.3.0 owns BROKEN-MARK\n")
}

// recueIn runs this binary as recue in dir, with extra variables, and returns stdout, stderr and the exit code.
func (w *world) recueIn(dir string, extra []string, args ...string) (string, string, int) {
	w.t.Helper()
	exe, err := os.Executable()
	must(w.t, err)
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	cmd.Env = append(append(append([]string{}, w.env...), extra...), "RECUE_TEST_ROLE=recue")
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		w.t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

// ok runs recue in the root and fails the test unless it exits 0.
func (w *world) ok(extra []string, args ...string) string {
	w.t.Helper()
	out, errs, code := w.recueIn(w.root, extra, args...)
	if code != 0 {
		w.t.Fatalf("recue %v: exit %d\nstdout: %s\nstderr: %s", args, code, out, errs)
	}
	return out
}

// calls returns the fake's records, oldest first.
func (w *world) calls() []fakeRecord {
	files, _ := filepath.Glob(filepath.Join(w.fakeLog, "call-*.json"))
	sort.Strings(files)
	var out []fakeRecord
	for _, f := range files {
		var r fakeRecord
		b, _ := os.ReadFile(f)
		must(w.t, json.Unmarshal(b, &r))
		out = append(out, r)
	}
	return out
}

// lastInput returns the last call's input.
func (w *world) lastInput() string {
	c := w.calls()
	if len(c) == 0 {
		w.t.Fatal("no call was made")
	}
	return c[len(c)-1].Input
}

// logEntries returns the log's entries.
func (w *world) logEntries() []notes.Entry {
	w.t.Helper()
	out, err := notes.Store{Dir: w.state}.Entries()
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

// checkCallLines checks that the log has n call starts, each with one matching end, and that each logs the
// last call's input bytes.
func (w *world) checkCallLines(n int) {
	w.t.Helper()
	starts, ends := map[string]int{}, map[string]int{}
	for _, e := range w.logEntries() {
		switch e.Kind {
		case notes.KindCallStart:
			starts[e.Call]++
		case notes.KindCallEnd:
			ends[e.Call]++
		default:
			continue
		}
		if e.InputBytes != len(w.lastInput()) {
			w.t.Errorf("%s logs %d input bytes, want %d", e.Kind, e.InputBytes, len(w.lastInput()))
		}
	}
	ok := len(starts) == n && len(ends) == n
	for id := range starts {
		ok = ok && starts[id] == 1 && ends[id] == 1
	}
	if !ok {
		w.t.Errorf("call starts %v, ends %v, want %d calls with one of each", starts, ends, n)
	}
}

func (w *world) countLog(kind string) int {
	n := 0
	for _, e := range w.logEntries() {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

// answer returns the variable that makes the fake answer with notes.
// writeLog replaces w's log with n finished calls dated at.
func (w *world) writeLog(n int, at time.Time) {
	s := notes.Store{Dir: w.state}
	must(w.t, os.MkdirAll(w.state, 0o700))
	os.Remove(filepath.Join(w.state, "log.jsonl"))
	for i := range n {
		must(w.t, s.Append(notes.Entry{Time: at, Kind: notes.KindCallStart, Call: fmt.Sprint("c", i)}))
		must(w.t, s.Append(notes.Entry{Time: at, Kind: notes.KindCallEnd, Call: fmt.Sprint("c", i)}))
	}
}

// waitFile waits up to ten seconds for p to exist.
func waitFile(t *testing.T, p string) {
	t.Helper()
	for range 200 {
		if _, err := os.Stat(p); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s did not appear", p)
}

// gone waits up to five seconds for pid to end.
// AT1, AT4: the retired release commands are unknown, recue close takes only watcher IDs, the state an older
// recue left stays as it was, and the release-notes package is gone.
func TestRemovedCommandsAreUnknownAndOldStateIsKept(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	for _, args := range [][]string{{"start"}, {"send"}, {"wait"}, {"answer"}, {"list"}, {"stop"}, {"serve"},
		{"event", "gavel", "v1.0.0"}, {"notes"}, {"notes", "-a"}} {
		_, errs, code := w.recueIn(w.root, nil, args...)
		if code != 2 || !strings.Contains(errs, fmt.Sprintf("recue: unknown command %q; see: recue help", args[0])) {
			t.Errorf("%v: %d %q", args, code, errs)
		}
	}
	// An open release note, its seen set, and the files of an older host.
	const id = "3f2a9c1b0d4e"
	note := filepath.Join("events", notes.RootKey(w.root), "gavel@v1.4.0", id+".json")
	legacy := map[string]string{"sessions/app1/record.json": `{"name":"app1"}`, "host.lock": "", "host.pid": "123\n",
		note: `{"id":"` + id + `","target":"alpha","state":"open"}`, "seen/x.json": `["` + id + `"]`}
	for p, s := range legacy {
		write(t, filepath.Join(w.state, p), s)
	}
	if _, errs, code := w.recueIn(w.root, nil, "close", id, "useful", "x"); code != 2 ||
		!strings.Contains(errs, "begins with W-") {
		t.Errorf("close of a release note: %d %q", code, errs)
	}
	w.ok(nil, "log")
	for p, s := range legacy {
		if b, err := os.ReadFile(filepath.Join(w.state, p)); err != nil || string(b) != s {
			t.Errorf("%s changed: %q %v", p, b, err)
		}
	}
	if _, err := os.Stat("../../internal/gather"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("internal/gather remains: %v", err)
	}
}

// AT2: recue log counts an old release call with the judge's calls, and prints no event, note or close count.
func TestLogSumsOldAndNewCallsAndSpend(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	// A release call from before v0.11.0, with the release notes' own lines, written as that release wrote them.
	write(t, filepath.Join(w.state, "log.jsonl"), strings.Join([]string{
		`{"time":"2026-12-01T10:00:00Z","kind":"call start","call":"r1","root":"0123456789abcdef","event":"gavel@v1.4.0","model":"opus","input_bytes":1200}`,
		`{"time":"2026-12-01T10:00:09Z","kind":"call end","call":"r1","root":"0123456789abcdef","event":"gavel@v1.4.0","model":"claude-opus-5-5","session":"s","input_bytes":1200,"seconds":9,"cost_usd":0.5}`,
		`{"time":"2026-12-01T10:00:09Z","kind":"event","root":"0123456789abcdef","event":"gavel@v1.4.0","notes":["3f2a9c1b0d4e"]}`,
		`{"time":"2026-12-01T10:00:00Z","kind":"left out","root":"0123456789abcdef","event":"gavel@v1.4.0","facts":["F9"]}`,
		`{"time":"2026-12-01T10:01:00Z","kind":"close","note":"3f2a9c1b0d4e","as":"useful"}`, ""}, "\n"))
	cost := func(c float64) *float64 { return &c }
	s := notes.Store{Dir: w.state}
	for _, e := range []notes.Entry{
		{Kind: notes.KindCallStart, Call: "w1", Event: "watch alpha/gavel/ac3-x.md"},
		{Kind: notes.KindCallEnd, Call: "w1", Event: "watch alpha/gavel/ac3-x.md", Cost: cost(0.25)},
		{Kind: notes.KindCallStart, Call: "w2", Event: "turn s1"},
		{Kind: notes.KindCallEnd, Call: "w2", Event: "turn s1", Cost: cost(0.04)},
		{Kind: notes.KindRefusal, Event: "turn s2", Cause: "the daily cap of 30 calls is reached (30 today)"},
	} {
		e.Time = time.Now().AddDate(0, 0, -3)
		must(t, s.Append(e))
	}
	out := w.ok(nil, "log")
	want := "calls           3 (0 of unknown cost)\ncalls refused   1\nspend           $0.79\n"
	if !strings.HasPrefix(out, want) {
		t.Errorf("recue log printed\n%s\nwant it to start with\n%s", out, want)
	}
	for line := range strings.SplitSeq(out, "\n") {
		for _, word := range []string{"events", "notes", "closed"} {
			if strings.HasPrefix(line, word) {
				t.Errorf("recue log prints %q", line)
			}
		}
	}
}

func TestHelpAndVersion(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	plain := renderHelp(false)
	for _, flag := range []string{"help", "-h", "-?", "--help"} {
		if out := w.ok(nil, flag); out != plain {
			t.Errorf("recue %s printed other help", flag)
		}
	}
	for _, flag := range []string{"version", "-v", "--version"} {
		if out := w.ok(nil, flag); out != "recue v"+programVersion+"\n" {
			t.Errorf("recue %s printed %q", flag, out)
		}
	}
	lines := strings.Split(plain, "\n")
	if lines[0] != "recue v"+programVersion || lines[2] != "github.com/queone/recue" || lines[3] != "" {
		t.Errorf("help title lines %q", lines[:4])
	}
	if !strings.Contains(renderHelp(true), "\033[1;38;5;231mrecue\033[0m v") {
		t.Error("colored help lacks the bold name")
	}
	// The help names each command, flag and section, written out here apart from the renderer.
	for _, want := range []string{"\nUsage\n", "\nCommands\n", "\nOptions\n", "\nExamples\n",
		"\n  close W-ID useful|wrong|late REASON\n", "\n  log\n", "\n  help\n", "\n  version\n",
		"  -v, --version ", "  -h, -?, --help ", "Change no files.", "RECUE_ROOT", "RECUE_STATE"} {
		if !strings.Contains(plain, want) {
			t.Errorf("help lacks %q", want)
		}
	}
	// AT1: help names neither retired command.
	for _, gone := range []string{"recue event", "recue notes", "-a, --all", "RECUE_SESSION"} {
		if strings.Contains(plain, gone) {
			t.Errorf("help still names %q", gone)
		}
	}
	for line := range strings.SplitSeq(plain, "\n") {
		if row, ok := strings.CutPrefix(line, "  "); ok && (row == "event" || row == "notes" ||
			strings.HasPrefix(row, "event ") || strings.HasPrefix(row, "notes ")) {
			t.Errorf("help has a retired command row %q", line)
		}
	}
	if strings.Index(plain, "\nUsage\n") > strings.Index(plain, "\nCommands\n") ||
		strings.Index(plain, "\nOptions\n") > strings.Index(plain, "\nExamples\n") {
		t.Error("help sections are out of order")
	}
	readme, err := os.ReadFile("../../README.md")
	must(t, err)
	_, after, ok := strings.Cut(string(readme), "### Usage\n\n```text\n")
	block, _, ok2 := strings.Cut(after, "```\n")
	// The first line names the version, which each release changes; the README keeps a valid one.
	blockVersion, blockRest, _ := strings.Cut(block, "\n")
	_, plainRest, _ := strings.Cut(plain, "\n")
	if !ok || !ok2 || blockRest != plainRest {
		t.Errorf("README Usage block differs from plain help")
	}
	if !regexp.MustCompile(`^recue v[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(blockVersion) {
		t.Errorf("README Usage block starts with %q, not a recue version line", blockVersion)
	}
	for _, args := range [][]string{{"bogus"}, {"close", "W-1"}, {"log", "-x"}} {
		if _, errs, code := w.recueIn(w.root, nil, args...); code != 2 || !strings.Contains(errs, "recue help") {
			t.Errorf("%v: %d %q", args, code, errs)
		}
	}
}
