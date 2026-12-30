package watch

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/queone/rede/internal/embed"
)

// Identity reads only the session header to establish who produced the file.
func Identity(path string) (client, id, cwd string, err error) {
	f, e := os.Open(path)
	if e != nil {
		return "", "", "", e
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 4096), 16<<20)
	for scan.Scan() {
		if len(bytes.TrimSpace(scan.Bytes())) == 0 {
			continue
		}
		var h struct {
			Type, Entrypoint, Cwd, SessionID string
			IsSidechain                      bool
			Payload                          *codexPayload
		}
		if e = json.Unmarshal(scan.Bytes(), &h); e != nil {
			return "", "", "", errors.New("invalid transcript header")
		}
		if h.Type == "session_meta" && h.Payload != nil {
			if !interactiveCodex(h.Payload) {
				return "", "", "", nil
			}
			return "codex", h.Payload.ID, h.Payload.Cwd, nil
		}
		if h.Entrypoint != "" {
			if h.Entrypoint != "cli" || h.IsSidechain {
				return "", "", "", nil
			}
			return "claude", h.SessionID, h.Cwd, nil
		}
	}
	return "", "", "", scan.Err()
}

var pasted = regexp.MustCompile(`(?s)<pasted_content(?: [^>]*)?>.*?</pasted_content[^>]*>`)

var noticeHeader = regexp.MustCompile(`^W-[a-f0-9]{16}(?:[[:space:]]|$)`)

func cleanGoal(s string) string {
	s = pasted.ReplaceAllString(s, "")
	if strings.Contains(s, PrivateOrigin) || strings.Contains(s, "<pasted_content") || strings.Contains(s, "rede question") || strings.Contains(s, "W-") && strings.Contains(s, "Evidence:") {
		return ""
	}
	var lines []string
	inNotice := false
	for v := range strings.SplitSeq(s, "\n") {
		text := strings.TrimSpace(v)
		if noticeHeader.MatchString(text) {
			inNotice = true
			continue
		}
		if inNotice {
			if strings.HasPrefix(text, "Earlier goal (") {
				inNotice = false
			}
			continue
		}

		if !strings.HasPrefix(strings.TrimSpace(v), ">") {
			lines = append(lines, v)
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func claudeDirName(p string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, p)
}

// Only used on a discovery error. Claude's encoding maps both separators and
// punctuation to '-'. Check possible allowed folders before reporting a gap.
func allowedClaudeFolder(root, name string, scope Scope) bool {
	for _, repo := range scope.Sources {
		dir := filepath.Join(root, repo)
		if claudeDirName(dir) == name {
			return true
		}
		if (repo == "." && scope.AllRoot == "") || !strings.HasPrefix(name, claudeDirName(dir)+"-") {
			continue
		}
		found := false
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() {
				return nil
			}
			key := claudeDirName(path)
			if key == name {
				found = true
				return filepath.SkipAll
			}
			if !strings.HasPrefix(name, key+"-") {
				return filepath.SkipDir
			}
			return nil
		})
		if found || err != nil {
			return true
		}
	}
	return false
}

