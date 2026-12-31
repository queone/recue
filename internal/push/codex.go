package push

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
)

// Codex adds note to thread's history as one developer message, through the app server on socket. It starts no
// turn. version names recue's own version to the server.
func Codex(socket, thread, version, note string) (Result, error) {
	con, err := dial(socket, CodexLimit)
	if err != nil {
		return Unsent, err
	}
	defer con.Close()
	ws, err := upgrade(con)
	if err != nil {
		return Unsent, err
	}
	if _, err = ws.send(initializeCall(version)); err != nil {
		return Unsent, err
	}
	if err = ws.reply(initializeID); err != nil {
		return Unsent, fmt.Errorf("initialize: %w", err)
	}
	if _, err = ws.send(map[string]any{"method": "initialized"}); err != nil {
		return Unsent, err
	}
	// From the first byte of this message the server may hold the note.
	if n, err := ws.send(injectCall(thread, note)); err != nil {
		if n == 0 {
			return Unsent, err
		}
		return Unknown, err
	}
	err = ws.reply(injectID)
	if _, refused := errors.AsType[*refusal](err); refused {
		return Unsent, err
	}
	if err != nil {
		return Unknown, err
	}
	return Sent, nil
}

// The request IDs of the exchange.
const (
	initializeID = 1
	injectID     = 2
)

// The message shapes come from `codex app-server generate-json-schema`, codex-cli 0.180.0.
func initializeCall(version string) map[string]any {
	return map[string]any{"id": initializeID, "method": "initialize", "params": map[string]any{
		"clientInfo": map[string]any{"name": "recue", "version": version}}}
}
func injectCall(thread, note string) map[string]any {
	return map[string]any{"id": injectID, "method": "thread/inject_items", "params": map[string]any{
		"threadId": thread, "items": []any{map[string]any{"type": "message", "role": "developer",
			"content": []any{map[string]any{"type": "input_text", "text": note}}}}}}
}

// refusal is the server's error reply to a call.
type refusal struct{ text string }

func (r *refusal) Error() string { return "the app server refused: " + r.text }

// webSocket is the client side of RFC 6455, for text messages only.
type webSocket struct {
	con net.Conn
	in  *bufio.Reader
}

// maxMessage bounds one message from the server.
const maxMessage = 16 << 20

const (
	opContinue = 0x0
	opText     = 0x1
	opBinary   = 0x2
	opClose    = 0x8
	opPing     = 0x9
	opPong     = 0xA
)

func upgrade(con net.Conn) (*webSocket, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(nonce[:])
	if _, err := io.WriteString(con, "GET / HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: "+key+"\r\n\r\n"); err != nil {
		return nil, err
	}
	in := bufio.NewReader(con)
	resp, err := http.ReadResponse(in, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols || !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
		!slices.ContainsFunc(strings.Split(strings.Join(resp.Header.Values("Connection"), ","), ","), func(v string) bool {
			return strings.EqualFold(strings.TrimSpace(v), "upgrade")
		}) ||
		resp.Header.Get("Sec-WebSocket-Accept") != acceptKey(key) {
		return nil, fmt.Errorf("the app server did not accept a WebSocket: %s", resp.Status)
	}
	return &webSocket{con, in}, nil
}

func acceptKey(key string) string {
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// send writes v as one text message. n is how many of its bytes the socket took.
func (w *webSocket) send(v any) (n int, err error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err = enc.Encode(v); err != nil {
		return 0, err
	}
	return w.frame(opText, bytes.TrimSpace(b.Bytes()))
}

// frame writes one whole masked frame.
func (w *webSocket) frame(op byte, data []byte) (int, error) {
	head := []byte{0x80 | op}
	switch n := len(data); {
	case n < 126:
		head = append(head, 0x80|byte(n))
	case n < 1<<16:
		head = binary.BigEndian.AppendUint16(append(head, 0x80|126), uint16(n))
	default:
		head = binary.BigEndian.AppendUint64(append(head, 0x80|127), uint64(n))
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return 0, err
	}
	out := append(head, mask[:]...)
	for i, b := range data {
		out = append(out, b^mask[i%4])
	}
	return w.con.Write(out)
}

// message reads the next whole text message. It answers a ping and joins split frames.
func (w *webSocket) message() ([]byte, error) {
	var out []byte
	started := false
	for {
		var head [2]byte
		if _, err := io.ReadFull(w.in, head[:]); err != nil {
			return nil, err
		}
		final, op, size := head[0]&0x80 != 0, head[0]&0x0F, uint64(head[1]&0x7F)
		if head[0]&0x70 != 0 || head[1]&0x80 != 0 {
			return nil, errors.New("the app server sent an invalid frame")
		}
		switch size {
		case 126:
			var n [2]byte
			if _, err := io.ReadFull(w.in, n[:]); err != nil {
				return nil, err
			}
			size = uint64(binary.BigEndian.Uint16(n[:]))
		case 127:
			var n [8]byte
			if _, err := io.ReadFull(w.in, n[:]); err != nil {
				return nil, err
			}
			size = binary.BigEndian.Uint64(n[:])
		}
		if size > maxMessage || uint64(len(out))+size > maxMessage {
			return nil, errors.New("the app server sent a message past the size limit")
		}
		if op >= opClose && (!final || size > 125) {
			return nil, errors.New("the app server sent an invalid control frame")
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(w.in, data); err != nil {
			return nil, err
		}
		switch op {
		case opPing:
			if _, err := w.frame(opPong, data); err != nil {
				return nil, err
			}
			continue
		case opPong:
			continue
		case opClose:
			return nil, errors.New("the app server closed the WebSocket")
		case opText, opBinary:
			if started {
				return nil, errors.New("the app server sent a new message inside another")
			}
			started = true
		case opContinue:
			if !started {
				return nil, errors.New("the app server sent a stray frame")
			}
		default:
			return nil, errors.New("the app server sent an unknown frame")
		}
		if out = append(out, data...); final {
			return out, nil
		}
	}
}

// reply reads messages until the one that answers call id. Notifications, the server's own requests and other
// replies are passed over.
func (w *webSocket) reply(id int) error {
	for {
		b, err := w.message()
		if err != nil {
			return err
		}
		var m struct {
			ID     json.RawMessage
			Method string
			Result json.RawMessage
			Error  json.RawMessage
		}
		if err = json.Unmarshal(b, &m); err != nil {
			return fmt.Errorf("the app server sent an unreadable message: %w", err)
		}
		if m.Method != "" || string(m.ID) != fmt.Sprint(id) {
			continue
		}
		var result map[string]json.RawMessage
		var e *struct {
			Code    *int64
			Message *string
		}
		switch {
		case m.Result == nil && json.Unmarshal(m.Error, &e) == nil && e != nil && e.Code != nil && e.Message != nil:
			return &refusal{*e.Message}
		case m.Error == nil && json.Unmarshal(m.Result, &result) == nil && result != nil:
			return nil
		}
		// A field that is there but null is not absent. Neither a clear refusal nor a clear success says what became of the call.
		return errors.New("the app server sent an unclear reply")
	}
}
