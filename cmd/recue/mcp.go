package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"time"
)

// mcpServe is the program that each client runs for as long as a session is open: an MCP server that offers
// nothing, so that the session keeps the watch service running. It ends when the client closes in.
func mcpServe(in io.Reader, out io.Writer) error {
	go keepService()
	lines := bufio.NewReader(in)
	for {
		line, err := lines.ReadBytes('\n')
		if answer := mcpAnswer(line); answer != nil {
			b, e := json.Marshal(answer)
			if e == nil {
				_, e = out.Write(append(b, '\n'))
			}
			if e != nil {
				return e
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// mcpAnswer gives the answer to one JSON-RPC message, or nil for one that takes none.
func mcpAnswer(line []byte) map[string]any {
	var m struct {
		ID     json.RawMessage
		Method string
		Params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
	}
	if json.Unmarshal(line, &m) != nil || m.Method == "" || len(m.ID) == 0 || string(m.ID) == "null" {
		return nil
	}
	answer := map[string]any{"jsonrpc": "2.0", "id": m.ID}
	switch m.Method {
	case "initialize":
		// recue uses nothing that differs between versions, so it takes the client's.
		answer["result"] = map[string]any{"protocolVersion": m.Params.ProtocolVersion, "capabilities": map[string]any{},
			"serverInfo": map[string]string{"name": programName, "version": programVersion}}
	case "ping":
		answer["result"] = map[string]any{}
	case "tools/list":
		answer["result"] = map[string]any{"tools": []any{}}
	default:
		answer["error"] = map[string]any{"code": -32601, "message": "recue offers no " + m.Method}
	}
	return answer
}

// The shortest and longest waits between two tries to reach the service.
const (
	firstWait = 250 * time.Millisecond
	lastWait  = 30 * time.Second
)

// keepService holds a connection to the service, and starts the service whenever it has none. A service that
// keeps failing is tried ever more slowly.
func keepService() {
	wait := firstWait
	for {
		if started := time.Now(); holdService() && time.Since(started) >= lastWait {
			wait = firstWait
		}
		time.Sleep(wait)
		wait = min(2*wait, lastWait)
	}
}

// holdService stays connected until the service closes the connection, and reports whether it was connected. With
// no service to connect to, it starts one. The state is read each time, since an install can change it.
func holdService() bool {
	p, err := liveSetup()
	if err != nil || !p.observes() {
		return false
	}
	if privateEndpoint(p.socket) != nil {
		return false
	}
	if con, err := dialService(p.socket); err == nil {
		defer con.Close()
		_, _ = io.Copy(io.Discard, con)
		return true
	}
	if exe, err := os.Executable(); err == nil {
		_, _ = startService(exe)
	}
	return false
}

// dialService connects to the service behind socket. It gives an error for one that is stopping.
func dialService(socket string) (net.Conn, error) {
	con, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return nil, err
	}
	// The service can be reading transcripts before it answers.
	con.SetReadDeadline(time.Now().Add(lastWait))
	var b [1]byte
	if _, err = io.ReadFull(con, b[:]); err == nil && b[0] != greeting {
		err = errors.New("the socket is not the watch service's")
	}
	if err != nil {
		con.Close()
		return nil, err
	}
	con.SetReadDeadline(time.Time{})
	return con, nil
}
