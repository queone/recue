package watch

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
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
)

// Hook is the small part of either client's event that contributes evidence.
type Hook struct {
	Event  string          `json:"hook_event_name"`
	ID     string          `json:"session_id"`
	Turn   string          `json:"turn_id"`
	Path   string          `json:"transcript_path"`
	Cwd    string          `json:"cwd"`
	Tool   string          `json:"tool_name"`
	ToolID string          `json:"tool_use_id"`
	Input  json.RawMessage `json:"tool_input"`
	Output json.RawMessage `json:"tool_response"`
	Last   string          `json:"last_assistant_message"`
	Nested bool            `json:"stop_hook_active"`
	Remote bool            `json:"tool_target_is_remote"`
}
type Signal struct {
	Notice, Outcome string `json:",omitempty"`
	Receipt         string `json:",omitempty"`
	Source          string `json:",omitempty"` // the file that showed the session running
	Hook            Hook
	Client          string
	Writer          string
	PID             int
	Process         string
	At              time.Time
}

func LastMarker(text string) bool {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if lines[len(lines)-1] != "Awaiting Implement." {
		return false
	}
	fence := false
	for _, line := range lines[:len(lines)-1] {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fence = !fence
		}
	}
	return !fence
}
func latest(d *LiveData, path string) *Version {
	for i := len(d.Trail) - 1; i >= 0; i-- {
		if d.Trail[i].AC == path {
			return &d.Trail[i]
		}
	}
	return nil
}
func (d *LiveData) shut(id string, at time.Time) {
	c := d.Clients[id]
	k := StopID(id, c.Opened)
	if st, ok := d.Stops[k]; ok && st.Closed.IsZero() {
		st.Closed = at
		d.Stops[k] = st
	}
	c.Opened = time.Time{}
	c.WriteHash = ""
	c.Writes = nil
	c.WriteFence = at
	c.Pending = ""
	d.Clients[id] = c
	for k, n := range d.Notices {
		if n.Session == id && n.Closed.IsZero() {
			n.Closed = at
			d.Notices[k] = n
		}
	}
}
func replyKey(client, session, turn, tool string) string {
	if client == "claude" {
		return entryID(client, session, tool)
	}
	return entryID(client, session, turn)
}

func (d *LiveData) sawReply(reply string) bool {
	if d.ReplyKeys[reply] {
		return true
	}
	for _, st := range d.Stops {
		if st.Reply == reply {
			return true
		}
	}
	return false
}

func versionID(v Version) string {
	return entryID(v.Session, v.AC, v.ToolID, v.Time.UTC().Format(time.RFC3339Nano), v.Text)
}

// Look up the selected version by identity. A historical entry can carry a
// later wall-clock timestamp without being the write selected by the transcript.
func (d *LiveData) openVersion(id string) *Version {
	c := d.Clients[id]
	if c.Opened.IsZero() {
		return nil
	}
	st := d.Stops[StopID(id, c.Opened)]
	if !st.Closed.IsZero() {
		return nil
	}
	if st.Version == "" {
		v := latest(d, c.Pending)
		if v != nil && v.Session == id && v.Rebuilt && (c.Client != "claude" || c.WriteTool == v.ToolID) {
			return v
		}
		return nil
	}
	for i := len(d.Trail) - 1; i >= 0; i-- {
		v := &d.Trail[i]
		if v.Session == id && v.AC == st.AC && v.Rebuilt && (c.Client != "claude" || c.WriteTool == v.ToolID) && versionID(*v) == st.Version {
			return v
		}
	}
	return nil
}

func (d *LiveData) Open(v Version) bool {
	active := d.openVersion(v.Session)
	return active != nil && active.key() == v.key() && active.Text == v.Text
}

