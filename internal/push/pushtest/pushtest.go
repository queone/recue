// Package pushtest holds fake client endpoints for tests of note delivery.
package pushtest

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Folder makes a private folder with a path short enough for a socket.
func Folder(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "recue-push-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// Inbox is a fake Claude inbox socket. It keeps everything each connection sent up to its end.
type Inbox struct {
	Socket string
	// OnNote, when set, runs after each connection's end.
	OnNote func()
	mu     sync.Mutex
	got    []string
}

// NewInbox listens on a socket in a private folder.
func NewInbox(t testing.TB) *Inbox {
	t.Helper()
	b := &Inbox{Socket: filepath.Join(Folder(t), "inbox.sock")}
	ln, err := net.Listen("unix", b.Socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			con, err := ln.Accept()
			if err != nil {
				return
			}
			data, _ := io.ReadAll(con)
			con.Close()
			b.mu.Lock()
			b.got = append(b.got, string(data))
			b.mu.Unlock()
			if b.OnNote != nil {
				b.OnNote()
			}
		}
	}()
	return b
}

// Got gives what each connection sent.
func (b *Inbox) Got() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.got...)
}

// What a fake app server does.
const (
	Accept         = "accept"
	Refuse         = "refuse"
	DropInitialize = "drop at initialize"
	DropNote       = "drop after the note"
	Stall          = "stall after the note"
)

// Note is one thread/inject_items call the server took.
type Note struct {
	Thread string
	Items  []json.RawMessage
}

// AppServer is a fake Codex app server. It checks each step of the client's side.
type AppServer struct {
	Socket string
	// OnNote, when set, runs after the note's call came and before the reply.
	OnNote func()
	// Reply, when set, is the whole reply to the note's call, whose ID is 2.
	Reply  string
	mode   string
	mu     sync.Mutex
	notes  []Note
	faults []error
}

// NewAppServer listens in a private folder. Its mode says how it treats the exchange.
func NewAppServer(t testing.TB, mode string) *AppServer {
	t.Helper()
	s := &AppServer{Socket: filepath.Join(Folder(t), "server.sock"), mode: mode}
	ln, err := net.Listen("unix", s.Socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ln.Close()
		for _, err := range s.Faults() {
			t.Errorf("the client broke the protocol: %v", err)
		}
	})
	go func() {
		for {
			con, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer con.Close()
				if err := s.serve(con); err != nil {
					s.mu.Lock()
					s.faults = append(s.faults, err)
					s.mu.Unlock()
				}
			}()
		}
	}()
	return s
}

// Notes gives the notes the server took.
func (s *AppServer) Notes() []Note {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Note(nil), s.notes...)
}

// Faults gives each break of the protocol.
func (s *AppServer) Faults() []error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]error(nil), s.faults...)
}

type call struct {
	ID     json.RawMessage
	Method string
	Params json.RawMessage
}

