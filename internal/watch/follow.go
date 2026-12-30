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
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Running is one interactive session that its client reports as running. Source is the file that says so: a
// Claude session file or a Codex writer lock.
type Running struct {
	Client, ID, Source string
}

// RunningSessions lists the sessions each client reports as running: a Claude session file that names a live
// process with the recorded start time, and a Codex writer lock that exists and is held.
func RunningSessions(claudeHome, codexHome string) []Running {
	var out []Running
	files, _ := filepath.Glob(filepath.Join(claudeHome, "sessions", "*.json"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var s struct {
			PID        int    `json:"pid"`
			SessionID  string `json:"sessionId"`
			ProcStart  string `json:"procStart"`
			Entrypoint string `json:"entrypoint"`
		}
		if json.Unmarshal(b, &s) != nil || s.PID < 2 || s.SessionID == "" || s.ProcStart == "" || s.Entrypoint != "" && s.Entrypoint != "cli" {
			continue
		}
		if start := processStart(s.PID); start == "" || start != strings.Join(strings.Fields(s.ProcStart), " ") {
			continue
		}
		out = append(out, Running{"claude", s.SessionID, f})
	}
	locks, _ := filepath.Glob(filepath.Join(codexHome, "thread-writer-locks", "*.lock"))
	for _, l := range locks {
		id := strings.TrimSuffix(filepath.Base(l), ".lock")
		if id == "" || !held(l) {
			continue
		}
		// The lock shows only that the thread is loaded; its rollout header must show one the user types in.
		rollouts, _ := filepath.Glob(filepath.Join(codexHome, "sessions", "*", "*", "*", "rollout-*-"+id+".jsonl"))
		if len(rollouts) == 0 {
			continue
		}
		if client, _, _, err := Identity(rollouts[0]); err != nil || client != "codex" {
			continue
		}
		out = append(out, Running{"codex", id, l})
	}
	slices.SortFunc(out, func(a, b Running) int { return strings.Compare(a.Client+a.ID, b.Client+b.ID) })
	return out
}

// processStart gives a process's start time as Claude Code records it in a session file: the ps form in UTC.
func processStart(pid int) string {
	if syscall.Kill(pid, 0) != nil && !errors.Is(syscall.Kill(pid, 0), syscall.EPERM) {
		return ""
	}
	cmd := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "lstart=")
	cmd.Env = append(os.Environ(), "TZ=UTC")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.Join(strings.Fields(string(out)), " ")
}

// held reports whether another process holds the lock on path. A lock no one holds is taken and released at
// once; a held one is never taken.
func held(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if err == nil {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return false
	}
	return errors.Is(err, syscall.EWOULDBLOCK)
}

// FollowPoint is how far the follower has read one transcript, and what it needs to go on from there. It is
// saved only after complete lines.
type FollowPoint struct {
	Client, Session string
	Skip            bool   `json:",omitempty"` // the header shows a session the user does not type in
	Launch, Folder  string `json:",omitempty"` // the folder the session started in, and the latest line's
	Offset          int64
	Device, Inode   uint64
	HeadLen         int64                 `json:",omitempty"` // the bytes up to the end of the line that decided the header
	Head            string                `json:",omitempty"` // their digest
	Tail            string                `json:",omitempty"` // digest of up to tailBytes before Offset
	Tools           map[string]FollowTool `json:",omitempty"` // Claude writes waiting for their result
	Last            string                `json:",omitempty"` // Claude: the latest reply text in this turn
	LastFolder      string                `json:",omitempty"` // the folder of the line that gave Last
	Turn, Cwd       string                `json:",omitempty"` // Codex: the open turn and its folder
	Waiting         []Signal              `json:",omitempty"` // Codex events that wait for their turn's folder
	At              time.Time             `json:",omitzero"`  // the latest event time given
}

// FollowTool is a Claude write call whose result has not been read yet.
type FollowTool struct {
	Name, Cwd string
	Input     json.RawMessage
}

const tailBytes = 4096

// ErrInvalidLine marks a complete line that is not a valid record, or lacks a required field. Reading stops
// before it, so the checkpoint never passes it.
var ErrInvalidLine = errors.New("invalid transcript record")

