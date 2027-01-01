package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/queone/recue/internal/watch"
)

// rescanEvery is how often the follower reads every transcript, for what file events miss.
const rescanEvery = 30 * time.Second

// following is the service's view of the sessions it follows. Only points are saved, in the live store.
type following struct {
	points  map[string]watch.FollowPoint
	seen    map[string]fileStamp
	running map[string]watch.Running
	// cutoff is the end of the first completed scan. A turn that ended before it is history.
	cutoff time.Time
	last   time.Time
	rescan time.Duration
	notify *watch.Notifier
}

type fileStamp struct {
	size, ino int64
	mod       time.Time
}

func stampOf(st os.FileInfo) fileStamp {
	s := fileStamp{size: st.Size(), mod: st.ModTime()}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		s.ino = int64(sys.Ino)
	}
	return s
}

// newFollowing loads the saved points. RECUE_RESCAN sets the rescan interval and RECUE_FILE_EVENTS=off turns
// file events off; tests use both.
func (r *runner) newFollowing() (*following, error) {
	d, err := r.disk.Read()
	if err != nil {
		return nil, err
	}
	f := &following{points: map[string]watch.FollowPoint{}, seen: map[string]fileStamp{}, running: map[string]watch.Running{}, rescan: rescanEvery}
	maps.Copy(f.points, d.Follow)
	if v, err := time.ParseDuration(os.Getenv("RECUE_RESCAN")); err == nil && v > 0 {
		f.rescan = v
	}
	if os.Getenv("RECUE_FILE_EVENTS") != "off" {
		f.notify, _ = watch.NewNotifier()
	}
	return f, nil
}

// due reports whether a scan should run now: a file event came, or the rescan interval passed.
func (f *following) due() bool {
	if f.notify != nil {
		select {
		case <-f.notify.C:
			return true
		default:
		}
	}
	return time.Since(f.last) >= f.rescan
}

// runningFile reports whether a transcript's name holds the ID of a running session: Claude names it
// ID.jsonl, Codex rollout-TIME-ID.jsonl.
func (f *following) runningFile(path string) bool {
	name := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	for id := range f.running {
		if id != "" && strings.HasSuffix(name, id) {
			return true
		}
	}
	return false
}

// relevant reports whether a running session's start folder or latest folder is an allowed repository.
func (f *following) relevant(r *runner, scope watch.Scope) bool {
	for _, p := range f.points {
		if _, ok := f.running[p.Session]; !ok || p.Session == "" {
			continue
		}
		for _, folder := range []string{p.Launch, p.Folder} {
			if folder != "" && scope.Allows(scope.RepoOf(r.root, folder)) {
				return true
			}
		}
	}
	return false
}

