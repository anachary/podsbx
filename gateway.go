package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

func gwListen() string { return envOr("PODSBX_GW_LISTEN", "0.0.0.0:7777") }
func gwHost() string   { return envOr("PODSBX_GW_HOST", "host.containers.internal") }

func gwProbe() string {
	h, p, _ := net.SplitHostPort(gwListen())
	if h == "" || h == "0.0.0.0" || h == "::" {
		h = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(h, p)
}

func gwPort() string { _, p, _ := net.SplitHostPort(gwListen()); return p }

type gateway struct {
	mu  sync.Mutex
	ups map[string]*upEntry
	amu sync.Mutex
	aud io.Writer
}

// upEntry lets one goroutine connect while others for the same key wait on ready.
type upEntry struct {
	ready chan struct{}
	up    upstream
	err   error
}

type auditEntry struct {
	TS       time.Time `json:"ts"`
	Sandbox  string    `json:"sandbox"`
	Server   string    `json:"server"`
	Tool     string    `json:"tool"`
	Decision string    `json:"decision"`
	MS       int64     `json:"ms"`
	Error    string    `json:"error,omitempty"`
}

func newGateway() (*gateway, error) {
	f, err := os.OpenFile(pathOf("audit.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &gateway{ups: map[string]*upEntry{}, aud: f}, nil
}

func cmdGateway(args []string) error {
	fs := flag.NewFlagSet("gateway", flag.ContinueOnError)
	listen := fs.String("listen", gwListen(), "address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	g, err := newGateway()
	if err != nil {
		return err
	}
	log.Printf("podsbx gateway %s listening on %s", version, *listen)
	return http.ListenAndServe(*listen, g.routes())
}

func gatewayUp() bool {
	c := http.Client{Timeout: 500 * time.Millisecond}
	r, err := c.Get(gwProbe() + "/healthz")
	if err != nil {
		return false
	}
	r.Body.Close()
	return r.StatusCode == http.StatusOK
}

func ensureGateway() error {
	if gatewayUp() {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	lf, err := os.OpenFile(pathOf("gateway.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	c := exec.Command(exe, "gateway")
	c.Stdout, c.Stderr = lf, lf
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return err
	}
	c.Process.Release()
	for i := 0; i < 50; i++ {
		if gatewayUp() {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("gateway did not start; see " + pathOf("gateway.log"))
}

func (g *gateway) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("/s/", g.serveMCP)
	return mux
}

func (g *gateway) serveMCP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 3 || parts[2] != "mcp" {
		http.NotFound(w, r)
		return
	}
	sbs, err := loadSandboxes()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	sb, ok := sbs[parts[1]]
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || subtle.ConstantTimeCompare([]byte(tok), []byte(sb.Token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodPost:
	case http.MethodDelete:
		w.WriteHeader(http.StatusOK)
		return
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var m rpcMsg
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&m); err != nil {
		writeRPC(w, nil, nil, &rpcError{-32700, "parse error"})
		return
	}
	if len(m.ID) == 0 || m.Method == "" {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	res, rerr := g.dispatch(r.Context(), sb, m.Method, m.Params)
	writeRPC(w, m.ID, res, rerr)
}

func writeRPC(w http.ResponseWriter, id, res json.RawMessage, e *rpcError) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	if e == nil && len(res) == 0 {
		res = json.RawMessage(`{}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(raw(rpcMsg{JSONRPC: "2.0", ID: id, Result: res, Error: e}))
}

func (g *gateway) dispatch(ctx context.Context, sb Sandbox, method string, params json.RawMessage) (json.RawMessage, *rpcError) {
	switch method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = protoVersion
		}
		return raw(map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]string{"name": "podsbx", "version": version},
		}), nil
	case "ping":
		return json.RawMessage(`{}`), nil
	case "tools/list":
		return g.toolsList(ctx, sb)
	case "tools/call":
		return g.toolsCall(ctx, sb, params)
	}
	return nil, &rpcError{-32601, "method not found: " + method}
}

func permitted(s Server, tool string) bool {
	for _, p := range s.Deny {
		if ok, _ := path.Match(p, tool); ok {
			return false
		}
	}
	if len(s.Allow) == 0 {
		return true
	}
	for _, p := range s.Allow {
		if ok, _ := path.Match(p, tool); ok {
			return true
		}
	}
	return false
}

func (g *gateway) get(ctx context.Context, name string, s Server) (upstream, string, error) {
	key := name + "|" + string(raw(s))
	g.mu.Lock()
	e, ok := g.ups[key]
	if !ok {
		e = &upEntry{ready: make(chan struct{})}
		g.ups[key] = e
	}
	g.mu.Unlock()
	if !ok {
		// Shared startup: one agent disconnecting must not cancel it for the others.
		e.up, e.err = connect(context.WithoutCancel(ctx), s)
		if e.err != nil {
			g.mu.Lock()
			if g.ups[key] == e {
				delete(g.ups, key)
			}
			g.mu.Unlock()
		}
		close(e.ready)
	}
	select {
	case <-e.ready:
		return e.up, key, e.err
	case <-ctx.Done():
		return nil, key, ctx.Err()
	}
}

func (g *gateway) drop(key string) {
	g.mu.Lock()
	e, ok := g.ups[key]
	if ok {
		delete(g.ups, key)
	}
	g.mu.Unlock()
	if ok {
		<-e.ready
		if e.up != nil {
			e.up.close()
		}
	}
}

func (g *gateway) closeAll() {
	g.mu.Lock()
	es := g.ups
	g.ups = map[string]*upEntry{}
	g.mu.Unlock()
	for _, e := range es {
		<-e.ready
		if e.up != nil {
			e.up.close()
		}
	}
}

func (g *gateway) toolsList(ctx context.Context, sb Sandbox) (json.RawMessage, *rpcError) {
	servers, err := loadServers()
	if err != nil {
		return nil, &rpcError{-32603, err.Error()}
	}
	out := []map[string]any{}
	for _, name := range sb.MCP {
		s, ok := servers[name]
		if !ok {
			continue
		}
		up, key, err := g.get(ctx, name, s)
		if err != nil {
			log.Printf("%s: connect: %v", name, err)
			continue
		}
		tools, err := listTools(ctx, up)
		if err != nil {
			log.Printf("%s: tools/list: %v", name, err)
			var re *rpcError
			if !errors.As(err, &re) {
				g.drop(key)
			}
			continue
		}
		for _, t := range tools {
			tn, _ := t["name"].(string)
			if !permitted(s, tn) {
				continue
			}
			t["name"] = name + "__" + tn
			out = append(out, t)
		}
	}
	return raw(map[string]any{"tools": out}), nil
}

func toolErr(msg string) json.RawMessage {
	return raw(map[string]any{"content": []map[string]string{{"type": "text", "text": msg}}, "isError": true})
}

func (g *gateway) toolsCall(ctx context.Context, sb Sandbox, params json.RawMessage) (json.RawMessage, *rpcError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &rpcError{-32602, "invalid params"}
	}
	srv, tool, ok := strings.Cut(p.Name, "__")
	servers, _ := loadServers()
	s, known := servers[srv]
	if !ok || !known || !slices.Contains(sb.MCP, srv) {
		return nil, &rpcError{-32602, "unknown tool: " + p.Name}
	}
	start := time.Now()
	e := auditEntry{TS: start.UTC(), Sandbox: sb.Name, Server: srv, Tool: tool}
	defer func() { e.MS = time.Since(start).Milliseconds(); g.audit(e) }()
	if !permitted(s, tool) {
		e.Decision = "deny"
		return toolErr("podsbx: tool " + p.Name + " is denied by policy"), nil
	}
	e.Decision = "allow"
	args := p.Arguments
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	up, key, err := g.get(ctx, srv, s)
	if err != nil {
		e.Error = err.Error()
		return nil, &rpcError{-32603, srv + ": " + err.Error()}
	}
	res, err := up.call(ctx, "tools/call", map[string]any{"name": tool, "arguments": args})
	if err != nil {
		e.Error = err.Error()
		var re *rpcError
		if errors.As(err, &re) {
			return nil, re
		}
		g.drop(key)
		return nil, &rpcError{-32603, srv + ": " + err.Error()}
	}
	return res, nil
}

func (g *gateway) audit(e auditEntry) {
	g.amu.Lock()
	defer g.amu.Unlock()
	g.aud.Write(append(raw(e), '\n'))
}
