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
	"sync"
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
// A generation has two parts under one manifest: state, written by every transaction, and
// evidence, written only when it changed.
type LiveStore struct {
	Dir   string
	Limit int64
	// Trace, when set, receives the timing of each transaction this value runs.
	Trace func(Timing)
	// Cache, when set, keeps the decoded evidence part for every copy of this value.
	Cache *EvidenceCache
	// syncFolder, when set, replaces the folder sync, so a test can make it fail.
	syncFolder func(dir string) error
}

func (s LiveStore) syncDir() error {
	if s.syncFolder != nil {
		return s.syncFolder(s.Dir)
	}
	return syncDir(s.Dir)
}

// EvidenceCache keeps one decoded evidence part, keyed by its segment's name and file identity, so
// a transaction whose generation still names that same file decodes no evidence. It shares no
// slice, map or vector with any caller: each reader gets a deep copy, and a write that saves new
// evidence stores its own, with each time as a disk read gives it.
type EvidenceCache struct {
	mu      sync.Mutex
	name    string
	file    os.FileInfo
	ev      evidence
	decodes int // how many evidence segments this cache decoded
}

// NewEvidenceCache gives an empty cache.
func NewEvidenceCache() *EvidenceCache { return &EvidenceCache{} }

// evidence is a generation's evidence part: goals, trail entries, AC versions, their vectors,
// and the model that made the vectors.
type evidence struct {
	Compass, TrailEntries []Entry
	Trail                 []Version
	Info                  embed.Info
}

func evidenceOf(d *LiveData) evidence {
	return evidence{Compass: d.Compass, TrailEntries: d.TrailEntries, Trail: d.Trail, Info: d.Info}
}

func (e evidence) into(d *LiveData) {
	d.Compass, d.TrailEntries, d.Trail, d.Info = e.Compass, e.TrailEntries, e.Trail, e.Info
}

// clone gives a deep copy of e that keeps each nil slice nil.
func (e evidence) clone() evidence {
	entries := func(in []Entry) []Entry {
		if in == nil {
			return nil
		}
		out := slices.Clone(in)
		for i := range out {
			out[i].Vecs = cloneVecs(in[i].Vecs)
		}
		return out
	}
	out := evidence{Compass: entries(e.Compass), TrailEntries: entries(e.TrailEntries), Info: e.Info}
	if e.Trail != nil {
		out.Trail = slices.Clone(e.Trail)
		for i := range out.Trail {
			out.Trail[i].Vectors = cloneVecs(e.Trail[i].Vectors)
		}
	}
	return out
}

func cloneVecs(in [][]float32) [][]float32 {
	if in == nil {
		return nil
	}
	n := 0
	for _, v := range in {
		n += len(v)
	}
	all := make([]float32, n)
	out := make([][]float32, len(in))
	for i, v := range in {
		if v == nil {
			continue
		}
		out[i] = all[:len(v):len(v)]
		copy(out[i], v)
		all = all[len(v):]
	}
	return out
}

// equal reports whether e and o hold the same values, with each nil slice matched only by nil.
func (e evidence) equal(o evidence) bool {
	entries := func(a, b []Entry) bool {
		if (a == nil) != (b == nil) || len(a) != len(b) {
			return false
		}
		for i := range a {
			if !sameEntry(&a[i], &b[i]) {
				return false
			}
		}
		return true
	}
	if e.Info != o.Info || !entries(e.Compass, o.Compass) || !entries(e.TrailEntries, o.TrailEntries) {
		return false
	}
	if (e.Trail == nil) != (o.Trail == nil) || len(e.Trail) != len(o.Trail) {
		return false
	}
	for i := range e.Trail {
		if !sameVersion(&e.Trail[i], &o.Trail[i]) {
			return false
		}
	}
	return true
}

// entryFields and versionFields count the fields that sameEntry and sameVersion compare, so a
// test fails when a field is added without being compared.
const entryFields, versionFields = 15, 13

