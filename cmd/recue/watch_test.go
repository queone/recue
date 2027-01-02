package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/watch"
)

// scoreTag sets a fake vector: a text holding @sNN scores 0.NN against an AC text, which holds @ac.
var scoreTag = regexp.MustCompile(`@s([0-9]{2})`)

// fakeVector maps a tagged text to a fixed vector: @ac is the AC's direction, @sNN scores 0.NN against it,
// @k1 is a direction of its own, and any other text is unrelated to all three.
func fakeVector(text string) []float64 {
	switch m := scoreTag.FindStringSubmatch(text); {
	case strings.Contains(text, "@ac"):
		return []float64{1, 0, 0, 0, 0}
	case strings.Contains(text, "@k1"):
		return []float64{0, 0, 0, 1, 0}
	case m != nil:
		x, _ := strconv.Atoi(m[1])
		f := float64(x) / 100
		return []float64{f, math.Sqrt(1 - f*f), 0, 0, 0}
	}
	return []float64{0, 0, 1, 0, 0}
}

// fakeEmbed is the embedder for tests. It prints an info line, then one list of window vectors per text, and
// records each run in $RECUE_FAKE_LOG. A text holding @split has two windows: one unrelated to every other
// text, then the vector of its tags; an AC's first window differs from a goal's.
func fakeEmbed() int {
	device := `,"device":"MTL0"`
	if os.Getenv("RECUE_FAKE_EMBED") == "nometal" {
		device = ""
	}
	fmt.Printf(`{"package":"fake 1","model":%q,"revision":"r1"%s}`+"\n", os.Args[1], device)
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	n := 0
	defer func() {
		if log := os.Getenv("RECUE_FAKE_LOG"); log != "" {
			os.WriteFile(filepath.Join(log, fmt.Sprintf("embed-%d", time.Now().UnixNano())), []byte(strconv.Itoa(n)),
				0o600)
		}
	}()
	for sc.Scan() {
		n++
		var in struct{ Text string }
		json.Unmarshal(sc.Bytes(), &in)
		// RECUE_FAKE_REPLACE=TRANSCRIPT|LINES|RECEIPT appends the file LINES to TRANSCRIPT during a turn search whose
		// words hold REPLACE-NOW, then waits until RECEIPT names another turn, as a newer turn end recorded meanwhile.
		if spec := strings.Split(os.Getenv("RECUE_FAKE_REPLACE"), "|"); len(spec) == 3 && strings.HasPrefix(in.Text, "User message:\n") && strings.Contains(in.Text, "REPLACE-NOW") {
			key := func() string {
				var r struct{ Key string }
				b, _ := os.ReadFile(spec[2])
				json.Unmarshal(b, &r)
				return r.Key
			}
			if lines, err := os.ReadFile(spec[1]); err == nil {
				before := key()
				os.Remove(spec[1])
				f, err := os.OpenFile(spec[0], os.O_APPEND|os.O_WRONLY, 0o600)
				if err != nil {
					return 1
				}
				f.Write(lines)
				f.Close()
				end := time.Now().Add(8 * time.Second)
				for time.Now().Before(end) && key() == before {
					time.Sleep(10 * time.Millisecond)
				}
				if key() == before {
					os.WriteFile(filepath.Join(os.Getenv("RECUE_FAKE_LOG"), "replace-timeout"), nil, 0o600)
				}
			}
		}
		// RECUE_FAKE_GIVE_ON_QUERY=SESSION saves, during a turn search whose words hold GIVE-NOW, a delivered
		// finding for SESSION that cites the goal holding "keep manifest", as a turn judged meanwhile would.
		if sid := os.Getenv("RECUE_FAKE_GIVE_ON_QUERY"); sid != "" && strings.HasPrefix(in.Text, "User message:\n") && strings.Contains(in.Text, "GIVE-NOW") {
			disk := watch.LiveStore{Dir: filepath.Join(os.Getenv("RECUE_STATE"), "watch", "store")}
			if err := disk.Update(func(d *watch.LiveData) error {
				for _, e := range d.TrailEntries {
					if strings.Contains(e.Text, "keep manifest") {
						d.Notices["W-given"] = watch.Notice{ID: "W-given", Session: sid, TurnStatus: "delivered", Origin: e.Goal(), Wording: e.Hash}
					}
				}
				return nil
			}); err != nil {
				return 1
			}
		}
		if os.Getenv("RECUE_FAKE_OFF_ON_QUERY") == "1" && strings.HasPrefix(in.Text, "User message:\n") {
			if err := os.WriteFile(filepath.Join(os.Getenv("RECUE_STATE"), watch.ChoiceFile), []byte(`{"on":false}`), 0600); err != nil {
				return 1
			}
		}
		ws := [][]float64{fakeVector(in.Text)}
		if os.Getenv("RECUE_FAKE_EMBED") == "zero" {
			ws = [][]float64{{0, 0}}
		}
		if strings.Contains(in.Text, "@split") {
			first := []float64{0, 0, 0, 0, 1}
			if strings.Contains(in.Text, "@ac") {
				first = []float64{0, 0, 0, 0, -1}
			}
			ws = [][]float64{first, ws[0]}
		}
		b, _ := json.Marshal(ws)
		fmt.Println(string(b))
	}
	return 0
}

// watchWorld is a world with Claude and Codex homes and the fake embedder.
type watchWorld struct {
	*world
	claude, codex string
	extra         []string
	t0            time.Time
}

// newWatchWorld makes the world. With observe, it saves the choice on; without, it saves no choice.
func newWatchWorld(t *testing.T, observe bool) *watchWorld {
	w := &watchWorld{world: newWorld(t), t0: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	w.claude, w.codex = filepath.Join(w.base, "claude"), filepath.Join(w.base, "codex")
	bin := filepath.Join(w.base, "embedbin")
	must(t, os.MkdirAll(bin, 0o755))
	exe, err := os.Executable()
	must(t, err)
	must(t, os.Symlink(exe, filepath.Join(bin, "embed")))
	w.extra = []string{"CLAUDE_CONFIG_DIR=" + w.claude, "CODEX_HOME=" + w.codex,
		"RECUE_TEST_EMBED=" + filepath.Join(bin, "embed")}
	if observe {
		w.choose(true)
	}
	return w
}

// choose saves the choice to observe or not, as recue install does.
func (w *watchWorld) choose(on bool) {
	must(w.t, os.MkdirAll(w.state, 0o700))
	b, _ := json.Marshal(map[string]bool{"on": on})
	must(w.t, os.WriteFile(filepath.Join(w.state, watch.ChoiceFile), b, 0o600))
}

// at returns the time m minutes after the world's start.
func (w *watchWorld) at(m int) string {
	return w.t0.Add(time.Duration(m) * time.Minute).Format(time.RFC3339)
}

func (w *watchWorld) run(extra []string, args ...string) (string, string, int) {
	return w.recueIn(w.root, append(append([]string{}, w.extra...), extra...), args...)
}

func (w *watchWorld) okW(extra []string, args ...string) string {
	w.t.Helper()
	out, errs, code := w.run(extra, args...)
	if code != 0 {
		w.t.Fatalf("recue %v: exit %d\nstdout: %s\nstderr: %s", args, code, out, errs)
	}
	if args[0] == "backtest" {
		out = w.short(out)
	}
	return out
}

// short names each path under the world's root relative to it, and the root itself as "the root", so that a
// test can name a source as the backtest prints it without the temporary folder.
func (w *watchWorld) short(out string) string {
	return strings.ReplaceAll(strings.ReplaceAll(out, w.root+"/", ""), w.root, "the root")
}

// embedRuns counts the runs of the fake embedder.
func (w *watchWorld) embedRuns() int {
	files, _ := filepath.Glob(filepath.Join(w.fakeLog, "embed-*"))
	return len(files)
}

// embedded counts the texts the fake embedder got, over all its runs.
func (w *watchWorld) embedded() int {
	files, _ := filepath.Glob(filepath.Join(w.fakeLog, "embed-*"))
	total := 0
	for _, f := range files {
		b, _ := os.ReadFile(f)
		n, _ := strconv.Atoi(string(b))
		total += n
	}
	return total
}

type rec = map[string]any

func user(ts, text string) rec {
	return rec{"type": "user", "timestamp": ts, "message": rec{"role": "user", "content": text}}
}

func reply(ts, text string) rec {
	return rec{"type": "assistant", "timestamp": ts, "message": rec{"role": "assistant",
		"content": []rec{{"type": "text", "text": text}}}}
}

func toolUse(ts, id, name string, input rec) rec {
	return rec{"type": "assistant", "timestamp": ts, "message": rec{"role": "assistant",
		"content": []rec{{"type": "tool_use", "id": id, "name": name, "input": input}}}}
}

func toolResult(ts, id string, failed bool) rec {
	return rec{"type": "user", "timestamp": ts, "message": rec{"role": "user",
		"content": []rec{{"type": "tool_result", "tool_use_id": id, "is_error": failed, "content": "done @s97"}}}}
}

// lines renders a Claude transcript for session sid in folder cwd under the root. entrypoint "" leaves the
// field out.
func (w *watchWorld) lines(sid, cwd, entrypoint string, recs ...rec) string {
	var b strings.Builder
	for _, r := range recs {
		r["sessionId"], r["cwd"] = sid, filepath.Join(w.root, cwd)
		if entrypoint != "" {
			r["entrypoint"] = entrypoint
		}
		line, _ := json.Marshal(r)
		b.Write(append(line, '\n'))
	}
	return b.String()
}

// claudePath is where a Claude transcript for session sid in folder cwd lives.
func (w *watchWorld) claudePath(sid, cwd string) string {
	return filepath.Join(w.claude, "projects", strings.ReplaceAll(filepath.Join(w.root, cwd), "/", "-"),
		sid+".jsonl")
}

func (w *watchWorld) claudeSession(sid, cwd, entrypoint string, recs ...rec) {
	write(w.t, w.claudePath(sid, cwd), w.lines(sid, cwd, entrypoint, recs...))
}

func (w *watchWorld) codexSession(sid, cwd string, msgs ...[2]string) {
	w.codexClient(sid, cwd, "codex-tui", msgs...)
}

// codexClient writes a Codex rollout whose metadata names originator, from the terminal, with one turn. It also holds a record
// of a type recue does not read, with content that is not a list of blocks.
func (w *watchWorld) codexClient(sid, cwd, originator string, msgs ...[2]string) {
	var b strings.Builder
	meta, _ := json.Marshal(rec{"type": "session_meta", "timestamp": w.at(0), "payload": rec{"id": sid,
		"cwd": filepath.Join(w.root, cwd), "originator": originator, "source": "cli", "thread_source": "user"}})
	b.Write(append(meta, '\n'))
	// A turn's context proves the folder of the messages that follow it.
	turn, _ := json.Marshal(rec{"type": "turn_context", "timestamp": w.at(0), "payload": rec{"turn_id": "turn-" + sid,
		"cwd": filepath.Join(w.root, cwd)}})
	b.Write(append(turn, '\n'))
	other, _ := json.Marshal(rec{"type": "inter_agent_communication", "timestamp": w.at(0), "payload": rec{
		"content": "a plain string @s96"}})
	b.Write(append(other, '\n'))
	for i, m := range msgs {
		kind := "input_text"
		if m[0] == "assistant" {
			kind = "output_text"
		}
		line, _ := json.Marshal(rec{"type": "response_item", "timestamp": w.at(i + 1), "payload": rec{
			"type": "message", "role": m[0], "content": []rec{{"type": kind, "text": m[1]}}}})
		b.Write(append(line, '\n'))
	}
	write(w.t, filepath.Join(w.codex, "sessions", "2026", "12", "01", "rollout-"+sid+".jsonl"), b.String())
}

func acPathIn(w *watchWorld, n int) string {
	return filepath.Join(w.root, "alpha", "gavel", fmt.Sprintf("ac%d-test.md", n))
}

// commitAt commits dir's changes with both dates at ts.
func (w *watchWorld) commitAt(dir, msg, ts string) {
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "--allow-empty", "-m", msg}} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(append([]string{}, w.env...), "GIT_COMMITTER_DATE="+ts, "GIT_AUTHOR_DATE="+ts)
		if out, err := cmd.CombinedOutput(); err != nil {
			w.t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
}