// ReadNew reads the complete lines after p's offset and returns the events they record, in order, as the hooks
// gave them. A transcript replaced by another file, a shorter one or one whose header or bytes before the
// offset changed is read again from its start, and restarted is true. allowed reports whether a folder is in
// an allowed repository; a write call or reply text from any other folder is not kept in the point. With an
// invalid line, the events before it are returned with the point just before it, and an ErrInvalidLine.
func ReadNew(path string, p FollowPoint, allowed func(folder string) bool) (next FollowPoint, events []Signal, restarted bool, err error) {
	if allowed == nil {
		allowed = func(string) bool { return true }
	}
	f, err := os.Open(path)
	if err != nil {
		return p, nil, false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return p, nil, false, err
	}
	stat, ok := st.Sys().(*syscall.Stat_t)
	if !ok || !st.Mode().IsRegular() {
		return p, nil, false, errors.New("transcript is not a regular file")
	}
	if p.Client != "" || p.Skip {
		if uint64(stat.Dev) != p.Device || uint64(stat.Ino) != p.Inode || st.Size() < max(p.Offset, p.HeadLen) ||
			rangeDigest(f, 0, p.HeadLen) != p.Head || p.Offset > 0 && rangeDigest(f, max(p.Offset-tailBytes, 0), p.Offset) != p.Tail {
			p, restarted = FollowPoint{}, true
		}
	}
	p.Device, p.Inode = uint64(stat.Dev), uint64(stat.Ino)
	if p.Skip || st.Size() == p.Offset {
		return p, nil, restarted, nil
	}
	if p.Client == "" {
		client, id, cwd, n, decided, err := header(path)
		if err != nil {
			return p, nil, restarted, err
		}
		if !decided {
			return p, nil, restarted, nil
		}
		p.HeadLen, p.Head = n, rangeDigest(f, 0, n)
		if client == "" {
			p.Skip = true
			return p, nil, restarted, nil
		}
		p.Client, p.Session, p.Launch = client, id, cwd
	}
	if _, err = f.Seek(p.Offset, io.SeekStart); err != nil {
		return p, nil, restarted, err
	}
	reader := bufio.NewReader(io.LimitReader(f, st.Size()-p.Offset))
	var bad error
	for {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			break
		}
		if err != nil {
			return p, nil, restarted, err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			p.Offset += int64(len(line))
			continue
		}
		before := p
		more, e := p.step(path, line, allowed)
		if e != nil {
			p, bad = before, fmt.Errorf("%w at byte %d: %v", ErrInvalidLine, before.Offset, e)
			break
		}
		p.Offset += int64(len(line))
		events = append(events, more...)
	}
	p.Tail = rangeDigest(f, max(p.Offset-tailBytes, 0), p.Offset)
	return p, events, restarted, bad
}

// rangeDigest gives the digest of the bytes from start to end, or "" when they cannot be read.
func rangeDigest(f *os.File, start, end int64) string {
	b := make([]byte, end-start)
	if _, err := f.ReadAt(b, start); err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// header reads a transcript's header the way Identity does. decided is false while no header line is complete;
// n is the length up to the end of the line that decided it.
func header(path string) (client, id, cwd string, n int64, decided bool, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", "", 0, false, err
	}
	i := bytes.LastIndexByte(b, '\n')
	if i < 0 {
		return "", "", "", 0, false, nil
	}
	b = b[:i+1]
	for len(b) > 0 {
		end := bytes.IndexByte(b, '\n')
		line := b[:end]
		n += int64(end + 1)
		b = b[end+1:]
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var h struct {
			Type, Entrypoint, SessionID, Cwd string
			IsSidechain                      bool
			Payload                          *codexPayload
		}
		if json.Unmarshal(line, &h) != nil {
			return "", "", "", 0, false, errors.New("invalid transcript header")
		}
		if h.Type == "session_meta" && h.Payload != nil {
			if !interactiveCodex(h.Payload) {
				return "", "", "", n, true, nil
			}
			return "codex", h.Payload.ID, h.Payload.Cwd, n, true, nil
		}
		if h.Entrypoint != "" {
			if h.Entrypoint != "cli" || h.IsSidechain {
				return "", "", "", n, true, nil
			}
			return "claude", h.SessionID, h.Cwd, n, true, nil
		}
	}
	return "", "", "", 0, false, nil
}