func sameEntry(x, y *Entry) bool {
	return x.SourceRecord == y.SourceRecord && x.Writer == y.Writer && x.ID == y.ID && x.Kind == y.Kind &&
		x.Repo == y.Repo && x.Session == y.Session && x.Idea == y.Idea && x.Time == y.Time && x.Text == y.Text &&
		x.Full == y.Full && x.Turn == y.Turn && x.Final == y.Final && x.Context == y.Context && x.Hash == y.Hash &&
		sameVecs(x.Vecs, y.Vecs)
}

func sameVersion(x, y *Version) bool {
	return x.SourceRecord == y.SourceRecord && x.Order == y.Order && x.ToolID == y.ToolID && x.Model == y.Model &&
		x.AC == y.AC && x.Repo == y.Repo && x.Session == y.Session && x.Writer == y.Writer && x.Time == y.Time &&
		x.Text == y.Text && x.Rebuilt == y.Rebuilt && x.Native == y.Native && sameVecs(x.Vectors, y.Vectors)
}

func sameVecs(a, b [][]float32) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		if (a[i] == nil) != (b[i] == nil) || !slices.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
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
	Write, Opened, Offered, Closed                                                                                              time.Time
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
	ReplyKeys    map[string]bool `json:",omitempty"` // Opaque replay keys outlive detailed stop records.
	Suppressed   map[string]Suppression
	Replaced     map[string]bool `json:"-"` // source checkpoints replaced during this refresh
	Sources      []string
	Schema       int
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

// schema is the store's format. A store of any other format is not read, except legacySchema, which the
// first write migrates.
const schema = 3

// legacySchema is the one-segment format before schema 3: a manifest naming one segment that holds both parts.
const legacySchema = 2

func freshLive() LiveData {
	return LiveData{Schema: schema, ReplyKeys: map[string]bool{}, Suppressed: map[string]Suppression{}, SourcePaths: map[string]string{}, Positions: map[string]int64{}, SourceHashes: map[string]string{}, SourceDirs: map[string]string{}, SourceTurns: map[string]string{}, Clients: map[string]Client{}, Follow: map[string]FollowPoint{}, Stops: map[string]LiveStop{}, Claims: map[string]time.Time{}, Notices: map[string]Notice{}, Counts: map[string]int{}}
}

// manifest is what `current` names: a state segment and an evidence segment, or one legacy segment.
type manifest struct{ state, evidence, legacy string }

func (m manifest) names(name string) bool {
	return name != "" && (name == m.state || name == m.evidence || name == m.legacy)
}

func (s LiveStore) readManifest() (manifest, error) {
	b, err := os.ReadFile(filepath.Join(s.Dir, "current"))
	if errors.Is(err, os.ErrNotExist) {
		return manifest{}, nil
	}
	if err != nil {
		return manifest{}, err
	}
	names := strings.Fields(string(b))
	for _, name := range names {
		if filepath.Base(name) != name || !strings.HasPrefix(name, "segment-") {
			return manifest{}, errors.New("invalid live manifest")
		}
	}
	switch len(names) {
	case 1:
		return manifest{legacy: names[0]}, nil
	case 2:
		if names[0] == names[1] {
			return manifest{}, errors.New("invalid live manifest")
		}
		return manifest{state: names[0], evidence: names[1]}, nil
	}
	return manifest{}, errors.New("invalid live manifest")
}

// readSegment decodes the named segment into d and checks its schema.
func (s LiveStore) readSegment(name string, d *LiveData, want int) error {
	b, err := os.ReadFile(filepath.Join(s.Dir, name))
	if err != nil {
		return err
	}
	d.Schema = 0
	if err = decodeSegment(b, d); err != nil {
		return err
	}
	if d.Schema != want {
		return fmt.Errorf("unsupported live schema %d", d.Schema)
	}
	return nil
}

// loaded is one generation as a transaction reads it: data the caller may change, and the
// evidence as stored, which nothing changes.
type loaded struct {
	m    manifest
	d    LiveData
	base evidence
}