// claudeFolderMatch reports whether a Claude project folder's name is one liveFiles lists: a source's own
// folder, or one nested under it.
func claudeFolderMatch(root string, scope Scope) func(name string) bool {
	allowedDirs := map[string]bool{}
	var nestedPrefixes []string
	for _, repo := range scope.Sources {
		name := claudeDirName(filepath.Join(root, repo))
		allowedDirs[name] = true
		if repo != "." || scope.AllRoot != "" {
			nestedPrefixes = append(nestedPrefixes, name+"-")
		}
	}
	return func(name string) bool {
		return allowedDirs[name] || slices.ContainsFunc(nestedPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
	}
}

func liveFiles(claude, codex, root string, scope Scope, known map[string]bool) ([]string, error) {
	var paths []string
	listed := claudeFolderMatch(root, scope)
	for _, dir := range []string{filepath.Join(claude, "projects"), filepath.Join(codex, "sessions")} {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if filepath.Dir(path) == filepath.Join(claude, "projects") && !known[path] && !allowedClaudeFolder(root, filepath.Base(path), scope) {
					return filepath.SkipDir
				}
				return err
			}
			if d.IsDir() {
				if dir == filepath.Join(claude, "projects") && filepath.Dir(path) == dir && !listed(d.Name()) {
					return filepath.SkipDir
				}
				if filepath.Base(d.Name()) == "subagents" {
					return filepath.SkipDir
				}
				if dir == filepath.Join(claude, "projects") && filepath.Dir(path) != dir && path != dir {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type().IsRegular() && strings.HasSuffix(d.Name(), ".jsonl") {
				paths = append(paths, path)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return paths, nil
}

// Refresh reads only complete new records. The caller publishes the returned entries
// and positions together after rechecking scope, outside the hook's request path.
func Refresh(d LiveData, root, claude, codex string, scope Scope, emb embed.Embedder, now time.Time) (LiveData, error) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return d, err
	}
	root = realRoot
	scope, err = scope.Discover()
	if err != nil {
		return d, err
	}
	since := now.Add(-retention)
	d.Expire(scope, now)
	d.Incomplete = ""
	known := map[string]bool{}
	for _, path := range d.SourcePaths {
		known[path], known[filepath.Dir(path)] = true, true
	}
	for _, c := range d.Clients {
		known[c.Transcript], known[filepath.Dir(c.Transcript)] = true, true
	}
	files, err := liveFiles(claude, codex, root, scope, known)
	if err != nil {
		return d, err
	}
	// Preserve unchanged windows when a transcript grows or AC chunks are regrouped.
	cached := make(map[string][][]float32, len(d.TrailEntries))
	for _, e := range d.TrailEntries {
		if len(e.Vecs) > 0 {
			cached[e.Text] = e.Vecs
		}
	}
	var additions []Entry
	for _, path := range files {
		unadmitted := func() bool {
			dir := filepath.Dir(path)
			return !known[path] && !known[dir] && filepath.Dir(dir) == filepath.Join(claude, "projects") && !allowedClaudeFolder(root, filepath.Base(dir), scope)
		}
		st, e := os.Stat(path)
		if e != nil {
			if unadmitted() {
				continue
			}
			return d, e
		}
		if st.ModTime().Before(since) {
			continue
		}
		// Include the session ID in the checkpoint. A replaced file never inherits another session's offset.
		client, id, launch, e := Identity(path)
		if e != nil {
			if unadmitted() {
				continue
			}
			return d, fmt.Errorf("%s: %w", filepath.Base(path), e)
		}
		if client == "" {
			continue
		}
		// Each line counts for the repository its own folder names, so one transcript can feed several.
		repos, waiting, e := sourceRepos(&d, path, client, id, launch, root, scope)
		if e != nil {
			return d, fmt.Errorf("%s: %w", filepath.Base(path), e)
		}
		if waiting {
			d.Incomplete = errAwaitFolder.Error()
		}
		for _, repo := range repos {
			var err error
			if additions, err = d.refreshSource(path, client, id, repo, root, scope, since, now, additions); err != nil {
				return d, err
			}
		}
	}
	// Read each current plan and replace its previous active wording. Preserve the first
	// observation time of an unchanged idea across refreshes.
	for _, repo := range scope.Sources {
		dir := filepath.Join(root, repo)
		real, e := filepath.EvalSymlinks(dir)
		if e != nil || real != dir {
			return d, fmt.Errorf("cannot confirm plan source %s", repo)
		}
		b, e := readLiveFile(root, filepath.Join(repo, "plan.md"))
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return d, e
		}
		at := now
		if st, e := os.Stat(filepath.Join(dir, "plan.md")); e == nil && st.ModTime().Before(at) {
			at = st.ModTime()
		}
		// Load committed history once, then append only changes to the working copy.
		var last []Entry
		for _, e := range d.TrailEntries {
			if e.Repo == repo && (e.Kind == KindIdea || e.Kind == KindWithdrawal) {
				last = append(last, e)
			}
		}
		if len(last) == 0 {
			entries, err := PlanEntries(root, repo, at)
			if err != nil {
				return d, err
			}
			d.TrailEntries = append(d.TrailEntries, entries...)
		} else {
			current := map[string]string{}
			for _, e := range last {
				if e.Kind == KindWithdrawal {
					delete(current, e.Idea)
				} else if e.Full != "" {
					current[e.Idea] = e.Full
				}
			}
			for _, e := range ideaEntries(repo, []planRevision{{Time: time.Time{}, Ideas: current}, {Time: at, Ideas: parseIdeas(string(b))}}) {
				if !e.Time.IsZero() {
					d.TrailEntries = append(d.TrailEntries, e)
				}
			}
		}
	}
	ids := map[string]bool{}
	for _, item := range d.Compass {
		ids[item.ID] = true
	}
	for _, item := range additions {
		if !ids[item.ID] {
			d.Compass = append(d.Compass, item)
			ids[item.ID] = true
		}
	}
	d.TrailEntries = slices.DeleteFunc(d.TrailEntries, func(e Entry) bool { return e.Kind == KindAC })
	d.TrailEntries = append(d.TrailEntries, acEntries(d.Trail, since)...)
	for i := range d.TrailEntries {
		if len(d.TrailEntries[i].Vecs) == 0 {
			d.TrailEntries[i].Vecs = cached[d.TrailEntries[i].Text]
		}
	}
	d.Paired = true
	if len(d.Compass)+len(d.TrailEntries) >= MaxChunks() {
		return d, fmt.Errorf("compass reaches the %d chunk limit", MaxChunks())
	}
	err = vectorize(&d, emb)
	return d, err
}

// refreshSource reads the lines of one transcript that count for repo. A source is a repository and a session.
func (d *LiveData) refreshSource(path, client, id, repo, root string, scope Scope, since, now time.Time, additions []Entry) ([]Entry, error) {
	key := repo + "\x00" + id
	pos := d.Positions[key]
	cursor := goalCursor{}
	if _, checked := d.SourceTurns[key]; client == "codex" && !checked && pos != 0 {
		// Old checkpoints did not prove a Codex goal's turn directory.
		pos = 0
		d.Compass = slices.DeleteFunc(d.Compass, func(e Entry) bool { return e.Kind == KindMessage && e.Session == id && e.Repo == repo })
	}
	if pos > 0 {
		cursor = goalCursor{d.SourceDirs[key], d.SourceTurns[key]}
	}
	end, hash, items, e := readGoals(path, client, repo, id, pos, d.SourceHashes[key], since, MaxChunks()-len(additions), root, &cursor, scope)
	replaced := errors.Is(e, errPrefixChanged)
	if replaced {
		d.Compass = slices.DeleteFunc(d.Compass, func(item Entry) bool { return item.Repo == repo && item.Session == id })
		pos = 0
		cursor = goalCursor{}
		end, hash, items, e = readGoals(path, client, repo, id, 0, "", since, MaxChunks()-len(additions), root, &cursor, scope)
	}
	if errors.Is(e, errAwaitFolder) {
		d.Incomplete = errAwaitFolder.Error()
	} else if e != nil {
		return additions, fmt.Errorf("%s: %w", repo, e)
	}
	if end > pos || replaced {
		var users []Entry
		for _, e := range d.Compass {
			if e.Session == id && e.Repo == repo {
				users = append(users, e)
			}
		}
		users = append(users, items...)
		agents, err := conversation(path, client, repo, id, root, scope, end, hash, since, users)
		if err != nil {
			return additions, err
		}
		d.Compass = slices.DeleteFunc(d.Compass, func(e Entry) bool { return e.Session == id && e.Repo == repo })
		d.TrailEntries = slices.DeleteFunc(d.TrailEntries, func(e Entry) bool { return e.Session == id && e.Repo == repo })
		d.TrailEntries = append(d.TrailEntries, agents...)
		items = users
	}
	var versions []Version
	if end > pos {
		versions, e = checkpointTrail(path, root, repo, id, since, end, hash, scope)
		if e != nil {
			return additions, e
		}
	}
	if replaced {
		d.invalidateTranscript(root, repo, id, now, versions)
		if d.Replaced == nil {
			d.Replaced = map[string]bool{}
		}
		d.Replaced[key] = true
	}
	if len(versions) > 0 {
		d.MergeTrail(versions)
	}
	d.SourcePaths[key] = path
	d.SourceHashes[key] = hash
	d.Positions[key] = end
	d.SourceDirs[key], d.SourceTurns[key] = cursor.dir, cursor.turn
	additions = append(additions, items...)
	return additions, nil
}

// sourceRepos lists the allowed repositories that a transcript's lines name: Claude's per-line folder and
// Codex's turn folder. Lines read before are known from the saved sources; only newer lines are read. waiting
// is true while a Codex turn's user words wait for its folder. A transcript that names an allowed repository,
// or started in one, with a line rede cannot read leaves coverage incomplete.
func sourceRepos(d *LiveData, path, client, id, launch, root string, scope Scope) (repos []string, waiting bool, err error) {
	found := map[string]bool{}
	from, first := int64(-1), ""
	for key, p := range d.SourcePaths {
		repo, session, _ := strings.Cut(key, "\x00")
		if p != path || session != id || !scope.Allows(repo) {
			continue
		}
		found[repo] = true
		if pos := d.Positions[key]; from < 0 || pos < from {
			from, first = pos, key
		}
	}
	// A replaced transcript is read again from its start, so it can name new repositories.
	if from < 0 || from > 0 && !confirmedSource(path, from, d.SourceHashes[first]) {
		from = 0
	}
	repoOf := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	if _, err = f.Seek(from, io.SeekStart); err != nil {
		return nil, false, err
	}
	var bad error
	opened, folder, words := false, false, false
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false, err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		parsed, err := parseRecord(line)
		if err != nil {
			bad = errors.New("invalid transcript record")
			continue
		}
		if missing := parsed.missing(); missing != "" {
			bad = fmt.Errorf("record missing %s", missing)
			continue
		}
		var rec struct {
			Type, Cwd   string
			SessionID   string `json:"sessionId"`
			IsSidechain bool   `json:"isSidechain"`
			Payload     struct{ Cwd string }
		}
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		if client == "codex" {
			if turn, marker := turnMarker(parsed, line); marker && parsed.Type == "event_msg" && turn != "" {
				opened, folder, words = true, false, false
			}
			if codexTaskEnded(parsed, line) {
				opened = false
			}
			if codexUserText(parsed) != "" {
				words = true
			}
		}
		cwd := ""
		switch {
		case client == "claude" && (rec.Type == "user" || rec.Type == "assistant") && rec.SessionID == id && !rec.IsSidechain:
			cwd = rec.Cwd
		case client == "codex" && rec.Type == "turn_context":
			cwd = rec.Payload.Cwd
			folder = true
		}
		if !filepath.IsAbs(cwd) {
			continue
		}
		repo, ok := repoOf[cwd]
		if !ok {
			repo = scope.RepoOf(root, cwd)
			repoOf[cwd] = repo
		}
		if scope.Allows(repo) {
			found[repo] = true
		}
	}
	repos = make([]string, 0, len(found))
	for repo := range found {
		repos = append(repos, repo)
	}
	slices.Sort(repos)
	ours := len(repos) > 0 || filepath.IsAbs(launch) && scope.Allows(scope.RepoOf(root, launch))
	if bad != nil && ours {
		return nil, false, bad
	}
	return repos, ours && opened && !folder && words, nil
}

