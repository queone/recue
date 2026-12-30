package main

import (
	"encoding/json"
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

	"github.com/queone/rede/internal/embed"
	"github.com/queone/rede/internal/notes"
	"github.com/queone/rede/internal/watch"
)

type pilot struct {
	setup
	disk   watch.LiveStore
	socket string
}

func liveSetup() (pilot, error) {
	ws, e := watchSetup()
	if e != nil {
		return pilot{}, e
	}
	dir := filepath.Join(ws.state, "watch", notes.RootKey(ws.root))
	// macOS sockaddr_un has a short path field. The digest also distinguishes isolated state homes.
	endpoint := filepath.Join("/tmp", fmt.Sprintf("rede-%d-%s", os.Getuid(), notes.RootKey(dir)), "live.sock")
	return pilot{ws, watch.LiveStore{Dir: dir}, endpoint}, nil
}
func (p pilot) scope() (watch.Scope, error) {
	scope, err := watch.LoadScope(p.state, p.root)
	if err != nil && !errors.Is(err, watch.ErrScopeRoot) && p.disk.Paused() == "" {
		if _, existing := os.Stat(filepath.Join(p.disk.Dir, "current")); existing == nil {
			if pauseErr := p.disk.Pause("scope", errors.New("scope unavailable")); pauseErr != nil {
				return scope, errors.Join(err, pauseErr)
			}
		}
	}
	return scope, err
}

// running reports whether a session's client reports it as running.
func (p pilot) running(id string) bool {
	for _, run := range watch.RunningSessions(p.claudeHome, p.codexHome) {
		if run.ID == id {
			return true
		}
	}
	return false
}

// promptOutcome is the event a prompt hook queues to record what became of a ready note.
const promptOutcome = "PromptOutcome"

// hook takes a client's hook payload. Only the prompt hook is used: it decides by its own current folder,
// collects a ready note and starts a stopped service. The service follows each transcript itself.
func (p pilot) hook(client string, reader io.Reader, output ...io.Writer) error {
	arrived := time.Now()
	if client != "claude" && client != "codex" {
		return usageError{"usage: rede hook claude|codex"}
	}
	scope, e := p.scope()
	if errors.Is(e, watch.ErrNoScope) || (e == nil && scope.AllRoot == "" && len(scope.Sources) == 0) {
		return nil
	}
	if e != nil {
		return e
	}
	var h watch.Hook
	if e = json.NewDecoder(io.LimitReader(reader, 8<<20)).Decode(&h); e != nil {
		return e
	}
	repo := scope.RepoOf(p.root, h.Cwd)
	if h.Event != "UserPromptSubmit" || !scope.Allows(repo) || h.ID == "" || h.Nested || h.Remote {
		return nil
	}
	sig := watch.Signal{Hook: h, Writer: repo, Client: client, At: arrived}
	if err := privateEndpoint(p.socket); err != nil {
		return err
	}
	context, err := p.recordHook(sig, scope)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "watch-service")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = cmd.Start(); err != nil {
		return err
	}
	if err = cmd.Process.Release(); err != nil {
		return err
	}
	if len(output) > 0 {
		return hookContext(output[0], context)
	}
	return nil
}

// send delivers sig by until, starting the service with launch when it does not answer.
// The service greets only after accept. A listener that is shutting down may still
// accept a kernel-level connect; it cannot acknowledge an event it never read.
func (p pilot) send(sig watch.Signal, repo string, until time.Time, launch func() error) error {
	var lastErr error
	var launched time.Time
	for time.Now().Before(until) {
		e := deliver(p.socket, sig, until)
		if e == nil {
			return nil
		}
		if errors.Is(e, errRefused) || errors.Is(e, errRefusedUnpaused) {
			err := fmt.Errorf("the watcher could not record %s; see rede watch", sig.Hook.Event)
			// The service says whether its own pause persisted. Only when it did not does
			// the hook pause, so the service's reason is never replaced.
			if errors.Is(e, errRefusedUnpaused) {
				if pe := p.disk.Pause(repo, err); pe != nil {
					return fmt.Errorf("%w, and could not pause observation: %v", err, pe)
				}
			}
			return err
		}
		lastErr = e
		if sig.Hook.Event == "SessionEnd" {
			return nil
		}
		if time.Since(launched) > 250*time.Millisecond {
			if e = launch(); e != nil {
				return e
			}
			launched = time.Now()
		}
		time.Sleep(15 * time.Millisecond)
	}
	err := fmt.Errorf("watcher did not acknowledge %s within 1s: %v", sig.Hook.Event, lastErr)
	_ = p.disk.Pause(repo, err)
	return err
}

