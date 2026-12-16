package main

// The way out of a sandbox.
//
//	agent VM ──> relay container ──unix socket──> gateway (host)
//
// The agent joins the relay's network namespace, which has loopback and nothing else.
// So every request ends here, and the gateway decides:
//
//	/s/NAME/mcp             MCP tools (gateway.go)
//	/s/NAME/PROVIDER/...    model API; the gateway adds the real key
//	CONNECT host:port       all other hosts, if an allow rule matches

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ---- relay ----

func relayOf(name string) string { return name + "-relay" }

// startRelay runs a container that has no network and no secrets. It only forwards
// gwAddr to the gateway socket, because a VM cannot open a host unix socket itself.
func startRelay(name string) error {
	_, port, _ := net.SplitHostPort(gwAddr)
	_, err := podmanOut("run", "-d", "--pull", "never", "--name", relayOf(name), "--label", "podsbx.relay="+name,
		"--network", "none", "--read-only", "--cap-drop", "all",
		"--security-opt", "no-new-privileges", "--security-opt", "label=disable",
		"-v", sockDir()+":/run/podsbx", defaultImage,
		"socat", "-t", "60", "TCP-LISTEN:"+port+",bind=127.0.0.1,reuseaddr,fork", "UNIX-CONNECT:/run/podsbx/gateway.sock")
	if err != nil {
		return fmt.Errorf("cannot start the relay; run 'podsbx build' if its image is missing or old: %w", err)
	}
	return nil
}

// proxyEnv makes ordinary tools use the gateway for https.
func proxyEnv(name, tok string) map[string]string {
	p := "http://" + name + ":" + tok + "@" + gwAddr
	no := "127.0.0.1,localhost,::1"
	return map[string]string{
		"HTTPS_PROXY": p, "https_proxy": p, "HTTP_PROXY": p, "http_proxy": p,
		"NO_PROXY": no, "no_proxy": no, "NODE_USE_ENV_PROXY": "1",
	}
}

// ---- model APIs ----

// cred is a podman secret and the header that carries it upstream.
type cred struct {
	secret, header, prefix string
	agent                  string // if set, only this agent may use it
}

type provider struct {
	env, url string // env overrides url
	creds    []cred // the first secret that exists is used
	allow    []string
}

var providers = map[string]provider{
	"anthropic": {
		env: "PODSBX_ANTHROPIC_URL", url: "https://api.anthropic.com",
		creds: []cred{
			{secret: "ANTHROPIC_API_KEY", header: "X-Api-Key"},
			{secret: "CLAUDE_CODE_OAUTH_TOKEN", header: "Authorization", prefix: "Bearer ", agent: "claude"},
		},
		allow: []string{"POST /v1/messages", "POST /v1/messages/count_tokens", "GET /v1/models", "GET /v1/models/*"},
	},
	"openai": {
		env: "PODSBX_OPENAI_URL", url: "https://api.openai.com",
		creds: []cred{{secret: "OPENAI_API_KEY", header: "Authorization", prefix: "Bearer "}},
		allow: []string{"POST /v1/responses", "POST /v1/responses/compact", "POST /v1/chat/completions", "GET /v1/models", "GET /v1/models/*"},
	},
}

// cred returns the credential that agent uses. If none is stored, the error names the choices.
func (p provider) cred(agent string) (cred, error) {
	var names []string
	for _, c := range p.creds {
		if c.agent != "" && c.agent != agent {
			continue
		}
		if secretExists(c.secret) {
			return c, nil
		}
		names = append(names, c.secret)
	}
	return cred{}, errors.New("no key is stored; on the host, run: podsbx secret set " + strings.Join(names, " (or ") + strings.Repeat(")", len(names)-1))
}

func (g *gateway) serveModel(w http.ResponseWriter, r *http.Request) {
	tok := r.Header.Get("X-Api-Key")
	if tok == "" {
		tok = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	sb, ok := sandboxFor(r.PathValue("name"), tok)
	if !ok {
		http.Error(w, "podsbx: unauthorized", http.StatusUnauthorized)
		return
	}
	prov, rest := r.PathValue("provider"), "/"+r.PathValue("path")
	start := time.Now()
	e := auditEntry{TS: start.UTC(), Sandbox: sb.Name, Server: prov, Tool: r.Method + " " + rest, Decision: "deny"}
	defer func() { e.MS = time.Since(start).Milliseconds(); g.audit(e) }()

	p, known := providers[prov]
	if !known || !slices.Contains(agents[sb.Agent].providers, prov) || !matchAny(p.allow, r.Method+" "+rest) {
		http.Error(w, "podsbx: "+e.Tool+" on "+prov+" is not allowed", http.StatusForbidden)
		return
	}
	fail := func(err error) {
		e.Error = err.Error()
		http.Error(w, "podsbx: "+err.Error(), http.StatusBadGateway)
	}
	c, err := p.cred(sb.Agent)
	if err != nil {
		fail(err)
		return
	}
	key, err := expand("${secret:" + c.secret + "}")
	if err != nil {
		fail(err)
		return
	}
	up, err := url.Parse(envOr(p.env, p.url))
	if err != nil {
		fail(err)
		return
	}
	e.Decision = "allow"
	(&httputil.ReverseProxy{
		FlushInterval: -1, // agents stall if a streamed answer is buffered
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.Host = ""
			pr.Out.URL.Scheme, pr.Out.URL.Host = up.Scheme, up.Host
			// Send exactly the path that was checked.
			pr.Out.URL.Path, pr.Out.URL.RawPath = strings.TrimSuffix(up.Path, "/")+rest, ""
			for _, h := range []string{"Authorization", "X-Api-Key", "Cookie"} {
				pr.Out.Header.Del(h)
			}
			pr.Out.Header.Set(c.header, c.prefix+key)
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode >= 400 {
				e.Error = resp.Status
			}
			return nil
		},
		ErrorHandler: func(_ http.ResponseWriter, _ *http.Request, err error) { fail(err) },
	}).ServeHTTP(w, r)
}