var errPrefixChanged = errors.New("confirmed transcript prefix changed")

type goalCursor struct{ dir, turn string }

var errAwaitFolder = errors.New("waiting for a Codex turn folder")

func codexTaskEnded(rec record, line []byte) bool {
	if rec.Type != "event_msg" {
		return false
	}
	var event struct{ Payload struct{ Type string } }
	return json.Unmarshal(line, &event) == nil && (event.Payload.Type == "task_complete" || event.Payload.Type == "turn_aborted")
}

func readGoals(path, client, repo, id string, offset int64, expected string, since time.Time, limit int, root string, cursor *goalCursor, scope Scope) (int64, string, []Entry, error) {
	start := offset
	f, e := os.Open(path)
	if e != nil {
		return offset, "", nil, e
	}
	defer f.Close()
	digest := sha256.New()
	if _, e = io.CopyN(digest, f, offset); errors.Is(e, io.EOF) {
		return offset, "", nil, errPrefixChanged
	} else if e != nil {
		return offset, "", nil, e
	}
	if offset > 0 && hex.EncodeToString(digest.Sum(nil)) != expected {
		return offset, "", nil, errPrefixChanged
	}
	var out []Entry
	// Stage pre-context messages in memory. Their folder and hash come from
	// the same sequential read. No staged entry crosses a checkpoint.
	type pendingTurn struct {
		turn   string
		offset int64
		hash   string
		count  int
		prior  goalCursor
	}
	var pending *pendingTurn
	wait := func() (int64, string, []Entry, error) {
		*cursor = pending.prior
		return pending.offset, pending.hash, out[:pending.count], errAwaitFolder
	}
	r := bufio.NewReader(f)
	for {
		line, e := r.ReadBytes('\n')
		if e == io.EOF {
			if pending != nil {
				return wait()
			}
			return offset, hex.EncodeToString(digest.Sum(nil)), out, nil
		}
		if e != nil {
			return offset, "", nil, e
		}
		if len(bytes.TrimSpace(line)) == 0 {
			digest.Write(line)
			offset += int64(len(line))
			continue
		}
		rec, e := parseRecord(line)
		if e != nil {
			return start, expected, nil, errors.New("invalid transcript record")
		}
		if missing := rec.missing(); missing != "" {
			return start, expected, nil, fmt.Errorf("record missing %s", missing)
		}
		if client == "codex" {
			turn, marker := turnMarker(rec, line)
			finishes := codexTaskEnded(rec, line) || rec.Type == "session_meta"
			if pending != nil && (finishes || marker && pending.turn != turn) {
				if len(out) != pending.count {
					return wait()
				}
				pending = nil
			}
			if finishes {
				*cursor = goalCursor{}
			}
			if rec.Type == "event_msg" && marker && pending == nil && (cursor.turn != turn || turn == "") {
				pending = &pendingTurn{turn, offset, hex.EncodeToString(digest.Sum(nil)), len(out), *cursor}
				*cursor = goalCursor{}
			}
		}
		digest.Write(line)
		offset += int64(len(line))
		if client == "codex" && rec.Type == "session_meta" {
			if rec.Payload == nil || rec.Payload.ID != id || !interactiveCodex(rec.Payload) {
				return offset, "", nil, errors.New("transcript identity changed")
			}
			*cursor = goalCursor{}
		}
		if client == "codex" && rec.Type == "turn_context" {
			cwd := codexTurnCwd(line)
			if cwd == "" {
				return start, expected, nil, errors.New("turn_context missing absolute cwd")
			}
			turn, _ := turnMarker(rec, line)
			*cursor = goalCursor{cwd, turn}
			if pending != nil {
				if turn == "" || turn != pending.turn || scope.RepoOf(root, cwd) != repo {
					out = out[:pending.count]
				}
				pending = nil
			}
		}
		if client == "codex" && pending == nil && (cursor.turn == "" || scope.RepoOf(root, cursor.dir) != repo) {
			continue
		}
		if client == "claude" && rec.Type == "user" && (!filepath.IsAbs(rec.Cwd) || scope.RepoOf(root, rec.Cwd) != repo) {
			continue
		}
		if rec.Timestamp.Before(since) {
			continue
		}
		var text string
		if client == "claude" && rec.Type == "user" && rec.SessionID == id {
			text = userText(rec)
		}
		if client == "codex" {
			text = codexUserText(rec)
		}
		if text = cleanGoal(text); text != "" {
			out = append(out, messageEntries(repo, id, text, "", rec.Timestamp)...)
			if len(out) >= limit {
				return offset, "", nil, errors.New("live chunk limit reached")
			}
		}
	}
}
func vectorize(d *LiveData, emb embed.Embedder) error {
	info, _, err := emb.Embed(nil)
	if err != nil {
		return err
	}
	all := append(slices.Clone(d.Compass), d.TrailEntries...)
	key := func(e Entry) string {
		if e.Kind == KindMessage && e.Context != "" {
			return e.Text + "\n" + e.Context
		}
		return e.Text
	}
	cache := map[string][][]float32{}
	for i := range all {
		e := &all[i]
		if d.Info != info {
			e.Vecs = nil
		}
		if len(e.Vecs) > 0 {
			cache[key(*e)] = e.Vecs
		}
	}
	var missing []string
	for _, e := range all {
		if _, ok := cache[key(e)]; !ok {
			cache[key(e)] = nil
			missing = append(missing, key(e))
		}
	}
	for batch := range slices.Chunk(missing, 256) {
		got, v, e := emb.Embed(batch)
		if e != nil {
			return e
		}
		if got != info {
			return errors.New("embedding model changed during refresh")
		}
		for i, text := range batch {
			cache[text] = v[i]
		}
	}
	for i := range all {
		all[i].Vecs = cache[key(all[i])]
	}
	copy(d.Compass, all)
	copy(d.TrailEntries, all[len(d.Compass):])
	d.Info = info
	return nil
}

