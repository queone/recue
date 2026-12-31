package push

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/queone/recue/internal/push/pushtest"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestClaudeLine(t *testing.T) {
	t.Parallel()
	inbox := pushtest.NewInbox(t)
	if got, err := Claude(inbox.Socket, "a <note> & \"quote\"\nline two"); got != Sent || err != nil {
		t.Fatal(got, err)
	}
	want := `{"type":"user","message":{"role":"user","content":"<cross-session-message from-name=\"recue\">\na <note> & \"quote\"\nline two\n</cross-session-message>"}}` + "\n"
	for range 100 {
		if len(inbox.Got()) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := inbox.Got(); !slices.Equal(got, []string{want}) {
		t.Fatalf("%q", got)
	}
}

// A client that stops reading part way may have the note, so the result is unknown.
func TestClaudePartialLine(t *testing.T) {
	t.Parallel()
	socket := filepath.Join(pushtest.Folder(t), "full.sock")
	ln, err := net.Listen("unix", socket)
	must(t, err)
	defer ln.Close()
	if got, err := Claude(socket, strings.Repeat("x", 4<<20)); got != Unknown || err == nil {
		t.Fatal(got, err)
	}
}

func TestCodexResults(t *testing.T) {
	t.Parallel()
	for _, size := range []int{10, 1000, 100000} {
		s := pushtest.NewAppServer(t, pushtest.Accept)
		note := strings.Repeat("n", size)
		if got, err := Codex(s.Socket, "thread-1", "1.2.3", note); got != Sent || err != nil {
			t.Fatal(size, got, err)
		}
		notes := s.Notes()
		if len(notes) != 1 || notes[0].Thread != "thread-1" || len(notes[0].Items) != 1 {
			t.Fatal(notes)
		}
		var item struct {
			Type, Role string
			Content    []struct{ Type, Text string }
		}
		must(t, json.Unmarshal(notes[0].Items[0], &item))
		if item.Type != "message" || item.Role != "developer" || len(item.Content) != 1 || item.Content[0].Type != "input_text" || item.Content[0].Text != note {
			t.Fatalf("size %d: %+v", size, item)
		}
	}
	for mode, want := range map[string]Result{pushtest.Refuse: Unsent, pushtest.DropInitialize: Unsent, pushtest.DropNote: Unknown} {
		s := pushtest.NewAppServer(t, mode)
		if got, err := Codex(s.Socket, "thread-1", "1", "note"); got != want || err == nil {
			t.Fatal(mode, got, err)
		}
	}
}

// A reply that is neither a clear refusal nor a clear success leaves the result unknown.
func TestCodexUnclearReply(t *testing.T) {
	t.Parallel()
	for reply, want := range map[string]Result{
		`{"id":2,"error":{"code":-1,"message":"no"}}`:               Unsent,
		`{"id":2,"result":{}}`:                                      Sent,
		`{"id":2,"error":"no"}`:                                     Unknown,
		`{"id":2,"error":{}}`:                                       Unknown,
		`{"id":2,"error":{"code":"x","message":"no"}}`:              Unknown,
		`{"id":2,"error":{"code":-1,"message":"no"},"result":{}}`:   Unknown,
		`{"id":2,"result":"done"}`:                                  Unknown,
		`{"id":2,"error":{"code":-1,"message":"no"},"result":null}`: Unknown,
		`{"id":2,"result":{},"error":null}`:                         Unknown,
		`{"id":2,"error":null}`:                                     Unknown,
		`{"id":2,"result":null}`:                                    Unknown,
		`{"id":2}`:                                                  Unknown,
		`{"id":2,"result":`:                                         Unknown,
	} {
		s := pushtest.NewAppServer(t, pushtest.Accept)
		s.Reply = reply
		if got, err := Codex(s.Socket, "thread-1", "1", "note"); got != want || (err == nil) != (want == Sent) {
			t.Errorf("%s: %s %v", reply, got, err)
		}
	}
}