// load reads the generation `current` names. Without withEvidence it reads the state part
// alone, and d holds no evidence. A legacy segment gives both parts, with no reusable evidence.
// d's evidence is a copy of base when the cache holds base or when mutable says the caller will
// change d; otherwise d owns base.
func (s LiveStore) load(withEvidence, mutable bool) (loaded, error) {
	l := loaded{d: freshLive()}
	var err error
	if l.m, err = s.readManifest(); err != nil || l.m == (manifest{}) {
		return l, err
	}
	if l.m.legacy != "" {
		if err = s.readSegment(l.m.legacy, &l.d, legacySchema); err != nil {
			return l, err
		}
		l.d.Schema = schema
		if !withEvidence {
			evidence{}.into(&l.d)
		}
		return l, nil
	}
	if err = s.readSegment(l.m.state, &l.d, schema); err != nil {
		return l, err
	}
	if !withEvidence {
		return l, nil
	}
	if l.base, err = s.evidence(l.m.evidence); err != nil {
		return l, err
	}
	if s.Cache != nil || mutable {
		l.base.clone().into(&l.d)
	} else {
		l.base.into(&l.d)
	}
	return l, nil
}

// evidence gives the named evidence part as stored: the cache's copy when the cache holds that
// segment, else a decoded one, which then fills the cache. The caller must not change it.
// A missing evidence file is an error even when the cache holds it, so no write publishes a
// generation that a new process cannot read.
func (s LiveStore) evidence(name string) (evidence, error) {
	file, err := os.Stat(filepath.Join(s.Dir, name))
	if err != nil {
		return evidence{}, err
	}
	if s.Cache != nil {
		s.Cache.mu.Lock()
		defer s.Cache.mu.Unlock()
		// A retired name that a later write reuses is another file, so it misses.
		if c := s.Cache; c.name == name && os.SameFile(c.file, file) && c.file.Size() == file.Size() &&
			c.file.ModTime().Equal(file.ModTime()) {
			return c.ev, nil
		}
	}
	var d LiveData
	if err = s.readSegment(name, &d, schema); err != nil {
		return evidence{}, err
	}
	ev := evidenceOf(&d)
	if s.Cache != nil {
		s.Cache.name, s.Cache.file, s.Cache.ev = name, file, ev
		s.Cache.decodes++
	}
	return ev, nil
}

// remember makes the cache hold ev as the named segment, in a copy of its own that equals what a
// disk read gives. base is the evidence the write loaded, already as a disk read gives it, so only
// entries that differ from it need the segment's JSON round trip. A copy that cannot be made leaves
// the cache empty, so the next read decodes; the commit stands.
func (s LiveStore) remember(name string, ev, base evidence) {
	if s.Cache == nil {
		return
	}
	c, err := asDecoded(ev, base)
	var file os.FileInfo
	if err == nil {
		file, err = os.Stat(filepath.Join(s.Dir, name))
	}
	s.Cache.mu.Lock()
	defer s.Cache.mu.Unlock()
	if err != nil {
		s.Cache.name, s.Cache.file, s.Cache.ev = "", nil, evidence{}
		return
	}
	s.Cache.name, s.Cache.file, s.Cache.ev = name, file, c
}

// asDecoded gives a deep copy of ev as a disk read of its segment gives it: strings and times after
// the JSON round trip, a goal with no vectors holding nil, and each entry in the list its kind decodes
// to. An entry equal to base's at the same place is already in that form.
func asDecoded(ev, base evidence) (evidence, error) {
	c := ev.clone()
	fix := func(list, was []Entry) error {
		for i := range list {
			if i < len(was) && sameEntry(&list[i], &was[i]) {
				continue
			}
			vecs := list[i].Vecs
			list[i].Vecs = nil
			b, err := json.Marshal(list[i])
			if err != nil {
				return err
			}
			var out Entry
			if err = json.Unmarshal(b, &out); err != nil {
				return err
			}
			if len(vecs) > 0 {
				out.Vecs = vecs
			}
			list[i] = out
		}
		return nil
	}
	if err := fix(c.Compass, base.Compass); err != nil {
		return c, err
	}
	if err := fix(c.TrailEntries, base.TrailEntries); err != nil {
		return c, err
	}
	for i := range c.Trail {
		if i < len(base.Trail) && sameVersion(&c.Trail[i], &base.Trail[i]) {
			continue
		}
		b, err := json.Marshal(c.Trail[i])
		if err != nil {
			return c, err
		}
		var out Version
		if err = json.Unmarshal(b, &out); err != nil {
			return c, err
		}
		c.Trail[i] = out
	}
	b, err := json.Marshal(c.Info)
	if err == nil {
		err = json.Unmarshal(b, &c.Info)
	}
	// Decoding files each goal by its kind: messages in the compass, the rest in the trail entries.
	var compass, trail []Entry
	for _, e := range append(c.Compass, c.TrailEntries...) {
		if e.Kind == KindMessage {
			compass = append(compass, e)
		} else {
			trail = append(trail, e)
		}
	}
	c.Compass, c.TrailEntries = compass, trail
	return c, err
}