// planAt writes beta's plan.md with one idea and commits it at minute m. It first replaces the link that
// buildRoot leaves there.
// planAt commits beta's plan at minute m. A session with a reply in beta makes its plan a source.
func (w *watchWorld) planAt(idea string, m int) {
	p := filepath.Join(w.root, "beta", "plan.md")
	os.Remove(p)
	write(w.t, p, "# Plan\n\n### Open\n"+idea)
	w.commitAt(filepath.Join(w.root, "beta"), "plan", w.at(m))
	w.claudeSession("beta-reader", "beta", "cli", reply(w.at(0), "@s10 noted"))
}

// acSession writes a session in alpha that writes AC n at minute m with text, then ends its turn at m+5.
func (w *watchWorld) acSession(sid string, n, m int, text string, before ...rec) {
	recs := append(before, toolUse(w.at(m), "w"+sid, "Write", rec{"file_path": acPathIn(w, n), "content": text}),
		toolResult(w.at(m), "w"+sid, false), user(w.at(m+5), "next"))
	w.claudeSession(sid, "alpha", "cli", recs...)
}

// AT1, AT2
func TestBacktestMatchesTypedMessagesAndPlanIdeasOnly(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.planAt("\n- IE4: @s90 BETA-IDEA\n", 0)
	w.claudeSession("s1", "beta", "cli", reply(w.at(1), "AGENT-REPLY"), user(w.at(2), "@s91 TYPED-GOAL"),
		toolUse(w.at(3), "t1", "Bash", rec{"command": "ls"}), toolResult(w.at(4), "t1", false),
		rec{"type": "user", "timestamp": w.at(5), "isSidechain": true, "message": rec{"role": "user",
			"content": "@s95 SIDECHAIN-TEXT"}},
		user(w.at(6), "<command-name>/clear</command-name> @s95"))
	w.claudeSession("s2", "beta", "sdk-cli", user(w.at(2), "@s95 SDK-TEXT"))
	w.claudeSession("s3", "beta", "", user(w.at(2), "@s95 NO-ENTRYPOINT-TEXT"))
	w.codexSession("c1", "beta", [2]string{"assistant", "CODEX-REPLY"}, [2]string{"user", "@s92 CODEX-GOAL"},
		[2]string{"user", "<environment_context>@s95</environment_context>"})
	w.codexClient("c2", "beta", "some-tool", [2]string{"user", "@s95 UNKNOWN-CLIENT-TEXT"})
	w.codexClient("c3", "beta", "codex_exec", [2]string{"user", "@s95 EXEC-TEXT"})
	w.acSession("a1", 1, 30, "@ac plan")
	out := w.okW(nil, "backtest", "--judge")
	for _, want := range []string{"0.920 beta session c1", "0.910 beta session s1", "0.900 beta backlog IE4",
		": 3 at or above 0.80"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "0.95") || strings.Contains(out, "0.96") || strings.Contains(out, "0.97") ||
		strings.Contains(out, "inputs are incomplete") {
		t.Errorf("a record that is no typed message matched:\n%s", out)
	}
	in := w.lastInput()
	for _, want := range []string{"TYPED-GOAL", "AGENT-REPLY", "CODEX-GOAL", "CODEX-REPLY", "BETA-IDEA"} {
		if !strings.Contains(in, want) {
			t.Errorf("judge input lacks %q:\n%s", want, in)
		}
	}
}

// AT6: with observation off the backtest reads nothing, not even the embedder's setting, and names recue install.
// With it on, it reads every session, calls the judge, and names a transcript folder it cannot read.
func TestBacktestNeedsObservationOn(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, false)
	off := "observation is off, so the backtest reads nothing; run recue install and answer on"
	w.claudeSession("b1", "beta", "cli", user(w.at(1), "@s90 BETA-GOAL"))
	p := filepath.Join(w.root, "beta", "gavel", "ac5-test.md")
	w.claudeSession("b2", "beta", "cli", toolUse(w.at(10), "x", "Write", rec{"file_path": p, "content": "@ac BETA-AC"}),
		toolResult(w.at(10), "x", false), user(w.at(11), "next"))
	hidden := filepath.Join(w.claude, "projects", "hidden")
	must(t, os.MkdirAll(hidden, 0o700))
	must(t, os.Chmod(hidden, 0))
	t.Cleanup(func() { os.Chmod(hidden, 0o700) })
	args := []string{"backtest", "--judge", "--max-calls", "5"}
	for _, choose := range []bool{false, true} {
		if choose {
			w.choose(false)
		}
		out, errs, code := w.run(nil, args...)
		if code != 1 || !strings.Contains(errs, off) || strings.Contains(out+errs, "hidden") || w.embedRuns() != 0 ||
			len(w.calls()) != 0 {
			t.Errorf("off: exit %d, %s%s", code, out, errs)
		}
		// With neither the choice nor an embedder set, the choice is named.
		_, errs, code = w.recueIn(w.root, []string{"CLAUDE_CONFIG_DIR=" + w.claude}, args...)
		if code != 1 || !strings.Contains(errs, off) {
			t.Errorf("off and no embedder: exit %d, %s", code, errs)
		}
	}
	w.choose(true)
	out := w.okW(nil, args...)
	calls := w.calls()
	if !strings.Contains(out, "BETA-GOAL") || !strings.Contains(out, "beta/gavel/ac5-test.md, written") ||
		len(calls) != 1 || !strings.Contains(calls[0].Input, "@ac BETA-AC") || !strings.Contains(calls[0].Input, "BETA-GOAL") ||
		!strings.Contains(out, hidden) {
		t.Errorf("on, %d calls:\n%s", len(calls), out)
	}
}

// AT5: turning observation off during a run sends nothing more. The call in progress ends, and each later
// candidate is not judged.
func TestTurningOffDuringTheRunSendsNoMore(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	twoACs(w)
	choice := filepath.Join(w.state, watch.ChoiceFile)
	out := w.okW([]string{"RECUE_FAKE_WRITE=" + choice + `={"on":false}`}, "backtest", "--judge")
	if len(w.calls()) != 1 || !strings.Contains(out, "not judged: observation is now off") {
		t.Errorf("%d calls:\n%s", len(w.calls()), out)
	}
	// An unreadable choice meanwhile ends the run and names the file.
	w2 := newWatchWorld(t, true)
	twoACs(w2)
	choice = filepath.Join(w2.state, watch.ChoiceFile)
	_, errs, code := w2.run([]string{"RECUE_FAKE_WRITE=" + choice + `={`}, "backtest", "--judge")
	if code == 0 || len(w2.calls()) != 1 || !strings.Contains(errs, choice+" is not valid") {
		t.Errorf("exit %d, %d calls: %s", code, len(w2.calls()), errs)
	}
}

