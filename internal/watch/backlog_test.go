package watch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// commitAll commits every change in repo with both dates at t.
func commitAll(t *testing.T, repo string, at time.Time) {
	t.Helper()
	for _, args := range [][]string{{"add", "-A"}, {"-c", "user.name=fixture", "-c", "user.email=fixture@invalid",
		"commit", "-q", "--allow-empty", "-m", "fixture"}} {
		cmd := Git(append([]string{"-C", repo}, args...)...)
		ts := at.Format(time.RFC3339)
		cmd.Env = append(cmd.Env, "GIT_COMMITTER_DATE="+ts, "GIT_AUTHOR_DATE="+ts)
		if out, e := cmd.CombinedOutput(); e != nil {
			t.Fatal(e, string(out))
		}
	}
}

// AT3: history runs across the rename, in a source folder inside a larger repository with its own root backlog.
func TestBacklogHistoryRunsAcrossTheRename(t *testing.T) {
	t.Parallel()
	_, repo := workTree(t)
	app := filepath.Join(repo, "app")
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	writeFile(t, filepath.Join(repo, "backlog.md"), "# Root Backlog\n\n- IE9: root idea\n")
	writeFile(t, filepath.Join(app, "plan.md"), "# App Plan\n\n- IE1: first idea\n- IE2: second idea\n")
	commitAll(t, repo, at(0))
	if e := os.Remove(filepath.Join(app, "plan.md")); e != nil {
		t.Fatal(e)
	}
	writeFile(t, filepath.Join(app, "backlog.md"), "# App Backlog\n\n- IE1: first idea\n- IE2: second idea\n")
	commitAll(t, repo, at(1))
	writeFile(t, filepath.Join(app, "plan.md"), "# App Plan\n\n- IE3: stray idea\n")
	commitAll(t, repo, at(2))
	writeFile(t, filepath.Join(app, "backlog.md"), "# App Backlog\n\n- IE1: first idea\n")
	commitAll(t, repo, at(3))
	es, err := BacklogEntries(app, at(4))
	if err != nil {
		t.Fatal(err)
	}
	type got struct {
		kind, idea, text string
		time             time.Time
	}
	want := []got{{KindIdea, "IE1", "- IE1: first idea", at(0)}, {KindIdea, "IE2", "- IE2: second idea", at(0)},
		{KindWithdrawal, "IE2", "IE2 was removed from the backlog", at(3)}}
	if len(es) != len(want) {
		t.Fatalf("got %d entries: %+v", len(es), es)
	}
	for i, w := range want {
		e := es[i]
		if e.Kind != w.kind || e.Idea != w.idea || e.Text != w.text || !e.Time.Equal(w.time) {
			t.Errorf("entry %d: got %s %s %q %s; want %+v", i, e.Kind, e.Idea, e.Text, e.Time, w)
		}
	}
	if s := es[0].Source(); !strings.Contains(s, app+" backlog IE1, ") {
		t.Errorf("citation: %s", s)
	}
}

// AT2: with both files, only backlog.md is read, in history, in live state and at delivery.
func TestBacklogWinsOverPlan(t *testing.T) {
	t.Parallel()
	root, work := workTree(t)
	other := filepath.Join(root, "other")
	if out, err := Git("init", "-q", other).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	now := time.Now().Add(-time.Hour).Truncate(time.Second)
	writeFile(t, filepath.Join(other, "backlog.md"), "# Backlog\n\n- IE1: backlog idea\n")
	writeFile(t, filepath.Join(other, "plan.md"), "# Plan\n")
	commitAll(t, other, now)
	writeFile(t, filepath.Join(other, "plan.md"), "# Plan\n\n- IE2: plan idea\n")
	commitAll(t, other, now.Add(time.Minute))
	ideas := func(es []Entry) string {
		var ids []string
		for _, e := range es {
			if e.Repo == other {
				ids = append(ids, e.Kind+" "+e.Idea)
			}
		}
		return strings.Join(ids, ",")
	}
	es, err := BacklogEntries(other, time.Now())
	if err != nil || ideas(es) != "idea IE1" {
		t.Fatalf("history: %v %s", err, ideas(es))
	}
	home := t.TempDir()
	scope := NewScope(true)
	start := freshLive()
	start.Trail = []Version{{Text: "other version", Time: time.Now(), Repo: other, Writer: work}}
	d, err := Refresh(start, home, home, scope, new(countingEmbed), time.Now())
	if err != nil || ideas(d.TrailEntries) != "idea IE1" {
		t.Fatalf("first refresh: %v %s", err, ideas(d.TrailEntries))
	}
	writeFile(t, filepath.Join(other, "plan.md"), "# Plan\n\n- IE2: plan idea\n- IE3: later plan idea\n")
	d, err = Refresh(d, home, home, scope, new(countingEmbed), time.Now())
	if err != nil || ideas(d.TrailEntries) != "idea IE1" {
		t.Fatalf("later refresh: %v %s", err, ideas(d.TrailEntries))
	}
	ref := func(id, text string) GoalRef {
		return GoalRef{Kind: KindIdea, Repo: other, Idea: id, Hash: textHash(text)}
	}
	if !ref("IE1", "- IE1: backlog idea").Current(scope, time.Now()) ||
		ref("IE2", "- IE2: plan idea").Current(scope, time.Now()) {
		t.Fatal("Current read the wrong file")
	}
}