// VersionVectors uses a previously judged version only with the same permitted text
// and the exact package, model and revision used for the current compass.
func VersionVectors(d LiveData, v Version, scope Scope, emb embed.Embedder) ([][]float32, error) {
	for _, old := range d.Trail {
		if scope.Allows(old.Repo) && scope.Allows(old.Writer) && old.Rebuilt && old.Model == d.Info && old.Text == v.Text && len(old.Vectors) > 0 {
			return old.Vectors, nil
		}
	}
	info, vec, e := emb.Embed(Chunks(v.Text))
	if e != nil {
		return nil, e
	}
	if info != d.Info {
		return nil, errors.New("embedding identity changed")
	}
	var windows [][]float32
	for _, vs := range vec {
		windows = append(windows, vs...)
	}
	return windows, nil
}

// GoalRef retains every dependency of a judgment, even if the judge cites only one.
type GoalRef struct {
	Repo, Kind, Idea, Hash, Session string
	At                              time.Time
}

func Ref(e Entry) GoalRef { return GoalRef{e.Repo, e.Kind, e.Idea, e.Hash, e.Session, e.Time} }
func (r GoalRef) Allowed(scope Scope, now time.Time) bool {
	return scope.Allows(r.Repo) && (r.Kind == KindIdea || !r.At.Before(now.Add(-retention)))
}
func (r GoalRef) Current(root string, scope Scope, now time.Time) bool {
	if !r.Allowed(scope, now) {
		return false
	}
	if r.Kind != KindIdea {
		return true
	}
	b, e := readLiveFile(root, filepath.Join(r.Repo, "plan.md"))
	if e != nil {
		return false
	}
	text, ok := parseIdeas(string(b))[r.Idea]
	return ok && textHash(text) == r.Hash
}
func (d LiveData) GoalsCurrent(refs []GoalRef, root string, scope Scope) bool {
	now := time.Now()
	checked := map[string]bool{}
	for _, r := range refs {
		if r.Kind == KindAC {
			if !slices.ContainsFunc(d.Trail, func(v Version) bool {
				return v.Repo == r.Repo && v.AC == r.Idea && v.Session == r.Session && v.Time.Equal(r.At) && scope.Allows(v.Writer) && textHash(v.Text) == r.Hash
			}) {
				return false
			}
		}
		if r.Kind == KindAgent || r.Kind == KindMessage {
			key := r.Repo + "\x00" + r.Session
			if _, scoped := d.SourceTurns[key]; !scoped {
				return false
			}
			if !checked[key] {
				if !confirmedSource(d.SourcePaths[key], d.Positions[key], d.SourceHashes[key]) {
					return false
				}
				checked[key] = true
			}
			entries := d.Compass
			if r.Kind == KindAgent {
				entries = d.TrailEntries
			}
			if !slices.ContainsFunc(entries, func(e Entry) bool {
				return e.Repo == r.Repo && e.Session == r.Session && e.Hash == r.Hash && e.Time.Equal(r.At)
			}) {
				return false
			}
		}
		if !r.Current(root, scope, now) {
			return false
		}
	}
	return true
}
func PlanRepo(path string) (string, bool) { return acRepo(filepath.Clean(path)) }