// step turns one complete line into the events a hook gave for it. A line that is not a valid record, or lacks
// a required field, is an error, and step changes nothing.
func (p *FollowPoint) step(path string, line []byte, allowed func(string) bool) ([]Signal, error) {
	r, err := parseRecord(line)
	if err != nil {
		return nil, err
	}
	if missing := r.missing(); missing != "" {
		return nil, fmt.Errorf("record missing %s", missing)
	}
	var top struct {
		Type, Subtype, UUID string
		Timestamp           time.Time
		Cwd                 string
		SessionID           string `json:"sessionId"`
		IsSidechain         bool   `json:"isSidechain"`
		Payload             struct {
			Type, Cwd string
			Turn      string `json:"turn_id"`
			Last      string `json:"last_agent_message"`
			Item      struct {
				Type, ID, Status string
				Changes          json.RawMessage
			}
		}
	}
	if json.Unmarshal(line, &top) != nil {
		// A valid record of a shape the hooks never reported gives no event.
		return nil, nil
	}
	event := func(name string, h Hook, at time.Time) Signal {
		h.Event, h.ID, h.Path = name, p.Session, path
		if !at.After(p.At) {
			at = p.At.Add(time.Microsecond)
		}
		p.At = at
		return Signal{Hook: h, Client: p.Client, At: at}
	}
	if p.Client == "codex" {
		return p.stepCodex(top.Type, top.Payload.Type, top.Payload.Turn, top.Payload.Cwd, top.Payload.Last, top.Payload.Item.Type, top.Payload.Item.ID, top.Payload.Item.Status, top.Payload.Item.Changes, top.Timestamp, event, allowed), nil
	}
	if top.IsSidechain || top.SessionID != p.Session || !filepath.IsAbs(top.Cwd) {
		return nil, nil
	}
	p.Folder = top.Cwd
	if top.Type == "system" && top.Subtype == "turn_duration" {
		last := p.Last
		p.Last, p.LastFolder = "", ""
		return []Signal{withReceipt(event("Stop", Hook{Cwd: top.Cwd, Last: last}, top.Timestamp), top.UUID)}, nil
	}
	if r.Type != "user" && r.Type != "assistant" {
		return nil, nil
	}
	in := allowed(r.Cwd)
	var out []Signal
	if r.Type == "assistant" {
		var words []string
		for _, b := range r.blocks {
			switch {
			case b.Type == "text":
				words = append(words, b.Text)
			case b.Type == "tool_use" && (b.Name == "Write" || b.Name == "Edit" || b.Name == "MultiEdit"):
				// Only a write from an allowed folder to an allowed repository can count; no other input is kept.
				var target struct {
					FilePath string `json:"file_path"`
				}
				if json.Unmarshal(b.Input, &target) != nil || target.FilePath == "" {
					continue
				}
				if !filepath.IsAbs(target.FilePath) {
					target.FilePath = filepath.Join(r.Cwd, target.FilePath)
				}
				if !in || !allowed(filepath.Dir(target.FilePath)) {
					continue
				}
				if p.Tools == nil {
					p.Tools = map[string]FollowTool{}
				}
				p.Tools[b.ID] = FollowTool{b.Name, r.Cwd, b.Input}
			}
		}
		switch {
		case len(words) > 0 && in:
			p.Last, p.LastFolder = strings.Join(words, "\n"), r.Cwd
		case len(words) > 0:
			p.Last, p.LastFolder = "", ""
		}
		return nil, nil
	}
	for _, b := range r.blocks {
		call, ok := p.Tools[b.ToolUseID]
		if b.Type != "tool_result" || !ok {
			continue
		}
		delete(p.Tools, b.ToolUseID)
		if !b.IsError {
			out = append(out, event("PostToolUse", Hook{Cwd: call.Cwd, Tool: call.Name, ToolID: b.ToolUseID, Input: call.Input}, r.Timestamp))
		}
	}
	if genuineUserInput(r) {
		p.Last, p.LastFolder = "", ""
		out = append(out, event("UserPromptSubmit", Hook{Cwd: r.Cwd}, r.Timestamp))
	}
	return out, nil
}

func withReceipt(s Signal, key string) Signal {
	s.Receipt = key
	return s
}

