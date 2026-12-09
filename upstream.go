package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const protoVersion = "2025-06-18"

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("rpc %d: %s", e.Code, e.Message) }

func raw(v any) json.RawMessage {
	if r, ok := v.(json.RawMessage); ok {
		return r
	}
	b, _ := json.Marshal(v)
	return b
}

type upstream interface {
	call(ctx context.Context, method string, params any) (json.RawMessage, error)
	notify(ctx context.Context, method string) error
	close()
}

func connect(ctx context.Context, s Server) (upstream, error) {
	var up upstream
	var err error
	if s.URL != "" {
		up, err = newHTTPUp(s)
	} else {
		up, err = newStdioUp(s)
	}
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	_, err = up.call(ctx, "initialize", map[string]any{
		"protocolVersion": protoVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "podsbx-gateway", "version": version},
	})
	if err == nil {
		err = up.notify(ctx, "notifications/initialized")
	}
	if err != nil {
		up.close()
		return nil, fmt.Errorf("initialize: %w", err)
	}
	return up, nil
}

func listTools(ctx context.Context, up upstream) ([]map[string]any, error) {
	var all []map[string]any
	cursor := ""
	for i := 0; i < 50; i++ {
		p := map[string]any{}
		if cursor != "" {
			p["cursor"] = cursor
		}
		res, err := up.call(ctx, "tools/list", p)
		if err != nil {
			return nil, err
		}
		var r struct {
			Tools      []map[string]any `json:"tools"`
			NextCursor string           `json:"nextCursor"`
		}
		if err := json.Unmarshal(res, &r); err != nil {
			return nil, err
		}
		all = append(all, r.Tools...)
		if r.NextCursor == "" {
			break
		}
		cursor = r.NextCursor
	}
	return all, nil
}

// ---- streamable HTTP ----

type httpUp struct {
	url string
	hdr map[string]string
	c   *http.Client
	mu  sync.Mutex
	sid string
	pv  string
	n   atomic.Int64
}

func newHTTPUp(s Server) (*httpUp, error) {
	u, err := expand(s.URL)
	if err != nil {
		return nil, err
	}
	h := &httpUp{url: u, hdr: map[string]string{}, c: &http.Client{Timeout: 5 * time.Minute}}
	for k, v := range s.Headers {
		if h.hdr[k], err = expand(v); err != nil {
			return nil, err
		}
	}
	return h, nil
}

func (h *httpUp) post(ctx context.Context, m rpcMsg) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", h.url, bytes.NewReader(raw(m)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range h.hdr {
		req.Header.Set(k, v)
	}
	h.mu.Lock()
	if h.sid != "" {
		req.Header.Set("Mcp-Session-Id", h.sid)
	}
	if h.pv != "" {
		req.Header.Set("MCP-Protocol-Version", h.pv)
	}
	h.mu.Unlock()
	return h.c.Do(req)
}

func (h *httpUp) notify(ctx context.Context, method string) error {
	resp, err := h.post(ctx, rpcMsg{JSONRPC: "2.0", Method: method})
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s: http %d", method, resp.StatusCode)
	}
	return nil
}

func (h *httpUp) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := json.RawMessage(strconv.FormatInt(h.n.Add(1), 10))
	resp, err := h.post(ctx, rpcMsg{JSONRPC: "2.0", ID: id, Method: method, Params: raw(params)})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		h.mu.Lock()
		h.sid = sid
		h.mu.Unlock()
	}
	var m *rpcMsg
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		m, err = readSSE(resp.Body, id)
	} else {
		m = &rpcMsg{}
		err = json.NewDecoder(resp.Body).Decode(m)
	}
	if err != nil {
		return nil, err
	}
	if m.Error != nil {
		return nil, m.Error
	}
	if method == "initialize" {
		var r struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(m.Result, &r)
		h.mu.Lock()
		h.pv = r.ProtocolVersion
		h.mu.Unlock()
	}
	return m.Result, nil
}

