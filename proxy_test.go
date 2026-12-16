package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Secrets are files in $FAKE_SECRETS. Every other podman call is appended to $FAKE_LOG.
const fakePodman = `#!/bin/sh
case "$1 $2" in
"secret exists") test -f "$FAKE_SECRETS/$3" ;;
"secret inspect") for n; do :; done; cat "$FAKE_SECRETS/$n" ;;
"secret create") # like podman 4: --replace fails if the secret is new
	if [ "$3" = --replace ]; then shift; test -f "$FAKE_SECRETS/$3" || exit 1; fi
	cat >"$FAKE_SECRETS/$3" ;;
"container exists") exit 1 ;;
*) echo "$@" >>"$FAKE_LOG"; case "$*" in *FAILNOW*) exit 1 ;; esac ;;
esac
`

// setup gives the test its own podsbx home and a fake podman that knows these secrets.
// The path is short because a unix socket path may have only 108 bytes.
func setup(t *testing.T, secrets map[string]string) (log string) {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "psx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	log = filepath.Join(d, "log")
	t.Setenv("PODSBX_HOME", d)
	t.Setenv("PODSBX_PODMAN", filepath.Join(d, "podman"))
	t.Setenv("FAKE_SECRETS", filepath.Join(d, "secrets"))
	t.Setenv("FAKE_LOG", log)
	os.WriteFile(filepath.Join(d, "podman"), []byte(fakePodman), 0o700)
	os.Mkdir(filepath.Join(d, "secrets"), 0o700)
	for k, v := range secrets {
		os.WriteFile(filepath.Join(d, "secrets", k), []byte(v+"\n"), 0o600)
	}
	return log
}

func serve(t *testing.T) *httptest.Server {
	t.Helper()
	g, err := newGateway()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.routes())
	t.Cleanup(srv.Close)
	return srv
}

func audit(t *testing.T) string {
	t.Helper()
	b, _ := os.ReadFile(pathOf("audit.jsonl"))
	return string(b)
}

