package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/queone/recue/internal/notes"
	"github.com/queone/recue/internal/watch"
)

func serviceSocket(dir string) string {
	return filepath.Join("/tmp", fmt.Sprintf("recue-%d-%s", os.Getuid(), notes.RootKey(dir)), "live.sock")
}

// The active marker points back to the original store. Keeping that directory
// also keeps queued outcomes written by a hook spanning the upgrade.
func activePilot(ws setup) (pilot, error) {
	watchDir := filepath.Join(ws.state, "watch")
	marker := filepath.Join(watchDir, "active.json")
	socket := serviceSocket(filepath.Join(watchDir, "sessions"))
	pilotFor := func(root, endpoint string) pilot {
		dir := filepath.Join(watchDir, notes.RootKey(root))
		return pilot{ws, watch.LiveStore{Dir: dir}, endpoint}
	}
	read := func() (pilot, error) {
		data, err := os.ReadFile(marker)
		if err != nil {
			return pilot{}, err
		}
		var root string
		if json.Unmarshal(data, &root) != nil || !filepath.IsAbs(root) {
			return pilot{}, errors.New("invalid active watcher store")
		}
		return pilotFor(root, socket), nil
	}
	if p, err := read(); !errors.Is(err, os.ErrNotExist) {
		return p, err
	}
	scope, err := watch.LoadScope(ws.state, ws.root)
	if err != nil || scope.AllRoot == "" {
		dir := filepath.Join(watchDir, notes.RootKey(ws.root))
		return pilotFor(ws.root, serviceSocket(dir)), nil
	}
	if err = privateEndpoint(socket); err != nil {
		return pilot{}, err
	}
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(socket), "owner"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return pilot{}, err
	}
	defer lock.Close()
	for {
		if p, err := read(); !errors.Is(err, os.ErrNotExist) {
			return p, err
		}
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return pilot{}, err
		}
		time.Sleep(20 * time.Millisecond)
	}
	if p, err := read(); !errors.Is(err, os.ErrNotExist) {
		return p, err
	}
	p := pilotFor(scope.AllRoot, socket)
	if err = stopLegacy(serviceSocket(p.disk.Dir)); err != nil {
		return pilot{}, err
	}
	if err = p.upgradeHooks(scope.AllRoot); err != nil {
		return pilot{}, err
	}
	err = p.disk.Update(func(d *watch.LiveData) error { d.UpgradeSessions(scope.AllRoot); return nil })
	if err == nil {
		err = privateJSON(marker, scope.AllRoot)
	}
	return p, err
}

func stopLegacy(socket string) error {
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
		return errors.New("cannot identify legacy watcher owner")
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
		return errors.New("legacy owner is not a verified recue watch-service")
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
		return errors.New("cannot verify which watcher holds the legacy lock")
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
	return errors.New("legacy recue watch-service still holds its lock; stop it and retry recue watch")
}

func (p pilot) upgradeHooks(root string) error {
	abs := func(value string) string {
		if value != "" && filepath.IsLocal(value) {
			return filepath.Join(root, value)
		}
		return value
	}
	opts, err := filepath.Glob(filepath.Join(p.disk.Dir, "opt-in", "*"))
	if err != nil {
		return err
	}
	var missing []string
	for _, path := range opts {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var name string
		if err = json.Unmarshal(data, &name); err != nil {
			return err
		}
		if !filepath.IsLocal(name) {
			continue
		}
		to := abs(name)
		if _, err = os.Stat(filepath.Join(to, ".git")); errors.Is(err, os.ErrNotExist) {
			missing = append(missing, to)
			fmt.Fprintln(os.Stderr, "Opted-in work tree is missing:", to)
		}
		if err = privateJSON(p.optPath(to), to); err != nil {
			return err
		}
	}
	if len(missing) > 0 {
		if err := privateJSON(filepath.Join(p.state, "watch", "missing-opt-ins.json"), missing); err != nil {
			return err
		}
	}
	files, err := filepath.Glob(filepath.Join(p.inboxDir(), "*.json"))
	if err != nil {
		return err
	}
	for _, file := range files {
		if err = p.updateReceipt(file, func(r *turnReceipt) error {
			r.Repo = abs(r.Repo)
			for i := range r.Sources {
				r.Sources[i] = abs(r.Sources[i])
			}
			if r.Event != nil {
				r.Event.Writer = abs(r.Event.Writer)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
