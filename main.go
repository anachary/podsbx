package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

const version = "0.2.0"

const usage = `podsbx - agent sandboxes on podman microVMs

  podsbx build [-t image]
  podsbx run [-name N] [-image I] [-cpus 4] [-mem 4096] [-w dir] [-d] [-keep]
          [-mcp a,b | -no-mcp] [-allow-host H,H] [-secret NAME] <claude|codex|opencode|shell> [-- args]
  podsbx ls | attach N | start N | exec N [cmd] | stop N | rm N...
  podsbx mcp add [-url U] [-header K=V] [-image I] [-env K=V] [-allow g] [-deny g] NAME [-- cmd...]
  podsbx mcp ls | rm NAME | tools NAME
  podsbx secret set NAME | ls | rm NAME
  podsbx net allow HOST[:PORT]... | rm HOST[:PORT]... | ls
  podsbx gateway

  A sandbox has no network. The gateway is its only way out:
    model API  the gateway adds the key. Store one of these on the host:
               ANTHROPIC_API_KEY, CLAUDE_CODE_OAUTH_TOKEN (from: claude setup-token), OPENAI_API_KEY
    MCP tools  -allow and -deny of 'podsbx mcp add'
    the rest   https only, blocked until 'podsbx net allow' or -allow-host permits the host
  Every request is logged in ~/.podsbx/audit.jsonl, blocked ones too.
  -secret gives the raw value to the agent.
  A sandbox is removed when its agent exits. The project and the agent's home stay.
  -keep leaves it for 'podsbx start'. -d keeps it too.

  env: PODSBX_RUNTIME (krun) PODSBX_HOME (~/.podsbx) PODSBX_PODMAN (podman)
       PODSBX_ANTHROPIC_URL PODSBX_OPENAI_URL (model API base URLs)
  values in -header/-env may use ${secret:NAME} or ${env:NAME}`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	a := os.Args[2:]
	var err error
	switch os.Args[1] {
	case "run":
		err = cmdRun(a)
	case "ls", "ps":
		err = cmdLs()
	case "attach":
		err = one(a, func(n string) error { defer finish(n); return podman("attach", n) })
	case "start":
		err = one(a, func(n string) error {
			if err := ensureGateway(); err != nil {
				return err
			}
			defer finish(n)
			return podman("start", "-ai", n) // podman starts the relay first
		})
	case "exec":
		err = cmdExec(a)
	case "stop":
		err = cmdStop(a)
	case "rm":
		err = cmdRm(a)
	case "mcp":
		err = cmdMCP(a)
	case "secret":
		err = cmdSecret(a)
	case "net":
		err = cmdNet(a)
	case "gateway":
		err = cmdGateway(a)
	case "build":
		err = cmdBuild(a)
	case "version":
		fmt.Println(version)
	case "help", "-h", "--help":
		fmt.Println(usage)
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			os.Exit(ee.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "podsbx:", err)
		os.Exit(1)
	}
}

type multi []string

func (m *multi) String() string { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error {
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			*m = append(*m, p)
		}
	}
	return nil
}

type kvs map[string]string

func (k kvs) String() string { return "" }
func (k kvs) Set(v string) error {
	key, val, ok := strings.Cut(v, "=")
	if !ok || key == "" {
		return fmt.Errorf("want K=V, got %q", v)
	}
	k[key] = val
	return nil
}

func one(a []string, fn func(string) error) error {
	if len(a) != 1 {
		return errors.New("need exactly one sandbox name")
	}
	return fn(a[0])
}

func rest(fs *flag.FlagSet) []string {
	r := fs.Args()[1:]
	if len(r) > 0 && r[0] == "--" {
		r = r[1:]
	}
	return r
}

func cmdBuild(a []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	tag := fs.String("t", defaultImage, "image tag")
	if err := fs.Parse(a); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "podsbx-build")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), containerfile, 0o644); err != nil {
		return err
	}
	return podman("build", "-t", *tag, dir)
}