// Observe never invokes inference. Only a final marker paired with this turn's successful
// write returns a candidate. User input and newer writes invalidate an outstanding decision.
func (d *LiveData) Observe(root string, scope Scope, s Signal) (*Version, error) {
	h := s.Hook
	repo := scope.RepoOf(root, h.Cwd)
	if h.ID == "" || !scope.Allows(repo) || s.Writer != "" && !scope.Allows(s.Writer) || h.Remote {
		return nil, nil
	}
	c := d.Clients[h.ID]
	if s.At.After(c.LastSignal) {
		c.LastSignal = s.At
	} else if s.Client != "claude" || (h.Event != "PostToolUse" && h.Event != "Stop") || c.Pending == "" || !s.At.After(c.WriteFence) {
		return nil, nil
	}
	if c.Repo != "" && (c.Repo != repo && !scope.Allows(s.Writer) || c.Transcript != h.Path || c.Client != s.Client) {
		d.shut(h.ID, s.At)
		return nil, nil
	}
	c.AllRoot = scope.AllRoot
	c.Sources = scope.Sources
	c.Repo, c.Transcript, c.Client, c.PID, c.Process = repo, h.Path, s.Client, s.PID, s.Process
	if s.Source != "" {
		c.Source = s.Source
	}
	switch h.Event {
	case "SessionEnd":
		d.shut(h.ID, s.At)
		delete(d.Clients, h.ID)
		return nil, nil
	case "SessionStart", "UserPromptSubmit":
		if s.Client == "codex" && h.Turn != "" && d.sawReply(replyKey("codex", h.ID, h.Turn, "")) {
			d.Clients[h.ID] = c
			return nil, nil
		}
		if h.Event == "SessionStart" && !c.Opened.IsZero() && NoLaterInput(root, c) {
			d.Clients[h.ID] = c
			return nil, nil
		}
		d.shut(h.ID, s.At)
		c.WriteHash = ""
		c.Writes = nil
		c.FinishedWrites = nil
		c.WriteFence = s.At
		c.Pending = ""
		c.Opened = time.Time{}
		c.Turn = h.Turn
	case "PostToolUse":
		if c.Turn != "" && c.Turn != h.Turn {
			return nil, nil
		}
		if s.Client == "codex" && h.Turn != "" && d.sawReply(replyKey("codex", h.ID, h.Turn, "")) {
			return nil, nil
		}
		c.Turn = h.Turn
		paths := map[string]*string{}
		switch {
		case s.Client == "codex" && h.Tool == "apply_patch":
			var in struct{ Command string }
			var result string
			if json.Unmarshal(h.Input, &in) != nil || json.Unmarshal(h.Output, &result) != nil {
				return nil, errors.New("unreadable patch hook")
			}
			files, err := splitPatch(in.Command)
			if err != nil {
				d.shut(h.ID, s.At)
				d.Counts["unsupported patch"]++
				return nil, nil
			}
			for _, p := range files {
				rel, ok := planPath(root, h.Cwd, p.name, repo, scope)
				if !ok {
					continue
				}
				code := map[string]string{"Add": "A", "Update": "M", "Delete": "D"}[p.operation]
				if !strings.HasPrefix(result, "Exit code: 0\n") || !slices.Contains(strings.Split(result, "\n"), code+" "+p.name) {
					continue
				}
				paths[rel] = nil
				var base *string
				if prior := latest(d, rel); prior != nil && prior.Session == h.ID && prior.Rebuilt && prior.Native {
					base = &prior.Text
				}
				text, e := p.reconstruct(base)
				if e == nil {
					paths[rel] = &text
				}
			}
		case s.Client == "codex" && h.Tool == "FileChange":
			var changes map[string]fileChange
			if json.Unmarshal(h.Input, &changes) != nil {
				return nil, errors.New("unreadable file change")
			}
			// A transcript read again gives the same change again.
			if h.ToolID == "" || slices.ContainsFunc(d.Trail, func(v Version) bool { return v.Session == h.ID && v.ToolID == h.ToolID }) {
				return nil, nil
			}
			files := make([]string, 0, len(changes))
			for file := range changes {
				files = append(files, file)
			}
			slices.Sort(files)
			for _, file := range files {
				change := changes[file]
				rel, ok := planPath(root, h.Cwd, file, repo, scope)
				if !ok || change.Type == "delete" || change.Move != "" {
					continue
				}
				var base *string
				if prior := latest(d, rel); prior != nil && prior.Session == h.ID && prior.Rebuilt && prior.Native {
					base = &prior.Text
				}
				paths[rel] = change.text(base)
			}
		case s.Client == "claude" && (h.Tool == "Write" || h.Tool == "Edit" || h.Tool == "MultiEdit"):
			var in editInput
			if json.Unmarshal(h.Input, &in) != nil {
				return nil, errors.New("unreadable write hook")
			}
			rel, ok := planPath(root, h.Cwd, in.FilePath, repo, scope)
			if !ok {
				return nil, nil
			}
			paths[rel] = nil
			if h.ToolID == "" {
				d.Counts["unknown version"]++
				return nil, nil
			}
			if _, seen := c.Writes[h.ToolID]; seen || c.FinishedWrites[h.ToolID] {
				return nil, nil
			}
			if c.Writes == nil {
				c.Writes = make(map[string]pendingWrite)
				if c.Pending != "" && c.WriteTool != "" {
					c.Writes[c.WriteTool] = pendingWrite{c.Pending, c.WriteHash}
				}
			}
			c.WriteHash = writeHash(h.Tool, h.Cwd, in)

		default:
			return nil, nil
		}
		if len(paths) == 0 {
			return nil, nil
		}
		if _, repeat := paths[c.Pending]; s.Client == "claude" && c.WriteTool == h.ToolID && repeat {
			return nil, nil
		}
		if s.Client == "claude" {
			// Receipts can arrive across turns and writers in either order. They
			// contribute evidence only; a verified Stop owns the open decision.
			for path := range paths {
				c.Writes[h.ToolID] = pendingWrite{path, c.WriteHash}
				if c.Opened.IsZero() {
					c.Pending, c.WriteTool = path, h.ToolID
				}
			}
			break
		}
		d.shut(h.ID, s.At)
		c.Pending = ""
		c.Opened = time.Time{}
		for path, text := range paths {
			for id, other := range d.Clients {
				if id == h.ID || other.Pending != path {
					continue
				}
				if other.Opened.IsZero() {
					// Independent pending receipts remain available for either Stop.
					continue
				}
				if prior := d.openVersion(id); prior != nil && StillCurrent(root, *prior) {
					continue
				}
				d.shut(id, s.At)
			}
			c.WriteTool = h.ToolID
			target, _ := acRepo(path)
			writer := s.Writer
			if writer == "" {
				writer = repo
			}
			v := Version{AC: path, ToolID: h.ToolID, Repo: target, Writer: writer, Session: h.ID, Time: s.At, Native: s.Client == "codex"}
			if text != nil && len(*text) <= MaxACBytes {
				v.Rebuilt = true
				v.Text = *text
				if len(paths) == 1 {
					c.Pending = path
					c.NativeWrite = v.Time
				}
			} else {
				d.Counts["unknown version"]++
			}
			d.Trail = append(d.Trail, v)
		}
	case "Stop":
		if c.Pending == "" || (!c.Opened.IsZero() && s.Client != "claude") {
			return nil, nil
		}
		if c.Turn != h.Turn {
			return nil, nil
		}
		if h.Nested || !LastMarker(h.Last) {
			if h.Turn != "" && c.Opened.IsZero() {
				d.shut(h.ID, s.At)
			}
			d.Counts["skipped stop"]++
			return nil, nil
		}
		v := latest(d, c.Pending)
		if s.Client == "codex" && !c.NativeWrite.IsZero() {
			v = nil
			for i := len(d.Trail) - 1; i >= 0; i-- {
				write := &d.Trail[i]
				if write.Native && write.Session == h.ID && write.AC == c.Pending && write.Time.Equal(c.NativeWrite) {
					v = write
					break
				}
			}
		}
		if s.Client == "codex" && (v == nil || v.Session != h.ID || !v.Rebuilt) {
			return nil, nil
		}
		var reason string
		var confirmed Version
		evidence := stopEvidence{indexed: make(map[string]Version), finished: make(map[string]bool)}
		if s.Client == "claude" {
			for _, old := range d.Trail {
				if old.Session == h.ID && !old.Native && c.writesPath(old.AC) {
					evidence.indexed[old.ToolID] = Version{}
				}
			}
		}
		c.Boundary, confirmed, reason = transcriptBoundary(root, c, h, evidence)
		if reason == "" {
			reason = laterInputReason(root, c)
		}
		if reason != "" {
			// Without a turn ID, a delayed hook may describe an earlier reply.
			// Only a verified reply can act on this pending write.
			if h.Turn != "" && c.Opened.IsZero() {
				d.shut(h.ID, s.At)
			}
			d.Counts["unverified transcript"]++
			d.Counts["unverified transcript: "+reason]++
			return nil, nil
		}
		reply := replyKey(s.Client, h.ID, h.Turn, confirmed.ToolID)
		if d.sawReply(reply) {
			return nil, nil
		}
		candidate := v
		if s.Client == "claude" {
			candidate = &confirmed
		}
		var superseded []string
		for id, other := range d.Clients {
			if id == h.ID || other.Opened.IsZero() || other.Pending != candidate.AC {
				continue
			}
			prior := d.openVersion(id)
			if !StillCurrent(root, *candidate) || prior != nil && prior.Text == candidate.Text && NoLaterInput(root, other) {
				// Two live writers and no proof of supersession.
				return nil, nil
			}
			superseded = append(superseded, id)
		}
		for _, id := range superseded {
			d.shut(id, s.At)
		}
		if s.Client == "claude" {
			c.Pending, c.WriteTool = confirmed.AC, confirmed.ToolID
			if write, ok := c.Writes[confirmed.ToolID]; ok {
				c.WriteHash = write.Hash
			}
			confirmed.Writer = s.Writer
			if confirmed.Writer == "" {
				confirmed.Writer = repo
			}
			c.FinishedWrites = evidence.finished
			// Reconcile this writer and path only. The verified prefix also tells
			// us which saved versions lost their evidence when the file changed.
			d.Trail = slices.DeleteFunc(d.Trail, func(old Version) bool {
				if old.Native || old.Session != h.ID || old.AC != confirmed.AC {
					return false
				}
				proof := evidence.indexed[old.ToolID]
				return !proof.Rebuilt || proof.AC != old.AC || old.Text != proof.Text || old.ToolID == confirmed.ToolID
			})
			for i, old := range d.Trail {
				if old.Session == h.ID && !old.Native && old.AC == confirmed.AC {
					proof := evidence.indexed[old.ToolID]
					d.Trail[i].Time, d.Trail[i].Order = proof.Time, proof.Order
				}
			}
			d.MergeTrail([]Version{confirmed})
			v = &confirmed
		}
		if !c.Opened.IsZero() {
			d.shut(h.ID, s.At)
		}
		c.Opened = s.At
		for {
			if _, used := d.Stops[StopID(h.ID, c.Opened)]; !used {
				break
			}
			c.Opened = c.Opened.Add(time.Nanosecond)
		}
		d.ReplyKeys[reply] = true
		d.Stops[StopID(h.ID, c.Opened)] = LiveStop{Reply: reply, Version: versionID(*v), AC: v.AC, Repo: v.Repo, Session: h.ID, Opened: c.Opened}
		d.Clients[h.ID] = c
		d.Counts["open stops"]++
		return v, nil
	default:
		return nil, nil
	}
	d.Clients[h.ID] = c
	return nil, nil
}

