package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/push"
	"github.com/queone/recue/internal/watch"
)

// A receipt is one small file per recipient, apart from the store and its lock.
//
// A note's receipt goes from pending to ready, then to a settled status. The service holds it at sending
// while it pushes the note, so no other push can send it. The finding in the store has the same status and
// decides after a crash. Releases up to v0.17.0 also saved what their prompt hook saw, which is not read.
type turnReceipt struct {
	Repo, Client, Session, Key, Status, Notice string
	Stop                                       time.Time
	Note                                       string
	Sources                                    []string
	Event                                      *watch.Signal `json:",omitempty"` // the turn end, until it is judged
}

func privateJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".writing-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if ce := f.Close(); err == nil {
		err = ce
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
func (p pilot) inboxDir() string { return filepath.Join(p.disk.Dir, "turns") }
func (p pilot) receipt(client, id string, change func(*turnReceipt) error) error {
	return p.updateReceipt(p.receiptPath(client, id), change)
}
func (p pilot) updateReceipt(path string, change func(*turnReceipt) error) error {
	dir := p.inboxDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "receipt.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	var rec turnReceipt
	b, err := os.ReadFile(path)
	if err == nil {
		if err = json.Unmarshal(b, &rec); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = change(&rec); err != nil {
		return err
	}
	return privateJSON(path, rec)
}
func turnKey(sig watch.Signal) string {
	if sig.Hook.Turn != "" {
		return sig.Hook.Turn
	}
	if sig.Receipt != "" {
		return sig.Receipt
	}
	return sig.At.Format(time.RFC3339Nano)
}

func allowedSources(scope watch.Scope, sources []string) bool {
	for _, s := range sources {
		if !scope.Allows(s) {
			return false
		}
	}
	return true
}

// noteAllowed reports whether the scope still covers a receipt's note, and the note is young enough to give.
func (p pilot) noteAllowed(r turnReceipt, scope watch.Scope, now time.Time) bool {
	return scope.Allows(r.Repo) && allowedSources(scope, r.Sources) && now.Sub(r.Stop) < watch.Retention && p.disk.Paused() == ""
}

// The last statuses a note can have. The first one recorded stands.
const (
	noteDelivered   = "delivered"
	noteLate        = "late"
	noteClosed      = "closed"
	noteUnconfirmed = "unconfirmed" // the send's result is unknown, so the note is never sent again
)

func settled(status string) bool {
	return status == noteDelivered || status == noteLate || status == noteClosed || status == noteUnconfirmed
}

// finishTurn closes a turn that gives no note.
func (p pilot) finishTurn(sig watch.Signal, status string) error {
	return ignoreUnchanged(p.receipt(sig.Client, sig.Hook.ID, func(r *turnReceipt) error {
		if r.Key != turnKey(sig) || r.Status != "pending" {
			return errUnchanged
		}
		r.Status, r.Note, r.Notice, r.Sources = status, "", "", nil
		return nil
	}))
}

func ignoreUnchanged(err error) error {
	if errors.Is(err, errUnchanged) {
		return nil
	}
	return err
}

// stageNote keeps a note in its turn's pending receipt, so a crash after the finding is saved can still make
// the note ready. It gives the status the finding starts with: late when a newer turn came first.
func (p pilot) stageNote(sig watch.Signal, notice, note string, sources []string) (string, error) {
	status := noteLate
	err := p.receipt(sig.Client, sig.Hook.ID, func(r *turnReceipt) error {
		if r.Key != turnKey(sig) || r.Status != "pending" {
			return errUnchanged
		}
		r.Notice, r.Note, r.Sources = notice, note, sources
		status = "ready"
		return nil
	})
	return status, ignoreUnchanged(err)
}

// settleReceipt gives the receipt that still holds notice a new status, and returns the status it then has:
// "" when a newer turn has replaced it. A settled receipt never changes.
func (p pilot) settleReceipt(client, id, notice, status string) (string, error) {
	got := ""
	err := p.receipt(client, id, func(r *turnReceipt) error {
		if r.Notice != notice {
			return errUnchanged
		}
		if got = r.Status; settled(got) || got == status {
			return errUnchanged
		}
		if r.Status = status; settled(status) {
			r.Note = ""
		}
		got = status
		return nil
	})
	return got, ignoreUnchanged(err)
}

// settleFinding gives a saved finding a new status, counts a settled one once, and returns the status the
// finding then has: "" when it is gone.
func (p pilot) settleFinding(notice, status string) (string, error) {
	got := ""
	err := p.disk.Update(func(d *watch.LiveData) error {
		n, ok := d.Notices[notice]
		if !ok {
			return errUnchanged
		}
		if got = n.TurnStatus; settled(got) || got == status {
			return errUnchanged
		}
		settleNotice(d, n, status)
		got = status
		return nil
	})
	return got, ignoreUnchanged(err)
}

// settleNotice records when a pushed note was sent. It sets no display time: recue cannot see one.
func settleNotice(d *watch.LiveData, n watch.Notice, status string) {
	n.TurnStatus = status
	switch status {
	case "sending":
		n.Offered = time.Now()
	case "ready", noteLate, noteClosed:
		n.Offered = time.Time{}
	}
	if settled(status) {
		d.Counts[status]++
	}
	d.Notices[n.ID] = n
}

// settle records status on the finding first, then on its receipt. A note that can no longer be given is late.
func (p pilot) settle(client, id, notice, status string) error {
	got, err := p.settleFinding(notice, status)
	if err != nil {
		return err
	}
	if got == "" {
		got = noteClosed
	}
	kept, err := p.settleReceipt(client, id, notice, got)
	if err == nil && got == "ready" && kept != "ready" {
		_, err = p.settleFinding(notice, noteLate)
	}
	return err
}

// pushNote pushes the session's ready note into the session. A note that cannot be pushed now stays ready for
// the next try. No lock is held during the send. Only a failure of recue's own store is an error.
func (r *runner) pushNote(client, id string) error {
	rec, err := readReceipt(r.receiptPath(client, id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || rec.Status != "ready" || rec.Notice == "" || rec.Event == nil {
		return err
	}
	log := timingLog{path: filepath.Join(r.disk.Dir, "timings")}
	name := fmt.Sprintf("push %s session %s turn %q", client, id, rec.Key)
	late, _, why := r.pushable(rec)
	if why != nil {
		// A waiting note is tried often, so the log names each reason once.
		if old, logged := r.waits.Swap(rec.Notice, why.Error()); !logged || old != why.Error() {
			log.add("%s: waits for the next try: %v", name, why)
		}
		return nil
	}
	claimed := false
	if err = r.receipt(client, id, func(now *turnReceipt) error {
		if now.Notice != rec.Notice || now.Status != "ready" {
			return errUnchanged
		}
		now.Status, claimed = "sending", true
		return nil
	}); !claimed {
		return ignoreUnchanged(err)
	}
	if err != nil {
		return err
	}
	if late {
		log.add("%s: late, the user has typed since", name)
		return r.settle(client, id, rec.Notice, noteLate)
	}
	got, err := r.settleFinding(rec.Notice, "sending")
	if err != nil {
		// Nothing was sent, but the store may hold the claim. The receipt stays claimed unless the finding is
		// surely ready again; then the next start settles both. A store that takes the note back works again, so
		// that is no failure, which would pause the store and keep the note back.
		if e := r.settle(client, id, rec.Notice, "ready"); e != nil {
			return errors.Join(err, e)
		}
		log.add("%s: waits for the next try: %v", name, err)
		return nil
	}
	if got != "sending" {
		if got == "" {
			got = noteClosed
		}
		_, err = r.settleReceipt(client, id, rec.Notice, got)
		return err
	}
	// The claim can wait for the store, and the user, the scope or a pause can change meanwhile.
	late, send, why := r.pushable(rec)
	if now, err := readReceipt(r.receiptPath(client, id)); err != nil {
		why = errors.Join(why, err)
	} else if now.Notice != rec.Notice {
		late, why = true, nil
	}
	if why != nil || late {
		log.add("%s: not sent: late %v, %v", name, late, why)
		if late {
			return r.settle(client, id, rec.Notice, noteLate)
		}
		return r.settle(client, id, rec.Notice, "ready")
	}
	started := time.Now()
	result, err := send()
	log.add("%s: %s after %s: %v", name, result, since(started), err)
	return r.settle(client, id, rec.Notice, map[push.Result]string{push.Unsent: "ready", push.Sent: noteDelivered, push.Unknown: noteUnconfirmed}[result])
}

// pushable checks a ready note just before its push. late means that the user has typed since the turn ended.
// why says what keeps the note waiting.
func (p pilot) pushable(rec turnReceipt) (late bool, send func() (push.Result, error), why error) {
	scope, err := p.scope()
	if err != nil {
		return false, nil, err
	}
	if !p.noteAllowed(rec, scope, time.Now()) {
		return false, nil, errors.New("the scope, its age or a pause keeps it back")
	}
	typed, folder, err := watch.AfterTurn(*rec.Event)
	if err != nil {
		return false, nil, err
	}
	if typed {
		return true, nil, nil
	}
	if !scope.Allows(scope.RepoOf(p.root, folder)) {
		return false, nil, errors.New("the session is now in a folder outside the scope")
	}
	var found []watch.Running
	for _, run := range watch.RunningSessions(p.claudeHome, p.codexHome) {
		if run.Client == rec.Client && run.ID == rec.Session {
			found = append(found, run)
		}
	}
	if len(found) != 1 {
		return false, nil, fmt.Errorf("%d running copies of the session", len(found))
	}
	socket := found[0].Inbox
	if rec.Client == "codex" {
		socket = filepath.Join(p.codexHome, "app-server-control", "app-server-control.sock")
	}
	if socket == "" {
		return false, nil, errors.New("the session names no inbox socket")
	}
	if _, err = push.Endpoint(socket); err != nil {
		return false, nil, err
	}
	if rec.Client == "codex" {
		return false, func() (push.Result, error) { return push.Codex(socket, rec.Session, programVersion, rec.Note) }, nil
	}
	return false, func() (push.Result, error) { return push.Claude(socket, rec.Note) }, nil
}

func (p pilot) receiptPath(client, id string) string {
	return filepath.Join(p.inboxDir(), notes.RootKey(client+"\x00"+id)+".json")
}

func readReceipt(path string) (rec turnReceipt, err error) {
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &rec)
	}
	return rec, err
}

// eachReceipt gives every saved receipt. One that cannot be read is left out, and then all is false.
func (p pilot) eachReceipt(use func(turnReceipt) error) (all bool, err error) {
	files, err := filepath.Glob(filepath.Join(p.inboxDir(), "*.json"))
	if err != nil {
		return false, err
	}
	all = true
	for _, file := range files {
		rec, err := readReceipt(file)
		if err != nil {
			all = false
			continue
		}
		if err = use(rec); err != nil {
			return false, err
		}
	}
	return all, nil
}

// recoverNotes finishes what a stopped service left between a finding and its receipt. found gives each saved
// finding's status, read when no send can be running. The finding decides, except that a late receipt makes a
// ready finding late. Any other settled receipt with a ready finding is from a prompt hook, up to v0.17.0, whose
// queued event settles the finding.
func (p pilot) recoverNotes(found map[string]string) error {
	_, err := p.eachReceipt(func(rec turnReceipt) error {
		status, saved := found[rec.Notice]
		switch {
		case rec.Notice != "" && rec.Status == noteLate && status == "ready":
			_, err := p.settleFinding(rec.Notice, noteLate)
			return err
		case rec.Notice == "" || settled(rec.Status) || rec.Status == status:
			return nil
		case saved:
			return p.settle(rec.Client, rec.Session, rec.Notice, status)
		case rec.Status == "sending":
			_, err := p.settleReceipt(rec.Client, rec.Session, rec.Notice, noteUnconfirmed)
			return err
		}
		return nil
	})
	return err
}

// pushReady gives each ready note one push when the service starts. A ready finding that no receipt holds can
// no longer be given.
func (r *runner) pushReady() error {
	d, err := r.disk.Read()
	if err != nil {
		return err
	}
	held := map[string]bool{}
	var ready []turnReceipt
	all, err := r.eachReceipt(func(rec turnReceipt) error {
		held[rec.Notice] = true
		if rec.Status == "ready" {
			ready = append(ready, rec)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// A receipt that could not be read may still hold a ready note.
	if all {
		if err = r.dropUnheld(d, held); err != nil {
			return err
		}
	}
	return r.pushEach(ready)
}

// pushEach pushes notes side by side, so a client that stalls holds up no other note.
func (r *runner) pushEach(ready []turnReceipt) error {
	errs := make([]error, len(ready))
	var all sync.WaitGroup
	for i, rec := range ready {
		all.Go(func() { errs[i] = r.pushNote(rec.Client, rec.Session) })
	}
	all.Wait()
	return errors.Join(errs...)
}

// retryNotes tries again to push each note that still waits. It reads the store only for a note that it can push
// or that is late.
func (r *runner) retryNotes() error {
	var ready []turnReceipt
	if _, err := r.eachReceipt(func(rec turnReceipt) error {
		if rec.Status == "ready" {
			ready = append(ready, rec)
		}
		return nil
	}); err != nil {
		return err
	}
	return r.pushEach(ready)
}

// dropUnheld makes each finding late that d, an earlier read, shows as ready and that no receipt held since. A
// push that claimed the note after that read gives its finding its own result.
func (p pilot) dropUnheld(d watch.LiveData, held map[string]bool) error {
	for id, n := range d.Notices {
		if n.TurnStatus != "ready" || held[id] {
			continue
		}
		if err := ignoreUnchanged(p.disk.Update(func(d *watch.LiveData) error {
			n := d.Notices[id]
			if n.TurnStatus != "ready" {
				return errUnchanged
			}
			settleNotice(d, n, noteLate)
			return nil
		})); err != nil {
			return err
		}
	}
	return nil
}

// Expire a revoked or aged receipt under the same lock as every other change to it.
func (p pilot) expireTurns(scope watch.Scope, now time.Time) error {
	files, err := filepath.Glob(filepath.Join(p.inboxDir(), "*.json"))
	if err != nil {
		return err
	}
	for _, file := range files {
		b, err := os.ReadFile(file)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		var r turnReceipt
		if err = json.Unmarshal(b, &r); err != nil {
			return err
		}
		valid := func(r *turnReceipt) bool {
			return scope.Allows(r.Repo) && allowedSources(scope, r.Sources) &&
				r.Stop.After(now.Add(-watch.Retention))
		}
		if valid(&r) {
			continue
		}
		err = p.receipt(r.Client, r.Session, func(current *turnReceipt) error {
			if !valid(current) {
				if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
			return errUnchanged
		})
		if err != nil && !errors.Is(err, errUnchanged) {
			return err
		}
	}
	return nil
}

func (p pilot) listTurns(w io.Writer) error {
	files, err := filepath.Glob(filepath.Join(p.inboxDir(), "*.json"))
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	scope, err := p.scope()
	if err != nil {
		return err
	}
	for _, path := range files {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var rec turnReceipt
		if err = json.Unmarshal(b, &rec); err != nil {
			return err
		}
		if rec.Key == "" || !scope.Allows(rec.Repo) || !allowedSources(scope, rec.Sources) {
			continue
		}
		fmt.Fprintf(w, "%s session %s turn %s %s\n", rec.Repo, rec.Session, rec.Key, rec.Status)
	}
	return nil
}
func (p pilot) enqueue(sig watch.Signal) error {
	path := filepath.Join(p.disk.Dir, "events", fmt.Sprintf("%020d-%s.json", sig.At.UnixNano(), notes.RootKey(sig.Client+sig.Hook.ID+sig.Hook.Event)))
	return privateJSON(path, sig)
}
func (r *runner) drain() error {
	dir := filepath.Join(r.disk.Dir, "events")
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, f.Name())
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var sig watch.Signal
		if err = json.Unmarshal(b, &sig); err != nil {
			return err
		}
		if err = r.observe(sig, func(string) watch.LiveStore { return r.disk }); err != nil {
			return err
		}
		if err = os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}
