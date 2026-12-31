// Package push hands one note to a running client session over that client's own Unix socket.
package push

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Result says what is known about one send.
type Result int

// Unsent means that the client surely did not take the note. Unknown means that it may have.
const (
	Unsent Result = iota
	Sent
	Unknown
)

func (r Result) String() string { return [...]string{"unsent", "sent", "unknown"}[r] }

// The time limits for one whole send.
const (
	ClaudeLimit = time.Second
	CodexLimit  = 5 * time.Second
)

// Endpoint gives the real path of socket, after links. It is an error unless that is a socket which the user
// owns, in a folder which the user owns and no one else can write.
func Endpoint(socket string) (string, error) {
	real, err := filepath.EvalSymlinks(socket)
	if err != nil {
		return "", err
	}
	owned := func(path string) (os.FileInfo, error) {
		st, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		if sys, ok := st.Sys().(*syscall.Stat_t); !ok || sys.Uid != uint32(os.Getuid()) {
			return nil, fmt.Errorf("%s belongs to another user", path)
		}
		return st, nil
	}
	dir, err := owned(filepath.Dir(real))
	if err != nil {
		return "", err
	}
	if dir.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("others can write to %s", filepath.Dir(real))
	}
	st, err := owned(real)
	if err != nil {
		return "", err
	}
	if st.Mode()&os.ModeSocket == 0 {
		return "", fmt.Errorf("%s is not a socket", real)
	}
	return real, nil
}

// dial connects to a checked socket and sets the deadline for everything after.
func dial(socket string, limit time.Duration) (net.Conn, error) {
	until := time.Now().Add(limit)
	real, err := Endpoint(socket)
	if err != nil {
		return nil, err
	}
	con, err := net.DialTimeout("unix", real, time.Until(until))
	if err != nil {
		return nil, err
	}
	if err = con.SetDeadline(until); err != nil {
		con.Close()
		return nil, err
	}
	return con, nil
}

// Claude writes note as one message line to a Claude session's inbox socket. The client sends no reply, so Sent
// means that its socket took the whole line. The note goes in the client's own form for a message with a named
// sender, so its terminal shows the note's first line and folds the rest.
func Claude(socket, note string) (Result, error) {
	type message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	var line bytes.Buffer
	enc := json.NewEncoder(&line)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(struct {
		Type    string  `json:"type"`
		Message message `json:"message"`
	}{"user", message{"user", "<cross-session-message from-name=\"recue\">\n" + note + "\n</cross-session-message>"}}); err != nil {
		return Unsent, err
	}
	con, err := dial(socket, ClaudeLimit)
	if err != nil {
		return Unsent, err
	}
	defer con.Close()
	n, err := con.Write(line.Bytes())
	switch {
	case err == nil:
		return Sent, nil
	case n == 0:
		return Unsent, err
	}
	return Unknown, errors.Join(errors.New("the client took only part of the line"), err)
}