func planPath(root, cwd, path, repo string, scope Scope) (string, bool) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	rel, e := filepath.Rel(root, path)
	if scope.AllRoot != "" {
		rel = filepath.Clean(path)
		root = "/"
	}
	r, ok := acRepo(rel)
	if scope.AllRoot != "" && (!isWorkTree(r) || scope.RepoOf(root, r) != r) {
		return "", false
	}
	if e != nil || !ok || (r != repo && !scope.Allows(r)) {
		return "", false
	}
	// A historical file may be gone. Check every surviving ancestor and reject
	// even a dangling link rather than resolving it outside the granted tree.
	for cur := filepath.Clean(path); ; cur = filepath.Dir(cur) {
		st, err := os.Lstat(cur)
		if err == nil && st.Mode()&os.ModeSymlink != 0 {
			return "", false
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		if cur == root {
			break
		}
		if filepath.Dir(cur) == cur {
			return "", false
		}
	}
	return rel, true
}

func writeHash(tool, cwd string, in editInput) string {
	if !filepath.IsAbs(in.FilePath) {
		in.FilePath = filepath.Join(cwd, in.FilePath)
	}
	data, _ := json.Marshal(in)
	return entryID(tool, string(data))
}

func (d *LiveData) End(id string, at time.Time) { d.shut(id, at); delete(d.Clients, id) }