func cmdRun(a []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	name := fs.String("name", "", "sandbox name")
	image := fs.String("image", defaultImage, "agent image")
	cpus := fs.Int("cpus", 4, "vCPUs")
	mem := fs.Int("mem", 4096, "memory MiB")
	ws := fs.String("w", ".", "workspace dir")
	detach := fs.Bool("d", false, "detach")
	keep := fs.Bool("keep", false, "keep the sandbox when the agent exits")
	noMCP := fs.Bool("no-mcp", false, "no MCP")
	var mcps, secrets, hosts multi
	fs.Var(&mcps, "mcp", "MCP servers (default: all registered)")
	fs.Var(&secrets, "secret", "podman secrets to expose as env; the agent can read them")
	fs.Var(&hosts, "allow-host", "HOST or HOST:PORT this sandbox may reach, besides 'podsbx net ls'")
	if err := fs.Parse(a); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return errors.New("usage: podsbx run [flags] <claude|codex|opencode|shell> [-- args]")
	}
	an := fs.Arg(0)
	ag, ok := agents[an]
	if !ok {
		return fmt.Errorf("unknown agent %q", an)
	}
	wsAbs, err := workspace(*ws)
	if err != nil {
		return err
	}
	allow, err := parseRules(hosts)
	if err != nil {
		return err
	}
	if *name == "" {
		*name = "podsbx-" + an + "-" + token()[:6]
	}
	servers, err := loadServers()
	if err != nil {
		return err
	}
	var sel []string
	switch {
	case *noMCP:
	case len(mcps) > 0:
		for _, m := range mcps {
			if _, ok := servers[m]; !ok {
				return fmt.Errorf("mcp server %q not registered", m)
			}
		}
		sel = mcps
	default:
		for k := range servers {
			sel = append(sel, k)
		}
		sort.Strings(sel)
	}

	sb := Sandbox{Name: *name, Agent: an, Token: token(), MCP: sel, Allow: allow, Workspace: wsAbs, Created: time.Now().UTC(), Keep: *keep || *detach}
	for _, n := range []string{sb.Name, relayOf(sb.Name)} {
		if exists("container", n) { // a failed run removes these names, so they must be ours
			return fmt.Errorf("container %q exists", n)
		}
	}
	prune()
	if rt := ociRuntime(); rt != "krun" {
		fmt.Fprintf(os.Stderr, "podsbx: warning: %s is not a VM: the agent shares the host kernel, and on WSL2 it can reach Windows past the gateway (vsock)\n", rt)
	}
	if err := ensureGateway(); err != nil {
		return err
	}
	l := link{base: "http://" + gwAddr + "/s/" + sb.Name, tok: sb.Token, key: map[string]string{}}
	if len(sel) > 0 {
		l.mcp = l.base + "/mcp"
	}
	for _, p := range ag.providers {
		c, err := providers[p].cred(an)
		if err != nil {
			fmt.Fprintf(os.Stderr, "podsbx: %s: %v; then make a new sandbox\n", p, err)
			continue
		}
		l.key[p] = c.secret
	}

	pa := append([]string{"run", "-d", "-it", "--name", sb.Name, "--hostname", sb.Name,
		"--label", "podsbx=1", "--label", "podsbx.agent=" + an,
		"--network", "container:" + relayOf(sb.Name), "--http-proxy=false",
		"--userns=keep-id", "-v", wsAbs + ":/workspace:z", "-w", "/workspace",
		"-v", homeVolume(an, wsAbs) + ":/home/agent:U", "-e", "HOME=/home/agent"}, runtimeArgs()...)
	if ociRuntime() == "krun" {
		pa = append(pa, "--annotation", "krun.cpus="+strconv.Itoa(*cpus), "--annotation", "krun.ram_mib="+strconv.Itoa(*mem))
	} else {
		pa = append(pa, "--cpus", strconv.Itoa(*cpus), "--memory", strconv.Itoa(*mem)+"m")
	}
	env := proxyEnv(sb.Name, sb.Token)
	env["PODSBX_TOKEN"] = sb.Token
	if l.mcp != "" {
		env["PODSBX_MCP_URL"] = l.mcp
	}
	if ag.env != nil {
		maps.Copy(env, ag.env(l))
	}
	for k, v := range env {
		pa = append(pa, "-e", k+"="+v)
	}
	for _, s := range secrets {
		if !secretExists(s) {
			return fmt.Errorf("podman secret %q not found (podsbx secret set %s)", s, s)
		}
		pa = append(pa, "--secret", s+",type=env,target="+s)
	}
	pa = append(pa, *image)
	pa = append(pa, ag.cmd(l)...)
	pa = append(pa, rest(fs)...)

	if err := updateSandboxes(func(m map[string]Sandbox) error {
		if _, dup := m[sb.Name]; dup {
			return fmt.Errorf("sandbox %q exists", sb.Name)
		}
		m[sb.Name] = sb
		return nil
	}); err != nil {
		return err
	}
	err = startRelay(sb.Name)
	if err == nil {
		c := exec.Command(podmanBin(), pa...)
		c.Stdin, c.Stderr = os.Stdin, os.Stderr
		err = c.Run()
	}
	if err != nil {
		removeSandboxes([]string{sb.Name})
		return err
	}
	if *detach {
		fmt.Println(sb.Name)
		return nil
	}
	fmt.Fprintf(os.Stderr, "podsbx: %s (detach: ctrl-p ctrl-q, reattach: podsbx attach %s)\n", sb.Name, sb.Name)
	defer finish(sb.Name)
	return podman("attach", sb.Name)
}