// Reconstruct confirmed Claude writes only in a transcript whose records belong to
// this session and workspace. Replay supplies bases, never an eligible plan stop.
func historicalTrail(path, root, repo, id string, since time.Time) ([]Version, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	return replayTrail(f, root, repo, id, since, Scope{})
}

func checkpointTrail(path, root, repo, id string, since time.Time, end int64, hash string, scope Scope) ([]Version, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	digest := sha256.New()
	versions, err := replayTrail(io.TeeReader(io.LimitReader(f, end), digest), root, repo, id, since, scope)
	if err != nil {
		return nil, err
	}
	if hex.EncodeToString(digest.Sum(nil)) != hash {
		return nil, errPrefixChanged
	}
	return versions, nil
}

func replayTrail(input io.Reader, root, repo, id string, since time.Time, scope Scope) ([]Version, error) {
	s := newLiveReplay(root)
	s.scope = scope
	var t transcript
	var codex bool
	var turn, cwd string
	reader := bufio.NewReader(input)
	for {
		line, e := reader.ReadBytes('\n')
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		r, e := parseRecord(line)
		if e != nil {
			return nil, errors.New("invalid transcript record")
		}
		if r.Type == "session_meta" {
			codex = r.Payload != nil && r.Payload.ID == id && interactiveCodex(r.Payload)
			turn, cwd = "", ""
			continue
		}
		if codex {
			if next, marker := turnMarker(r, line); marker && (next != turn || r.Type == "turn_context") {
				turn = next
				cwd = ""
				if r.Type == "turn_context" {
					candidate := codexTurnCwd(line)
					source := scope.RepoOf(root, candidate)
					if source == repo || scope.Allows(source) {
						cwd = candidate
					} else {
						clear(s.text)
					}
				}
			}
			if codexTaskEnded(r, line) {
				turn, cwd = "", ""
			}
			if r.Type == "event_msg" && turn != "" && cwd != "" {
				t.versions = append(t.versions, s.patchResult(line, cwd, turn, scope.RepoOf(root, cwd), id, r.Timestamp)...)
			}
			continue
		}
		if !r.read {
			continue
		}
		if r.IsSidechain || !s.inSource(r, repo, id) {
			continue
		}
		known := len(t.versions)
		s.step(r, &t)
		t.messages = nil
		// A write counts for a source only when its own line names that repository.
		for i := known; i < len(t.versions); i++ {
			t.versions[i].Writer = scope.RepoOf(root, r.Cwd)
		}
	}
	s.endTurn(&t)
	var versions []Version
	for _, v := range t.versions {
		_, safe := planPath(root, root, v.AC, repo, scope)
		if safe && v.Writer == repo && v.Rebuilt && len(v.Text) <= MaxACBytes && !v.Time.Before(since) {
			versions = append(versions, v)
		}
	}
	return versions, nil
}

