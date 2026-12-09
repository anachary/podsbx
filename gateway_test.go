package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("PODSBX_FAKE_MCP") == "1" {
		if d, err := time.ParseDuration(os.Getenv("PODSBX_FAKE_DELAY")); err == nil {
			time.Sleep(d)
		}
		fakeStdio()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeHandle(m rpcMsg) any {
	switch m.Method {
	case "initialize":
		return map[string]any{"protocolVersion": protoVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "fake"}}
	case "tools/list":
		return map[string]any{"tools": []map[string]any{
			{"name": "echo", "inputSchema": map[string]any{"type": "object"}},
			{"name": "rm_all", "inputSchema": map[string]any{"type": "object"}},
		}}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		json.Unmarshal(m.Params, &p)
		return map[string]any{"content": []map[string]string{{"type": "text", "text": p.Name + ":" + string(p.Arguments)}}}
	}
	return nil
}

func fakeStdio() {
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var m rpcMsg
		json.Unmarshal(sc.Bytes(), &m)
		if len(m.ID) == 0 {
			continue
		}
		os.Stdout.Write(append(raw(rpcMsg{JSONRPC: "2.0", ID: m.ID, Result: raw(fakeHandle(m))}), '\n'))
	}
}

func fakeHTTP(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer upstream-key" {
			http.Error(w, "nope", 401)
			return
		}
		var m rpcMsg
		json.NewDecoder(r.Body).Decode(&m)
		if m.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != "sess-1" {
			http.Error(w, "no session", 400)
			return
		}
		if len(m.ID) == 0 {
			w.WriteHeader(202)
			return
		}
		res := raw(rpcMsg{JSONRPC: "2.0", ID: m.ID, Result: raw(fakeHandle(m))})
		if m.Method == "initialize" {
			w.Header().Set("Mcp-Session-Id", "sess-1")
			w.Header().Set("Content-Type", "application/json")
			w.Write(res)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\ndata: %s\n\n", res)
	}))
}

