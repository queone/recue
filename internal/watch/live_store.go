package watch

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/queone/recue/internal/embed"
)

const LiveLimit int64 = 256 << 20

// Retention is the live lifetime of transcript evidence and pending deliveries.
const Retention = 30 * 24 * time.Hour
const retention = Retention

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
	Sources                                 []string                `json:",omitempty"`
	AllRoot                                 string                  `json:",omitempty"`
	NativeWrite                             time.Time               `json:",omitzero"`
	FinishedWrites                          map[string]bool         `json:",omitempty"`
	WriteFence                              time.Time               `json:",omitzero"`
	Writes                                  map[string]pendingWrite `json:",omitempty"`
	Boundary                                TranscriptBoundary
	Source                                  string `json:",omitempty"` // the file that showed the session running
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

type LocalMatch struct{ Source, Text string }

type Notice struct {
	LocalMatches                                                                                                                []LocalMatch `json:",omitempty"`
	TurnStatus                                                                                                                  string       `json:",omitempty"`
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
	KeyRoot, KeyGoal string    `json:",omitempty"`
	Offered          time.Time `json:",omitzero"`
	Repo, GoalRepo   string
	Until            time.Time
}

type LiveData struct {
	ScopeBase    string          `json:",omitempty"`
	Reindex      map[string]bool `json:",omitempty"`
	AllRoot      string          `json:",omitempty"`
	ReplyKeys    map[string]bool `json:",omitempty"` // Opaque replay keys outlive detailed stop records.
	Suppressed   map[string]Suppression
	Replaced     map[string]bool `json:"-"` // source checkpoints replaced during this refresh
	Sources      []string
	Schema       int
	Paired       bool    `json:",omitempty"`
	TrailEntries []Entry `json:",omitempty"`
	Compass      []Entry
	Trail        []Version
	Info         embed.Info
	SourcePaths  map[string]string
	SourceDirs   map[string]string
	SourceTurns  map[string]string
	SourceHashes map[string]string
	Positions    map[string]int64
	Clients      map[string]Client
	Follow       map[string]FollowPoint `json:",omitempty"` // how far each transcript was followed
	Claims       map[string]time.Time
	Stops        map[string]LiveStop
	Notices      map[string]Notice
	Counts       map[string]int
	Misses       []Miss
	Catchup      time.Duration
	Incomplete   string
}

func freshLive() LiveData {
	return LiveData{Schema: 1, ReplyKeys: map[string]bool{}, Suppressed: map[string]Suppression{}, SourcePaths: map[string]string{}, Positions: map[string]int64{}, SourceHashes: map[string]string{}, SourceDirs: map[string]string{}, SourceTurns: map[string]string{}, Clients: map[string]Client{}, Follow: map[string]FollowPoint{}, Stops: map[string]LiveStop{}, Claims: map[string]time.Time{}, Notices: map[string]Notice{}, Counts: map[string]int{}}
}

// StartPilot checks the old generation under the same lock that replaces it.
func (d *LiveData) StartPilot() error {
	if d.Paired {
		return nil
	}
	if len(d.Stops)+len(d.Notices)+len(d.Misses)+len(d.Claims)+len(d.Suppressed)+len(d.ReplyKeys) > 0 {
		return errors.New("pilot reset stopped: the watcher has decisions or feedback")
	}
	for _, key := range []string{"open stops", "displayed", "missed", "wrong", "useful", "late"} {
		if d.Counts[key] > 0 {
			return errors.New("pilot reset stopped: decision history exists")
		}
	}
	schema, all := d.Schema, d.AllRoot
	*d = freshLive()
	d.Schema, d.AllRoot = schema, all
	d.Paired = true
	return nil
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
	b, err = os.ReadFile(filepath.Join(s.Dir, name))
	if err != nil {
		return d, name, err
	}
	d.Schema = 0
	if err = decodeSegment(b, &d); err != nil {
		return d, name, err
	}
	if d.Schema != 1 && d.Schema != 2 {
		return d, name, fmt.Errorf("unsupported live schema %d", d.Schema)
	}
	return d, name, nil
}

// segmentMagic opens a segment that keeps goal vectors as raw bytes after its JSON.
// A segment without it is gzip JSON with the vectors inline.
const segmentMagic = "recue-seg1"