func readSSE(r io.Reader, id json.RawMessage) (*rpcMsg, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	var data strings.Builder
	flush := func() *rpcMsg {
		defer data.Reset()
		if data.Len() == 0 {
			return nil
		}
		var m rpcMsg
		if json.Unmarshal([]byte(data.String()), &m) == nil && m.Method == "" && string(m.ID) == string(id) {
			return &m
		}
		return nil
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if m := flush(); m != nil {
				return m, nil
			}
			continue
		}
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(v, " "))
		}
	}
	if m := flush(); m != nil {
		return m, nil
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("sse stream ended without a response")
}

func (h *httpUp) close() {}

// ---- stdio (host process, or its own podman/krun container) ----

type stdioUp struct {
	cmd  *exec.Cmd
	in   io.WriteCloser
	wmu  sync.Mutex
	pmu  sync.Mutex
	pend map[string]chan *rpcMsg
	n    atomic.Int64
	done chan struct{}
}

func newStdioUp(s Server) (*stdioUp, error) {
	env := os.Environ()
	var argv []string
	if s.Image != "" {
		argv = []string{podmanBin(), "run", "-i", "--rm", "--runtime", ociRuntime(), "--label", "podsbx.mcp=1"}
		for k, v := range s.Env {
			ev, err := expand(v)
			if err != nil {
				return nil, err
			}
			argv = append(argv, "-e", k+"="+ev)
		}
		argv = append(append(argv, s.Image), s.Command...)
	} else {
		if len(s.Command) == 0 {
			return nil, errors.New("no command")
		}
		argv = s.Command
		for k, v := range s.Env {
			ev, err := expand(v)
			if err != nil {
				return nil, err
			}
			env = append(env, k+"="+ev)
		}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	u := &stdioUp{cmd: cmd, in: in, pend: map[string]chan *rpcMsg{}, done: make(chan struct{})}
	go u.read(out)
	return u, nil
}

func (u *stdioUp) read(r io.Reader) {
	defer func() { close(u.done); u.cmd.Wait() }()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		var m rpcMsg
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m.Method != "" {
			if len(m.ID) > 0 {
				res := &rpcMsg{JSONRPC: "2.0", ID: m.ID}
				if m.Method == "ping" {
					res.Result = json.RawMessage(`{}`)
				} else {
					res.Error = &rpcError{-32601, "method not found"}
				}
				u.send(res)
			}
			continue
		}
		u.pmu.Lock()
		ch := u.pend[string(m.ID)]
		delete(u.pend, string(m.ID))
		u.pmu.Unlock()
		if ch != nil {
			ch <- &m
		}
	}
}

func (u *stdioUp) send(m *rpcMsg) error {
	u.wmu.Lock()
	defer u.wmu.Unlock()
	_, err := u.in.Write(append(raw(m), '\n'))
	return err
}

func (u *stdioUp) notify(_ context.Context, method string) error {
	return u.send(&rpcMsg{JSONRPC: "2.0", Method: method})
}

func (u *stdioUp) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := strconv.FormatInt(u.n.Add(1), 10)
	ch := make(chan *rpcMsg, 1)
	u.pmu.Lock()
	u.pend[id] = ch
	u.pmu.Unlock()
	forget := func() { u.pmu.Lock(); delete(u.pend, id); u.pmu.Unlock() }
	if err := u.send(&rpcMsg{JSONRPC: "2.0", ID: json.RawMessage(id), Method: method, Params: raw(params)}); err != nil {
		forget()
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	select {
	case m := <-ch:
		if m.Error != nil {
			return nil, m.Error
		}
		return m.Result, nil
	case <-u.done:
		forget()
		return nil, errors.New("mcp server exited")
	case <-ctx.Done():
		forget()
		return nil, ctx.Err()
	}
}

func (u *stdioUp) close() {
	u.in.Close()
	if u.cmd.Process != nil {
		u.cmd.Process.Kill()
	}
}