func TestGateway(t *testing.T) {
	t.Setenv("PODSBX_HOME", t.TempDir())
	t.Setenv("FAKE_KEY", "upstream-key")
	up := fakeHTTP(t)
	defer up.Close()

	if err := writeJSON("mcp.json", map[string]Server{
		"local":  {Command: []string{os.Args[0], "-test.run=^$"}, Env: map[string]string{"PODSBX_FAKE_MCP": "1"}, Deny: []string{"rm_*"}},
		"remote": {URL: up.URL, Headers: map[string]string{"Authorization": "Bearer ${env:FAKE_KEY}"}},
		"other":  {URL: up.URL},
	}); err != nil {
		t.Fatal(err)
	}
	writeJSON("sandboxes.json", map[string]Sandbox{"sb1": {Name: "sb1", Token: "tok", MCP: []string{"local", "remote"}}})

	g, err := newGateway()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.routes())
	defer srv.Close()

	post := func(tok, body string) (int, rpcMsg) {
		req, _ := http.NewRequest("POST", srv.URL+"/s/sb1/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m rpcMsg
		json.NewDecoder(resp.Body).Decode(&m)
		return resp.StatusCode, m
	}

	if c, _ := post("bad", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); c != 401 {
		t.Fatalf("bad token: %d", c)
	}
	if c, m := post("tok", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`); c != 200 || !bytes.Contains(m.Result, []byte("2025-03-26")) {
		t.Fatalf("initialize: %d %s", c, m.Result)
	}
	if c, _ := post("tok", `{"jsonrpc":"2.0","method":"notifications/initialized"}`); c != 202 {
		t.Fatalf("notify: %d", c)
	}

	_, m := post("tok", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	var tl struct{ Tools []struct{ Name string } }
	json.Unmarshal(m.Result, &tl)
	var names []string
	for _, x := range tl.Tools {
		names = append(names, x.Name)
	}
	got := strings.Join(names, ",")
	if got != "local__echo,remote__echo,remote__rm_all" {
		t.Fatalf("tools: %s (err %v)", got, m.Error)
	}

	_, m = post("tok", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"local__echo","arguments":{"x":1}}}`)
	if !bytes.Contains(m.Result, []byte(`echo:{\"x\":1}`)) {
		t.Fatalf("local call: %s %v", m.Result, m.Error)
	}
	_, m = post("tok", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"remote__echo","arguments":{"y":2}}}`)
	if !bytes.Contains(m.Result, []byte(`echo:{\"y\":2}`)) {
		t.Fatalf("remote call: %s %v", m.Result, m.Error)
	}
	_, m = post("tok", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"local__rm_all"}}`)
	if !bytes.Contains(m.Result, []byte(`"isError":true`)) {
		t.Fatalf("deny: %s", m.Result)
	}
	_, m = post("tok", `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"other__echo"}}`)
	if m.Error == nil {
		t.Fatal("sandbox reached server outside its -mcp list")
	}

	b, _ := os.ReadFile(pathOf("audit.jsonl"))
	if n := strings.Count(string(b), "\n"); n != 3 || !strings.Contains(string(b), `"decision":"deny"`) {
		t.Fatalf("audit (%d lines): %s", n, b)
	}
	g.closeAll()
}

// A slow-starting server must not block calls to other servers.
func TestSlowConnectDoesNotBlock(t *testing.T) {
	t.Setenv("PODSBX_HOME", t.TempDir())
	writeJSON("mcp.json", map[string]Server{
		"slow": {Command: []string{os.Args[0], "-test.run=^$"}, Env: map[string]string{"PODSBX_FAKE_MCP": "1", "PODSBX_FAKE_DELAY": "2s"}},
		"fast": {Command: []string{os.Args[0], "-test.run=^$"}, Env: map[string]string{"PODSBX_FAKE_MCP": "1"}},
	})
	sb := Sandbox{Name: "sb", Token: "t", MCP: []string{"slow", "fast"}}
	g, err := newGateway()
	if err != nil {
		t.Fatal(err)
	}
	defer g.closeAll()

	slowDone := make(chan error, 1)
	go func() {
		_, e := g.toolsCall(context.Background(), sb, json.RawMessage(`{"name":"slow__echo"}`))
		if e != nil {
			slowDone <- e
			return
		}
		slowDone <- nil
	}()
	time.Sleep(200 * time.Millisecond) // let slow grab its connect

	start := time.Now()
	res, e := g.toolsCall(context.Background(), sb, json.RawMessage(`{"name":"fast__echo","arguments":{}}`))
	if e != nil || !bytes.Contains(res, []byte("echo")) {
		t.Fatalf("fast call: %s %v", res, e)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("fast call waited %v behind slow connect", d)
	}
	if err := <-slowDone; err != nil {
		t.Fatalf("slow call: %v", err)
	}
}

// Concurrent first calls to one server share a single process.
func TestConcurrentConnectShared(t *testing.T) {
	t.Setenv("PODSBX_HOME", t.TempDir())
	writeJSON("mcp.json", map[string]Server{
		"s": {Command: []string{os.Args[0], "-test.run=^$"}, Env: map[string]string{"PODSBX_FAKE_MCP": "1", "PODSBX_FAKE_DELAY": "300ms"}},
	})
	sb := Sandbox{Name: "sb", Token: "t", MCP: []string{"s"}}
	g, _ := newGateway()
	defer g.closeAll()
	errs := make(chan *rpcError, 8)
	for i := 0; i < 8; i++ {
		go func() {
			_, e := g.toolsCall(context.Background(), sb, json.RawMessage(`{"name":"s__echo"}`))
			errs <- e
		}()
	}
	for i := 0; i < 8; i++ {
		if e := <-errs; e != nil {
			t.Fatal(e)
		}
	}
	if n := len(g.ups); n != 1 {
		t.Fatalf("want 1 upstream, got %d", n)
	}
}