func TestModelProxy(t *testing.T) {
	setup(t, map[string]string{"ANTHROPIC_API_KEY": "real-key", "CLAUDE_CODE_OAUTH_TOKEN": "real-oauth", "OPENAI_API_KEY": "real-openai"})
	var got *http.Request
	calls, more := 0, make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		if r.URL.Query().Get("stream") != "" {
			<-more
		}
		fmt.Fprint(w, "data: two\n\n")
	}))
	defer up.Close()
	t.Setenv("PODSBX_ANTHROPIC_URL", up.URL)
	t.Setenv("PODSBX_OPENAI_URL", up.URL)
	writeJSON("sandboxes.json", map[string]Sandbox{
		"c": {Name: "c", Agent: "claude", Token: "tok"}, "x": {Name: "x", Agent: "codex", Token: "tokx"},
		"o": {Name: "o", Agent: "opencode", Token: "toko"}, "s": {Name: "s", Agent: "shell", Token: "toks"},
	})
	srv := serve(t)

	do := func(method, p, hdr, val string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+p, strings.NewReader("{}"))
		req.Header.Set(hdr, val)
		req.Header.Set("anthropic-beta", "keep-me")
		req.Header.Set("Cookie", "a=b")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// The token goes in, the real key comes out, and other headers are kept.
	if c, b := do("POST", "/s/c/anthropic/v1/messages?beta=true", "Authorization", "Bearer tok"); c != 200 || !strings.Contains(b, "two") {
		t.Fatalf("messages: %d %s", c, b)
	}
	if h := got.Header; h.Get("X-Api-Key") != "real-key" || h.Get("Authorization") != "" || h.Get("Cookie") != "" || h.Get("Anthropic-Beta") != "keep-me" {
		t.Fatalf("upstream headers: %v", h)
	}
	if got.URL.String() != "/v1/messages?beta=true" || "http://"+got.Host != up.URL {
		t.Fatalf("upstream got %s on %s", got.URL, got.Host)
	}
	if c, _ := do("POST", "/s/x/openai/v1/responses", "Authorization", "Bearer tokx"); c != 200 || got.Header.Get("Authorization") != "Bearer real-openai" {
		t.Fatalf("openai: %d %v", c, got.Header)
	}

	// Refused before anything is sent upstream.
	calls = 0
	for _, x := range []struct {
		method, path, tok string
		want              int
	}{
		{"POST", "/s/c/anthropic/v1/messages", "bad", 401},
		{"POST", "/s/c/anthropic/v1/messages", "", 401},
		{"POST", "/s/c/anthropic/v1/messages", "tokx", 401}, // token of another sandbox
		{"POST", "/s/none/anthropic/v1/messages", "tok", 401},
		{"POST", "/s/c/anthropic/v1/files", "tok", 403},
		{"DELETE", "/s/c/anthropic/v1/messages", "tok", 403},
		{"POST", "/s/c/anthropic/v1/messages%2F..%2Ffiles", "tok", 403},
		{"POST", "/s/c/openai/v1/responses", "tok", 403}, // claude has no business there
		{"POST", "/s/s/anthropic/v1/messages", "toks", 403},
		{"POST", "/s/c/nope/v1/messages", "tok", 403},
	} {
		if c, b := do(x.method, x.path, "X-Api-Key", x.tok); c != x.want || strings.Contains(b, "real-") {
			t.Errorf("%s %s with %q: got %d, want %d (%s)", x.method, x.path, x.tok, c, x.want, b)
		}
	}
	if calls != 0 {
		t.Fatalf("%d refused calls reached upstream", calls)
	}

	// Without an API key, claude uses the subscription token. opencode may not.
	os.Remove(filepath.Join(os.Getenv("FAKE_SECRETS"), "ANTHROPIC_API_KEY"))
	if c, _ := do("POST", "/s/c/anthropic/v1/messages", "Authorization", "Bearer tok"); c != 200 || got.Header.Get("Authorization") != "Bearer real-oauth" || got.Header.Get("X-Api-Key") != "" {
		t.Fatalf("oauth: %d %v", c, got.Header)
	}
	if c, b := do("POST", "/s/o/anthropic/v1/messages", "X-Api-Key", "toko"); c != 502 || !strings.Contains(b, "podsbx secret set ANTHROPIC_API_KEY") || strings.Contains(b, "OAUTH") {
		t.Fatalf("opencode with subscription token: %d %s", c, b)
	}

	// A streamed answer arrives in pieces: "two" is sent only after "one" was read.
	req, _ := http.NewRequest("POST", srv.URL+"/s/c/anthropic/v1/messages?stream=1", nil)
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	first := make(chan string, 1)
	br := bufio.NewReader(resp.Body)
	go func() { l, _ := br.ReadString('\n'); first <- l }()
	select {
	case l := <-first:
		if l != "data: one\n" {
			t.Fatalf("first event: %q", l)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the stream is buffered")
	}
	close(more)

	if a := audit(t); !strings.Contains(a, `"tool":"POST /v1/files","decision":"deny"`) || strings.Contains(a, "real-") {
		t.Fatalf("audit: %s", a)
	}
}