// stepCodex keeps a turn's events until its folder is known. A turn that ends with no folder counts for no
// repository: its events are dropped.
func (p *FollowPoint) stepCodex(typ, kind, turn, cwd, last, itemType, itemID, status string, changes json.RawMessage, at time.Time, event func(string, Hook, time.Time) Signal, allowed func(string) bool) []Signal {
	var out []Signal
	give := func(s Signal) {
		if p.Cwd == "" {
			// A waiting write keeps only the files in allowed repositories.
			if s.Hook.Tool == "FileChange" {
				if left, _ := keepChanges(&s.Hook, allowed); !left {
					return
				}
			}
			p.Waiting = append(p.Waiting, s)
			return
		}
		s.Hook.Cwd = p.Cwd
		out = append(out, s)
	}
	switch {
	case typ == "session_meta":
		p.Turn, p.Cwd, p.Waiting = "", "", nil
	case typ == "turn_context":
		if !filepath.IsAbs(cwd) || turn != "" && p.Turn != "" && turn != p.Turn {
			return nil
		}
		if p.Turn == "" {
			p.Turn = turn
		}
		p.Cwd, p.Folder = cwd, cwd
		for _, s := range p.Waiting {
			give(s)
		}
		p.Waiting = nil
	case typ != "event_msg":
	case kind == "task_started":
		p.Turn, p.Cwd, p.Waiting = turn, "", nil
	case kind == "item_completed" && turn != "" && turn == p.Turn && itemType == "UserMessage":
		give(event("UserPromptSubmit", Hook{Turn: turn}, at))
	case kind == "item_completed" && turn != "" && turn == p.Turn && itemType == "FileChange" && status == "completed":
		give(event("PostToolUse", Hook{Turn: turn, Tool: "FileChange", ToolID: itemID, Input: changes}, at))
	case kind == "task_complete" && turn != "" && turn == p.Turn:
		if p.Cwd != "" {
			give(event("Stop", Hook{Turn: turn, Last: last}, at))
		}
		p.Turn, p.Cwd, p.Waiting = "", "", nil
	case kind == "turn_aborted":
		p.Turn, p.Cwd, p.Waiting = "", "", nil
	}
	return out
}

// Prune removes from the point what allowed no longer admits: a write call from or to a folder outside the
// allowed repositories, reply text from such a folder, and waiting Codex files outside them. It reports
// whether anything was removed.
func (p *FollowPoint) Prune(allowed func(string) bool) bool {
	pruned := false
	for id, call := range p.Tools {
		var target struct {
			FilePath string `json:"file_path"`
		}
		_ = json.Unmarshal(call.Input, &target)
		file := target.FilePath
		if file != "" && !filepath.IsAbs(file) {
			file = filepath.Join(call.Cwd, file)
		}
		if file == "" || !allowed(call.Cwd) || !allowed(filepath.Dir(file)) {
			delete(p.Tools, id)
			pruned = true
		}
	}
	if p.Last != "" && (p.LastFolder == "" || !allowed(p.LastFolder)) {
		p.Last, p.LastFolder, pruned = "", "", true
	}
	kept := p.Waiting[:0:0]
	for _, s := range p.Waiting {
		if s.Hook.Tool == "FileChange" {
			left, dropped := keepChanges(&s.Hook, allowed)
			pruned = pruned || dropped
			if !left {
				continue
			}
		}
		kept = append(kept, s)
	}
	if pruned {
		p.Waiting = kept
	}
	return pruned
}

// keepChanges drops the files of a Codex FileChange outside allowed repositories. left reports whether any
// file is left, and dropped whether any was dropped.
func keepChanges(h *Hook, allowed func(string) bool) (left, dropped bool) {
	var changes map[string]json.RawMessage
	if json.Unmarshal(h.Input, &changes) != nil {
		return false, true
	}
	for file := range changes {
		if !filepath.IsAbs(file) || !allowed(filepath.Dir(file)) {
			delete(changes, file)
			dropped = true
		}
	}
	if dropped && len(changes) > 0 {
		h.Input, _ = json.Marshal(changes)
	}
	return len(changes) > 0, dropped
}

// FollowFiles lists the transcripts the follower reads: each Claude transcript in a project folder the scope
// allows, and each Codex rollout. known names files and folders read before. folders lists each Claude
// project folder the scope allows, empty ones included, for file events.
func FollowFiles(claude, codex, root string, scope Scope, known map[string]bool) (files, folders []string, err error) {
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, nil, err
	}
	if scope, err = scope.Discover(); err != nil {
		return nil, nil, err
	}
	if files, err = liveFiles(claude, codex, real, scope, known); err != nil {
		return nil, nil, err
	}
	listed := claudeFolderMatch(real, scope)
	entries, _ := os.ReadDir(filepath.Join(claude, "projects"))
	for _, e := range entries {
		if e.IsDir() && listed(e.Name()) {
			folders = append(folders, filepath.Join(claude, "projects", e.Name()))
		}
	}
	return files, folders, nil
}
