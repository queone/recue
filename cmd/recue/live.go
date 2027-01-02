package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/queone/recue/internal/embed"
	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/watch"
)

func serviceSocket(dir string) string {
	return filepath.Join("/tmp", fmt.Sprintf("recue-%d-%s", os.Getuid(), notes.RootKey(dir)), "live.sock")
}

// stopService stops the service behind socket, once it is sure which process that is. A service that is not
// running is no error.
func stopService(socket string) error {
	path := filepath.Join(filepath.Dir(socket), "owner")
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	take := func() error { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) }
	if err = take(); !errors.Is(err, syscall.EWOULDBLOCK) {
		return err
	}
	var pid int
	if _, err = fmt.Fscan(f, &pid); err != nil || pid <= 1 {
		return errors.New("cannot identify the process of the running watch-service")
	}
	stop, err := watcherSignal(socket, pid)
	if err != nil {
		if e := take(); e == nil {
			return nil
		}
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	number := strconv.Itoa(pid)
	command, err := exec.CommandContext(ctx, "ps", "-p", number, "-o", "command=").Output()
	args := strings.TrimSpace(string(command))
	exe, ok := strings.CutSuffix(args, " watch-service")
	thisExe, _ := os.Executable()
	if err != nil || !ok || (exe != thisExe && filepath.Base(exe) != "recue") {
		if err = take(); err == nil {
			return nil
		}
		return errors.New("the process that holds the lock is not a verified recue watch-service")
	}
	lsof, lookup := exec.LookPath("lsof")
	if lookup != nil {
		lsof = "/usr/sbin/lsof"
	}
	holders, err := exec.CommandContext(ctx, lsof, "-t", "-a", "-p", number, "--", path).Output()
	if err != nil || strings.TrimSpace(string(holders)) != number {
		if err = take(); err == nil {
			return nil
		}
		return errors.New("cannot verify which process holds the watch-service lock")
	}
	if err = take(); !errors.Is(err, syscall.EWOULDBLOCK) {
		return err
	}
	if err = stop(); err != nil {
		if e := take(); e == nil {
			return nil
		}
		return err
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if err = take(); !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
	return errors.New("the running recue watch-service still holds its lock; stop it and retry")
}

type pilot struct {
	setup
	disk   watch.LiveStore
	socket string
}

// liveSetup gives the store, watch/store in the state folder, and the service's socket.
func liveSetup() (pilot, error) {
	ws, e := watchSetup()
	if e != nil {
		return pilot{}, e
	}
	dir := filepath.Join(ws.state, "watch", "store")
	return pilot{ws, watch.LiveStore{Dir: dir}, serviceSocket(dir)}, nil
}

// scope reads the saved choice. An error means that observation is off.
func (p pilot) scope() (watch.Scope, error) { return watch.LoadScope(p.state) }

// choiceStamp names the version of the saved choice's file. Any write between two reads, such as off and then
// on again, gives another stamp.
func (p pilot) choiceStamp() string {
	info, err := os.Stat(filepath.Join(p.state, watch.ChoiceFile))
	if err != nil {
		return ""
	}
	var inode uint64
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		inode = st.Ino
	}
	return fmt.Sprint(inode, info.Size(), info.ModTime().UnixNano())
}

// graceTime is how long the service stays with no recue mcp program connected, no followed session running and no
// job, so a session that opens soon finds it.
const graceTime = 30 * time.Second

// greeting is the byte with which the service takes a connection. A connection that closes without it reached a
// service that was stopping.
const greeting byte = 1

// observes reports whether observation is on.
func (p pilot) observes() bool {
	scope, err := p.scope()
	return err == nil && scope.On
}

// errOff ends a job that finds observation turned off. It is no failure.
var errOff = errors.New("observation is off")

// startService starts exe's watch service as a process of its own, in no terminal and no session of the caller. A
// second service exits at once. ended gives the process's result, if the caller lives that long.
func startService(exe string) (ended <-chan error, err error) {
	cmd := exec.Command(exe, "watch-service")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return done, nil
}

func privateEndpoint(socket string) error {
	dir := filepath.Dir(socket)
	if e := os.Mkdir(dir, 0700); e != nil && !errors.Is(e, os.ErrExist) {
		return e
	}
	st, e := os.Lstat(dir)
	if e != nil {
		return e
	}
	if !st.IsDir() || st.Mode().Perm() != 0700 || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return errors.New("watcher socket directory must be private and owned by the user")
	}
	st, e = os.Lstat(socket)
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	if st.Mode()&os.ModeSocket == 0 || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return errors.New("watcher endpoint is not the user's socket")
	}
	return nil
}