// StillCurrent can only veto a tool-reconstructed version. Disk contents never supply
// an author, an input to the judge, or a missing patch base.
func StillCurrent(root string, v Version) bool {
	b, e := readLiveFile(root, v.AC)
	return e == nil && string(b) == v.Text
}

type TranscriptBoundary struct {
	Device uint64
	Inode  uint64
	Size   int64
	Hash   string
}

type stopEvidence struct {
	indexed  map[string]Version // Only entries already stored for this session's pending paths.
	finished map[string]bool    // Successful plan writes since the latest user input.
}

func transcriptBoundary(root string, c Client, stop Hook, evidence stopEvidence) (TranscriptBoundary, Version, string) {
	f, err := os.Open(c.Transcript)
	if err != nil {
		return TranscriptBoundary{}, Version{}, "transcript open failed"
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return TranscriptBoundary{}, Version{}, "transcript stat failed"
	}
	if !st.Mode().IsRegular() || st.Size() == 0 {
		return TranscriptBoundary{}, Version{}, "no transcript boundary"
	}
	stat, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return TranscriptBoundary{}, Version{}, "no transcript identity"
	}
	h := sha256.New()
	reader := bufio.NewReader(io.LimitReader(f, st.Size()))
	var offset int64
	inTurn := false
	folderVerified := false
	var confirmed Version
	replay := newLiveReplay(root)
	replay.scope = Scope{AllRoot: c.AllRoot, Sources: c.Sources, resolved: map[string]string{}}
	writes := c.Writes
	if len(writes) == 0 && c.WriteTool != "" && c.Pending != "" {
		writes = map[string]pendingWrite{c.WriteTool: {c.Pending, c.WriteHash}}
	}
	matched := make(map[string]bool)
	proved := make(map[string]bool)
	reason := "turn not found"
	if c.Client == "claude" {
		reason = "write tool not found"
	}
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			if err != io.EOF {
				return TranscriptBoundary{}, Version{}, "transcript read failed"
			}
			if len(line) > 0 {
				return TranscriptBoundary{}, Version{}, "incomplete transcript line"
			}
			return TranscriptBoundary{}, Version{}, reason
		}
		offset += int64(len(line))
		h.Write(line)
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		r, err := parseRecord(line)
		if err != nil {
			return TranscriptBoundary{}, Version{}, "invalid transcript record"
		}
		if c.Client == "codex" {
			if r.Type == "turn_context" && codexTurnCwd(line) == "" {
				return TranscriptBoundary{}, Version{}, "turn_context missing absolute cwd"
			}
			if turn, start := turnMarker(r, line); start {
				inTurn = turn != "" && turn == stop.Turn
				if !inTurn {
					folderVerified = false
				} else if r.Type == "turn_context" {
					folderVerified = true
				}
				if inTurn && r.Type == "turn_context" && replay.scope.RepoOf(root, codexTurnCwd(line)) != c.Repo {
					return TranscriptBoundary{}, Version{}, "turn_context repository changed"
				}
				if inTurn {
					reason = "final reply not found"
				} else if reason != "turn not found" {
					reason = "different turn"
				}
			}
			if inTurn && !folderVerified {
				reason = "turn_context not found"
				continue
			}
			if !inTurn || r.Payload == nil || r.Payload.Role != "assistant" || r.Payload.Phase != "final_answer" {
				continue
			}
		} else {
			if !r.read || r.IsSidechain {
				continue
			}
			if missing := r.missing(); missing != "" {
				return TranscriptBoundary{}, Version{}, "incomplete Claude record: " + missing
			}
			if !replay.inSource(r, c.Repo, stop.ID) {
				inTurn = false
				clear(matched)
				clear(evidence.finished)
				if reason != "write tool not found" {
					reason = "session or repository changed"
				}
				continue
			}
			for _, b := range r.blocks {
				if write, ok := writes[b.ID]; b.Type == "tool_use" && ok {
					var in editInput
					matched[b.ID] = json.Unmarshal(b.Input, &in) == nil && writeHash(b.Name, r.Cwd, in) == write.Hash
					if matched[b.ID] {
						reason = "successful write result not found"
					} else {
						reason = "write input mismatch"
					}
				}
			}
			var t transcript
			replay.step(r, &t)
			for _, w := range t.versions {
				if _, stored := evidence.indexed[w.ToolID]; stored && len(w.Text) <= MaxACBytes {
					evidence.indexed[w.ToolID] = w
				}
				evidence.finished[w.ToolID] = true
				write, received := writes[w.ToolID]
				valid := received && matched[w.ToolID] && w.AC == write.Path
				if valid {
					proved[w.ToolID] = true
				}
				inTurn = valid && w.Rebuilt && len(w.Text) <= MaxACBytes
				if inTurn {
					confirmed = w
					reason = "final reply not found"
				} else if valid {
					reason = "write result not eligible"
				} else if confirmed.ToolID != "" {
					reason = "superseded write"
				}
			}
			// A human message follows all tool results in the record and closes the decision.
			if genuineUserInput(r) {
				if inTurn || len(matched) > 0 {
					reason = "later user input"
				}
				inTurn = false
				clear(matched)
				clear(evidence.finished)
			}
			if !inTurn || r.Type != "assistant" || r.Message == nil || r.Message.StopReason != "end_turn" || slices.ContainsFunc(r.blocks, func(b block) bool { return b.Type == "tool_use" }) {
				continue
			}
			if len(proved) != len(writes) {
				reason = "pending write not confirmed"
				continue
			}
		}
		var words []string
		for _, b := range r.blocks {
			if b.Type == "text" || b.Type == "output_text" {
				words = append(words, b.Text)
			}
		}
		if strings.TrimSpace(strings.Join(words, "\n")) == strings.TrimSpace(stop.Last) {
			return TranscriptBoundary{Size: offset, Hash: hex.EncodeToString(h.Sum(nil)), Device: uint64(stat.Dev), Inode: uint64(stat.Ino)}, confirmed, ""
		}
		reason = "final reply text mismatch"
	}
}