// The server must accept the WebSocket in full before anything is sent on it.
func TestUpgradeResponse(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status, headers string
		ok              bool
	}{
		"accepted":      {"101 Switching Protocols", "Upgrade: websocket\r\nConnection: keep-alive, Upgrade\r\nSec-WebSocket-Accept: KEY\r\n", true},
		"no connection": {"101 Switching Protocols", "Upgrade: websocket\r\nSec-WebSocket-Accept: KEY\r\n", false},
		"no upgrade":    {"101 Switching Protocols", "Connection: Upgrade\r\nSec-WebSocket-Accept: KEY\r\n", false},
		"wrong key":     {"101 Switching Protocols", "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: x\r\n", false},
		"refused":       {"200 OK", "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: KEY\r\n", false},
	} {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			req, err := http.ReadRequest(bufio.NewReader(server))
			if err == nil {
				fmt.Fprintf(server, "HTTP/1.1 %s\r\n%s\r\n", tc.status, strings.ReplaceAll(tc.headers, "KEY", acceptKey(req.Header.Get("Sec-WebSocket-Key"))))
			}
		}()
		if _, err := upgrade(client); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
		client.Close()
	}
}

func TestEndpoint(t *testing.T) {
	t.Parallel()
	dir := pushtest.Folder(t)
	socket := filepath.Join(dir, "a.sock")
	ln, err := net.Listen("unix", socket)
	must(t, err)
	defer ln.Close()
	link := filepath.Join(t.TempDir(), "link.sock")
	must(t, os.Symlink(socket, link))
	real, err := filepath.EvalSymlinks(socket)
	must(t, err)
	if got, err := Endpoint(link); err != nil || got != real {
		t.Fatal(got, err)
	}
	file := filepath.Join(dir, "file")
	must(t, os.WriteFile(file, nil, 0o600))
	for _, bad := range []string{file, filepath.Join(dir, "absent")} {
		if _, err := Endpoint(bad); err == nil {
			t.Fatal("accepted", bad)
		}
	}
	for _, mode := range []os.FileMode{0o720, 0o702} {
		must(t, os.Chmod(dir, mode))
		if _, err := Endpoint(link); err == nil {
			t.Fatalf("accepted a folder with mode %o", mode)
		}
	}
}

// The calls match the schema that the installed Codex gives, so the sender and the fake server cannot share a
// mistake.
func TestCodexShapesMatchInstalledSchema(t *testing.T) {
	t.Parallel()
	codex, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex is not installed")
	}
	dir := t.TempDir()
	if out, err := exec.Command(codex, "app-server", "generate-json-schema", "--out", dir).CombinedOutput(); err != nil {
		t.Skipf("this codex gives no schema: %v %s", err, out)
	}
	type schema struct {
		Required    []string
		Properties  map[string]json.RawMessage
		Definitions map[string]schema
	}
	load := func(name string) (s schema) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		must(t, err)
		must(t, json.Unmarshal(b, &s))
		return s
	}
	fits := func(name string, s schema, v map[string]any) {
		t.Helper()
		for _, key := range s.Required {
			if _, ok := v[key]; !ok {
				t.Errorf("%s lacks %s", name, key)
			}
		}
		for key := range v {
			if _, ok := s.Properties[key]; !ok {
				t.Errorf("%s has unknown %s", name, key)
			}
		}
	}
	hello := initializeCall("1")["params"].(map[string]any)
	s := load("v1/InitializeParams.json")
	fits("initialize", s, hello)
	fits("clientInfo", s.Definitions["ClientInfo"], hello["clientInfo"].(map[string]any))
	fits("thread/inject_items", load("v2/ThreadInjectItemsParams.json"), injectCall("t", "n")["params"].(map[string]any))
	b, err := os.ReadFile(filepath.Join(dir, "ClientRequest.json"))
	must(t, err)
	for _, method := range []string{`"initialize"`, `"thread/inject_items"`} {
		if !strings.Contains(string(b), method) {
			t.Errorf("no method %s", method)
		}
	}
}
