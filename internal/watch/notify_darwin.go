package watch

import (
	"sync"
	"syscall"
)

// Notifier tells, through C, that a watched file or folder changed. It uses the system's event queue.
type Notifier struct {
	kq   int
	mu   sync.Mutex
	open map[string]watched
	C    chan struct{}
}

type watched struct {
	fd  int
	ino uint64
}

// NewNotifier starts an event queue with nothing watched.
func NewNotifier() (*Notifier, error) {
	kq, err := syscall.Kqueue()
	if err != nil {
		return nil, err
	}
	syscall.CloseOnExec(kq)
	n := &Notifier{kq: kq, open: map[string]watched{}, C: make(chan struct{}, 1)}
	go n.run()
	return n, nil
}

func (n *Notifier) run() {
	events := make([]syscall.Kevent_t, 64)
	for {
		k, err := syscall.Kevent(n.kq, nil, events, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return
		}
		if k > 0 {
			select {
			case n.C <- struct{}{}:
			default:
			}
		}
	}
}

// Watch makes paths the set watched. A path now naming another file is watched again.
func (n *Notifier) Watch(paths []string) {
	want := make(map[string]uint64, len(paths))
	for _, p := range paths {
		var st syscall.Stat_t
		if syscall.Stat(p, &st) == nil {
			want[p] = st.Ino
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for p, w := range n.open {
		if ino, ok := want[p]; !ok || ino != w.ino {
			syscall.Close(w.fd)
			delete(n.open, p)
		}
	}
	for p, ino := range want {
		if _, ok := n.open[p]; ok {
			continue
		}
		fd, err := syscall.Open(p, syscall.O_EVTONLY|syscall.O_CLOEXEC, 0)
		if err != nil {
			continue
		}
		ev := syscall.Kevent_t{Ident: uint64(fd), Filter: syscall.EVFILT_VNODE, Flags: syscall.EV_ADD | syscall.EV_CLEAR,
			Fflags: syscall.NOTE_WRITE | syscall.NOTE_EXTEND | syscall.NOTE_DELETE | syscall.NOTE_RENAME}
		if _, err = syscall.Kevent(n.kq, []syscall.Kevent_t{ev}, nil, nil); err != nil {
			syscall.Close(fd)
			continue
		}
		n.open[p] = watched{fd, ino}
	}
}