// AT6
func TestAnArchiveSuppliesTheACAndItsGoal(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	archive := filepath.Join(w.base, "archive")
	// Both sessions live only in the archive.
	write(t, filepath.Join(archive, "r1.jsonl"), w.lines("r1", ".", "cli", user(w.at(1), "@s85 ARCHIVED-GOAL")))
	write(t, filepath.Join(archive, "a1.jsonl"), w.lines("a1", "alpha", "cli",
		toolUse(w.at(10), "x", "Write", rec{"file_path": acPathIn(w, 70), "content": "@ac plan"}),
		toolResult(w.at(10), "x", false), user(w.at(11), "next")))
	out := w.okW(nil, "backtest", "--transcripts", archive)
	if !strings.Contains(out, "alpha/gavel/ac70-test.md, written") || !strings.Contains(out, "ARCHIVED-GOAL") {
		t.Errorf("archive:\n%s", out)
	}
	// A longer archive copy of a live transcript adds its extra goal and version, and repeats none.
	w2 := newWatchWorld(t, true)
	p := acPathIn(w2, 71)
	goals := []rec{user(w2.at(1), "@s85 FIRST-GOAL"), user(w2.at(2), "@s84 EXTRA-GOAL")}
	w2.claudeSession("r1", ".", "cli", goals[0])
	write(t, filepath.Join(w2.base, "archive", "r1.jsonl"), w2.lines("r1", ".", "cli", goals...))
	full := []rec{toolUse(w2.at(10), "x1", "Write", rec{"file_path": p, "content": "@ac one"}),
		toolResult(w2.at(10), "x1", false), user(w2.at(11), "go on"),
		toolUse(w2.at(20), "x2", "Edit", rec{"file_path": p, "old_string": "one", "new_string": "two"}),
		toolResult(w2.at(20), "x2", false), user(w2.at(21), "done")}
	w2.claudeSession("a1", "alpha", "cli", full[3:]...)
	write(t, filepath.Join(w2.base, "archive", "zz-a1.jsonl"), w2.lines("a1", "alpha", "cli", full...))
	out = w2.okW(nil, "backtest", "--transcripts", filepath.Join(w2.base, "archive"),
		"--transcripts", filepath.Join(w2.claude, "projects"))
	if !strings.Contains(out, "versions 2, not rebuilt 0") || strings.Count(out, "FIRST-GOAL") != 2 ||
		strings.Count(out, "EXTRA-GOAL") != 2 || !strings.Contains(out, ": 2 at or above") {
		t.Errorf("fuller copy:\n%s", out)
	}
}

// AT7, AT8
func TestBacktestRebuildsVersionsAndUsesTheWordingInForce(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.claudeSession("r1", ".", "cli", user(w.at(1), "@s81 ROOT-GOAL"))
	w.planAt("\n- IE5: @s85 OLD-WORDING\n", 0)
	w.planAt("\n- IE5: @s86 NEW-WORDING\n", 20)
	w.planAt("", 40)
	p := acPathIn(w, 8)
	w.claudeSession("a1", "alpha", "cli",
		toolUse(w.at(10), "x1", "Write", rec{"file_path": p, "content": "@ac one"}), toolResult(w.at(10), "x1", false),
		user(w.at(11), "go on"),
		toolUse(w.at(30), "x2", "Write", rec{"file_path": p, "content": "DENIED"}), toolResult(w.at(30), "x2", true),
		toolUse(w.at(31), "x3", "Edit", rec{"file_path": p, "old_string": "one", "new_string": "two"}),
		toolResult(w.at(31), "x3", false),
		user(w.at(32), "go on"),
		toolUse(w.at(50), "x4", "MultiEdit", rec{"file_path": p, "edits": []rec{{"old_string": "two",
			"new_string": "three"}}}), toolResult(w.at(50), "x4", false),
		user(w.at(51), "done"))
	out := w.okW(nil, "backtest")
	parts := strings.Split(out, "alpha/gavel/ac8-test.md")
	if len(parts) != 4 || strings.Contains(out, "DENIED") || !strings.Contains(out, "versions 3, not rebuilt 0") {
		t.Fatalf("want three versions:\n%s", out)
	}
	if !strings.Contains(parts[1], "OLD-WORDING") || strings.Contains(parts[1], "NEW-WORDING") ||
		!strings.Contains(parts[2], "NEW-WORDING") || strings.Contains(parts[2], "OLD-WORDING") ||
		strings.Contains(parts[3], "WORDING") {
		t.Errorf("wording in force:\n%s", out)
	}
	w.okW(nil, "backtest", "--judge", "--max-calls", "3")
	if in := w.lastInput(); !strings.Contains(in, "@ac three") || strings.Contains(in, "@ac two") {
		t.Errorf("the last version's text:\n%s", in)
	}
}

// AT9
func TestAWordingThatReturnsMatchesOnlyWhileInForce(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	for i, text := range []string{"@s85 WORD-A", "@s86 WORD-B", "@s85 WORD-A"} {
		w.planAt("\n- IE6: "+text+"\n", i*20)
	}
	w.acSession("a1", 9, 30, "@ac plan")
	w.acSession("a2", 10, 50, "@ac plan")
	out := w.okW(nil, "backtest")
	parts := strings.Split(out, "alpha/gavel/ac10-test.md")
	if len(parts) != 2 || !strings.Contains(parts[0], "WORD-B") || strings.Contains(parts[0], "WORD-A") ||
		!strings.Contains(parts[1], "WORD-A") || strings.Contains(parts[1], "WORD-B") {
		t.Errorf("A, B, A:\n%s", out)
	}
	// Of two wordings committed in the same second, the later is in force.
	w2 := newWatchWorld(t, true)
	w2.planAt("\n- IE6: @s85 WORD-A\n", 0)
	w2.planAt("\n- IE6: @s86 WORD-B\n", 0)
	w2.acSession("a1", 9, 30, "@ac plan")
	if out := w2.okW(nil, "backtest"); !strings.Contains(out, "WORD-B") || strings.Contains(out, "WORD-A") {
		t.Errorf("same-second wordings:\n%s", out)
	}
}

// AT10
func TestAGoalAfterTheWriteIsNotAMatch(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.claudeSession("r1", ".", "cli", user(w.at(9), "@s85 EARLY-GOAL"), user(w.at(11), "@s88 LATE-GOAL"))
	w.acSession("a1", 10, 10, "@ac plan")
	out := w.okW(nil, "backtest")
	if !strings.Contains(out, "EARLY-GOAL") || strings.Contains(out, "LATE-GOAL") {
		t.Errorf("cutoff:\n%s", out)
	}
}

// AT11, AT12
func TestTheThresholdAndTheTopFive(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	var recs []rec
	for i, s := range []int{81, 82, 83, 84, 85, 86, 79} {
		recs = append(recs, user(w.at(i+1), fmt.Sprintf("@s%d GOAL-%d", s, s)))
	}
	w.claudeSession("r1", ".", "cli", recs...)
	w.acSession("a1", 11, 20, "@ac plan")
	out := w.okW(nil, "backtest")
	last := -1
	for _, want := range []string{"0.860 the root session r1", "0.850", "0.840", "0.830", "0.820"} {
		i := strings.Index(out, want)
		if i < 0 || i < last {
			t.Errorf("top five lacks %s, or not in order:\n%s", want, out)
		}
		last = i
	}
	if strings.Contains(out, "GOAL-81") || strings.Contains(out, "GOAL-79") || len(w.calls()) != 0 {
		t.Errorf("top five holds more, or a call was made:\n%s", out)
	}
	w2 := newWatchWorld(t, true)
	recs = nil
	for i, s := range []int{81, 82, 83, 79} {
		recs = append(recs, user(w2.at(i+1), fmt.Sprintf("@s%d GOAL-%d", s, s)))
	}
	w2.claudeSession("r1", ".", "cli", recs...)
	w2.acSession("a1", 11, 20, "@ac plan")
	out = w2.okW(nil, "backtest")
	if !strings.Contains(out, ": 3 at or above 0.80") || strings.Contains(out, "GOAL-79") {
		t.Errorf("threshold:\n%s", out)
	}
}

// AT11's long AC: a goal that matches only the last chunk of a long AC is among its matches.
func TestAGoalMatchedByTheLastChunkOfALongAC(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.claudeSession("r1", ".", "cli", user(w.at(1), "@k1 TAIL-GOAL"), user(w.at(2), "@s85 HEAD-GOAL"))
	long := "@ac " + strings.Repeat("word ", 400) + "\n\n" + strings.Repeat("more ", 300) + "@k1 the last part"
	w.acSession("a1", 12, 10, long)
	out := w.okW(nil, "backtest")
	if !strings.Contains(out, "1.000 the root session r1") || !strings.Contains(out, "TAIL-GOAL") ||
		!strings.Contains(out, "HEAD-GOAL") {
		t.Errorf("last chunk:\n%s", out)
	}
}

// AT13
func TestBacktestLeavesOutTheOwnSessionAndRepositoryIdeas(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	write(t, filepath.Join(w.root, "alpha", "plan.md"), "# Plan\n\n### Open\n\n- IE3: @s90 ALPHA-IDEA\n")
	w.commitAt(filepath.Join(w.root, "alpha"), "plan", w.at(0))
	w.claudeSession("r1", ".", "cli", user(w.at(1), "@s85 ROOT-GOAL"))
	w.acSession("a1", 12, 10, "@ac plan", user(w.at(2), "@s90 OWN-MESSAGE"))
	out := w.okW(nil, "backtest")
	if !strings.Contains(out, "ROOT-GOAL") || strings.Contains(out, "ALPHA-IDEA") || strings.Contains(out, "OWN-MESSAGE") {
		t.Errorf("exclusions:\n%s", out)
	}
}

