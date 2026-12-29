package watch

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/queone/rede/internal/embed"
)

const LiveLimit int64 = 256 << 20
const retention = 30 * 24 * time.Hour

// LiveStore publishes a complete generation, including input positions and call claims.
// A process lock serializes hook, worker and Director transactions, never a model call.
type LiveStore struct {
	Dir   string
	Limit int64
	// Trace, when set, receives the timing of each transaction this value runs.
	Trace func(Timing)
}

// Timing splits one store transaction into its lock wait, load, change and save.
type Timing struct {
	Wait, Load, Change, Save time.Duration
}

func (t Timing) String() string {
	ms := func(d time.Duration) string { return d.Round(time.Millisecond).String() }
	return fmt.Sprintf("wait %s load %s change %s save %s", ms(t.Wait), ms(t.Load), ms(t.Change), ms(t.Save))
}

type Client struct {
	AllRoot                                 string                  `json:",omitempty"`
	NativeWrite                             time.Time               `json:",omitzero"`
	FinishedWrites                          map[string]bool         `json:",omitempty"`
	WriteFence                              time.Time               `json:",omitzero"`
	Writes                                  map[string]pendingWrite `json:",omitempty"`
	Boundary                                TranscriptBoundary
	WriteHash                               string
	LastSignal                              time.Time
	Repo, Transcript, Client, Turn, Process string
	PID                                     int
	Pending                                 string
	WriteTool                               string
	Opened                                  time.Time
}
type pendingWrite struct {
	Path, Hash string
}

func (c Client) writesPath(path string) bool {
	if c.Pending == path {
		return true
	}
	if !c.Opened.IsZero() {
		return false
	}
	for _, write := range c.Writes {
		if write.Path == path {
			return true
		}
	}
	return false
}

type Notice struct {
	Dependencies                                                                                                                []GoalRef
	ID, AC, Repo, Session, GoalRepo, Origin, Wording, Decision, Effect, Question, PlanQuote, GoalQuote, Source, Verdict, Reason string
	Write, Opened, Offered, Displayed, Closed                                                                                   time.Time
}
type LiveStop struct {
	Reserved                   bool   `json:",omitempty"`
	Reply, Version             string `json:",omitempty"`
	AC, Repo, Session, Outcome string
	Opened, Closed, Judged     time.Time
}

func StopID(session string, t time.Time) string { return entryID(session, t.Format(time.RFC3339Nano)) }

type Miss struct {
	Plan, Repo, Source, Evidence string
	Time                         time.Time
}
type Suppression struct {
	Offered        time.Time `json:",omitzero"`
	Repo, GoalRepo string
	Until          time.Time
}

type LiveData struct {
	AllRoot      string          `json:",omitempty"`
	ReplyKeys    map[string]bool `json:",omitempty"` // Opaque replay keys outlive detailed stop records.
	Suppressed   map[string]Suppression
	Replaced     map[string]bool `json:"-"` // source checkpoints replaced during this refresh
	Sources      []string
	Schema       int
	Compass      []Entry
	Trail        []Version
	Info         embed.Info
	SourcePaths  map[string]string
	SourceDirs   map[string]string
	SourceTurns  map[string]string
	SourceHashes map[string]string
	Positions    map[string]int64
	Clients      map[string]Client
	Claims       map[string]time.Time
	Stops        map[string]LiveStop
	Notices      map[string]Notice
	Counts       map[string]int
	Misses       []Miss
	Catchup      time.Duration
	Incomplete   string
}