func (s *AppServer) serve(con net.Conn) error {
	con.SetDeadline(time.Now().Add(20 * time.Second))
	in := bufio.NewReader(con)
	req, err := http.ReadRequest(in)
	if err != nil {
		return err
	}
	key, err := base64.StdEncoding.DecodeString(req.Header.Get("Sec-WebSocket-Key"))
	if err != nil || len(key) != 16 || req.Method != "GET" || req.Header.Get("Upgrade") != "websocket" || req.Header.Get("Connection") != "Upgrade" || req.Header.Get("Sec-WebSocket-Version") != "13" {
		return fmt.Errorf("bad upgrade request: %v", req.Header)
	}
	sum := sha1.Sum([]byte(req.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	fmt.Fprintf(con, "HTTP/1.1 101 Switching Protocols\r\nconnection: Upgrade\r\nupgrade: websocket\r\nsec-websocket-accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(sum[:]))
	read := func(method string) (call, error) {
		var c call
		op, data, err := readFrame(in)
		if err == nil && op != 1 {
			err = fmt.Errorf("frame type %d before %s", op, method)
		}
		if err == nil {
			err = json.Unmarshal(data, &c)
		}
		if err == nil && c.Method != method {
			err = fmt.Errorf("got %q, want %q", c.Method, method)
		}
		return c, err
	}
	c, err := read("initialize")
	if err != nil {
		return err
	}
	var hello struct {
		ClientInfo struct{ Name, Version string }
	}
	if json.Unmarshal(c.Params, &hello) != nil || hello.ClientInfo.Name == "" || hello.ClientInfo.Version == "" {
		return fmt.Errorf("bad initialize: %s", c.Params)
	}
	if s.mode == DropInitialize {
		return nil
	}
	// A split reply with a ping between its parts, as the protocol allows.
	reply := fmt.Appendf(nil, `{"id":%s,"result":{"userAgent":"fake"}}`, c.ID)
	con.Write(frame(false, 1, reply[:9]))
	con.Write(frame(true, 9, []byte("are you there")))
	con.Write(frame(true, 0, reply[9:]))
	op, data, err := readFrame(in)
	if err != nil || op != 10 || string(data) != "are you there" {
		return fmt.Errorf("no matching pong: type %d %q %v", op, data, err)
	}
	if c, err = read("initialized"); err != nil || len(c.ID) > 0 {
		return fmt.Errorf("bad initialized %s: %v", c.ID, err)
	}
	if c, err = read("thread/inject_items"); err != nil {
		return err
	}
	var params struct {
		ThreadID string `json:"threadId"`
		Items    []json.RawMessage
	}
	if err = json.Unmarshal(c.Params, &params); err != nil {
		return err
	}
	s.mu.Lock()
	s.notes = append(s.notes, Note{params.ThreadID, params.Items})
	s.mu.Unlock()
	if s.OnNote != nil {
		s.OnNote()
	}
	switch s.mode {
	case DropNote:
		return nil
	case Stall:
		_, _ = in.ReadByte() // until the client gives up
		return nil
	}
	// Neither a notification nor another call's reply is the answer.
	con.Write(frame(true, 1, []byte(`{"method":"thread/status/changed","params":{}}`)))
	con.Write(frame(true, 1, []byte(`{"id":99,"error":{"code":-1,"message":"another call"}}`)))
	if s.Reply != "" {
		con.Write(frame(true, 1, []byte(s.Reply)))
	} else if s.mode == Refuse {
		con.Write(frame(true, 1, fmt.Appendf(nil, `{"id":%s,"error":{"code":-32600,"message":"thread not found"}}`, c.ID)))
	} else {
		con.Write(frame(true, 1, fmt.Appendf(nil, `{"id":%s,"result":{}}`, c.ID)))
	}
	return nil
}

func frame(final bool, op byte, data []byte) []byte {
	if final {
		op |= 0x80
	}
	if len(data) < 126 {
		return append([]byte{op, byte(len(data))}, data...)
	}
	return append(binary.BigEndian.AppendUint16([]byte{op, 126}, uint16(len(data))), data...)
}

func readFrame(in *bufio.Reader) (op byte, data []byte, err error) {
	var head [2]byte
	if _, err = io.ReadFull(in, head[:]); err != nil {
		return 0, nil, err
	}
	if head[0]&0xF0 != 0x80 || head[1]&0x80 == 0 {
		return 0, nil, errors.New("a client frame must be whole and masked")
	}
	size := uint64(head[1] & 0x7F)
	switch size {
	case 126:
		var n uint16
		err = binary.Read(in, binary.BigEndian, &n)
		size = uint64(n)
	case 127:
		err = binary.Read(in, binary.BigEndian, &size)
	}
	if err != nil {
		return 0, nil, err
	}
	var mask [4]byte
	if _, err = io.ReadFull(in, mask[:]); err != nil {
		return 0, nil, err
	}
	data = make([]byte, size)
	_, err = io.ReadFull(in, data)
	for i := range data {
		data[i] ^= mask[i%4]
	}
	return head[0] & 0x0F, data, err
}