func codexTurnCwd(line []byte) string {
	var turn struct{ Payload struct{ Cwd string } }
	if json.Unmarshal(line, &turn) != nil || !filepath.IsAbs(turn.Payload.Cwd) {
		return ""
	}
	return turn.Payload.Cwd
}

func turnMarker(r record, line []byte) (string, bool) {
	if r.Type != "event_msg" && r.Type != "turn_context" {
		return "", false
	}
	var event struct {
		Payload struct {
			Type string
			Turn string `json:"turn_id"`
		}
	}
	json.Unmarshal(line, &event)
	return event.Payload.Turn, r.Type == "turn_context" || event.Payload.Type == "task_started"
}

// ErrNoTurnEnd means a transcript does not show the end of the turn that was asked for.
var ErrNoTurnEnd = errors.New("the transcript does not show the turn's end")

// AfterTurn reads what follows the turn that ended with stop, in file order: whether the user has typed since,
// and the folder the session is in now. It finds the turn by its end record's own ID, never by time. An error
// means that the transcript gives no proof either way.
func AfterTurn(stop Signal) (typed bool, folder string, err error) {
	key := stop.Receipt
	if stop.Client == "codex" {
		key = stop.Hook.Turn
	}
	if key == "" {
		return false, "", ErrNoTurnEnd
	}
	f, err := os.Open(stop.Hook.Path)
	if err != nil {
		return false, "", err
	}
	defer f.Close()
	folder = stop.Hook.Cwd
	found := false
	for reader := bufio.NewReader(f); ; {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			switch {
			case len(line) > 0:
				return false, "", errors.New("the transcript's last line is incomplete")
			case !found:
				return false, "", ErrNoTurnEnd
			}
			return typed, folder, nil
		}
		if err != nil {
			return false, "", err
		}
		if len(bytes.TrimSpace(line)) == 0 || !found && !bytes.Contains(line, []byte(key)) {
			continue
		}
		var at struct {
			Type, Subtype, UUID, Cwd string
			SessionID                string `json:"sessionId"`
			IsSidechain              bool   `json:"isSidechain"`
			Payload                  struct {
				Type string
				Turn string `json:"turn_id"`
			}
		}
		if !found {
			if json.Unmarshal(line, &at) == nil {
				found = stop.Client == "claude" && at.Type == "system" && at.Subtype == "turn_duration" && at.UUID == key ||
					stop.Client == "codex" && at.Type == "event_msg" && at.Payload.Type == "task_complete" && at.Payload.Turn == key
			}
			continue
		}
		r, err := parseRecord(line)
		if err != nil {
			return false, "", err
		}
		if missing := r.missing(); missing != "" {
			return false, "", fmt.Errorf("record missing %s", missing)
		}
		if genuineUserInput(r) {
			typed = true
		}
		if stop.Client == "codex" {
			// Only the user starts a Codex turn.
			if turn, start := turnMarker(r, line); start && turn != key {
				typed = true
			}
		} else if json.Unmarshal(line, &at) == nil && at.SessionID == stop.Hook.ID && !at.IsSidechain && filepath.IsAbs(at.Cwd) {
			folder = at.Cwd
		}
	}
}