func TestConnect(t *testing.T) {
	setup(t, nil)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }() // echo, and close when the client half-closes
		}
	}()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	writeJSON("sandboxes.json", map[string]Sandbox{"c": {Name: "c", Agent: "claude", Token: "tok", Allow: []string{"127.0.0.1:" + port}}})
	if err := cmdNet([]string{"allow", "LOCALHOST:" + port, "*.example.com"}); err != nil {
		t.Fatal(err)
	}
	srv := serve(t)

	connect := func(target, user, pass string) (net.Conn, *bufio.Reader, *http.Response) {
		t.Helper()
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		r := &http.Request{Header: http.Header{}}
		r.SetBasicAuth(user, pass)
		fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", target, target, r.Header.Get("Authorization"))
		br := bufio.NewReader(c)
		resp, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"})
		if err != nil {
			t.Fatal(err)
		}
		return c, br, resp
	}

	for _, x := range []struct {
		target, user, pass string
		want               int
	}{
		{"127.0.0.1:" + port, "c", "bad", 407},
		{"127.0.0.1:" + port, "", "", 407},
		{"github.com:443", "c", "tok", 403},
		{"www.example.com:22", "c", "tok", 403}, // the rule is for 443
		{"localhost:" + port, "c", "tok", 502},  // allowed name, but it leads to the host itself
		{"127.0.0.1:" + port, "c", "tok", 200},  // allowed by IP, for this sandbox
		{"169.254.169.254:80", "c", "tok", 403},
	} {
		if _, _, resp := connect(x.target, x.user, x.pass); resp.StatusCode != x.want {
			t.Errorf("CONNECT %s as %q: got %d, want %d", x.target, x.user, resp.StatusCode, x.want)
		}
	}

	c, br, _ := connect("127.0.0.1:"+port, "c", "tok")
	big := strings.Repeat("x", 1<<20)
	go func() { io.WriteString(c, big); c.(*net.TCPConn).CloseWrite() }()
	if b, _ := io.ReadAll(br); string(b) != big {
		t.Fatalf("tunnel returned %d of %d bytes", len(b), len(big))
	}

	resp, err := http.DefaultTransport.(*http.Transport).Clone().RoundTrip(func() *http.Request {
		r, _ := http.NewRequest("GET", srv.URL, nil)
		r.URL.Opaque = "http://example.com/" // absolute form, as a plain http proxy request
		return r
	}())
	if err != nil || resp.StatusCode != 403 {
		t.Fatalf("plain http: %v %v", resp, err)
	}
	if a := audit(t); !strings.Contains(a, `"tool":"github.com:443","decision":"deny"`) {
		t.Fatalf("audit: %s", a)
	}
}

func TestHostRules(t *testing.T) {
	rules := []string{"github.com", "*.example.com", "git.lan:3000", "10.0.0.5:22", "[fd00::1]:443"}
	for _, x := range []struct {
		host, port string
		ok, byIP   bool
	}{
		{"github.com", "443", true, false},
		{"github.com", "22", false, false},
		{"evil-github.com", "443", false, false},
		{"github.com.evil.net", "443", false, false},
		{"a.b.example.com", "443", true, false},
		{"example.com", "443", false, false},
		{"evilexample.com", "443", false, false},
		{"git.lan", "3000", true, false},
		{"10.0.0.5", "22", true, true},
		{"10.0.0.5", "443", false, false},
		{"fd00::1", "443", true, true},
	} {
		if ok, byIP := allowedHost(rules, x.host, x.port); ok != x.ok || byIP != x.byIP {
			t.Errorf("%s:%s: got %v %v", x.host, x.port, ok, byIP)
		}
	}
	if ok, byIP := allowedHost([]string{"*"}, "10.0.0.5", "443"); !ok || byIP {
		t.Error("* must match an IP, but not make a private address acceptable")
	}
	for _, r := range []string{"https://github.com", "a b", "", "x:0", "x:99999", "x:ssh", "[", "u@h"} {
		if _, err := parseRules([]string{r}); err == nil {
			t.Errorf("rule %q was accepted", r)
		}
	}
	for ip, want := range map[string]bool{
		"1.1.1.1": true, "2606:4700:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "192.168.30.5": false, "172.16.0.1": false, "169.254.169.254": false,
		"100.100.1.1": false, "0.0.0.0": false, "255.255.255.255": false, "224.0.0.1": false,
		"::1": false, "::ffff:127.0.0.1": false, "fd7a:115c:a1e0::1": false, "fe80::1": false, "64:ff9b::7f00:1": false,
	} {
		if public(netip.MustParseAddr(ip)) != want {
			t.Errorf("public(%s) != %v", ip, want)
		}
	}
}