// newSegment creates a segment file with a 128-bit random name, so a retired name never returns.
func (s LiveStore) newSegment() (*os.File, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	return os.OpenFile(filepath.Join(s.Dir, "segment-"+hex.EncodeToString(id[:])), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
}

// segmentMagic opens a segment, which keeps goal vectors as raw bytes after its JSON.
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
		return errors.New("the live segment has an unknown format")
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
	combined := d.Compass
	d.Compass = nil
	for _, entry := range combined {
		if entry.Kind == KindMessage {
			d.Compass = append(d.Compass, entry)
		} else {
			d.TrailEntries = append(d.TrailEntries, entry)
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

// Read gives the whole generation, in a copy the caller owns.
func (s LiveStore) Read() (LiveData, error) { return s.read(true) }

// ReadState gives the state part alone, with no goals, trail entries, AC versions or model, and
// opens no evidence segment.
func (s LiveStore) ReadState() (LiveData, error) { return s.read(false) }

func (s LiveStore) read(withEvidence bool) (d LiveData, err error) {
	err = s.locked(syscall.LOCK_SH, func(wait time.Duration) error {
		start := time.Now()
		l, e := s.load(withEvidence, false)
		d = l.d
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

// Update runs fn on the generation and publishes the result. Every publication writes a new state
// segment. It writes a new evidence segment only when fn changed the evidence, by value, or when the
// generation has no reusable evidence segment.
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
		l, err := s.load(true, true)
		if err != nil {
			return err
		}
		t.Load, step = max(time.Since(step), time.Nanosecond), time.Now()
		d := l.d
		if err = fn(&d); err != nil {
			return err
		}
		t.Change, step = max(time.Since(step), time.Nanosecond), time.Now()
		ev := evidenceOf(&d)
		writeEvidence := l.m.evidence == "" || !ev.equal(l.base)
		// A crash's leftovers are removed first, under the lock, so they never count against this write.
		// The folder is synced first, so the files that `current` names are those a crash would keep.
		if err = s.syncDir(); err != nil {
			return err
		}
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
			if (strings.HasPrefix(f.Name(), "segment-") || f.Name() == "next") && !l.m.names(f.Name()) {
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
			if !writeEvidence && f.Name() == l.m.evidence {
				// Reused evidence counts toward the new generation's cap.
				generationMax -= i.Size()
			}
		}
		// One budget covers every file this write stages.
		lw := &limitedWriter{room: min(limit-4096, generationMax)}
		var staged []string
		keep := false
		defer func() {
			if !keep {
				for _, name := range staged {
					os.Remove(filepath.Join(s.Dir, name))
				}
			}
		}()
		stage := func(part LiveData) (string, error) {
			f, err := s.newSegment()
			if err != nil {
				return "", err
			}
			defer f.Close()
			staged = append(staged, filepath.Base(f.Name()))
			// The header is patched in place, so the segment needs no second pass or buffer.
			lw.Writer = f
			bw := bufio.NewWriterSize(lw, 256<<10)
			part.Schema = schema
			if err = encodeSegment(flushedAt{f, bw}, bw, part); err != nil {
				return "", err
			}
			if err = bw.Flush(); err != nil {
				return "", err
			}
			if err = f.Sync(); err != nil {
				return "", err
			}
			return filepath.Base(f.Name()), f.Close()
		}
		next := manifest{evidence: l.m.evidence}
		if writeEvidence {
			var part LiveData
			ev.into(&part)
			if next.evidence, err = stage(part); err != nil {
				return err
			}
		}
		state := d
		evidence{}.into(&state)
		if next.state, err = stage(state); err != nil {
			return err
		}
		m := filepath.Join(s.Dir, "next")
		mf, err := os.OpenFile(m, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		if _, err = mf.WriteString(next.state + "\n" + next.evidence + "\n"); err == nil {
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
		if err = s.syncDir(); err != nil {
			return err
		}
		if writeEvidence {
			s.remember(next.evidence, ev, l.base)
		}
		// Only now, with the new manifest durable, go the segments it does not name.
		for _, old := range []string{l.m.state, l.m.evidence, l.m.legacy} {
			if old != "" && !next.names(old) {
				if err = os.Remove(filepath.Join(s.Dir, old)); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Expire removes what the 30-day limit no longer keeps, and reports whether it changed anything.
// Observation on or off removes nothing.
func (d *LiveData) Expire(now time.Time) (changed bool) {
	cut := now.Add(-retention)
	lists := len(d.TrailEntries) + len(d.Compass) + len(d.Trail) + len(d.Misses)
	d.TrailEntries = slices.DeleteFunc(d.TrailEntries, func(e Entry) bool {
		return (e.Kind == KindAgent || e.Kind == KindAC) && e.Time.Before(cut)
	})
	d.Compass = slices.DeleteFunc(d.Compass, func(e Entry) bool { return e.Kind == KindMessage && e.Time.Before(cut) })
	d.Trail = slices.DeleteFunc(d.Trail, func(v Version) bool { return v.Time.Before(cut) })
	for id, v := range d.Stops {
		if v.Opened.Before(cut) {
			if v.Reply != "" {
				d.ReplyKeys[v.Reply] = true
			}
			delete(d.Stops, id)
			changed = true
		}
	}
	for key, mark := range d.Suppressed {
		if !mark.Until.IsZero() && !now.Before(mark.Until) {
			delete(d.Suppressed, key)
			changed = true
		}
	}
	for id, n := range d.Notices {
		if !n.Offered.IsZero() && n.TurnStatus != "sending" {
			old, had := d.Suppressed[n.repeatKey()]
			d.Remember(n)
			if got := d.Suppressed[n.repeatKey()]; !had || !sameSuppression(old, got) {
				changed = true
			}
		}
		expired := n.Opened.Before(cut)
		for _, ref := range n.Dependencies {
			if (ref.Kind == KindMessage || ref.Kind == KindAgent || ref.Kind == KindAC) && ref.At.Before(cut) {
				expired = true
			}
		}
		if expired && n.Offered.IsZero() {
			delete(d.Notices, id)
			changed = true
		} else if expired {
			if n.LocalMatches != nil || n.PlanQuote+n.GoalQuote+n.Reason+n.Question+n.Effect+n.Decision+n.Source != "" {
				changed = true
			}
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
			changed = true
		}
	}
	d.Misses = slices.DeleteFunc(d.Misses, func(m Miss) bool { return m.Time.Before(cut) })
	return changed || len(d.TrailEntries)+len(d.Compass)+len(d.Trail)+len(d.Misses) != lists
}

func sameSuppression(a, b Suppression) bool {
	return a.Repo == b.Repo && a.GoalRepo == b.GoalRepo && a.Until.Equal(b.Until) && a.Offered.Equal(b.Offered)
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
func (s LiveStore) Recover(now time.Time, then func(*LiveData) error) error {
	read, err := s.pausedRaw()
	if err != nil {
		return err
	}
	err = s.Update(func(d *LiveData) error {
		if read != "" {
			d.Expire(now)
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
	d.Suppressed[n.repeatKey()] = Suppression{Repo: n.Repo, GoalRepo: n.GoalRepo, Until: until, Offered: n.Offered}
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

func (d LiveData) hasRepeat(n Notice) bool {
	_, ok := d.Suppressed[n.repeatKey()]
	return ok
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