func newLiveReplay(root string) session {
	return session{root: root, calls: map[string]toolCall{}, text: map[string]*string{}, dirty: map[string]time.Time{}, broken: map[string]bool{}, eachWrite: true}
}

func (s *session) inSource(r record, repo, id string) bool {
	source := s.scope.RepoOf(s.root, r.Cwd)
	if r.SessionID == id && filepath.IsAbs(r.Cwd) && (source == repo || s.scope.Allows(source)) {
		return true
	}
	// Never carry an edit base across an unobserved context.
	clear(s.text)
	clear(s.calls)
	clear(s.broken)
	return false
}

// Merge only historical evidence. Do not overwrite a live stop or replay a notification.
type versionKey struct {
	ac, id, tool string
	at           int64
}

func (v Version) key() versionKey { return versionKey{v.AC, v.Session, v.ToolID, v.Time.UnixNano()} }

func (d *LiveData) invalidateTranscript(root, repo, id string, now time.Time, replay []Version) {
	removed := map[versionKey]bool{}
	proved := make(map[string]Version, len(replay))
	for _, v := range replay {
		if v.ToolID != "" && v.Rebuilt {
			proved[v.ToolID] = v
		}
	}
	for i, v := range d.Trail {
		if v.Writer == repo && v.Session == id && !v.Native {
			if proof, ok := proved[v.ToolID]; ok && proof.AC == v.AC && (!v.Rebuilt || proof.Text == v.Text) {
				d.Trail[i].Order, d.Trail[i].Time = proof.Order, proof.Time
				continue
			}
			// A stop committed during catch-up has an independent, later proof.
			c := d.Clients[id]
			if v.ToolID != "" && v.ToolID == c.WriteTool && d.Open(v) && NoLaterInput(root, c) {
				continue
			}
			removed[v.key()] = true
		}
	}
	d.removeVersions(removed, now)
}