// segmentJSON is the JSON part of a segment. Windows gives each compass entry's vector
// count, in compass order, and Length the size of each vector.
type segmentJSON struct {
	LiveData
	Windows []int  `json:",omitempty"`
	Length  int    `json:",omitempty"`
	Sum     uint32 `json:",omitempty"` // CRC-32C of the vector bytes; gzip covers only the JSON
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

func decodeSegment(b []byte, d *LiveData) error {
	if !bytes.HasPrefix(b, []byte(segmentMagic)) {
		z, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return err
		}
		defer z.Close()
		raw, err := io.ReadAll(z)
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, d)
	}
	b = b[len(segmentMagic):]
	if len(b) < 8 {
		return errors.New("short live segment")
	}
	n := binary.LittleEndian.Uint64(b)
	b = b[8:]
	if n > uint64(len(b)) {
		return errors.New("short live segment")
	}
	z, err := gzip.NewReader(bytes.NewReader(b[:n]))
	if err != nil {
		return err
	}
	defer z.Close()
	raw, err := io.ReadAll(z)
	if err != nil {
		return err
	}
	seg := segmentJSON{LiveData: *d}
	if err = json.Unmarshal(raw, &seg); err != nil {
		return err
	}
	*d = seg.LiveData
	rest := b[n:]
	bad := errors.New("live segment vectors do not match its goals")
	if len(seg.Windows) != len(d.Compass) || seg.Length < 0 || seg.Length > len(rest)/4 {
		return bad
	}
	total := 0
	for _, w := range seg.Windows {
		// Each window holds at least one float, so a count past the data is damage.
		if w < 0 || w > len(rest)/4-total {
			return bad
		}
		total += w
	}
	if total > 0 && seg.Length == 0 || len(rest) != total*seg.Length*4 || crc32.Checksum(rest, castagnoli) != seg.Sum {
		return bad
	}
	all := make([]float32, total*seg.Length)
	for i := range all {
		all[i] = math.Float32frombits(binary.LittleEndian.Uint32(rest[4*i:]))
	}
	for i, w := range seg.Windows {
		if w == 0 {
			d.Compass[i].Vecs = nil
			continue
		}
		vecs := make([][]float32, w)
		for j := range vecs {
			vecs[j], all = all[:seg.Length:seg.Length], all[seg.Length:]
		}
		d.Compass[i].Vecs = vecs
	}
	if d.Paired {
		combined := d.Compass
		d.Compass = nil
		for _, entry := range combined {
			if entry.Kind == KindMessage {
				d.Compass = append(d.Compass, entry)
			} else {
				d.TrailEntries = append(d.TrailEntries, entry)
			}
		}
	}
	return nil
}

// encodeSegment writes d with goal vectors as raw little-endian float32 after the JSON.
func encodeSegment(w io.WriterAt, out io.Writer, d LiveData) error {
	d.Compass = append(slices.Clone(d.Compass), d.TrailEntries...)
	d.TrailEntries = nil
	seg := segmentJSON{LiveData: d, Windows: make([]int, len(d.Compass))}
	seg.Compass = slices.Clone(d.Compass)
	var vecs [][]float32
	for i := range seg.Compass {
		for _, v := range seg.Compass[i].Vecs {
			if seg.Length == 0 {
				seg.Length = len(v)
			}
			if len(v) != seg.Length || len(v) == 0 {
				return errors.New("goal vectors differ in length")
			}
			vecs = append(vecs, v)
		}
		seg.Windows[i] = len(seg.Compass[i].Vecs)
		seg.Compass[i].Vecs = nil
	}
	// Two passes over the vectors, one to checksum and one to write, keep memory bounded.
	each := func(fn func([]byte) error) error {
		buf := make([]byte, 0, 64<<10)
		for _, v := range vecs {
			for _, x := range v {
				buf = binary.LittleEndian.AppendUint32(buf, math.Float32bits(x))
				if len(buf) == cap(buf) {
					if err := fn(buf); err != nil {
						return err
					}
					buf = buf[:0]
				}
			}
		}
		return fn(buf)
	}
	_ = each(func(b []byte) error { seg.Sum = crc32.Update(seg.Sum, castagnoli, b); return nil })
	if _, err := io.WriteString(out, segmentMagic+"\x00\x00\x00\x00\x00\x00\x00\x00"); err != nil {
		return err
	}
	counted := &countingWriter{Writer: out}
	z, err := gzip.NewWriterLevel(counted, gzip.BestSpeed)
	if err != nil {
		return err
	}
	if err = json.NewEncoder(z).Encode(seg); err != nil {
		return err
	}
	if err = z.Close(); err != nil {
		return err
	}
	var size [8]byte
	binary.LittleEndian.PutUint64(size[:], uint64(counted.n))
	if _, err = w.WriteAt(size[:], int64(len(segmentMagic))); err != nil {
		return err
	}
	return each(func(b []byte) error { _, err := out.Write(b); return err })
}