// errRefused is the service's answer when it could not record the event and paused.
// errRefusedUnpaused is the same answer when its pause failed too.
var (
	errRefused         = errors.New("the watcher refused the event")
	errRefusedUnpaused = errors.New("the watcher refused the event and could not pause")
)

// The service's reply bytes.
const (
	replyRecorded        byte = 1
	replyRefused         byte = 0
	replyRefusedUnpaused byte = 2
)

// deliver makes one attempt to hand sig to the service. Its error names the step that
// failed, so a warning tells whether the service received the event.
func deliver(socket string, sig watch.Signal, until time.Time) error {
	con, e := net.DialTimeout("unix", socket, 60*time.Millisecond)
	if e != nil {
		return fmt.Errorf("could not connect: %v", e)
	}
	defer con.Close()
	con.SetDeadline(until)
	byteOne := func() error {
		var ready [1]byte
		if _, e := io.ReadFull(con, ready[:]); e != nil {
			return e
		}
		if ready[0] != 1 {
			return fmt.Errorf("unexpected byte %d", ready[0])
		}
		return nil
	}
	if e = byteOne(); e != nil {
		return fmt.Errorf("no greeting, so the event was not sent: %v", e)
	}
	if e = json.NewEncoder(con).Encode(sig); e != nil {
		return fmt.Errorf("sending the event failed: %v", e)
	}
	var answer [1]byte
	if _, e = io.ReadFull(con, answer[:]); e != nil {
		return fmt.Errorf("the event was sent but no reply came: %v", e)
	}
	switch answer[0] {
	case replyRecorded:
		return nil
	case replyRefused:
		return errRefused
	case replyRefusedUnpaused:
		return errRefusedUnpaused
	}
	return fmt.Errorf("the event was sent but the reply was byte %d", answer[0])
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

// slowStep is the shortest store transaction outside a hook reply that the timing log keeps.
const slowStep = 100 * time.Millisecond

// timingLog keeps the timing of each hook reply and slow store transaction in the store's
// folder, so a hook warning can be matched to the step that delayed it. Two files of at
// most timingLimit bytes each hold the latest lines.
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
}