func (d *LiveData) removeVersions(removed map[versionKey]bool, now time.Time) {
	for id, c := range d.Clients {
		if c.Client == "claude" && c.Opened.IsZero() && len(c.Writes) > 0 {
			// Hook receipts survive a checkpoint. Stop verifies each against the current file.
			continue
		}
		if v := latest(d, c.Pending); v != nil && v.Session == id && removed[v.key()] && (c.Client != "claude" || c.WriteTool == v.ToolID) {
			d.shut(id, now)
		}
	}
	d.Trail = slices.DeleteFunc(d.Trail, func(v Version) bool { return removed[v.key()] })
}

var ErrStaleRefresh = errors.New("new stop during refresh")

// Reconcile against the current store under its write lock. A hook can confirm
// a write against either transcript while the refresh is in flight.
func (d *LiveData) PublishTrail(snapshot LiveData, root string, now time.Time) error {
	if snapshot.Counts["open stops"] < d.Counts["open stops"] {
		return ErrStaleRefresh
	}
	for key := range snapshot.Replaced {
		path := snapshot.SourcePaths[key]
		repo, id, _ := strings.Cut(key, "\x00")
		var replay []Version
		if slices.ContainsFunc(d.Trail, func(v Version) bool { return v.Writer == repo && v.Session == id && !v.Native }) {
			var err error
			replay, err = checkpointTrail(path, root, repo, id, now.Add(-retention), snapshot.Positions[key], snapshot.SourceHashes[key], Scope{AllRoot: snapshot.AllRoot, Sources: snapshot.Sources})
			if err != nil {
				return err
			}
		}
		if !confirmedSource(path, snapshot.Positions[key], snapshot.SourceHashes[key]) {
			return errPrefixChanged
		}
		d.invalidateTranscript(root, repo, id, now, replay)
	}
	d.MergeTrail(snapshot.Trail)
	return nil
}

