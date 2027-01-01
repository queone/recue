package main

import (
	"errors"
	"net"
	"syscall"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// macOS identifies this socket peer by PID and generation in its audit token.
// A later process with the same numeric PID cannot receive the signal.
func watcherSignal(socket string, pid int) (func() error, error) {
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	raw, err := conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		return nil, err
	}
	var token [8]uint32
	size := uint32(unsafe.Sizeof(token))
	var errno syscall.Errno
	const localPeerToken = 6 // LOCAL_PEERTOKEN in sys/un.h, at SOL_LOCAL (0).
	if err = raw.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, 0, localPeerToken, uintptr(unsafe.Pointer(&token)), uintptr(unsafe.Pointer(&size)), 0)
	}); err != nil {
		return nil, err
	}
	if errno != 0 {
		return nil, errno
	}
	if size != 32 || token[5] != uint32(pid) {
		return nil, errors.New("the watch-service socket and owner PID disagree")
	}
	return func() error {
		lib, err := purego.Dlopen("/usr/lib/libproc.dylib", purego.RTLD_NOW)
		if err != nil {
			return err
		}
		defer purego.Dlclose(lib)
		sym, err := purego.Dlsym(lib, "proc_signal_with_audittoken")
		if err != nil {
			return err
		}
		var send func(*[8]uint32, int32) int32
		purego.RegisterFunc(&send, sym)
		if send(&token, int32(syscall.SIGTERM)) != 0 {
			return errors.New("could not stop the verified watch-service")
		}
		return nil
	}, nil
}