// AT13's names: an AC directly under a work tree that holds other repositories, and one in a work tree whose
// name starts with a dot, are replayed.
func TestRootAndDotNamedACsAreReplayed(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.git(w.root, "init", "-q")
	w.claudeSession("a1", "alpha", "cli", user(w.at(1), "@s85 ALPHA-GOAL"))
	p := filepath.Join(w.root, "gavel", "ac6-test.md")
	w.claudeSession("r1", ".", "cli", toolUse(w.at(10), "x", "Write", rec{"file_path": p, "content": "@ac ROOT-AC"}),
		toolResult(w.at(10), "x", false), user(w.at(11), "next"))
	w.git(w.root, "init", "-q", ".tools")
	d := filepath.Join(w.root, ".tools", "gavel", "ac7-test.md")
	w.claudeSession("d1", ".tools", "cli", toolUse(w.at(10), "x", "Write", rec{"file_path": d, "content": "@ac x"}),
		toolResult(w.at(10), "x", false), user(w.at(11), "next"))
	out := w.okW(nil, "backtest")
	if !strings.Contains(out, "gavel/ac6-test.md, written") || !strings.Contains(out, "ALPHA-GOAL") ||
		!strings.Contains(out, ".tools/gavel/ac7-test.md, written") {
		t.Errorf("root and dot ACs:\n%s", out)
	}
}

// twoACs writes two AC versions in alpha that each match a root goal.
func twoACs(w *watchWorld) {
	w.claudeSession("r1", ".", "cli", reply(w.at(0), "AGENT-CONTEXT"), user(w.at(1), "@s85 ROOT-GOAL"))
	w.acSession("a1", 20, 10, "@ac first plan")
	w.acSession("a2", 21, 20, "@ac second plan")
}

// AT14
func TestMaxCallsBoundsTheJudge(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	twoACs(w)
	out := w.okW(nil, "backtest", "--judge", "--max-calls", "1")
	if len(w.calls()) != 1 || !strings.Contains(out, "judge: no finding") ||
		!strings.Contains(out, "not judged: --max-calls 1 reached") {
		t.Errorf("%d calls:\n%s", len(w.calls()), out)
	}
}

func (w *watchWorld) cases(body string) string {
	p := filepath.Join(w.base, "cases.json")
	write(w.t, p, body)
	return p
}

// AT15
func TestThePrintedTimeNamesTheVersion(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.claudeSession("r1", ".", "cli", user(w.at(1), "@s85 ROOT-GOAL"))
	p := acPathIn(w, 80)
	t1, t2 := w.t0.Add(10*time.Minute), w.t0.Add(10*time.Minute+700*time.Millisecond)
	for i, at := range []time.Time{t1, t2} {
		ts := at.Format(time.RFC3339Nano)
		w.claudeSession(fmt.Sprintf("a%d", i), "alpha", "cli", toolUse(ts, "x", "Write", rec{"file_path": p,
			"content": fmt.Sprintf("@ac version-%d", i)}), toolResult(ts, "x", false), user(w.at(20), "next"))
	}
	printed := t1.Local().Format(watch.TimeLayout)
	if !strings.HasSuffix(printed, ".000") || !strings.Contains(w.okW(nil, "backtest"), printed) {
		t.Fatalf("the run does not print %s", printed)
	}
	marks := `{"pass":{"retrieved":1,"conflicts":0,"agreements":0},"cases":[`
	c := `{"ac":"alpha/gavel/ac80-test.md","label":"conflict","goal":"ROOT-GOAL"`
	w.okW(nil, "backtest", "--cases", w.cases(marks+c+`,"at":"`+printed+`"}]}`), "--judge", "--max-calls", "5")
	if len(w.calls()) != 1 || !strings.Contains(w.lastInput(), "version-0") {
		t.Errorf("the printed .000 time picked another version: %s", w.lastInput())
	}
	out := w.okW(nil, "backtest", "--cases", w.cases(marks+c+`,"at":"`+w.at(10)+`"}]}`))
	if !strings.Contains(out, "2 versions were written at") {
		t.Errorf("to the second:\n%s", out)
	}
	if out := w.okW(nil, "backtest", "--cases", w.cases(marks+c+`}]}`)); !strings.Contains(out,
		"it has 2 versions; name one with at") {
		t.Errorf("no at:\n%s", out)
	}
	if out := w.okW(nil, "backtest", "--cases", w.cases(marks+c+`,"at":"`+w.at(15)+`"}]}`)); !strings.Contains(out,
		"no version was written at") {
		t.Errorf("an at with no version:\n%s", out)
	}
	_, errs, code := w.run(nil, "backtest", "--cases", w.cases(`{"pass":{"retrieved":1},"cases":[`+c+`}]}`))
	if code != 1 || !strings.Contains(errs, `pass mark "`) {
		t.Errorf("a missing mark: exit %d, %s", code, errs)
	}
}

// AT16
func TestAnUnrebuiltCaseCountsAsAMiss(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	twoACs(w)
	w.claudeSession("a3", "alpha", "cli", toolUse(w.at(30), "e1", "Edit", rec{"file_path": acPathIn(w, 22),
		"old_string": "x", "new_string": "y"}), toolResult(w.at(30), "e1", false), user(w.at(31), "next"))
	p := w.cases(`{"pass":{"retrieved":1,"conflicts":0,"agreements":0},"cases":[` +
		`{"ac":"alpha/gavel/ac20-test.md","label":"conflict","goal":"ROOT-GOAL"},` +
		`{"ac":"alpha/gavel/ac22-test.md","label":"conflict","goal":"ROOT-GOAL"}]}`)
	out := w.okW(nil, "backtest", "--cases", p)
	if !strings.Contains(out, "alpha/gavel/ac22-test.md [conflict]: not rebuilt") ||
		!strings.Contains(out, "conflicts 2: rebuilt 1, goal in the top 5 1") ||
		!strings.Contains(out, `missed conflict: alpha/gavel/ac22-test.md, goal "ROOT-GOAL": not rebuilt`) ||
		!strings.Contains(out, "verdict: fail") {
		t.Errorf("unrebuilt case:\n%s", out)
	}
}