func (p pilot) serve() error {
	if s, e := p.scope(); e != nil || s.AllRoot == "" && len(s.Sources) == 0 {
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
	// A previous process's open stops cannot be used to publish a result. Its session records, the hook-made
	// ones of v0.11.0 included, end here; the follower makes each again from its transcript.
	if e = traced("startup").Update(func(d *watch.LiveData) error {
		if err := d.StartPilot(); err != nil {
			return err
		}
		for id := range d.Clients {
			d.End(id, time.Now())
		}
		return nil
	}); e != nil {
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
	started := time.Now()
	last := time.Now()
	var lastCheck time.Time
	lastExpiry := time.Time{}
	scopeKey := ""
	lastGeneration := ""
	var observedClients map[string]watch.Client
	for {
		if err := r.drain(); err != nil {
			return err
		}
		if follow.due() {
			if err := r.scan(follow, log); err != nil {
				return err
			}
		}
		listener.SetDeadline(time.Now().Add(100 * time.Millisecond))
		con, e := listener.Accept()
		if e == nil {
			accepted := time.Now()
			con.SetDeadline(accepted.Add(time.Second))
			_, _ = con.Write([]byte{1})
			var sig watch.Signal
			e = json.NewDecoder(io.LimitReader(con, 8<<20)).Decode(&sig)
			if e == nil && sig.Hook.Event != promptOutcome {
				// The follower reads each event from the transcript; a hook payload changes nothing.
				_, _ = con.Write([]byte{replyRecorded})
				log.add("%s %s session %s turn %q: ignored, read from the transcript", sig.Hook.Event, sig.Client, sig.Hook.ID, sig.Hook.Turn)
			} else if e == nil {
				line := []string{fmt.Sprintf("%s %s session %s turn %q: read %s", sig.Hook.Event, sig.Client, sig.Hook.ID, sig.Hook.Turn, since(accepted))}
				err := r.observe(sig, func(step string) watch.LiveStore {
					d := p.disk
					d.Trace = func(t watch.Timing) { line = append(line, fmt.Sprintf("%s %s", step, t)) }
					return d
				})
				answer, reply := replyRecorded, "replied"
				if err != nil {
					fmt.Fprintln(os.Stderr, err)
					line = append(line, "error "+err.Error())
					answer, reply = replyRefused, "refused"
					if pe := p.disk.Pause(watch.RepoOf(p.root, sig.Hook.Cwd), err); pe != nil {
						line = append(line, "pause failed "+pe.Error())
						answer = replyRefusedUnpaused
					}
				}
				last = time.Now()
				if _, we := con.Write([]byte{answer}); we != nil {
					reply += ", reply failed: " + we.Error()
				}
				log.add("%s; %s after %s, %s since the hook built the event", strings.Join(line, "; "), reply, since(accepted), since(sig.At))
			} else {
				log.add("no event read after %s: %v", since(accepted), e)
			}
			con.Close()
		} else if ne, ok := e.(net.Error); !ok || !ne.Timeout() {
			return e
		}
		if time.Since(lastCheck) < time.Second {
			continue
		}
		lastCheck = time.Now()
		scope, e := p.scope()
		if e != nil {
			// An unreadable file suspends access. Only a valid scope may purge data.
			if scopeKey != "invalid" {
				if err := p.disk.Update(func(d *watch.LiveData) error {
					d.SkipOpen(time.Now(), "scope unavailable")
					d.Incomplete = "scope unavailable"
					return nil
				}); err != nil {
					return err
				}
				scopeKey = "invalid"
			}
			if r.jobs.Load() == 0 {
				return nil
			}
			continue
		}
		key := scope.AllRoot + "\x00" + strings.Join(scope.Sources, "\x00")
		gen, e := os.ReadFile(filepath.Join(p.disk.Dir, "current"))
		if e != nil {
			return e
		}
		if string(gen) != lastGeneration {
			d, e := traced("client reload").Read()
			if e != nil {
				return e
			}
			observedClients = d.Clients
			lastGeneration = string(gen)
		}
		// A session ends when its client no longer reports it running, once no judgement is in flight.
		var dead []string
		for id, c := range observedClients {
			if _, running := follow.running[id]; !scope.Allows(c.Repo) || !running && r.jobs.Load() == 0 {
				dead = append(dead, id)
			}
		}
		if key != scopeKey || len(dead) > 0 || time.Since(lastExpiry) >= time.Minute {
			lastExpiry = time.Now()
			if err := p.expireTurns(scope, lastExpiry); err != nil {
				return err
			}
			if e = traced("expiry").Update(func(d *watch.LiveData) error {
				for _, id := range dead {
					d.End(id, time.Now())
				}
				d.Expire(scope, time.Now())
				return nil
			}); e != nil {
				return e
			}
			scopeKey = key
		}
		if !follow.cutoff.IsZero() && !follow.relevant(&r, scope) && time.Since(last) > 2*time.Second && time.Since(started) > 5*time.Second && r.jobs.Load() == 0 {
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
	paused := r.disk.Paused() != ""
	if paused && sig.Hook.Event != "SessionStart" && sig.Hook.Event != "UserPromptSubmit" && sig.Hook.Event != promptOutcome {
		return nil
	}
	var v *watch.Version
	record := func(d *watch.LiveData) error {
		d.Expire(scope, time.Now())
		if n, ok := d.Notices[sig.Notice]; ok && n.TurnStatus == "ready" && n.Session == sig.Hook.ID && (sig.Outcome == "late" || sig.Outcome == "delivered" || sig.Outcome == "closed") {
			n.TurnStatus = sig.Outcome
			if sig.Outcome == "delivered" {
				n.Offered, n.Displayed = sig.At, sig.At
			}
			d.Notices[n.ID] = n
			d.Counts[sig.Outcome]++
		}
		if sig.Hook.Event == promptOutcome {
			return nil
		}
		var err error
		v, err = d.Observe(r.root, scope, sig)
		return err
	}
	// A paused event recovers and records in one transaction, so its reply waits for one rewrite.
	if paused && sig.Hook.Event != promptOutcome {
		e = traced("record").Recover(scope, time.Now(), record)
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

			if e := r.work(v, sig); e != nil {
				reason := fmt.Errorf("%s: %w", watch.RepoOf(r.root, sig.Hook.Cwd), e)
				_ = r.disk.Pause(watch.RepoOf(r.root, sig.Hook.Cwd), e)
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
	var stopKey string
	if v != nil {
		stopKey = watch.StopID(v.Session, snap.Clients[v.Session].Opened)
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
		idx, e = watch.Refresh(snap, r.root, r.claudeHome, r.codexHome, scope, emb, start)
		if e != nil {
			return e
		}
		e = r.disk.Update(func(d *watch.LiveData) error {
			now, e := r.scope()
			if e != nil {
				return e
			}
			if scope.AllRoot != now.AllRoot || !slices.Equal(scope.Sources, now.Sources) {
				return errors.New("scope changed during catch-up")
			}
			for _, src := range idx.Sources {
				if !now.Allows(src) {
					return errors.New("repository left scope during catch-up")
				}
			}
			d.Paired, d.TrailEntries = idx.Paired, idx.TrailEntries
			d.SourcePaths = idx.SourcePaths
			d.Compass, d.Positions, d.SourceHashes, d.Info = idx.Compass, idx.Positions, idx.SourceHashes, idx.Info
			d.Catchup = time.Since(start)
			if err := d.PublishTrail(idx, r.root, time.Now()); err != nil {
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
	if e != nil || v == nil {
		return e
	}
	if idx.Incomplete != "" {
		return r.stopOutcome(stopKey, "incomplete coverage")
	}
	windows, e := watch.VersionVectors(idx, *v, scope, emb)
	if e != nil {
		return e
	}
	if e = r.disk.Update(func(d *watch.LiveData) error {
		current, err := r.scope()
		if err != nil {
			return err
		}
		if !current.Allows(v.Repo) || !d.Open(*v) {
			return errClosed
		}
		for i := len(d.Trail) - 1; i >= 0; i-- {
			record := &d.Trail[i]
			if record.AC == v.AC && record.Session == v.Session && record.ToolID == v.ToolID && record.Time.Equal(v.Time) && record.Text == v.Text {
				record.Model = idx.Info
				record.Vectors = windows
				break
			}
		}
		return nil
	}); errors.Is(e, errClosed) {
		return nil
	} else if e != nil {
		return e
	}
	// Older state may contain a goal whose turn folder was never verified.
	// Preserve that history but keep it out of retrieval until its source is reread.
	eligible := make([]watch.Entry, 0, len(idx.Compass))
	for _, goal := range idx.Compass {
		_, scoped := idx.SourceTurns[goal.Repo+"\x00"+goal.Session]
		if goal.Kind != watch.KindMessage || scoped {
			eligible = append(eligible, goal)
		}
	}
	for _, e := range idx.TrailEntries {
		if e.Kind == watch.KindIdea || e.Kind == watch.KindWithdrawal {
			eligible = append(eligible, e)
		}
	}
	sent := watch.Match(eligible, scope, *v, windows, watch.MatchMin())
	snap, e = r.disk.Read()
	if e != nil {
		return e
	}
	sent = slices.DeleteFunc(sent, func(sc watch.Scored) bool {
		return snap.AlreadyOffered(v.AC, *sc.Entry)
	})
	if len(sent) == 0 {
		return r.stopOutcome(stopKey, "no candidate")
	}
	var refs []watch.GoalRef
	var evidence []string
	for _, s := range sent {
		refs = append(refs, watch.Ref(*s.Entry))
		evidence = append(evidence, s.Entry.ID)
	}
	key := notes.RootKey(strings.Join(append([]string{v.AC, v.Text}, evidence...), "\x00"))
	recipient := scope.RepoOf(r.root, sig.Hook.Cwd)
	local := func() error {
		status, err := r.storeLocalMatches("W-"+watch.StopID(v.Session, sig.At), recipient, *v, sig.At, sent, nil, []string{recipient, v.Writer, v.Repo})
		if err != nil {
			return err
		}
		return r.stopOutcome(stopKey, status)
	}
	if !r.opted(recipient) {
		return local()
	}
	claim := func() error {
		return r.disk.Update(func(d *watch.LiveData) error {
			allowed, e := r.scope()
			if e != nil {
				return e
			}
			if !r.opted(recipient) {
				return errFolderOut
			}
			if d.Incomplete != "" || r.disk.Paused() != "" || !d.GoalsCurrent(refs, r.root, allowed) || !allowed.Allows(v.Repo) || !d.Open(*v) || !watch.StillCurrent(r.root, *v) || !watch.NoLaterInput(r.root, d.Clients[v.Session]) {
				return errClosed
			}
			for _, sc := range sent {
				if !allowed.Allows(sc.Entry.Repo) {
					return errClosed
				}
			}
			stop, exists := d.Stops[stopKey]
			if !exists || stop.Reserved || !stop.Closed.IsZero() {
				return errClosed
			}
			if _, ok := d.Claims[key]; ok {
				return errClosed
			}
			stop.Reserved = true
			d.Stops[stopKey] = stop
			d.Claims[key] = time.Now()
			return nil
		})
	}
	f, why, ok, e := judgeWith(r.store, r.root, *v, sent, "watch", claim)
	if errors.Is(e, errFolderOut) || !r.opted(recipient) {
		return local()
	}
	if e != nil {
		if errors.Is(e, errClosed) {
			return nil
		}
		return r.stopOutcome(stopKey, "skipped: "+e.Error())
	}
	return r.disk.Update(func(d *watch.LiveData) error {
		allowed, e := r.scope()
		if e != nil {
			return e
		}
		for _, s := range sent {
			if !allowed.Allows(s.Entry.Repo) {
				d.Expire(allowed, time.Now())
				return nil
			}
		}
		if !d.GoalsCurrent(refs, r.root, allowed) {
			if st, ok := d.Stops[stopKey]; ok {
				st.Judged = time.Now()
				st.Outcome = "goal changed"
				d.Stops[stopKey] = st
			}
			d.Counts["goal changed"]++
			return nil
		}
		if d.Incomplete != "" || r.disk.Paused() != "" || !d.Open(*v) || !watch.NoLaterInput(r.root, d.Clients[v.Session]) || !watch.StillCurrent(r.root, *v) || !allowed.Allows(v.Repo) {
			if st, ok := d.Stops[stopKey]; ok {
				st.Judged = time.Now()
				st.Outcome = "judged after close"
				d.Stops[stopKey] = st
			}
			d.Counts["judged after close"]++
			return nil
		}
		if st, has := d.Stops[stopKey]; has {
			st.Judged = time.Now()
			st.Outcome = why
			d.Stops[stopKey] = st
		}
		if !ok || f == nil {
			d.Counts[why]++
			return nil
		}
		id := "W-" + key
		d.Notices[id] = watch.Notice{Dependencies: refs, ID: id, AC: v.AC, Repo: v.Repo, Session: v.Session, GoalRepo: f.Goal.Repo, Origin: f.Goal.Goal(), Wording: f.Goal.Hash, Decision: f.Decision, Effect: f.Gap, Question: f.Question, PlanQuote: f.ACQuote, GoalQuote: f.GoalQuote, Source: f.Goal.Source(), Write: v.Time, Opened: d.Clients[v.Session].Opened}
		return nil
	})
}

var errClosed = errors.New("stop closed or already reserved")

func (r *runner) stopOutcome(stop, outcome string) error {
	return r.disk.Update(func(d *watch.LiveData) error {
		d.Counts[outcome]++
		if st, ok := d.Stops[stop]; ok {
			st.Outcome = outcome
			d.Stops[stop] = st
		}
		return nil
	})
}

// An offline scope edit takes effect on the next reader, even if no client is alive
// to start the daemon. A missing or invalid scope revokes all access.
func (p pilot) reconcile() error {
	if _, e := os.Stat(filepath.Join(p.disk.Dir, "current")); errors.Is(e, os.ErrNotExist) {
		return nil
	}
	err := p.disk.Update(func(d *watch.LiveData) error {
		s, e := p.scope()
		if e != nil {
			return e
		}

		d.Expire(s, time.Now())
		return nil
	})
	if errors.Is(err, errUnchanged) {
		return nil
	}
	return err
}

func (p pilot) display(w io.Writer) error {
	var previous string
	var priorScope string
	for {
		s, scopeErr := p.scope()
		if scopeErr != nil {
			previous = ""
			priorScope = ""
			time.Sleep(200 * time.Millisecond)
			continue
		}
		scopeKey := s.AllRoot + "\x00" + strings.Join(s.Sources, "\x00")
		if scopeKey != priorScope {
			if e := p.reconcile(); e != nil {
				if _, scopeErr := p.scope(); scopeErr != nil {
					continue
				}
				return e
			}
			priorScope = scopeKey
		}

		b, e := os.ReadFile(filepath.Join(p.disk.Dir, "current"))
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		if e == nil && string(b) != previous {
			if err := p.show(w); err != nil {
				if _, scopeErr := p.scope(); scopeErr != nil {
					continue
				}
				return err
			}
			previous = string(b)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

var errUnchanged = errors.New("unchanged")

func (p pilot) show(w io.Writer) error {
	if _, e := os.Stat(filepath.Join(p.disk.Dir, "current")); errors.Is(e, os.ErrNotExist) {
		return nil
	}
	for {
		var id string
		var offer watch.Notice
		var reserved time.Time
		err := p.disk.Update(func(d *watch.LiveData) error {
			scope, e := p.scope()
			if e != nil {
				return e
			}
			for key, n := range d.Notices {
				if !n.Offered.IsZero() || !eligible(p, *d, scope, n) {
					continue
				}
				reserved = time.Now()
				if !d.ReserveNotice(n, reserved) {
					continue
				}
				id = key
				offer = n
				return nil
			}
			return errUnchanged
		})
		if errors.Is(err, errUnchanged) {
			return nil
		}
		if err != nil {
			return err
		}
		release := func(cause error) error {
			return errors.Join(cause, p.disk.Update(func(d *watch.LiveData) error {
				d.ReleaseUnwritten(offer, reserved)
				return nil
			}))
		}
		d, e := p.disk.Read()
		if e != nil {
			return release(e)
		}
		n, ok := d.Notices[id]
		scope, e := p.scope()
		if e != nil {
			return release(e)
		}
		if !ok || !eligible(p, d, scope, n) {
			return release(nil)
		}
		message := fmt.Sprintf("%s  %s\nDecision: %s\n%s\n%s\nPlan (%s): %q\nEarlier goal (%s): %q\n", id, n.AC, n.Decision, n.Question, n.Effect, n.Write.Local().Format(time.DateTime), n.PlanQuote, n.Source, n.GoalQuote)
		if len(n.LocalMatches) > 0 {
			var b strings.Builder
			fmt.Fprintf(&b, "%s  Local matches for %s session %s (%s)\n", n.ID, n.Repo, n.Session, n.Write.Local().Format(time.DateTime))
			for _, m := range n.LocalMatches {
				fmt.Fprintf(&b, "  %s: %q\n", m.Source, m.Text)
			}
			message = b.String()
		}
		written, e := io.WriteString(w, message)
		if e == nil && written != len(message) {
			e = io.ErrShortWrite
		}
		if e != nil && written == 0 {
			return release(e)
		}
		if e != nil {
			return e
		}
		if e = p.disk.Update(func(d *watch.LiveData) error {
			if n, ok := d.Notices[id]; ok {
				n.Displayed = time.Now()
				d.Notices[id] = n
			}
			d.Counts["displayed"]++
			return nil
		}); e != nil {
			return e
		}
	}
}
func eligible(p pilot, d watch.LiveData, scope watch.Scope, n watch.Notice) bool {
	if n.TurnStatus != "" {
		return n.TurnStatus == "local matches" && !p.opted(n.Repo) && scope.Allows(n.Repo) && scope.Allows(n.GoalRepo) && p.disk.Paused() == "" && d.GoalsCurrent(n.Dependencies, p.root, scope)
	}
	c, ok := d.Clients[n.Session]
	return ok && p.opted(c.Repo) && d.Incomplete == "" && p.disk.Paused() == "" && d.GoalsCurrent(n.Dependencies, p.root, scope) && scope.Allows(n.Repo) && scope.Allows(n.GoalRepo) && n.Closed.IsZero() && c.Opened.Equal(n.Opened) && p.running(n.Session) && d.NoticeCurrent(p.root, n) && watch.NoLaterInput(p.root, c)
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
	if e != nil && cmd == "hook" && len(pos) == 1 && (pos[0] == "claude" || pos[0] == "codex") {
		if store, se := store(false); se == nil {
			scope, se := watch.LoadScope(store.Dir, "")
			if errors.Is(se, watch.ErrNoScope) || (se == nil && scope.AllRoot == "" && len(scope.Sources) == 0) {
				return nil
			}
		}
	}
	if e != nil {
		return e
	}
	if cmd != "hook" && cmd != "watch-service" {
		if e = p.reconcile(); e != nil {
			return e
		}
	}
	switch cmd {
	case "hook":
		if e = want(cmd, pos, 1, "claude|codex"); e != nil {
			return e
		}
		return p.hook(pos[0], os.Stdin, stdout)
	case "opt-in", "opt-out":
		if e = want(cmd, pos, 1, "PATH"); e != nil {
			return e
		}
		return p.setOpt(pos[0], cmd == "opt-in")
	case "watch-service":
		if e = want(cmd, pos, 0, ""); e != nil {
			return e
		}
		return p.serve()
	case "watch":
		if e = want(cmd, pos, 0, ""); e != nil {
			return e
		}
		if _, e = p.scope(); e != nil {
			return e
		}
		return p.display(stdout)
	case "missed":
		if len(pos) < 3 {
			return usageError{"usage: rede missed PLAN SOURCE EVIDENCE"}
		}
		scope, e := p.scope()
		if e != nil {
			return e
		}
		if !scope.Allows(pos[1]) {
			return errors.New("evidence source is outside watch scope")
		}
		plan := filepath.Clean(pos[0])
		repo, isPlan := watch.PlanRepo(plan)
		if !isPlan || !scope.Allows(repo) {
			return errors.New("plan is outside watch scope")
		}
		return p.disk.Update(func(d *watch.LiveData) error {
			d.Misses = append(d.Misses, watch.Miss{Plan: plan, Repo: repo, Source: pos[1], Evidence: strings.Join(pos[2:], " "), Time: time.Now()})
			d.Counts["missed"]++
			return nil
		})
	case "close":
		if !slices.Contains([]string{"useful", "wrong", "late"}, pos[1]) {
			return usageError{"usage: rede close W-ID useful|wrong|late REASON"}
		}
		return p.disk.Update(func(d *watch.LiveData) error {
			n, ok := d.Notices[pos[0]]
			if !ok {
				return errors.New("unknown watcher notice")
			}
			scope, e := p.scope()
			if e != nil {
				return e
			}
			if !scope.Allows(n.Repo) || !scope.Allows(n.GoalRepo) {
				return errors.New("notice outside current scope")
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
		scope, e := p.scope()
		if e != nil {
			return e
		}
		for _, n := range d.Notices {
			if !scope.Allows(n.Repo) || !scope.Allows(n.GoalRepo) {
				continue
			}
			verdict := n.Verdict
			if verdict == "" {
				verdict = "unknown"
			}
			fmt.Fprintf(stdout, "%s %s verdict=%s opened=%s", n.ID, n.AC, verdict, n.Opened.Local().Format(time.DateTime))
			if n.TurnStatus != "" {
				fmt.Fprintf(stdout, " status=%s", n.TurnStatus)
			}
			if !n.Displayed.IsZero() {
				fmt.Fprintf(stdout, " display delay=%s", n.Displayed.Sub(n.Opened).Round(time.Millisecond))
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
			if scope.Allows(st.Repo) && st.Outcome != "" {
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
			if scope.Allows(m.Repo) && scope.Allows(m.Source) {
				fmt.Fprintf(stdout, "missed %s from %s: %q\n", m.Plan, m.Source, m.Evidence)
			}
		}
	}
	return nil
}