func (d *LiveData) MergeTrail(items []Version) {
	seen := map[versionKey]bool{}
	type toolWrite struct{ session, path, tool string }
	tools := map[toolWrite]int{}
	for i, v := range d.Trail {
		seen[v.key()] = true
		if v.ToolID != "" {
			tools[toolWrite{v.Session, v.AC, v.ToolID}] = i
		}
	}
	for _, v := range items {
		if v.ToolID != "" {
			origin := toolWrite{v.Session, v.AC, v.ToolID}
			if i, ok := tools[origin]; ok {
				// Catch-up can confirm a draft even when its turn never opens a stop.
				// Opening a stop still requires rebuilding it from the live transcript.
				if saved := &d.Trail[i]; !saved.Rebuilt && v.Rebuilt {
					saved.Rebuilt, saved.Text, saved.Order, saved.Time = true, v.Text, v.Order, v.Time
				}
				continue
			}
			tools[origin] = len(d.Trail)
		} else if c, ok := d.Clients[v.Session]; ok && c.Pending == v.AC {
			continue
		}
		k := v.key()
		if !seen[k] {
			seen[k] = true
			d.Trail = append(d.Trail, v)
		}
	}
	d.sortTrail()
}
func (d *LiveData) sortTrail() {
	slices.SortStableFunc(d.Trail, func(a, b Version) int {
		if order := a.Time.Compare(b.Time); order != 0 {
			return order
		}
		if order := strings.Compare(a.Session, b.Session); order != 0 {
			return order
		}
		return cmp.Compare(a.Order, b.Order)
	})
}

// Read the named regular file through verified directory handles. A link cannot
// transfer a sibling repository's authority to the root's plan or an AC.
func readLiveFile(root, rel string) ([]byte, error) {
	if !filepath.IsLocal(rel) {
		return nil, errors.New("invalid live path")
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { dir.Close() }()
	parts := strings.Split(filepath.Clean(rel), string(filepath.Separator))
	for _, name := range parts[:len(parts)-1] {
		want, e := dir.Lstat(name)
		if e != nil {
			return nil, e
		}
		if !want.IsDir() {
			return nil, errors.New("unverified live directory")
		}
		child, e := dir.OpenRoot(name)
		if e != nil {
			return nil, e
		}
		actual, e := child.Stat(".")
		if e != nil || !os.SameFile(want, actual) {
			child.Close()
			return nil, errors.New("live directory changed")
		}
		dir.Close()
		dir = child
	}
	name := parts[len(parts)-1]
	want, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !want.Mode().IsRegular() {
		return nil, errors.New("live evidence must be a regular file")
	}
	f, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(want, actual) {
		return nil, errors.New("live file changed")
	}
	return io.ReadAll(f)
}

func confirmedSource(path string, size int64, hash string) bool {
	if size <= 0 || hash == "" {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	digest := sha256.New()
	_, err = io.CopyN(digest, f, size)
	return err == nil && hex.EncodeToString(digest.Sum(nil)) == hash
}