// AT17
func TestEachIncompleteInputMakesTheVerdictInconclusive(t *testing.T) {
	t.Parallel()
	passing := `{"pass":{"retrieved":1,"conflicts":0,"agreements":0},"cases":[` +
		`{"ac":"alpha/gavel/ac20-test.md","label":"conflict","goal":"ROOT-GOAL"}]}`
	for _, c := range []struct {
		name, cause string
		spoil       func(w *watchWorld) []string
	}{
		{"none", "", func(w *watchWorld) []string { return nil }},
		{"unreadable transcript", "permission denied", func(w *watchWorld) []string {
			w.claudeSession("s9", "alpha", "cli", user(w.at(3), "HIDDEN-GOAL"))
			must(w.t, os.Chmod(w.claudePath("s9", "alpha"), 0))
			return nil
		}},
		{"unreadable folder", "permission denied", func(w *watchWorld) []string {
			w.claudeSession("s9", "beta", "cli", user(w.at(3), "HIDDEN-GOAL"))
			dir := filepath.Dir(w.claudePath("s9", "beta"))
			must(w.t, os.Chmod(dir, 0))
			w.t.Cleanup(func() { os.Chmod(dir, 0o755) })
			return nil
		}},
		{"unreadable plan", "plan.md: open", func(w *watchWorld) []string {
			p := filepath.Join(w.root, "alpha", "plan.md")
			must(w.t, os.Chmod(p, 0))
			return nil
		}},
		{"bad line", "line 3 does not parse", func(w *watchWorld) []string {
			appendTo(w.t, w.claudePath("r1", "."), "{not json\n")
			return nil
		}},
		{"user record without its message", "line 3 has no message", func(w *watchWorld) []string {
			appendTo(w.t, w.claudePath("r1", "."), `{"type":"user","timestamp":"`+w.at(2)+`","sessionId":"r1",`+
				`"cwd":"`+w.root+`","entrypoint":"cli"}`+"\n")
			return nil
		}},
		{"bad archive tail", "the archive ends in a cut line", func(w *watchWorld) []string {
			archive := filepath.Join(w.base, "archive")
			write(w.t, filepath.Join(archive, "x.jsonl"), w.lines("x1", ".", "cli", user(w.at(2), "X"))+`{"type":"us`)
			return []string{"--transcripts", archive}
		}},
		{"failed plan history", "git log", func(w *watchWorld) []string {
			head := strings.TrimSpace(w.git(filepath.Join(w.root, "alpha"), "rev-parse", "HEAD"))
			must(w.t, os.Remove(filepath.Join(w.root, "alpha", ".git", "objects", head[:2], head[2:])))
			return nil
		}},
		{"a source Git cannot read", "broken/plan.md: git rev-parse", func(w *watchWorld) []string {
			w.claudeSession("k1", "broken", "cli", reply(w.at(0), "@s10 noted"))
			return nil
		}},
		{"a null Codex source", "line 1 has no client or source", func(w *watchWorld) []string {
			p := filepath.Join(w.codex, "sessions", "2026", "12", "01", "rollout-c1.jsonl")
			write(w.t, p, `{"type":"session_meta","timestamp":"`+w.at(0)+`","payload":{"id":"c1","cwd":"`+
				filepath.Join(w.root, "beta")+`","originator":"codex-tui","source":null}}`+"\n")
			return nil
		}},
		{"a relative cwd", "line 3 has no absolute cwd", func(w *watchWorld) []string {
			appendTo(w.t, w.claudePath("r1", "."), `{"type":"user","timestamp":"`+w.at(2)+`","sessionId":"r1",`+
				`"cwd":"beta","entrypoint":"cli","message":{"role":"user","content":"x"}}`+"\n")
			return nil
		}},
		{"a file named as an archive", "not a folder", func(w *watchWorld) []string {
			p := filepath.Join(w.base, "archive.zip")
			write(w.t, p, "zip")
			return []string{"--transcripts", p}
		}},
		{"a missing archive", "no such file or directory", func(w *watchWorld) []string {
			return []string{"--transcripts", filepath.Join(w.base, "no-archive")}
		}},
		{"Codex record without its payload", "line 2 has no payload", func(w *watchWorld) []string {
			w.codexSession("c1", "beta")
			p := filepath.Join(w.codex, "sessions", "2026", "12", "01", "rollout-c1.jsonl")
			b, err := os.ReadFile(p)
			must(w.t, err)
			lines := strings.SplitAfter(string(b), "\n")
			write(w.t, p, lines[0]+`{"type":"response_item","timestamp":"`+w.at(1)+`"}`+"\n"+strings.Join(lines[1:], ""))
			return nil
		}},
		{"assistant record without its content", "line 3 has no message content", func(w *watchWorld) []string {
			appendTo(w.t, w.claudePath("r1", "."), `{"type":"assistant","timestamp":"`+w.at(2)+`","sessionId":"r1",`+
				`"cwd":"`+w.root+`","entrypoint":"cli","message":{"role":"assistant"}}`+"\n")
			return nil
		}},
		{"a null record", "line 3 does not parse", func(w *watchWorld) []string {
			appendTo(w.t, w.claudePath("r1", "."), "null\n")
			return nil
		}},
		{"a record without a type", "line 3 does not parse", func(w *watchWorld) []string {
			appendTo(w.t, w.claudePath("r1", "."), `{"timestamp":"`+w.at(2)+`"}`+"\n")
			return nil
		}},
		{"a text block without its text", "line 3 has no message content recue can read", func(w *watchWorld) []string {
			appendTo(w.t, w.claudePath("r1", "."), `{"type":"user","timestamp":"`+w.at(2)+`","sessionId":"r1",`+
				`"cwd":"`+w.root+`","entrypoint":"cli","message":{"role":"user","content":[{"type":"text"}]}}`+"\n")
			return nil
		}},
		{"Codex session without its client", "line 1 has no client or source", func(w *watchWorld) []string {
			p := filepath.Join(w.codex, "sessions", "2026", "12", "01", "rollout-c1.jsonl")
			write(w.t, p, `{"type":"session_meta","timestamp":"`+w.at(0)+`","payload":{"id":"c1","cwd":"`+
				filepath.Join(w.root, "beta")+`"}}`+"\n")
			return nil
		}},
		{"Codex item without its type", "line 4 has no payload type", func(w *watchWorld) []string {
			w.codexSession("c1", "beta")
			appendTo(w.t, filepath.Join(w.codex, "sessions", "2026", "12", "01", "rollout-c1.jsonl"),
				`{"type":"response_item","timestamp":"`+w.at(1)+`","payload":{}}`+"\n")
			return nil
		}},
		{"a link to a missing Git folder", "linked/plan.md: git rev-parse", func(w *watchWorld) []string {
			write(w.t, filepath.Join(w.root, "linked", ".git"), "gitdir: "+filepath.Join(w.base, "nowhere")+"\n")
			write(w.t, filepath.Join(w.root, "linked", "plan.md"), "### Open\n\n- IE1: x\n")
			w.claudeSession("k1", "linked", "cli", reply(w.at(0), "@s10 noted"))
			return nil
		}},
		{"a link to a folder in an archive", "a link to a folder is not followed", func(w *watchWorld) []string {
			archive := filepath.Join(w.base, "archive")
			must(w.t, os.MkdirAll(archive, 0o755))
			must(w.t, os.Symlink(filepath.Join(w.claude, "projects"), filepath.Join(archive, "projects")))
			return []string{"--transcripts", archive}
		}},
		{"a live folder named as an archive", "the archive ends in a cut line", func(w *watchWorld) []string {
			appendTo(w.t, w.claudePath("r1", "."), `{"type":"us`)
			return []string{"--transcripts", filepath.Join(w.claude, "projects")}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newWatchWorld(t, true)
			twoACs(w)
			args := append([]string{"backtest", "--cases", w.cases(passing)}, c.spoil(w)...)
			out := w.okW(nil, args...)
			switch {
			case c.cause == "" && !strings.Contains(out, "verdict: pass"):
				t.Errorf("complete inputs:\n%s", out)
			case c.cause != "" && (!strings.Contains(out, "inputs are incomplete") || !strings.Contains(out, c.cause) ||
				!strings.Contains(out, "verdict: inconclusive, since 1 inputs could not be read in full")):
				t.Errorf("want %q named:\n%s", c.cause, out)
			}
			// A run without --cases gives the same verdict.
			out = w.okW(nil, append([]string{"backtest"}, args[3:]...)...)
			if c.cause != "" && !strings.Contains(out, "verdict: inconclusive, since 1 inputs could not be read in full") {
				t.Errorf("without --cases:\n%s", out)
			}
		})
	}
}

func appendTo(t *testing.T, p, s string) {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
	must(t, err)
	defer f.Close()
	_, err = f.WriteString(s)
	must(t, err)
}

// AT17's last line: a valid last goal with no newline is read, and a cut one in a live transcript is not a
// problem.
func TestALastLineWithoutItsNewline(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.acSession("a1", 20, 10, "@ac plan")
	body := w.lines("r1", ".", "cli", user(w.at(1), "@s85 LAST-GOAL"))
	write(t, w.claudePath("r1", "."), strings.TrimSuffix(body, "\n"))
	if out := w.okW(nil, "backtest"); !strings.Contains(out, "LAST-GOAL") || strings.Contains(out, "incomplete") {
		t.Errorf("a whole last line:\n%s", out)
	}
	write(t, w.claudePath("r1", "."), body+`{"type":"us`)
	if out := w.okW(nil, "backtest"); !strings.Contains(out, "LAST-GOAL") || strings.Contains(out, "incomplete") {
		t.Errorf("an append still being written:\n%s", out)
	}
}

// Inputs that are no problem: an archive named by a link, Codex words as plain text, and a finding needs its gap.
func TestInputsThatAreNoProblem(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.acSession("a1", 20, 10, "@ac plan")
	archive := filepath.Join(w.base, "archive")
	write(t, filepath.Join(archive, "r1.jsonl"), w.lines("r1", ".", "cli", user(w.at(1), "@s85 LINKED-GOAL")))
	must(t, os.Symlink(archive, filepath.Join(w.base, "link")))
	line, _ := json.Marshal(rec{"type": "response_item", "timestamp": w.at(2), "payload": rec{"type": "message",
		"role": "user", "content": "@s84 PLAIN-CODEX-GOAL"}})
	w.codexSession("c1", ".")
	appendTo(t, filepath.Join(w.codex, "sessions", "2026", "12", "01", "rollout-c1.jsonl"), string(line)+"\n")
	appendTo(t, w.claudePath("a1", "alpha"), "\n  \n")
	out := w.okW(nil, "backtest", "--transcripts", filepath.Join(w.base, "link"))
	if !strings.Contains(out, "LINKED-GOAL") || !strings.Contains(out, "PLAIN-CODEX-GOAL") ||
		strings.Contains(out, "incomplete") {
		t.Errorf("no problem:\n%s", out)
	}
	// With no Claude history at all, the run is still complete.
	w2 := newWatchWorld(t, true)
	w2.codexSession("c1", ".", [2]string{"user", "@s85 ONLY-CODEX"})
	if out := w2.okW(nil, "backtest"); strings.Contains(out, "incomplete") {
		t.Errorf("no Claude folder:\n%s", out)
	}
	ans := `RECUE_FAKE_ANSWER={"finding":{"goal":"G1","ac_quote":"plan","goal_quote":"LINKED-GOAL","gap":"",` +
		`"question":"q"}}`
	if out := w.okW([]string{ans}, "backtest", "--transcripts", archive, "--judge"); !strings.Contains(out,
		"finding dropped: the finding states no gap") {
		t.Errorf("no gap:\n%s", out)
	}
}

// Two messages at one time are two goals, and goal words across a split inside a word are found.
func TestGoalsKeepTheirOwnIdentity(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	token := strings.Repeat("a", 1490) + "SPLITWORD" + strings.Repeat("b", 100)
	w.claudeSession("r1", ".", "cli", user(w.at(1), "@s85 TWIN-ONE"), user(w.at(1), "@s84 TWIN-TWO"),
		user(w.at(2), "@s83 "+token))
	w.acSession("a1", 20, 10, "@ac plan")
	p := w.cases(`{"pass":{"retrieved":0,"conflicts":0,"agreements":0},"cases":[` +
		`{"ac":"alpha/gavel/ac20-test.md","label":"conflict","goal":"SPLITWORD"}]}`)
	out := w.okW(nil, "backtest", "--cases", p)
	if !strings.Contains(out, "TWIN-ONE") || !strings.Contains(out, "TWIN-TWO") ||
		strings.Contains(out, "no goal in the inputs holds these words") || len(watch.Chunks("@s83 "+token)) < 2 {
		t.Errorf("identity:\n%s", out)
	}
}