// NoLaterInput checks a verified plan stop's transcript. A queued or missed hook
// must not turn an already answered plan into an open decision. An unreadable tail
// gives no proof. Only the part after this stop can close it.
func NoLaterInput(root string, c Client) bool { return laterInputReason(root, c) == "" }

func laterInputReason(root string, c Client) string {
	f, e := os.Open(c.Transcript)
	if e != nil {
		return "transcript reopen failed"
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return "transcript stat failed"
	}
	stat, ok := st.Sys().(*syscall.Stat_t)
	if !ok || uint64(stat.Dev) != c.Boundary.Device || uint64(stat.Ino) != c.Boundary.Inode {
		return "transcript identity changed"
	}
	if c.Boundary.Size <= 0 || st.Size() < c.Boundary.Size {
		return "transcript shortened"
	}
	digest := sha256.New()
	if _, e = io.CopyN(digest, f, c.Boundary.Size); e != nil || hex.EncodeToString(digest.Sum(nil)) != c.Boundary.Hash {
		return "transcript prefix changed"
	}
	// Inspect the full tail since the stop. A partial or large tail is inconclusive.
	if st.Size()-c.Boundary.Size > 4<<20 {
		return "transcript tail too large"
	}
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 4096), 4<<20)
	for scan.Scan() {
		if len(bytes.TrimSpace(scan.Bytes())) == 0 {
			continue
		}
		r, e := parseRecord(scan.Bytes())
		if e != nil {
			return "invalid transcript tail"
		}
		if missing := r.missing(); missing != "" {
			return "incomplete transcript tail: " + missing
		}
		if c.Client == "codex" {
			if r.Type == "turn_context" {
				cwd := codexTurnCwd(scan.Bytes())
				if cwd == "" {
					return "turn_context missing absolute cwd"
				}
				if (Scope{AllRoot: c.AllRoot}).RepoOf(root, cwd) != c.Repo {
					return "turn_context repository changed"
				}
			}
			if turn, start := turnMarker(r, scan.Bytes()); start && turn != c.Turn {
				return "later turn"
			}
		}
		if c.Client == "claude" && !r.IsSidechain && (r.Type == "assistant" || r.Type == "user" && slices.ContainsFunc(r.blocks, func(b block) bool { return b.Type == "tool_result" })) {
			return "later assistant activity"
		}
		if genuineUserInput(r) {
			return "later user input"
		}
	}
	if scan.Err() != nil {
		return "transcript tail read failed"
	}
	return ""
}