// scan reads the new lines of each changed transcript and acts on the events they record.
func (r *runner) scan(f *following, log timingLog) error {
	defer func() { f.last = time.Now() }()
	scope, err := r.scope()
	if err != nil {
		return nil
	}
	// Running sessions are read first, so a session found with its first event has its source.
	f.running = map[string]watch.Running{}
	for _, run := range watch.RunningSessions(r.claudeHome, r.codexHome) {
		f.running[run.ID] = run
	}
	allowed := map[string]bool{}
	inScope := func(folder string) bool {
		ok, seen := allowed[folder]
		if !seen {
			ok = scope.Allows(scope.RepoOf(r.root, folder))
			allowed[folder] = ok
		}
		return ok
	}
	files, folders, err := watch.FollowFiles(r.claudeHome, r.codexHome)
	if err != nil {
		log.add("follow: listing transcripts failed: %v", err)
	}
	since := time.Now().Add(-watch.Retention)
	listed := map[string]bool{}
	changed := map[string]watch.FollowPoint{}
	for path, p := range f.points {
		// A narrower grant removes saved text that is now outside it, before any new line can use it.
		if p.Prune(inScope) {
			changed[path] = p
			f.points[path] = p
		}
	}
	watched := []string{}
	mods := map[string]time.Time{}
	for _, path := range files {
		listed[path] = true
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		point, have := f.points[path]
		if !have && st.ModTime().Before(since) && !f.runningFile(path) {
			continue
		}
		mods[path] = st.ModTime()
		stamp := stampOf(st)
		if old, ok := f.seen[path]; ok && old == stamp {
			continue
		}
		next, events, _, err := watch.ReadNew(path, point, inScope)
		if err != nil && !errors.Is(err, watch.ErrInvalidLine) {
			log.add("follow %s: %v", filepath.Base(path), err)
			continue
		}
		if err != nil {
			log.add("follow %s: %v", filepath.Base(path), err)
		}
		for _, ev := range history(events, f.cutoff) {
			if err = r.handle(f, ev, scope, log); err != nil {
				return err
			}
		}
		f.seen[path] = stamp
		f.points[path], changed[path] = next, next
	}
	for _, path := range files {
		p := f.points[path]
		if _, run := f.running[p.Session]; run && p.Session != "" || time.Since(mods[path]) < time.Hour {
			watched = append(watched, path)
		}
	}
	var dropped []string
	for path := range f.points {
		if !listed[path] {
			if st, err := os.Stat(path); err != nil || st.ModTime().Before(since) {
				dropped = append(dropped, path)
				delete(f.points, path)
				delete(f.seen, path)
			}
		}
	}
	if len(changed)+len(dropped) > 0 {
		// A checkpoint is saved only after its events were acted on.
		if err := r.disk.Update(func(d *watch.LiveData) error {
			if d.Follow == nil {
				d.Follow = map[string]watch.FollowPoint{}
			}
			maps.Copy(d.Follow, changed)
			for _, path := range dropped {
				delete(d.Follow, path)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if f.notify != nil {
		f.notify.Watch(append(watchFolders(r.claudeHome, r.codexHome, folders), watched...))
	}
	if f.cutoff.IsZero() {
		f.cutoff = time.Now()
	}
	return nil
}

// history drops the events of each turn that ended before cutoff: they give no judge call. Before the first
// scan completes, cutoff is zero and every turn that has ended is history.
func history(events []watch.Signal, cutoff time.Time) []watch.Signal {
	last := -1
	for i, ev := range events {
		if ev.Hook.Event == "Stop" && (cutoff.IsZero() || ev.At.Before(cutoff)) {
			last = i
		}
	}
	return events[last+1:]
}

// watchFolders lists the folders where session files, transcripts and writer locks appear: projects names
// each Claude project folder the scope allows.
func watchFolders(claude, codex string, projects []string) []string {
	dirs := map[string]bool{filepath.Join(claude, "projects"): true, filepath.Join(claude, "sessions"): true,
		filepath.Join(codex, "sessions"): true, filepath.Join(codex, "thread-writer-locks"): true}
	now := time.Now()
	for _, layout := range []string{"2006", "2006/01", "2006/01/02"} {
		dirs[filepath.Join(codex, "sessions", now.Format(layout))] = true
	}
	for _, dir := range projects {
		dirs[dir] = true
	}
	out := make([]string, 0, len(dirs))
	for dir := range dirs {
		out = append(out, dir)
	}
	slices.Sort(out)
	return out
}

// handle acts on one event. A turn end is recorded in the
// session's receipt, with the event, before it is judged, so a restart judges it once. An event the store
// fails to record pauses it; the next prompt recovers from the transcripts.
func (r *runner) handle(f *following, ev watch.Signal, scope watch.Scope, log timingLog) error {
	repo := scope.RepoOf(r.root, ev.Hook.Cwd)
	if !scope.Allows(repo) {
		return nil
	}
	ev.Writer = repo
	if run, ok := f.running[ev.Hook.ID]; ok {
		ev.Source = run.Source
	}
	if ev.Hook.Event == "Stop" {
		fresh, err := r.receiveStop(ev, repo)
		if err != nil || !fresh {
			return err
		}
	}
	started := time.Now()
	line := []string{fmt.Sprintf("%s %s session %s turn %q: follow", ev.Hook.Event, ev.Client, ev.Hook.ID, ev.Hook.Turn)}
	oe := r.observe(ev, func(step string) watch.LiveStore {
		d := r.disk
		d.Trace = func(t watch.Timing) { line = append(line, fmt.Sprintf("%s %s", step, t)) }
		return d
	})
	if oe != nil {
		line = append(line, "error "+oe.Error())
		if pe := r.disk.Pause(repo, oe); pe != nil {
			line = append(line, "pause failed "+pe.Error())
		}
	}
	log.add("%s; done after %s", strings.Join(line, "; "), since(started))
	return nil
}

// receiveStop records a turn end in its session's receipt. fresh is false for a turn end recorded before. A note
// that still waited in the receipt is late. When only that cannot be saved, the error ends the service, and the next
// start makes the note late and judges the recorded turn.
func (p pilot) receiveStop(sig watch.Signal, repo string) (fresh bool, err error) {
	waiting := ""
	err = p.receipt(sig.Client, sig.Hook.ID, func(r *turnReceipt) error {
		key := turnKey(sig)
		if key == r.Key || !sig.At.After(r.Stop) {
			return errUnchanged
		}
		if r.Status == "ready" {
			waiting = r.Notice
		}
		event := sig
		*r = turnReceipt{Client: sig.Client, Session: sig.Hook.ID, Repo: repo, Key: key, Stop: sig.At, Status: "pending", Event: &event}
		fresh = true
		return nil
	})
	if errors.Is(err, errUnchanged) {
		err = nil
	}
	if err == nil && waiting != "" {
		_, err = p.settleFinding(waiting, noteLate)
	}
	return fresh, err
}

// requeuePending gives each turn end that was recorded but not judged when the service stopped to the event
// queue again. The judge's claim keeps a turn from a second call.
func (p pilot) requeuePending() error {
	files, err := filepath.Glob(filepath.Join(p.inboxDir(), "*.json"))
	if err != nil {
		return err
	}
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var rec turnReceipt
		if json.Unmarshal(b, &rec) != nil || rec.Status != "pending" || rec.Event == nil {
			continue
		}
		if err = p.enqueue(*rec.Event); err != nil {
			return err
		}
	}
	return nil
}