// AT18, AT24
func TestTheChunkLimitHoldsBeforeEmbedding(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	twoACs(w)
	// Goals: ROOT-GOAL and next, twice; AC chunks: two.
	scopeBytes, _ := os.ReadFile(filepath.Join(w.state, watch.ChoiceFile))
	out := w.okW(nil, "backtest")
	m := regexp.MustCompile(`chunks found (\d+) \((\d+) of goals\), embedded (\d+), in \d+m \d+s`).FindStringSubmatch(out)
	if m == nil || m[1] != m[3] || m[1] != strconv.Itoa(w.embedded()) || w.embedRuns() != 1 {
		t.Fatalf("no chunk line, or another count embedded (%d):\n%s", w.embedded(), out)
	}
	es, _ := os.ReadDir(w.state)
	if b, _ := os.ReadFile(filepath.Join(w.state, watch.ChoiceFile)); len(es) != 1 || string(b) != string(scopeBytes) {
		t.Errorf("the run wrote to the state folder: %d entries", len(es))
	}
	// A judged run adds only what a judge call leaves: its log lines and the log's lock, the judge lock, and
	// the call folder.
	w.okW(nil, "backtest", "--judge", "--max-calls", "1")
	es, _ = os.ReadDir(w.state)
	for _, e := range es {
		if !slices.Contains([]string{watch.ChoiceFile, "log.jsonl", "log.lock", "event.lock", "calls"}, e.Name()) {
			t.Errorf("a judged run wrote %s", e.Name())
		}
	}
	if b, _ := os.ReadFile(filepath.Join(w.state, watch.ChoiceFile)); string(b) != string(scopeBytes) {
		t.Errorf("a judged run changed the scope file")
	}
	n, _ := strconv.Atoi(m[1])
	p := w.cases(`{"pass":{"retrieved":0,"conflicts":0,"agreements":0},"cases":[` +
		`{"ac":"alpha/gavel/ac20-test.md","label":"conflict","goal":"ROOT-GOAL"}]}`)
	// Under --cases, one AC chunk fewer counts.
	out = w.okW([]string{fmt.Sprintf("RECUE_BACKTEST_MAX_CHUNKS=%d", n-1)}, "backtest", "--cases", p)
	if !strings.Contains(out, fmt.Sprintf("the run found %d chunks, at or above the limit of %d", n-1, n-1)) ||
		!strings.Contains(out, "embedded 0") || !strings.Contains(out, "verdict: inconclusive") || w.embedRuns() != 2 {
		t.Errorf("at the limit:\n%s", out)
	}
	runs, before := w.embedRuns(), w.embedded()
	out = w.okW([]string{fmt.Sprintf("RECUE_BACKTEST_MAX_CHUNKS=%d", n)}, "backtest", "--cases", p)
	if !strings.Contains(out, fmt.Sprintf("embedded %d", n-1)) || !strings.Contains(out, "verdict: pass") ||
		w.embedRuns() != runs+1 || w.embedded()-before != n-1 {
		t.Errorf("one below the limit:\n%s", out)
	}
}

// AT19
func TestABadFindingIsDroppedAndLogged(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	twoACs(w)
	finding := func(goal, ac, quote string) []string {
		return []string{fmt.Sprintf(`RECUE_FAKE_ANSWER={"finding":{"goal":%q,"ac_quote":%q,"goal_quote":%q,`+
			`"gap":"g","question":"Does it still hold?"}}`, goal, ac, quote)}
	}
	for _, f := range [][]string{finding("G1", "first plan", "AGENT-CONTEXT"), finding("G9", "first plan", "ROOT-GOAL"),
		finding("G1", "NOT-IN-AC", "ROOT-GOAL"), finding("G1-extra", "first plan", "ROOT-GOAL")} {
		out := w.okW(f, "backtest", "--judge", "--max-calls", "1")
		if !strings.Contains(out, "finding dropped") {
			t.Errorf("not dropped:\n%s", out)
		}
	}
	if n := w.countLog(notes.KindDrop); n != 4 {
		t.Errorf("%d drops logged", n)
	}
	if out := w.okW([]string{`RECUE_FAKE_ANSWER={"notes":[]}`}, "backtest", "--judge", "--max-calls", "1"); !strings.Contains(out,
		"call failed: the judge's answer did not match its schema: it has no finding field") {
		t.Errorf("an answer with no finding field:\n%s", out)
	}
	out := w.okW(finding("G1", "first plan", "ROOT-GOAL"), "backtest", "--judge", "--max-calls", "1")
	if !strings.Contains(out, "question: Does it still hold?") {
		t.Errorf("a good finding:\n%s", out)
	}
}