// AT4: the running service keeps ideas through the rename; a later edit gives one entry dated by backlog.md.
func TestLiveKeepsIdeasThroughTheRename(t *testing.T) {
	t.Parallel()
	root, work := workTree(t)
	other := filepath.Join(root, "other")
	if out, err := Git("init", "-q", other).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	writeFile(t, filepath.Join(other, "plan.md"), "# Plan\n\n- IE1: Ask before removing the preview.\n")
	home := t.TempDir()
	scope := NewScope(true)
	start := freshLive()
	start.Trail = []Version{{Text: "other version", Time: time.Now(), Repo: other, Writer: work}}
	d, err := Refresh(start, home, home, scope, new(countingEmbed), time.Now())
	if err != nil || len(d.TrailEntries) != 1 {
		t.Fatalf("first refresh: %v %d", err, len(d.TrailEntries))
	}
	if e := os.Rename(filepath.Join(other, "plan.md"), filepath.Join(other, "backlog.md")); e != nil {
		t.Fatal(e)
	}
	first := d.TrailEntries[0]
	d, err = Refresh(d, home, home, scope, new(countingEmbed), time.Now())
	if err != nil || len(d.TrailEntries) != 1 || d.TrailEntries[0].ID != first.ID || !d.TrailEntries[0].Time.Equal(first.Time) {
		t.Fatalf("the rename changed the ideas: %v %+v", err, d.TrailEntries)
	}
	writeFile(t, filepath.Join(other, "backlog.md"), "# Backlog\n\n- IE1: Ask before removing the draft.\n")
	edited := time.Now().Add(-time.Minute).Truncate(time.Second)
	if e := os.Chtimes(filepath.Join(other, "backlog.md"), edited, edited); e != nil {
		t.Fatal(e)
	}
	d, err = Refresh(d, home, home, scope, new(countingEmbed), time.Now())
	if err != nil || len(d.TrailEntries) != 2 {
		t.Fatalf("edit: %v %+v", err, d.TrailEntries)
	}
	if e := d.TrailEntries[1]; e.Kind != KindIdea || !strings.Contains(e.Text, "draft") || !e.Time.Equal(edited) {
		t.Fatalf("edit entry: %+v", e)
	}
}

// AT4: a rename that lands between choosing plan.md and reading it reads backlog.md, so nothing is withdrawn.
func TestARenameDuringTheReadReadsTheBacklog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "plan.md"), "- IE1: kept idea\n")
	moved := false
	name, b, err := readBacklog(dir, func(name string) ([]byte, error) {
		if name == "plan.md" && !moved {
			moved = true
			if e := os.Rename(filepath.Join(dir, "plan.md"), filepath.Join(dir, "backlog.md")); e != nil {
				t.Fatal(e)
			}
		}
		return os.ReadFile(filepath.Join(dir, name))
	})
	if err != nil || name != "backlog.md" || parseIdeas(string(b))["IE1"] != "- IE1: kept idea" {
		t.Fatalf("got %s %q %v", name, b, err)
	}
}

// A committed backlog.md that is not a regular file holds no ideas, and plan.md is not read in its place.
func TestACommittedBacklogFolderHoldsNoIdeas(t *testing.T) {
	t.Parallel()
	_, repo := workTree(t)
	writeFile(t, filepath.Join(repo, "backlog.md", "- IE7: draft"), "x\n")
	writeFile(t, filepath.Join(repo, "plan.md"), "- IE2: plan idea\n")
	commitAll(t, repo, time.Now().Add(-time.Hour).Truncate(time.Second))
	es, err := BacklogEntries(repo, time.Now())
	if err != nil || len(es) != 0 {
		t.Fatalf("got %v %+v", err, es)
	}
}

// An old plan.md that Git cannot read after the rename is named in the error, not today's backlog.md.
func TestAnUnreadableOldPlanIsNamed(t *testing.T) {
	t.Parallel()
	_, repo := workTree(t)
	t0 := time.Now().Add(-time.Hour).Truncate(time.Second)
	writeFile(t, filepath.Join(repo, "plan.md"), "- IE1: old idea\n")
	commitAll(t, repo, t0)
	if e := os.Rename(filepath.Join(repo, "plan.md"), filepath.Join(repo, "backlog.md")); e != nil {
		t.Fatal(e)
	}
	commitAll(t, repo, t0.Add(time.Minute))
	out, err := Git("-C", repo, "rev-parse", "HEAD~1:plan.md").Output()
	if err != nil {
		t.Fatal(err)
	}
	blob := strings.TrimSpace(string(out))
	if e := os.Remove(filepath.Join(repo, ".git", "objects", blob[:2], blob[2:])); e != nil {
		t.Fatal(e)
	}
	_, err = BacklogEntries(repo, time.Now())
	if err == nil || !strings.HasPrefix(err.Error(), filepath.Join(repo, "plan.md")+" in commit ") {
		t.Fatalf("error: %v", err)
	}
}

// AT4: a rename and a new plan.md that both land between choosing plan.md and reading it still read backlog.md.
func TestARenameAndANewPlanDuringTheReadReadTheBacklog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "plan.md"), "- IE1: kept idea\n")
	moved := false
	name, b, err := readBacklog(dir, func(name string) ([]byte, error) {
		if name == "plan.md" && !moved {
			moved = true
			if e := os.Rename(filepath.Join(dir, "plan.md"), filepath.Join(dir, "backlog.md")); e != nil {
				t.Fatal(e)
			}
			writeFile(t, filepath.Join(dir, "plan.md"), "- IE3: stray idea\n")
		}
		return os.ReadFile(filepath.Join(dir, name))
	})
	if ideas := parseIdeas(string(b)); err != nil || name != "backlog.md" || len(ideas) != 1 || ideas["IE1"] == "" {
		t.Fatalf("got %s %q %v", name, b, err)
	}
}