// finish cleans up after an agent exits. If the user only detached, the agent still runs.
func finish(name string) {
	sbs, err := loadSandboxes()
	sb, ok := sbs[name]
	if err != nil || !ok || !exited(name) {
		return
	}
	if sb.Keep {
		podmanOut("stop", "--ignore", relayOf(name))
		return
	}
	removeSandboxes([]string{name})
}

func exited(name string) bool {
	st, err := podmanOut("container", "inspect", "--format", "{{.State.Status}}", name)
	return err == nil && slices.Contains([]string{"exited", "stopped", "dead"}, strings.TrimSpace(st))
}

// prune removes what finish could not, for example after a closed window or a shutdown.
// It leaves alone what runs, and what another podsbx may be starting right now.
func prune() {
	sbs, err := loadSandboxes()
	if err != nil {
		return
	}
	var old []string
	for n, sb := range sbs {
		gone := time.Since(sb.Created) > 10*time.Minute && !exists("container", n)
		if !sb.Keep && (gone || exited(n)) {
			old = append(old, n)
		}
	}
	if len(old) > 0 && removeSandboxes(old) == nil {
		fmt.Fprintf(os.Stderr, "podsbx: removed %d finished sandbox(es)\n", len(old))
	}
}

func cmdLs() error {
	out, err := podmanOut("ps", "-a", "--filter", "label=podsbx=1", "--format", "{{.Names}}\t{{.Status}}")
	if err != nil {
		return err
	}
	sbs, _ := loadSandboxes()
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tAGENT\tSTATUS\tMCP\tWORKSPACE")
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		n, st, _ := strings.Cut(l, "\t")
		if n == "" {
			continue
		}
		sb := sbs[n]
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", n, sb.Agent, st, strings.Join(sb.MCP, ","), sb.Workspace)
	}
	return tw.Flush()
}

func cmdExec(a []string) error {
	if len(a) < 1 {
		return errors.New("usage: podsbx exec NAME [cmd...]")
	}
	cmd := a[1:]
	if len(cmd) == 0 {
		cmd = []string{"bash"}
	}
	return podman(append([]string{"exec", "-it", a[0]}, cmd...)...)
}

func cmdStop(a []string) error {
	err := podman(append([]string{"stop"}, a...)...)
	sbs, _ := loadSandboxes()
	for _, n := range a {
		if _, ok := sbs[n]; ok {
			podmanOut("stop", "--ignore", relayOf(n))
		}
	}
	return err
}

func cmdRm(a []string) error {
	if len(a) == 0 {
		return errors.New("usage: podsbx rm NAME...")
	}
	err := podman(append([]string{"rm", "-f"}, a...)...)
	if e := removeSandboxes(a); e != nil {
		return e
	}
	return err
}