// ---- all other hosts ----

func (g *gateway) serveConnect(w http.ResponseWriter, r *http.Request) {
	// Same syntax as Authorization, so let net/http parse it.
	name, tok, _ := (&http.Request{Header: http.Header{"Authorization": r.Header.Values("Proxy-Authorization")}}).BasicAuth()
	sb, ok := sandboxFor(name, tok)
	if !ok {
		w.Header().Set("Proxy-Authenticate", `Basic realm="podsbx"`)
		http.Error(w, "podsbx: unauthorized", http.StatusProxyAuthRequired)
		return
	}
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		http.Error(w, "podsbx: "+err.Error(), http.StatusBadRequest)
		return
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	start := time.Now()
	e := auditEntry{TS: start.UTC(), Sandbox: sb.Name, Server: "net", Tool: net.JoinHostPort(host, port), Decision: "deny"}
	done := func() { e.MS = time.Since(start).Milliseconds(); g.audit(e) }

	rules, err := loadAllow()
	if err != nil {
		e.Error = err.Error()
	}
	ok, byIP := allowedHost(append(rules, sb.Allow...), host, port)
	if !ok {
		done()
		http.Error(w, "podsbx: "+e.Tool+" is blocked; on the host, run: podsbx net allow "+e.Tool, http.StatusForbidden)
		return
	}
	e.Decision = "allow"
	up, err := dialOut(r.Context(), host, port, byIP)
	if err != nil {
		e.Error = err.Error()
		done()
		http.Error(w, "podsbx: "+err.Error(), http.StatusBadGateway)
		return
	}
	done()
	defer up.Close()
	down, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer down.Close()
	io.WriteString(down, "HTTP/1.1 200 Connection Established\r\n\r\n")
	half := make(chan struct{}, 2)
	pipe := func(dst net.Conn, src io.Reader) {
		io.Copy(dst, src)
		if c, ok := dst.(interface{ CloseWrite() error }); ok {
			c.CloseWrite()
		}
		half <- struct{}{}
	}
	go pipe(up, buf)
	go pipe(down, up)
	<-half
	<-half
}

func splitRule(r string) (host, port string) {
	if h, p, err := net.SplitHostPort(r); err == nil {
		return h, p
	}
	return strings.Trim(r, "[]"), "443"
}

// allowedHost reports whether a rule permits host:port. A rule is HOST or HOST:PORT, where
// HOST may be a glob and PORT is 443 if absent. byIP is true if a rule names that exact IP.
func allowedHost(rules []string, host, port string) (ok, byIP bool) {
	isIP := net.ParseIP(host) != nil
	for _, r := range rules {
		h, p := splitRule(r)
		if p != port {
			continue
		}
		if isIP && h == host {
			return true, true
		}
		if m, _ := path.Match(h, host); m {
			ok = true
		}
	}
	return ok, false
}

func parseRules(in []string) ([]string, error) {
	var out []string
	for _, r := range in {
		r = strings.ToLower(r)
		h, p := splitRule(r)
		n, perr := strconv.ParseUint(p, 10, 16)
		if _, err := path.Match(h, ""); err != nil || h == "" || strings.ContainsAny(r, "/@ \t") || perr != nil || n == 0 {
			return nil, fmt.Errorf("bad rule %q: want HOST or HOST:PORT, for example github.com or '*.example.com'", r)
		}
		out = append(out, r)
	}
	return out, nil
}

// Ranges that netip counts as global unicast but that can lead to the host or its networks.
// 100.64.0.0/10 is also what Tailscale uses.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("2002::/16"),
}

func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() &&
		!slices.ContainsFunc(notPublic, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// dialOut connects from the host. A name must not lead to the host itself or to a private
// network, so the address is checked after DNS, right before the connect.
func dialOut(ctx context.Context, host, port string, private bool) (net.Conn, error) {
	d := net.Dialer{Timeout: 15 * time.Second}
	if !private {
		d.Control = func(_, addr string, _ syscall.RawConn) error {
			if ap, err := netip.ParseAddrPort(addr); err != nil || !public(ap.Addr()) {
				return errors.New(addr + " is not a public address; allow it by IP if you want this")
			}
			return nil
		}
	}
	return d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
}