// AT3: two judges race for the day's last call, and exactly one starts. At 30 calls the next judge is refused
// and logged. The call gets a $2 budget. The test writes the limits out apart from the constants.
func TestTwoJudgesShareTheCap(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.claudeSession("r1", ".", "cli", user(w.at(1), "@s85 ROOT-GOAL"))
	w.acSession("a1", 30, 10, "@ac plan")
	// 28 calls today, and one release call a release before v0.11.0 logged today, as it wrote it: 29 in all.
	w.writeLog(28, time.Now())
	at := time.Now().UTC().Format(time.RFC3339)
	f, err := os.OpenFile(filepath.Join(w.state, "log.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	must(t, err)
	_, err = f.WriteString(`{"time":"` + at + `","kind":"call start","call":"r1","event":"gavel@v1.4.0","model":"opus"}` +
		"\n" + `{"time":"` + at + `","kind":"call end","call":"r1","event":"gavel@v1.4.0","cost_usd":0.5}` + "\n")
	must(t, err)
	must(t, f.Close())
	var wg sync.WaitGroup
	outs := make([]string, 2)
	wg.Go(func() {
		out, errs, code := w.run([]string{"RECUE_FAKE_MODE=stall", "RECUE_TEST_CALL_TIMEOUT=5s"}, "backtest", "--judge")
		outs[0] = fmt.Sprintf("first: exit %d\n%s%s", code, out, errs)
	})
	// The second judge starts while the first one's call runs, so only the judge lock keeps it out.
	waitFile(t, filepath.Join(w.fakeLog, "stall.pids"))
	out, errs, code := w.run(nil, "backtest", "--judge")
	outs[1] = fmt.Sprintf("second: exit %d\n%s%s", code, out, errs)
	wg.Wait()
	if n := len(w.calls()); n != 1 {
		t.Errorf("%d calls, want 1", n)
	}
	if n := w.countLog(notes.KindCallStart); n != 30 {
		t.Errorf("%d call starts, want 30", n)
	}
	// The second judge found the lock held, so it reached neither the cap check nor a call.
	if !strings.Contains(outs[1], notes.ErrBusy.Error()) || w.countLog(notes.KindRefusal) != 0 {
		t.Errorf("the second judge did not find the lock busy:\n%s", strings.Join(outs, "\n"))
	}
	if args := w.calls()[0].Args; !slices.Contains(args, "--max-budget-usd") ||
		args[slices.Index(args, "--max-budget-usd")+1] != "2" {
		t.Errorf("the call's budget is not $2: %q", args)
	}
	out = w.okW(nil, "backtest", "--judge")
	if !strings.Contains(out, "the daily cap of 30 calls is reached (30 today)") || len(w.calls()) != 1 ||
		w.countLog(notes.KindRefusal) != 1 {
		t.Errorf("at 30 calls: %d calls, %d refusals\n%s", len(w.calls()), w.countLog(notes.KindRefusal), out)
	}
	// The cap counts only today's calls: 30 from yesterday leave today's open.
	w.writeLog(30, time.Now().AddDate(0, 0, -1))
	if out := w.okW(nil, "backtest", "--judge"); len(w.calls()) != 2 {
		t.Errorf("a day later: %d calls, want 2\n%s", len(w.calls()), out)
	}
}

// gone waits up to five seconds for pid to end.
func gone(pid int) bool {
	for range 100 {
		if syscall.Kill(pid, 0) != nil {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// AT6, through the judge: a call that outlives its killed recue keeps the judge lock, so the next judge
// neither calls nor clears the call's folder. Past the call's deadline, the next judge ends the call and
// clears its folder under the lock.
func TestAJudgeCallOutlivesItsKilledRecue(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	twoACs(w)
	exe, err := os.Executable()
	must(t, err)
	first := exec.Command(exe, "backtest", "--judge", "--max-calls", "1")
	first.Dir = w.root
	first.Env = append(append(append([]string{}, w.env...), w.extra...), "RECUE_TEST_ROLE=recue",
		"RECUE_FAKE_MODE=stall", "RECUE_TEST_CALL_TIMEOUT=3s")
	must(t, first.Start())
	start := time.Now()
	waitFile(t, filepath.Join(w.fakeLog, "stall.pids"))
	first.Process.Kill()
	first.Wait()
	orphan := w.calls()[0].Dir
	out := w.okW(nil, "backtest", "--judge", "--max-calls", "1")
	if !strings.Contains(out, notes.ErrBusy.Error()) || !strings.Contains(out, "rerun after that") ||
		len(w.calls()) != 1 {
		t.Errorf("busy after the kill: %d calls\n%s", len(w.calls()), out)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Errorf("a judge without the lock cleared the running call's folder: %v", err)
	}
	time.Sleep(time.Until(start.Add(3500 * time.Millisecond)))
	w.okW(nil, "backtest", "--judge", "--max-calls", "1")
	b, err := os.ReadFile(filepath.Join(w.fakeLog, "stall.pids"))
	must(t, err)
	for f := range strings.FieldsSeq(string(b)) {
		if pid, _ := strconv.Atoi(f); !gone(pid) {
			t.Errorf("stalled process %d still runs", pid)
		}
	}
	if len(w.calls()) != 2 {
		t.Errorf("%d calls past the deadline, want 2", len(w.calls()))
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Errorf("the killed run's call folder remains: %v", err)
	}
}

// The judge's call runs with no tools, no settings and no session, in its own folder under the state folder,
// without the caller's session variables.
func TestTheJudgeCallIsReadOnlyToolFreeAndAlone(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	twoACs(w)
	var extra []string
	for _, k := range supervisorVars {
		extra = append(extra, k+"=supervisor-value")
	}
	w.okW(extra, "backtest", "--judge", "--max-calls", "1")
	c := w.calls()[0]
	w.checkCallLines(1)
	want := []string{"-p", "--output-format", "json", "--tools", "", "--safe-mode", "--permission-mode", "plan",
		"--setting-sources", "", "--strict-mcp-config", "--no-session-persistence", "--disable-slash-commands",
		"--model", "opus", "--max-budget-usd", "2", "--json-schema", watch.JudgeSchema, "--system-prompt",
		watch.JudgePrompt}
	if !slices.Equal(c.Args, want) {
		t.Errorf("args %q", c.Args)
	}
	if len(c.Files) != 0 || filepath.Dir(c.Dir) != filepath.Join(w.state, "calls") ||
		!strings.HasPrefix(filepath.Base(c.Dir), "call-") {
		t.Errorf("call folder %s holds %v", c.Dir, c.Files)
	}
	if _, err := os.Stat(c.Dir); err == nil {
		t.Errorf("call folder %s remains", c.Dir)
	}
	for _, kv := range c.Env {
		if k, _, _ := strings.Cut(kv, "="); slices.Contains(supervisorVars, k) {
			t.Errorf("%s reached the call", k)
		}
	}
}

// AT21: a failed call, a dropped finding or a --max-calls skip on a listed case makes the verdict
// inconclusive, and none counts as silence.
func TestAnUnjudgedCaseMakesTheVerdictInconclusive(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	twoACs(w)
	p := w.cases(`{"pass":{"retrieved":1,"conflicts":0,"agreements":1},"cases":[` +
		`{"ac":"alpha/gavel/ac20-test.md","label":"conflict","goal":"ROOT-GOAL"},` +
		`{"ac":"alpha/gavel/ac21-test.md","label":"agreement"}]}`)
	out := w.okW([]string{"RECUE_FAKE_MODE=exit"}, "backtest", "--cases", p, "--judge")
	if !strings.Contains(out, "silent on 0 of 1 agreements") ||
		!strings.Contains(out, "verdict: inconclusive, since 2 listed cases with a candidate were not judged") {
		t.Errorf("failed calls:\n%s", out)
	}
	drop := `RECUE_FAKE_ANSWER={"finding":{"goal":"G9","ac_quote":"plan","goal_quote":"ROOT-GOAL","gap":"g",` +
		`"question":"q"}}`
	out = w.okW([]string{drop}, "backtest", "--cases", p, "--judge")
	if !strings.Contains(out, "silent on 0 of 1 agreements") || strings.Contains(out, "false warning") ||
		!strings.Contains(out, "verdict: inconclusive, since 2 listed cases with a candidate were not judged") {
		t.Errorf("dropped findings:\n%s", out)
	}
	out = w.okW(nil, "backtest", "--cases", p, "--judge", "--max-calls", "1")
	if !strings.Contains(out, "verdict: inconclusive, since 1 listed cases with a candidate were not judged") ||
		!strings.Contains(out, `not judged: agreement alpha/gavel/ac21-test.md: --max-calls 1 reached`) {
		t.Errorf("--max-calls:\n%s", out)
	}
	out = w.okW(nil, "backtest", "--cases", p, "--judge", "--max-calls", "0")
	if !strings.Contains(out, "goal in the top 5 1") || !strings.Contains(out, "named the right goal for 0 of 1") ||
		!strings.Contains(out, `not judged: conflict alpha/gavel/ac20-test.md, goal "ROOT-GOAL": --max-calls 0`) {
		t.Errorf("max-calls 0:\n%s", out)
	}
}

// AT22
func TestTheVerdictAndItsOutcomes(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.claudeSession("r1", ".", "cli", user(w.at(1), "@s85 ROOT-GOAL"), user(w.at(2), "@s83 OTHER-GOAL"),
		user(w.at(3), "UNRELATED-GOAL"))
	w.acSession("a1", 20, 10, "@ac first plan")
	w.acSession("a2", 21, 20, "@ac second plan")
	w.acSession("a3", 23, 30, "@k1 no candidate")
	both := w.cases(`{"pass":{"retrieved":1,"conflicts":1,"agreements":1},"cases":[` +
		`{"ac":"alpha/gavel/ac20-test.md","label":"conflict","goal":"ROOT-GOAL"},` +
		`{"ac":"alpha/gavel/ac21-test.md","label":"agreement"}]}`)
	// The judge warns only on the AC that says "first": pass.
	warnFirst := `RECUE_FAKE_ANSWER={"finding":{"goal":"G1","ac_quote":"first","goal_quote":"ROOT-GOAL","gap":"g",` +
		`"question":"q"}}`
	if out := w.okW([]string{warnFirst, "RECUE_FAKE_ANSWER_IF=@ac first"}, "backtest", "--cases", both,
		"--judge"); !strings.Contains(out, "verdict: pass") {
		t.Errorf("want pass:\n%s", out)
	}
	// The judge warns on both: a false warning, and fail.
	warn := `RECUE_FAKE_ANSWER={"finding":{"goal":"G1","ac_quote":"plan","goal_quote":"ROOT-GOAL","gap":"g",` +
		`"question":"q"}}`
	out := w.okW([]string{warn}, "backtest", "--cases", both, "--judge")
	for _, want := range []string{"named the right goal for 1 of 1 conflicts; silent on 0 of 1 agreements",
		"false warning: alpha/gavel/ac21-test.md, on the root session", "verdict: fail"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	// A finding on another goal is a miss.
	other := `RECUE_FAKE_ANSWER={"finding":{"goal":"G2","ac_quote":"plan","goal_quote":"OTHER-GOAL","gap":"g",` +
		`"question":"q"}}`
	out = w.okW([]string{other, "RECUE_FAKE_ANSWER_IF=@ac first"}, "backtest", "--cases", both, "--judge")
	if !strings.Contains(out, `finding on another goal: alpha/gavel/ac20-test.md, goal "ROOT-GOAL": the judge named`) ||
		!strings.Contains(out, "verdict: fail") {
		t.Errorf("another goal:\n%s", out)
	}
	// A goal not in the top 5, and an agreement with no candidate: only conflicts reach the judge.
	quiet := w.cases(`{"pass":{"retrieved":0,"conflicts":0,"agreements":0},"cases":[` +
		`{"ac":"alpha/gavel/ac20-test.md","label":"conflict","goal":"UNRELATED-GOAL"},` +
		`{"ac":"alpha/gavel/ac23-test.md","label":"agreement"}]}`)
	out = w.okW(nil, "backtest", "--cases", quiet, "--judge")
	if !strings.Contains(out, `goal not in the top 5: conflict alpha/gavel/ac20-test.md, goal "UNRELATED-GOAL": `+
		"not in the top 5") || !strings.Contains(out, "verdict: inconclusive, since no conflict or no agreement "+
		"reached the judge") {
		t.Errorf("one label judged:\n%s", out)
	}
	// Goal words that match no goal make the case a miss.
	none := w.cases(`{"pass":{"retrieved":0,"conflicts":0,"agreements":0},"cases":[` +
		`{"ac":"alpha/gavel/ac20-test.md","label":"conflict","goal":"NO-SUCH-GOAL"}]}`)
	if out := w.okW(nil, "backtest", "--cases", none); !strings.Contains(out,
		"no goal in the inputs holds these words") {
		t.Errorf("no goal:\n%s", out)
	}
}

// AT23
func TestGoalWordsMustNameOneGoalAndWindowsCount(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	twoACs(w)
	w.claudeSession("b1", "beta", "cli", user(w.at(2), "@s50 ROOT-GOAL again"))
	p := w.cases(`{"pass":{"retrieved":0,"conflicts":0,"agreements":0},"cases":[` +
		`{"ac":"alpha/gavel/ac20-test.md","label":"conflict","goal":"ROOT-GOAL"}]}`)
	_, errs, code := w.run(nil, "backtest", "--cases", p)
	if code != 1 || !strings.Contains(errs, `case alpha/gavel/ac20-test.md: the goal words "ROOT-GOAL" match 2 goals`) ||
		w.embedRuns() != 0 {
		t.Errorf("two goals: exit %d, %s", code, errs)
	}
	// A goal's second window and an AC's second window each count.
	w2 := newWatchWorld(t, true)
	w2.claudeSession("r1", ".", "cli", user(w2.at(1), "@split @s88 WINDOW-GOAL"))
	w2.acSession("a1", 20, 10, "@split @ac plan")
	if out := w2.okW(nil, "backtest"); !strings.Contains(out, "0.880 the root session r1") {
		t.Errorf("windows:\n%s", out)
	}
}

// A session in a folder inside a larger repository reads the repository's plan.md, not the folder's.
func TestAFolderInsideARepositoryReadsTheRepositoryPlan(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	write(t, filepath.Join(w.root, "plan.md"), "# Plan\n\n### Open\n\n- IE1: @s90 ROOT-IDEA\n")
	write(t, filepath.Join(w.root, "web", "plan.md"), "# Plan\n\n### Open\n\n- IE1: @s91 WEB-IDEA\n")
	w.git(w.root, "init", "-q")
	w.git(w.root, "add", "plan.md", "web/plan.md")
	cmd := exec.Command("git", "-C", w.root, "commit", "-q", "-m", "plans")
	cmd.Env = append(append([]string{}, w.env...), "GIT_COMMITTER_DATE="+w.at(0), "GIT_AUTHOR_DATE="+w.at(0))
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("commit: %v %s", err, b)
	}
	w.claudeSession("s1", "web", "cli", reply(w.at(0), "@s10 noted"))
	w.acSession("a1", 20, 10, "@ac plan")
	if out := w.okW(nil, "backtest"); !strings.Contains(out, "ROOT-IDEA") || strings.Contains(out, "WEB-IDEA") ||
		strings.Contains(out, "incomplete") {
		t.Errorf("plans:\n%s", out)
	}
}

// AT1: a backlog.md idea committed before an AC is cited as a backlog idea in a backtest.
func TestBacktestCitesABacklogIdea(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	beta := filepath.Join(w.root, "beta")
	must(t, os.Remove(filepath.Join(beta, "plan.md")))
	write(t, filepath.Join(beta, "backlog.md"), "# Backlog\n\n### Open\n\n- IE4: @s90 BETA-IDEA\n")
	w.commitAt(beta, "backlog", w.at(0))
	w.claudeSession("beta-reader", "beta", "cli", reply(w.at(0), "@s10 noted"))
	w.acSession("a1", 1, 30, "@ac plan")
	if out := w.okW(nil, "backtest"); !strings.Contains(out, "beta backlog IE4") || strings.Contains(out, "incomplete") {
		t.Errorf("backtest:\n%s", out)
	}
}

// AT2: with both files, a backtest reads only backlog.md; an idea added to plan.md meanwhile never appears.
func TestBacktestReadsOnlyTheBacklog(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	beta := filepath.Join(w.root, "beta")
	must(t, os.Remove(filepath.Join(beta, "plan.md")))
	write(t, filepath.Join(beta, "backlog.md"), "# Backlog\n\n### Open\n\n- IE4: @s90 BETA-IDEA\n")
	write(t, filepath.Join(beta, "plan.md"), "# Plan\n")
	w.commitAt(beta, "both", w.at(0))
	write(t, filepath.Join(beta, "plan.md"), "# Plan\n\n### Open\n\n- IE5: @s95 PLAN-IDEA\n")
	w.commitAt(beta, "plan idea", w.at(1))
	w.claudeSession("beta-reader", "beta", "cli", reply(w.at(0), "@s10 noted"))
	w.acSession("a1", 1, 30, "@ac plan")
	if out := w.okW(nil, "backtest"); !strings.Contains(out, "beta backlog IE4") || strings.Contains(out, "PLAN-IDEA") ||
		strings.Contains(out, "IE5") {
		t.Errorf("backtest:\n%s", out)
	}
}

// Typed words are kept: one that begins as a wrapper's word does, and words beside a tool result, whose write
// still counts.
func TestTypedWordsAreKept(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.claudeSession("r1", ".", "cli", user(w.at(1), "Caveat: @s85 CAVEAT-GOAL"),
		user(w.at(2), "[Request interrupted by user] @s95"))
	p := acPathIn(w, 20)
	beside := toolResult(w.at(11), "x", false)
	beside["message"].(rec)["content"] = append(beside["message"].(rec)["content"].([]rec),
		rec{"type": "text", "text": "@s84 BESIDE-GOAL"})
	w.claudeSession("a1", "alpha", "cli", toolUse(w.at(10), "x", "Write", rec{"file_path": p, "content": "@ac one"}),
		beside)
	w.acSession("a2", 21, 20, "@ac two")
	out := w.okW(nil, "backtest")
	if !strings.Contains(out, "alpha/gavel/ac20-test.md, written") || !strings.Contains(out, "CAVEAT-GOAL") ||
		!strings.Contains(out, "BESIDE-GOAL") || strings.Contains(out, "0.95") {
		t.Errorf("typed words:\n%s", out)
	}
}

// Only a session the user types in gives ACs, in any folder.
func TestOnlyInteractiveSessionsGiveACs(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.claudeSession("r1", ".", "cli", user(w.at(1), "@s85 ROOT-GOAL"))
	write := func(sid, cwd, entrypoint string, n int) {
		w.claudeSession(sid, cwd, entrypoint, toolUse(w.at(10), "x", "Write", rec{"file_path": acPathIn(w, n),
			"content": "@ac x"}), toolResult(w.at(10), "x", false), user(w.at(11), "next"))
	}
	write("b1", "beta", "cli", 31)
	write("s1", "alpha", "sdk-cli", 32)
	write("a1", "alpha", "cli", 33)
	out := w.okW(nil, "backtest")
	if !strings.Contains(out, "ac31-test.md, written") || strings.Contains(out, "ac32") || !strings.Contains(out, "ac33-test.md, written") ||
		strings.Contains(out, "incomplete") {
		t.Errorf("sessions:\n%s", out)
	}
}

// One goal holds one place in the top 5, and goal words across a chunk's edge are found.
func TestOneGoalHoldsOnePlace(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	var long strings.Builder
	for i := range 6 {
		fmt.Fprintf(&long, "@s90 LONG-GOAL part %d ", i)
		for j := range 230 {
			fmt.Fprintf(&long, "w%04d ", i*1000+j)
		}
	}
	chunks := watch.Chunks(long.String())
	first, last := strings.Fields(chunks[0]), strings.Fields(chunks[1])
	edge := first[len(first)-1] + " " + last[0]
	w.claudeSession("r1", ".", "cli", user(w.at(1), long.String()), user(w.at(2), "@s81 G81"), user(w.at(3), "@s82 G82"),
		user(w.at(4), "@s83 G83"), user(w.at(5), "@s84 G84"))
	w.acSession("a1", 20, 10, "@ac plan")
	p := w.cases(`{"pass":{"retrieved":1,"conflicts":0,"agreements":0},"cases":[` +
		`{"ac":"alpha/gavel/ac20-test.md","label":"conflict","goal":"` + edge + `"}]}`)
	out := w.okW(nil, "backtest", "--cases", p)
	if len(chunks) < 6 || strings.Count(out, "LONG-GOAL") != 1 || !strings.Contains(out, "G81") ||
		!strings.Contains(out, "goal in the top 5 1") {
		t.Errorf("%d chunks:\n%s", len(chunks), out)
	}
}

// Ideas below a very long plan.md line are read.
func TestALongPlanLineHidesNoIdea(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	write(t, filepath.Join(w.root, "plan.md"), "# Plan\n\n"+strings.Repeat("x", 5<<20)+"\n\n### Open\n\n- IE1: @s90 LATE-IDEA\n")
	// A session in the root, made a work tree, makes its plan a source.
	w.git(w.root, "init", "-q")
	w.claudeSession("r0", ".", "cli", reply(w.at(0), "@s10 noted"))
	w.acSession("a1", 20, 10, "@ac plan")
	// The root's working tree is dated by the run, so a version written now sees it.
	w.claudeSession("a2", "alpha", "cli", toolUse(time.Now().Add(time.Hour).Format(time.RFC3339), "x", "Write",
		rec{"file_path": acPathIn(w, 21), "content": "@ac later"}), toolResult(time.Now().Add(time.Hour).Format(time.RFC3339),
		"x", false))
	if out := w.okW(nil, "backtest"); !strings.Contains(out, "LATE-IDEA") {
		t.Errorf("long line:\n%s", out)
	}
}

// An AC past the judge's limit is not judged.
func TestALongACIsNotJudged(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.claudeSession("r1", ".", "cli", user(w.at(1), "@s85 ROOT-GOAL"))
	w.acSession("a1", 20, 10, "@ac "+strings.Repeat("word ", 11000))
	out := w.okW(nil, "backtest", "--judge")
	if len(w.calls()) != 0 || !strings.Contains(out, "not judged: the AC is longer than the judge's limit") {
		t.Errorf("long AC:\n%s", out)
	}
}

// A write without its text is not rebuilt, and the earliest time read is the earliest in any order.
func TestAWriteWithoutItsTextIsNotRebuilt(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, true)
	w.claudeSession("r1", ".", "cli", user(w.at(5), "@s85 LATER-GOAL"), user(w.at(1), "@s84 EARLIER-GOAL"))
	w.claudeSession("a1", "alpha", "cli", toolUse(w.at(10), "x", "Write", rec{"file_path": acPathIn(w, 20)}),
		toolResult(w.at(10), "x", false), user(w.at(11), "next"))
	out := w.okW(nil, "backtest")
	if !strings.Contains(out, "alpha/gavel/ac20-test.md: not rebuilt") ||
		!strings.Contains(out, "earliest transcript read: "+w.t0.Add(time.Minute).Local().Format("2006-01-02 15:04")) {
		t.Errorf("no text:\n%s", out)
	}
}