// removeSandboxes deletes the containers and records of these sandboxes, so their tokens
// stop working. Names without a record are left alone.
func removeSandboxes(names []string) error {
	return updateSandboxes(func(m map[string]Sandbox) error {
		for _, n := range names {
			if _, ok := m[n]; ok {
				// Two calls: podman removes in parallel, and refuses the relay while the agent depends on it.
				podmanOut("rm", "-f", "--ignore", n)
				podmanOut("rm", "-f", "--ignore", "-t", "0", relayOf(n))
				delete(m, n)
			}
		}
		return nil
	})
}

// homeVolume names the agent's home volume. Each project has its own, because an agent can
// leave a hook in its home that runs in the next sandbox.
func homeVolume(agent, workspace string) string {
	return fmt.Sprintf("podsbx-home-%s-%x", agent, sha256.Sum256([]byte(workspace)))[:len("podsbx-home-")+len(agent)+1+12]
}

// workspace returns the absolute path of d. It refuses folders that hold secrets: one that
// contains the home folder or podsbx's own state, and hidden folders of the home, such as ~/.ssh.
func workspace(d string) (string, error) {
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	p := []string{d, h, home()}
	for i := range p {
		if p[i], err = filepath.Abs(p[i]); err != nil {
			return "", err
		}
		if p[i], err = filepath.EvalSymlinks(p[i]); err != nil {
			return "", err
		}
	}
	ws := p[0]
	for _, secret := range p[1:] {
		if rel, err := filepath.Rel(ws, secret); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			return "", fmt.Errorf("the agent could read your secrets, because %s contains %s; use -w PROJECT", ws, secret)
		}
	}
	if rel, err := filepath.Rel(p[1], ws); err == nil && rel[0] == '.' && !strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("the agent could read your secrets, because %s is in a hidden folder of your home; use -w PROJECT", ws)
	}
	return ws, nil
}

func cmdNet(a []string) error {
	if len(a) == 1 && a[0] == "ls" {
		l, err := loadAllow()
		for _, r := range l {
			fmt.Println(r)
		}
		return err
	}
	if len(a) < 2 || (a[0] != "allow" && a[0] != "rm") {
		return errors.New("usage: podsbx net allow HOST[:PORT]... | rm HOST[:PORT]... | ls")
	}
	rules, err := parseRules(a[1:])
	if err != nil {
		return err
	}
	return updateAllow(func(l []string) []string {
		l = slices.DeleteFunc(l, func(r string) bool { return slices.Contains(rules, r) })
		if a[0] == "allow" {
			l = append(l, rules...)
		}
		slices.Sort(l)
		return slices.Compact(l)
	})
}