// slowStep is the shortest store transaction of the service's own that the timing log keeps.
const slowStep = 100 * time.Millisecond

// timingLog keeps the timing of each followed event and slow store transaction, and each push,
// in the store's folder. Two files of at most timingLimit bytes each hold the latest lines.
type timingLog struct {
	path string
}

const timingLimit = 64 << 10

func (l timingLog) add(format string, args ...any) {
	if st, e := os.Stat(l.path); e == nil && st.Size() >= timingLimit {
		_ = os.Rename(l.path, l.path+".1")
	}
	f, e := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return
	}
	defer f.Close()
	line := time.Now().Format("2006-01-02 15:04:05.000 MST") + " " + fmt.Sprintf(format, args...)
	if len(line) > 1024 {
		line = line[:1024]
	}
	_, _ = f.WriteString(line + "\n")
}
func since(t time.Time) string { return time.Since(t).Round(time.Millisecond).String() }

type runner struct {
	judges sync.Mutex
	pilot
	lock sync.Mutex
	jobs atomic.Int32
	// conns counts the connected recue mcp programs.
	conns atomic.Int32
	// waits holds the reason last logged for each note that waits, by its finding's ID.
	waits sync.Map
}

// hold keeps a recue mcp program's connection until either side closes it.
func (r *runner) hold(con net.Conn, log timingLog) {
	log.add("recue mcp connected: %d", r.conns.Add(1))
	go func() {
		defer func() { log.add("recue mcp left: %d", r.conns.Add(-1)) }()
		defer con.Close()
		con.SetWriteDeadline(time.Now().Add(time.Second))
		if _, err := con.Write([]byte{greeting}); err == nil {
			_, _ = io.Copy(io.Discard, con)
		}
	}()
}