type countingWriter struct {
	io.Writer
	n int64
}

func (w *countingWriter) Write(b []byte) (int, error) {
	n, e := w.Writer.Write(b)
	w.n += int64(n)
	return n, e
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

// flushedAt flushes buffered bytes before it writes at an offset in the file.
type flushedAt struct {
	f  *os.File
	bw *bufio.Writer
}

func (w flushedAt) WriteAt(b []byte, off int64) (int, error) {
	if err := w.bw.Flush(); err != nil {
		return 0, err
	}
	return w.f.WriteAt(b, off)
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
		// The header is patched in place, so the segment needs no second pass or buffer.
		lw := &limitedWriter{f, min(limit-4096, generationMax)}
		bw := bufio.NewWriterSize(lw, 256<<10)
		if err = encodeSegment(flushedAt{f, bw}, bw, d); err != nil {
			return err
		}
		if err = bw.Flush(); err != nil {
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
		if d.Schema == 2 && d.AllRoot != "" && scope.AllRoot == "" {
			d.narrowFeedback(scope)
		} else if d.Schema == 2 && d.AllRoot == "" && scope.AllRoot != "" && filepath.IsAbs(d.ScopeBase) {
			d.qualifySources(d.ScopeBase)
		} else {
			d.expireSources(Scope{}, now)
		}
		d.Incomplete = "waiting for catch-up under changed scope"
	}
	d.AllRoot = scope.AllRoot
	d.ScopeBase = scope.base
	if scope.AllRoot != "" {
		d.ScopeBase = "/"
	}
	d.expireSources(scope, now)
}
func (d *LiveData) expireSources(scope Scope, now time.Time) {
	if scope.AllRoot == "" {
		d.Sources = slices.Clone(scope.Sources)
	}
	cut := now.Add(-retention)
	d.TrailEntries = slices.DeleteFunc(d.TrailEntries, func(e Entry) bool {
		return !scope.Allows(e.Repo) || e.Writer != "" && !scope.Allows(e.Writer) || (e.Kind == KindAgent || e.Kind == KindAC) && e.Time.Before(cut)
	})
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
			if (ref.Kind == KindMessage || ref.Kind == KindAgent || ref.Kind == KindAC) && ref.At.Before(cut) {
				expired = true
			}
		}
		if revoked || !scope.Allows(n.Repo) || !scope.Allows(n.GoalRepo) || (expired && n.Offered.IsZero()) {
			delete(d.Notices, id)
		} else if expired {
			n.LocalMatches = nil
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
// Each pause ends with a unique token, so recovery can tell a newer pause from the
// one it read, even when both give the same reason.
func (s LiveStore) Pause(source string, cause error) error {
	b := []byte(source + ": " + cause.Error())
	if len(b) > 512 {
		b = b[:512]
	}
	var token [12]byte
	if _, e := rand.Read(token[:]); e != nil {
		return e
	}
	b = append(b, pauseToken+hex.EncodeToString(token[:])...)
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
	return s.pauseLocked(func() error {
		if e := os.Rename(f.Name(), filepath.Join(s.Dir, "paused")); e != nil {
			return e
		}
		return syncDir(s.Dir)
	})
}

const pauseToken = "\ntoken "

// pauseLocked runs fn under the lock that orders a new pause against its removal.
func (s LiveStore) pauseLocked(fn func() error) error {
	f, err := os.OpenFile(filepath.Join(s.Dir, "pause.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

// pausedRaw gives the whole pause file, token included, or "" when there is none.
func (s LiveStore) pausedRaw() (string, error) {
	b, e := os.ReadFile(filepath.Join(s.Dir, "paused"))
	if errors.Is(e, os.ErrNotExist) {
		return "", nil
	}
	return string(b), e
}

// Paused gives the reason for the current pause, or "" when observation is not paused.
func (s LiveStore) Paused() string {
	raw, e := s.pausedRaw()
	if e != nil {
		return e.Error()
	}
	if i := strings.LastIndex(raw, pauseToken); i >= 0 {
		return raw[:i]
	}
	return raw
}

// Recover starts with no reusable open stop or patch base after an unrecorded write.
// then runs in the same transaction, after the recovery steps. Recovery removes only
// the pause it read; a pause written meanwhile stays for the next eligible event. A
// repeated recovery, after a crash before the removal, reopens nothing.
func (s LiveStore) Recover(scope Scope, now time.Time, then func(*LiveData) error) error {
	read, err := s.pausedRaw()
	if err != nil {
		return err
	}
	err = s.Update(func(d *LiveData) error {
		if read != "" {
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
		}
		if then != nil {
			return then(d)
		}
		return nil
	})
	if err != nil || read == "" {
		return err
	}
	// The event is committed. A pause that cannot be removed stays, and the next
	// eligible event recovers again, so a cleanup failure is not a record failure.
	_ = s.pauseLocked(func() error {
		now, e := s.pausedRaw()
		if e != nil || now != read {
			return e
		}
		if e = os.Remove(filepath.Join(s.Dir, "paused")); e != nil {
			return e
		}
		return syncDir(s.Dir)
	})
	return nil
}

// Remember retains only the repeat key for the cited goal, independent of other inputs.
func (d *LiveData) Remember(n Notice) {
	var until time.Time
	if n.TurnStatus == "local matches" {
		until = n.Opened.Add(retention)
	}
	for _, ref := range n.Dependencies {
		if ref.Kind == KindMessage && ref.Hash == n.Wording && ref.Repo == n.GoalRepo {
			until = ref.At.Add(retention)
			break
		}
	}
	d.Suppressed[n.repeatKey()] = Suppression{KeyRoot: d.ScopeBase, KeyGoal: n.GoalRepo, Repo: n.Repo, GoalRepo: n.GoalRepo, Until: until, Offered: n.Offered}
}
func (n Notice) repeatKey() string {
	if n.TurnStatus != "" {
		return entryID(n.Session, n.AC, n.Origin, n.Wording)
	}
	return entryID(n.AC, n.Origin, n.Wording)
}
func (d LiveData) AlreadyOffered(ac string, e Entry) bool {
	return d.hasRepeat(Notice{AC: ac, GoalRepo: e.Repo, Origin: e.Goal(), Wording: e.Hash})
}

// A legacy mark can outlive its notice. Recreate its hash in the naming scheme
// it was written under, including its original goal owner for nested work trees.
func (d LiveData) hasRepeat(n Notice) bool {
	if _, ok := d.Suppressed[n.repeatKey()]; ok {
		return true
	}
	for key, mark := range d.Suppressed {
		if mark.GoalRepo != n.GoalRepo || mark.KeyRoot == "" || mark.KeyRoot == d.ScopeBase && mark.KeyGoal == n.GoalRepo {
			continue
		}
		candidate := n
		if _, ok := acRepo(n.AC); ok {
			path := n.AC
			if filepath.IsLocal(path) {
				path = filepath.Join(d.ScopeBase, path)
			}
			if mark.KeyRoot != "/" {
				rel, err := filepath.Rel(mark.KeyRoot, path)
				if err != nil || !filepath.IsLocal(rel) {
					continue
				}
				path = rel
			}
			candidate.AC = path
		}
		if idea, ok := strings.CutPrefix(n.Origin, "idea "+n.GoalRepo+" "); ok {
			candidate.Origin = "idea " + mark.KeyGoal + " " + idea
		}
		if candidate.repeatKey() == key {
			return true
		}
	}
	return false
}

func (d *LiveData) ReserveNotice(n Notice, at time.Time) bool {
	if d.hasRepeat(n) {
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