func freshLive() LiveData {
	return LiveData{Schema: 1, ReplyKeys: map[string]bool{}, Suppressed: map[string]Suppression{}, SourcePaths: map[string]string{}, Positions: map[string]int64{}, SourceHashes: map[string]string{}, SourceDirs: map[string]string{}, SourceTurns: map[string]string{}, Clients: map[string]Client{}, Stops: map[string]LiveStop{}, Claims: map[string]time.Time{}, Notices: map[string]Notice{}, Counts: map[string]int{}}
}
func (s LiveStore) load() (LiveData, string, error) {
	d := freshLive()
	b, err := os.ReadFile(filepath.Join(s.Dir, "current"))
	if errors.Is(err, os.ErrNotExist) {
		return d, "", nil
	}
	if err != nil {
		return d, "", err
	}
	name := string(b)
	if filepath.Base(name) != name || !strings.HasPrefix(name, "segment-") {
		return d, "", errors.New("invalid live manifest")
	}
	f, err := os.Open(filepath.Join(s.Dir, name))
	if err != nil {
		return d, name, err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return d, name, err
	}
	defer z.Close()
	raw, err := io.ReadAll(z)
	if err != nil {
		return d, name, err
	}
	d.Schema = 0
	if err = json.Unmarshal(raw, &d); err != nil {
		return d, name, err
	}
	if d.Schema != 1 {
		return d, name, fmt.Errorf("unsupported live schema %d", d.Schema)
	}
	return d, name, nil
}
func (s LiveStore) locked(how int, fn func(wait time.Duration) error) error {
	if err := os.MkdirAll(s.Dir, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.Dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	start := time.Now()
	if err = syscall.Flock(int(f.Fd()), how); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn(time.Since(start))
}
func (s LiveStore) Read() (d LiveData, err error) {
	err = s.locked(syscall.LOCK_SH, func(wait time.Duration) error {
		start := time.Now()
		var e error
		d, _, e = s.load()
		if s.Trace != nil {
			s.Trace(Timing{Wait: wait, Load: time.Since(start)})
		}
		return e
	})
	return
}

type limitedWriter struct {
	io.Writer
	room int64
}

func (w *limitedWriter) Write(b []byte) (int, error) {
	if int64(len(b)) > w.room {
		return 0, errors.New("live store byte limit reached")
	}
	n, e := w.Writer.Write(b)
	w.room -= int64(n)
	return n, e
}
func syncDir(dir string) error {
	f, e := os.Open(dir)
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
func (s LiveStore) Update(fn func(*LiveData) error) error {
	return s.locked(syscall.LOCK_EX, func(wait time.Duration) error {
		t := Timing{Wait: wait}
		step := time.Now()
		if s.Trace != nil {
			// The deferred report also covers a failed transaction, up to the failing step.
			defer func() {
				switch {
				case t.Load == 0:
					t.Load = time.Since(step)
				case t.Change == 0:
					t.Change = time.Since(step)
				default:
					t.Save = time.Since(step)
				}
				s.Trace(t)
			}()
		}
		d, current, err := s.load()
		if err != nil {
			return err
		}
		t.Load, step = max(time.Since(step), time.Nanosecond), time.Now()
		if err = fn(&d); err != nil {
			return err
		}
		t.Change, step = max(time.Since(step), time.Nanosecond), time.Now()
		files, err := os.ReadDir(s.Dir)
		if err != nil {
			return err
		}
		limit := s.Limit
		if limit == 0 {
			limit = LiveLimit
		}
		generationMax := (limit - 8192) / 2
		for _, f := range files {
			if strings.HasPrefix(f.Name(), "segment-") && f.Name() != current {
				if err = os.Remove(filepath.Join(s.Dir, f.Name())); err != nil {
					return err
				}
				continue
			}
			i, e := f.Info()
			if e != nil {
				return e
			}
			limit -= i.Size()
		}
		f, err := os.CreateTemp(s.Dir, "segment-")
		if err != nil {
			return err
		}
		keep := false
		defer func() {
			f.Close()
			if !keep {
				os.Remove(f.Name())
			}
		}()
		z := gzip.NewWriter(&limitedWriter{f, min(limit-4096, generationMax)})
		if err = json.NewEncoder(z).Encode(d); err != nil {
			return err
		}
		if err = z.Close(); err != nil {
			return err
		}
		if err = f.Sync(); err != nil {
			return err
		}
		if err = f.Close(); err != nil {
			return err
		}
		m := filepath.Join(s.Dir, "next")
		mf, err := os.OpenFile(m, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		if _, err = mf.WriteString(filepath.Base(f.Name())); err == nil {
			err = mf.Sync()
		}
		ce := mf.Close()
		if err != nil {
			return err
		}
		if ce != nil {
			return ce
		}
		if err = os.Rename(m, filepath.Join(s.Dir, "current")); err != nil {
			return err
		}
		keep = true
		if err = syncDir(s.Dir); err != nil {
			return err
		}
		if current != "" {
			return os.Remove(filepath.Join(s.Dir, current))
		}
		return nil
	})
}
func (d *LiveData) Expire(scope Scope, now time.Time) {
	if d.AllRoot != scope.AllRoot {
		// Folder and work-tree grants can give the same text different owners.
		// Discard derived evidence before admitting it under the new grant.
		d.expireSources(Scope{}, now)
		d.Incomplete = "waiting for catch-up under changed scope"
	}
	d.AllRoot = scope.AllRoot
	d.expireSources(scope, now)
}
func (d *LiveData) expireSources(scope Scope, now time.Time) {
	d.Sources = slices.Clone(scope.Sources)
	cut := now.Add(-retention)
	goals := d.Compass[:0]
	for _, e := range d.Compass {
		if scope.Allows(e.Repo) && (e.Kind != KindMessage || !e.Time.Before(cut)) {
			goals = append(goals, e)
		}
	}
	d.Compass = goals
	versions := d.Trail[:0]
	for _, v := range d.Trail {
		if scope.Allows(v.Repo) && scope.Allows(v.Writer) && !v.Time.Before(cut) {
			versions = append(versions, v)
		}
	}
	d.Trail = versions
	for id, v := range d.Stops {
		if !scope.Allows(v.Repo) || v.Opened.Before(cut) {
			if v.Reply != "" {
				d.ReplyKeys[v.Reply] = true
			}
			delete(d.Stops, id)
		}
	}
	for key, mark := range d.Suppressed {
		if !scope.Allows(mark.Repo) || !scope.Allows(mark.GoalRepo) || (!mark.Until.IsZero() && !now.Before(mark.Until)) {
			delete(d.Suppressed, key)
		}
	}
	for id, n := range d.Notices {
		if !n.Offered.IsZero() && scope.Allows(n.Repo) && scope.Allows(n.GoalRepo) {
			d.Remember(n)
		}
		revoked := false
		expired := n.Opened.Before(cut)
		for _, ref := range n.Dependencies {
			if !scope.Allows(ref.Repo) {
				revoked = true
			}
			if ref.Kind == KindMessage && ref.At.Before(cut) {
				expired = true
			}
		}
		if revoked || !scope.Allows(n.Repo) || !scope.Allows(n.GoalRepo) || (expired && n.Offered.IsZero()) {
			delete(d.Notices, id)
		} else if expired {
			n.PlanQuote = ""
			n.GoalQuote = ""
			n.Reason = ""
			n.Question = ""
			n.Effect = ""
			n.Decision = ""
			n.Source = ""
			d.Notices[id] = n
		}
	}
	for k, t := range d.Claims {
		if t.Before(cut) {
			delete(d.Claims, k)
		}
	}
	kept := d.Misses[:0]
	for _, m := range d.Misses {
		if scope.Allows(m.Repo) && scope.Allows(m.Source) && !m.Time.Before(cut) {
			kept = append(kept, m)
		}
	}
	d.Misses = kept
	for k := range d.Positions {
		repo, _, _ := strings.Cut(k, "\x00")
		if !scope.Allows(repo) {
			delete(d.Positions, k)
			delete(d.SourceHashes, k)
			delete(d.SourceDirs, k)
			delete(d.SourceTurns, k)
			delete(d.SourcePaths, k)
		}
	}
	for id, c := range d.Clients {
		if !scope.Allows(c.Repo) {
			delete(d.Clients, id)
		}
	}
}

// Pause is outside the generation so a refused generation cannot also hide the gap.
// Space for this bounded record is reserved by every successful publication.
func (s LiveStore) Pause(source string, cause error) error {
	b := []byte(source + ": " + cause.Error())
	if len(b) > 512 {
		b = b[:512]
	}
	if err := os.MkdirAll(s.Dir, 0700); err != nil {
		return err
	}
	f, e := os.CreateTemp(s.Dir, "gap-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(b); e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e != nil {
		return e
	}
	if ce != nil {
		return ce
	}
	if e = os.Rename(f.Name(), filepath.Join(s.Dir, "paused")); e != nil {
		return e
	}
	return syncDir(s.Dir)
}
func (s LiveStore) Paused() string {
	b, e := os.ReadFile(filepath.Join(s.Dir, "paused"))
	if errors.Is(e, os.ErrNotExist) {
		return ""
	}
	if e != nil {
		return e.Error()
	}
	return string(b)
}

// Recover starts with no reusable open stop or patch base after an unrecorded write.
func (s LiveStore) Recover(scope Scope, now time.Time) error {
	if s.Paused() == "" {
		return nil
	}
	err := s.Update(func(d *LiveData) error {
		d.Expire(scope, now)
		for id := range d.Clients {
			d.shut(id, now)
		}
		seen := map[string]bool{}
		for _, v := range slices.Backward(d.Trail) {
			if !seen[v.AC] {
				seen[v.AC] = true
				if !v.Rebuilt {
					continue
				}
				d.Trail = append(d.Trail, Version{AC: v.AC, Repo: v.Repo, Writer: v.Writer, Time: now})
			}
		}
		d.Incomplete = "waiting for catch-up after an input gap"
		return nil
	})
	if err != nil {
		return err
	}
	return os.Remove(filepath.Join(s.Dir, "paused"))
}

// Remember retains only the repeat key for the cited goal, independent of other inputs.
func (d *LiveData) Remember(n Notice) {
	var until time.Time
	for _, ref := range n.Dependencies {
		if ref.Kind == KindMessage && ref.Hash == n.Wording && ref.Repo == n.GoalRepo {
			until = ref.At.Add(retention)
			break
		}
	}
	d.Suppressed[n.repeatKey()] = Suppression{Repo: n.Repo, GoalRepo: n.GoalRepo, Until: until, Offered: n.Offered}
}
func (n Notice) repeatKey() string { return entryID(n.AC, n.Origin, n.Wording) }
func (d LiveData) AlreadyOffered(ac string, e Entry) bool {
	_, ok := d.Suppressed[entryID(ac, e.Goal(), e.Hash)]
	return ok
}

func (d *LiveData) ReserveNotice(n Notice, at time.Time) bool {
	if _, exists := d.Suppressed[entryID(n.AC, n.Origin, n.Wording)]; exists {
		return false
	}
	n.Offered = at
	d.Notices[n.ID] = n
	d.Remember(n)
	return true
}

// An interrupted or partial write can have been seen. Only its owner can
// release a reservation, and only on a confirmed zero-byte write.
func (d *LiveData) ReleaseUnwritten(reserved Notice, at time.Time) {
	if n, ok := d.Notices[reserved.ID]; ok {
		if !n.Offered.Equal(at) || !n.Displayed.IsZero() {
			return
		}
		n.Offered = time.Time{}
		d.Notices[n.ID] = n
	}
	key := reserved.repeatKey()
	if mark, ok := d.Suppressed[key]; ok && mark.Offered.Equal(at) {
		delete(d.Suppressed, key)
	}
}

func (d *LiveData) SkipOpen(now time.Time, why string) {
	for id, c := range d.Clients {
		if !c.Opened.IsZero() {
			k := StopID(id, c.Opened)
			st := d.Stops[k]
			st.Outcome = why
			d.Stops[k] = st
		}
		d.shut(id, now)
	}
}