func (p pilot) serve() error {
	if s, e := p.scope(); e != nil || !s.On {
		return e
	}
	if e := os.MkdirAll(p.disk.Dir, 0700); e != nil {
		return e
	}
	sockDir := filepath.Dir(p.socket)
	if err := privateEndpoint(p.socket); err != nil {
		return err
	}
	f, e := os.OpenFile(filepath.Join(sockDir, "owner"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		if errors.Is(e, syscall.EWOULDBLOCK) {
			return nil
		}
		return e
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	// The owner file names the service's process, for whoever must stop it.
	if e = f.Truncate(0); e == nil {
		_, e = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	if e != nil {
		return e
	}
	// One evidence cache serves every copy of the store value below, the traced ones included.
	p.disk.Cache = watch.NewEvidenceCache()
	r := runner{pilot: p}
	log := timingLog{path: filepath.Join(p.disk.Dir, "timings")}
	// traced gives a copy of the store that logs each slow transaction under step.
	traced := func(step string) watch.LiveStore {
		d := p.disk
		d.Trace = func(t watch.Timing) {
			if t.Wait+t.Load+t.Change+t.Save >= slowStep {
				log.add("%s: %s", step, t)
			}
		}
		return d
	}
	// A previous process's open stops cannot be used to publish a result, so a session record with one ends here.
	// Another keeps its pending write: the follower goes on from its saved place and cannot read that write again.
	// A send that was still running then has no known result.
	found := map[string]string{}
	if e = traced("startup").Update(func(d *watch.LiveData) error {
		for id, n := range d.Notices {
			if n.TurnStatus == "sending" {
				settleNotice(d, n, noteUnconfirmed)
			}
			found[id] = d.Notices[id].TurnStatus
		}
		for id, c := range d.Clients {
			if !c.Opened.IsZero() {
				d.End(id, time.Now())
			}
		}
		return nil
	}); e != nil {
		return e
	}
	if e = p.recoverNotes(found); e != nil {
		return e
	}
	if e = p.requeuePending(); e != nil {
		return e
	}
	follow, e := r.newFollowing()
	if e != nil {
		return e
	}
	// The first scan sets the history cutoff before the socket says the service is up.
	if e = r.scan(follow, log); e != nil {
		return e
	}
	_ = os.Remove(p.socket)
	listener, e := net.ListenUnix("unix", &net.UnixAddr{Name: p.socket, Net: "unix"})
	if e != nil {
		return e
	}
	defer listener.Close()
	grace := graceTime
	// Tests use a shorter time.
	if v, err := time.ParseDuration(os.Getenv("RECUE_GRACE")); err == nil && v > 0 {
		grace = v
	}
	busy := time.Now()
	var lastCheck time.Time
	lastExpiry := time.Time{}
	scopeKey := ""
	lastGeneration := ""
	var observedClients map[string]watch.Client
	// The first push follows the first drain, so what is still ready can be pushed. Each later one tries what still waits, on a clock that no other work moves.
	var lastPush time.Time
	var pushing atomic.Bool
	push := r.pushReady
	for {
		if err := r.drain(); err != nil {
			return err
		}
		if time.Since(lastPush) >= follow.rescan && pushing.CompareAndSwap(false, true) {
			lastPush = time.Now()
			now := push
			push = r.retryNotes
			go func() {
				defer pushing.Store(false)
				if err := now(); err != nil {
					log.add("push: %v", err)
				}
			}()
		}
		if follow.due() {
			if err := r.scan(follow, log); err != nil {
				return err
			}
		}
		listener.SetDeadline(time.Now().Add(100 * time.Millisecond))
		con, e := listener.Accept()
		if e == nil {
			r.hold(con, log)
		} else if ne, ok := e.(net.Error); !ok || !ne.Timeout() {
			return e
		}
		if time.Since(lastCheck) < time.Second {
			continue
		}
		lastCheck = time.Now()
		scope, e := p.scope()
		if e != nil {
			// A choice that cannot be read suspends access and removes nothing.
			if scopeKey != "invalid" {
				if err := p.disk.Update(func(d *watch.LiveData) error {
					d.SkipOpen(time.Now(), "the saved choice cannot be read")
					d.Incomplete = "the saved choice cannot be read"
					return nil
				}); err != nil {
					return err
				}
				scopeKey = "invalid"
			}
			if r.jobs.Load() == 0 && !pushing.Load() {
				return nil
			}
			continue
		}
		key := fmt.Sprint(scope.On)
		gen, e := os.ReadFile(filepath.Join(p.disk.Dir, "current"))
		if e != nil {
			return e
		}
		if string(gen) != lastGeneration {
			d, e := traced("client reload").ReadState()
			if e != nil {
				return e
			}
			observedClients = d.Clients
			lastGeneration = string(gen)
		}
		// A session ends when its client no longer reports it running, once no judgement is in flight.
		var dead []string
		for id := range observedClients {
			if _, running := follow.running[id]; !running && r.jobs.Load() == 0 {
				dead = append(dead, id)
			}
		}
		if key != scopeKey || len(dead) > 0 || time.Since(lastExpiry) >= time.Minute {
			lastExpiry = time.Now()
			if err := p.expireTurns(scope, lastExpiry); err != nil {
				return err
			}
			if e = ignoreUnchanged(traced("expiry").Update(expiry(dead))); e != nil {
				return e
			}
			scopeKey = key
		}
		if r.jobs.Load() > 0 {
			busy = time.Now()
		} else if scope.On && (r.conns.Load() > 0 || follow.live()) {
			busy = time.Now()
		} else if !pushing.Load() && (!scope.On || time.Since(busy) >= grace) {
			break
		}
	}

	return nil
}

// observe records sig. traced labels the store transactions that the reply waits for.
func (r *runner) observe(sig watch.Signal, traced func(step string) watch.LiveStore) error {
	scope, e := r.scope()
	if e != nil {
		return e
	}
	if !scope.On {
		return nil
	}
	paused := r.disk.Paused() != ""
	if paused && sig.Hook.Event != "SessionStart" && sig.Hook.Event != "UserPromptSubmit" {
		return nil
	}
	var v *watch.Version
	record := func(d *watch.LiveData) error {
		d.Expire(time.Now())
		var err error
		v, err = d.Observe(scope, sig)
		return err
	}
	// A paused event recovers and records in one transaction, so its reply waits for one rewrite.
	if paused {
		e = traced("record").Recover(time.Now(), record)
	} else {
		e = traced("record").Update(record)
	}
	if e != nil {
		return e
	}
	if v != nil || sig.Hook.Event == "SessionStart" || sig.Hook.Event == "Stop" {
		r.jobs.Add(1)
		go func() {
			defer r.jobs.Add(-1)

			if e := r.work(v, sig); e != nil && !errors.Is(e, errOff) {
				source := watch.NewScope(true).RepoOf(sig.Hook.Cwd)
				reason := fmt.Errorf("%s: %w", source, e)
				_ = r.disk.Pause(source, e)
				_ = r.disk.Update(func(d *watch.LiveData) error {
					d.SkipOpen(time.Now(), "incomplete coverage")
					d.Incomplete = reason.Error()
					d.Counts["incomplete"]++
					return nil
				})
			}
		}()
	}
	return nil
}
func (r *runner) work(v *watch.Version, sig watch.Signal) error {
	r.lock.Lock()
	locked := true
	defer func() {
		if locked {
			r.lock.Unlock()
		}
	}()
	start := time.Now()
	scope, e := r.scope()
	if e != nil {
		return e
	}
	snap, e := r.disk.Read()
	if e != nil {
		return e
	}
	if v != nil && !snap.Open(*v) {
		return nil
	}
	emb, e := embed.FromEnv()
	if e != nil {
		return e
	}
	if proc, ok := emb.(embed.Proc); ok {
		proc.Timeout = 2 * time.Minute
		emb = proc
	}
	// A verified stop reconciles its path against a fresh transcript. Publishing
	// a snapshot taken before that decision would restore the evidence it removed.
	var idx watch.LiveData
	for {
		idx, e = watch.Refresh(snap, r.claudeHome, r.codexHome, scope, emb, start)
		if e != nil {
			return e
		}
		e = r.disk.Update(func(d *watch.LiveData) error {
			now, e := r.scope()
			if e != nil {
				return e
			}
			if !now.On {
				return errOff
			}
			d.TrailEntries = idx.TrailEntries
			d.Sources = idx.Sources
			d.SourcePaths = idx.SourcePaths
			d.Compass, d.Positions, d.SourceHashes, d.Info = idx.Compass, idx.Positions, idx.SourceHashes, idx.Info
			d.Catchup = time.Since(start)
			if err := d.PublishTrail(idx, time.Now()); err != nil {
				return err
			}
			d.SourceDirs, d.SourceTurns = idx.SourceDirs, idx.SourceTurns
			d.Incomplete = idx.Incomplete
			return nil
		})
		if !errors.Is(e, watch.ErrStaleRefresh) {
			break
		}
		snap, e = r.disk.Read()
		if e != nil || v != nil && !snap.Open(*v) {
			return e
		}
	}
	r.lock.Unlock()
	locked = false
	if e == nil && sig.Writer != "" && sig.Hook.Event == "Stop" {
		return r.judgeTurn(sig, v, idx, scope, emb)
	}
	return e
}

// reconcile applies the 30-day limit, even when no service runs.
func (p pilot) reconcile() error {
	if _, e := os.Stat(filepath.Join(p.disk.Dir, "current")); errors.Is(e, os.ErrNotExist) {
		return nil
	}
	return p.disk.Update(func(d *watch.LiveData) error {
		d.Expire(time.Now())
		return nil
	})
}

var errUnchanged = errors.New("unchanged")

// expiry ends the dead sessions and ages out old data. It saves nothing when neither changed anything, since
// each save rewrites the whole store.
func expiry(dead []string) func(*watch.LiveData) error {
	return func(d *watch.LiveData) error {
		for _, id := range dead {
			d.End(id, time.Now())
		}
		if !d.Expire(time.Now()) && len(dead) == 0 {
			return errUnchanged
		}
		return nil
	}
}

func printTrackedSessions(w io.Writer, clients map[string]watch.Client) {
	counts := make(map[string]int)
	for _, c := range clients {
		counts[c.Client]++
	}
	fmt.Fprintf(w, "tracked sessions: %d (Claude Code: %d, Codex: %d)\n", len(clients), counts["claude"], counts["codex"])
}

// printRunningSessions lists each session its client reports as running, by client and session ID.
func printRunningSessions(w io.Writer, claude, codex string) {
	runs := watch.RunningSessions(claude, codex)
	fmt.Fprintf(w, "running sessions: %d\n", len(runs))
	for _, run := range runs {
		fmt.Fprintf(w, "  %s %s\n", run.Client, run.ID)
	}
}

func liveCommand(cmd string, pos []string, stdout io.Writer) error {
	p, e := liveSetup()
	if e != nil {
		return e
	}
	if cmd != "watch-service" {
		if e = p.reconcile(); e != nil {
			return e
		}
	}
	switch cmd {
	case "watch-service":
		if e = want(cmd, pos, 0, ""); e != nil {
			return e
		}
		return p.serve()
	case "missed":
		if len(pos) < 3 {
			return usageError{"usage: recue missed PLAN SOURCE EVIDENCE"}
		}
		plan, e := filepath.Abs(pos[0])
		if e != nil {
			return e
		}
		repo, isPlan := watch.PlanRepo(plan)
		if !isPlan {
			return usageError{"PLAN must be an AC's path, such as REPO/gavel/ac3-name.md; see: recue help"}
		}
		source, e := filepath.Abs(pos[1])
		if e != nil {
			return e
		}
		return p.disk.Update(func(d *watch.LiveData) error {
			d.Misses = append(d.Misses, watch.Miss{Plan: plan, Repo: repo, Source: source, Evidence: strings.Join(pos[2:], " "), Time: time.Now()})
			d.Counts["missed"]++
			return nil
		})
	case "close":
		if !slices.Contains([]string{"useful", "wrong", "late"}, pos[1]) {
			return usageError{"usage: recue close W-ID useful|wrong|late REASON"}
		}
		return p.disk.Update(func(d *watch.LiveData) error {
			n, ok := d.Notices[pos[0]]
			if !ok {
				return errors.New("unknown watcher notice")
			}
			if n.Verdict != "" {
				return errors.New("watcher notice already has a verdict")
			}
			n.Verdict = pos[1]
			n.Reason = strings.Join(pos[2:], " ")
			d.Notices[n.ID] = n
			d.Counts[n.Verdict]++
			return nil
		})
	case "log":
		if _, e := p.scope(); e != nil {
			fmt.Fprintln(stdout, "observation is off:", e)
		} else if !p.observes() {
			fmt.Fprintln(stdout, "observation is off; run recue install and answer on to start it")
		}
		if err := p.listTurns(stdout); err != nil {
			return err
		}
		if _, e = os.Stat(filepath.Join(p.disk.Dir, "current")); errors.Is(e, os.ErrNotExist) {
			printTrackedSessions(stdout, nil)
			printRunningSessions(stdout, p.claudeHome, p.codexHome)
			return nil
		}
		d, e := p.disk.Read()
		if e != nil {
			return e
		}
		printTrackedSessions(stdout, d.Clients)
		printRunningSessions(stdout, p.claudeHome, p.codexHome)
		fmt.Fprintf(stdout, "watcher: %d compass chunks, %d trail versions\n", len(d.Compass), len(d.Trail))
		fmt.Fprintf(stdout, "latest catch-up: %s\n", d.Catchup.Round(time.Millisecond))
		if gap := p.disk.Paused(); gap != "" {
			fmt.Fprintln(stdout, "ingestion paused:", gap)
		}
		if d.Incomplete != "" {
			fmt.Fprintln(stdout, "incomplete coverage:", d.Incomplete)
		}
		var keys []string
		for k := range d.Counts {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			fmt.Fprintf(stdout, "%s: %d\n", k, d.Counts[k])
		}
		for _, n := range d.Notices {
			verdict := n.Verdict
			if verdict == "" {
				verdict = "unknown"
			}
			fmt.Fprintf(stdout, "%s %s verdict=%s opened=%s", n.ID, n.AC, verdict, n.Opened.Local().Format(time.DateTime))
			if n.TurnStatus != "" {
				fmt.Fprintf(stdout, " status=%s", n.TurnStatus)
			}
			if !n.Closed.IsZero() {
				fmt.Fprintf(stdout, " closed=%s", n.Closed.Local().Format(time.DateTime))
			}
			if n.Reason != "" {
				fmt.Fprintf(stdout, " reason=%q", n.Reason)
			}
			fmt.Fprintln(stdout)
		}
		for _, st := range d.Stops {
			if st.Outcome != "" {
				fmt.Fprintf(stdout, "%s %s opened=%s", st.AC, st.Outcome, st.Opened.Local().Format(time.DateTime))
				if !st.Closed.IsZero() {
					fmt.Fprintf(stdout, " closed=%s", st.Closed.Local().Format(time.DateTime))
				}
				if !st.Judged.IsZero() {
					fmt.Fprintf(stdout, " judged=%s", st.Judged.Local().Format(time.DateTime))
				}
				fmt.Fprintln(stdout)
			}
		}
		for _, m := range d.Misses {
			fmt.Fprintf(stdout, "missed %s from %s: %q\n", m.Plan, m.Source, m.Evidence)
		}
	}
	return nil
}