// The sandbox must get no network except the relay, and never a stored key.
func TestRunArgs(t *testing.T) {
	log := setup(t, map[string]string{"ANTHROPIC_API_KEY": "real-key", "OPENAI_API_KEY": "real-openai", "MINE": "x"})
	l, err := listenSock()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	defer func() { gwLock.Close() }()
	if fi, _ := os.Stat(sockPath()); fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode %v", fi.Mode())
	}
	if _, err := listenSock(); err == nil {
		t.Fatal("a second gateway started")
	}
	writeJSON("mcp.json", map[string]Server{"m": {URL: "http://x"}})

	ws := t.TempDir()
	for _, an := range []string{"claude", "codex", "opencode", "shell"} {
		os.Remove(log)
		if err := cmdRun([]string{"-d", "-name", "n-" + an, "-w", ws, "-allow-host", "GitHub.com", "-secret", "MINE", an}); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(log)
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(lines) != 2 {
			t.Fatalf("%s: want relay and agent, got %q", an, lines)
		}
		relay, agent := lines[0], lines[1]
		if !strings.Contains(relay, "--network none") || !strings.Contains(relay, sockDir()+":/run/podsbx") {
			t.Errorf("%s relay: %s", an, relay)
		}
		if !strings.Contains(agent, "--network container:n-"+an+"-relay") || !strings.Contains(agent, "--http-proxy=false") || strings.Contains(agent, sockDir()) {
			t.Errorf("%s agent: %s", an, agent)
		}
		if strings.Contains(string(b), "real-") || strings.Contains(agent, "_API_KEY,type=env") || !strings.Contains(agent, "--secret MINE,type=env") {
			t.Errorf("%s secrets: %s", an, agent)
		}
	}
	sbs, _ := loadSandboxes()
	if sb := sbs["n-claude"]; len(sb.Allow) != 1 || sb.Allow[0] != "github.com" {
		t.Errorf("allow: %v", sb.Allow)
	}

	// A failed start leaves no record, so its token is dead.
	if err := cmdRun([]string{"-d", "-name", "bad", "-w", ws, "shell", "FAILNOW"}); err == nil {
		t.Error("failed run reported success")
	}
	if sbs, _ = loadSandboxes(); sbs["bad"].Token != "" {
		t.Error("failed run left a record")
	}

}

func TestWorkspace(t *testing.T) {
	setup(t, nil)
	d := t.TempDir()
	for _, p := range []string{"home/me/proj/.git", "home/me/.ssh", "home/me/.config/x", "srv/state/run", "srv/app"} {
		os.MkdirAll(filepath.Join(d, p), 0o700)
	}
	os.Symlink(filepath.Join(d, "home/me/.ssh"), filepath.Join(d, "srv/link"))
	t.Setenv("HOME", filepath.Join(d, "home/me"))
	t.Setenv("PODSBX_HOME", filepath.Join(d, "srv/state"))
	for p, ok := range map[string]bool{
		".": false, "home": false, "home/me": false, "home/me/.ssh": false, "home/me/.config/x": false,
		"srv/link": false, "srv": false, "srv/state": false,
		"home/me/proj": true, "home/me/proj/.git": true, "srv/app": true,
	} {
		if _, err := workspace(filepath.Join(d, p)); (err == nil) != ok {
			t.Errorf("workspace %s: %v", p, err)
		}
	}
}

func TestHomeVolume(t *testing.T) {
	a := homeVolume("claude", "/p/a")
	if a != homeVolume("claude", "/p/a") || a == homeVolume("claude", "/p/b") || a == homeVolume("codex", "/p/a") {
		t.Fatal("a home volume must belong to one agent and one project")
	}
}

func TestSecretSet(t *testing.T) {
	setup(t, nil)
	old := os.Stdin
	defer func() { os.Stdin = old }()
	for _, v := range []string{"one", "two"} { // a new secret, then a new value for it
		f := filepath.Join(t.TempDir(), "in")
		os.WriteFile(f, []byte(v+"\n"), 0o600)
		os.Stdin, _ = os.Open(f)
		if err := cmdSecret([]string{"set", "K"}); err != nil {
			t.Fatalf("set %s: %v", v, err)
		}
		if got, err := expand("${secret:K}"); got != v {
			t.Fatalf("got %q, want %q (%v)", got, v, err)
		}
	}
}

func TestNetCommand(t *testing.T) {
	setup(t, nil)
	for _, a := range [][]string{{"allow", "b.com", "A.com"}, {"allow", "a.com"}, {"rm", "b.com"}} {
		if err := cmdNet(a); err != nil {
			t.Fatal(err)
		}
	}
	l, _ := loadAllow()
	if b, _ := json.Marshal(l); string(b) != `["a.com"]` {
		t.Fatalf("rules: %s", b)
	}
}