func cmdMCP(a []string) error {
	if len(a) == 0 {
		return errors.New("usage: podsbx mcp add|ls|rm|tools")
	}
	switch a[0] {
	case "add":
		return mcpAdd(a[1:])
	case "ls":
		servers, err := loadServers()
		if err != nil {
			return err
		}
		names := make([]string, 0, len(servers))
		for n := range servers {
			names = append(names, n)
		}
		sort.Strings(names)
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tTYPE\tTARGET\tALLOW\tDENY")
		for _, n := range names {
			s := servers[n]
			typ, tgt := "stdio", strings.Join(s.Command, " ")
			if s.URL != "" {
				typ, tgt = "http", s.URL
			} else if s.Image != "" {
				typ, tgt = "image", strings.TrimSpace(s.Image+" "+tgt)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", n, typ, tgt, strings.Join(s.Allow, ","), strings.Join(s.Deny, ","))
		}
		return tw.Flush()
	case "rm":
		return one(a[1:], func(n string) error {
			return updateServers(func(m map[string]Server) error {
				if _, ok := m[n]; !ok {
					return fmt.Errorf("no mcp server %q", n)
				}
				delete(m, n)
				return nil
			})
		})
	case "tools":
		return one(a[1:], func(n string) error {
			servers, err := loadServers()
			if err != nil {
				return err
			}
			s, ok := servers[n]
			if !ok {
				return fmt.Errorf("no mcp server %q", n)
			}
			ctx := context.Background()
			up, err := connect(ctx, s)
			if err != nil {
				return err
			}
			defer up.close()
			tools, err := listTools(ctx, up)
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "TOOL\tPOLICY\tDESCRIPTION")
			for _, t := range tools {
				tn, _ := t["name"].(string)
				d, _ := t["description"].(string)
				d, _, _ = strings.Cut(d, "\n")
				if len(d) > 70 {
					d = d[:67] + "..."
				}
				pol := "allow"
				if !permitted(s, tn) {
					pol = "deny"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\n", tn, pol, d)
			}
			return tw.Flush()
		})
	}
	return fmt.Errorf("unknown mcp command %q", a[0])
}

func mcpAdd(a []string) error {
	fs := flag.NewFlagSet("mcp add", flag.ContinueOnError)
	url := fs.String("url", "", "streamable HTTP endpoint")
	image := fs.String("image", "", "run stdio server in this image (own krun microVM)")
	hdr, env := kvs{}, kvs{}
	var allow, deny multi
	fs.Var(hdr, "header", "HTTP header K=V")
	fs.Var(env, "env", "env K=V")
	fs.Var(&allow, "allow", "tool globs to allow")
	fs.Var(&deny, "deny", "tool globs to deny")
	if err := fs.Parse(a); err != nil {
		return err
	}
	name := fs.Arg(0)
	if name == "" || strings.Contains(name, "__") || strings.ContainsAny(name, "/ \t") {
		return errors.New("usage: podsbx mcp add [flags] NAME [-- cmd...] (NAME: no '/', spaces or '__')")
	}
	var r []string
	if fs.NArg() > 1 {
		r = rest(fs)
	}
	s := Server{URL: *url, Image: *image, Allow: allow, Deny: deny}
	if len(hdr) > 0 {
		s.Headers = hdr
	}
	if len(env) > 0 {
		s.Env = env
	}
	switch {
	case s.URL != "" && s.Image != "":
		return errors.New("use -url or -image, not both")
	case s.URL != "":
		if len(r) > 0 {
			return errors.New("-url takes no command")
		}
	case s.Image != "":
		s.Command = r
	default:
		if len(r) == 0 {
			return errors.New("need -url, -image, or a command after --")
		}
		s.Command = r
	}
	return updateServers(func(m map[string]Server) error { m[name] = s; return nil })
}

func cmdSecret(a []string) error {
	if len(a) == 0 {
		return errors.New("usage: podsbx secret set|ls|rm")
	}
	switch a[0] {
	case "ls":
		return podman("secret", "ls")
	case "rm":
		return one(a[1:], func(n string) error { return podman("secret", "rm", n) })
	case "set":
		return one(a[1:], func(n string) error {
			var val []byte
			if fi, _ := os.Stdin.Stat(); fi.Mode()&os.ModeCharDevice != 0 {
				fmt.Fprintf(os.Stderr, "%s: ", n)
				stty("-echo")
				defer stty("echo")
				sig := make(chan os.Signal, 1)
				signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
				go func() {
					if _, ok := <-sig; ok {
						stty("echo")
						fmt.Fprintln(os.Stderr)
						os.Exit(130)
					}
				}()
				defer func() { signal.Stop(sig); close(sig) }()
				line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
				fmt.Fprintln(os.Stderr)
				val = []byte(strings.TrimRight(line, "\r\n"))
			} else {
				b, err := io.ReadAll(os.Stdin)
				if err != nil {
					return err
				}
				val = []byte(strings.TrimRight(string(b), "\r\n"))
			}
			if len(val) == 0 {
				return errors.New("empty secret")
			}
			args := []string{"secret", "create", n, "-"}
			if secretExists(n) { // podman 4 refuses --replace for a new secret
				args = []string{"secret", "create", "--replace", n, "-"}
			}
			c := exec.Command(podmanBin(), args...)
			c.Stdin = strings.NewReader(string(val))
			c.Stdout, c.Stderr = io.Discard, os.Stderr
			return c.Run()
		})
	}
	return fmt.Errorf("unknown secret command %q", a[0])
}

func stty(arg string) {
	c := exec.Command("stty", arg)
	c.Stdin = os.Stdin
	c.Run()
}
