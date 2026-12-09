package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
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

const version = "0.1.0"

const usage = `podsbx - agent sandboxes on podman microVMs

  podsbx build [-t image]
  podsbx run [-name N] [-image I] [-cpus 4] [-mem 4096] [-w dir] [-d]
          [-mcp a,b | -no-mcp] [-secret NAME] <claude|codex|opencode|shell> [-- args]
  podsbx ls | attach N | start N | exec N [cmd] | stop N | rm N...
  podsbx mcp add [-url U] [-header K=V] [-image I] [-env K=V] [-allow g] [-deny g] NAME [-- cmd...]
  podsbx mcp ls | rm NAME | tools NAME
  podsbx secret set NAME | ls | rm NAME
  podsbx gateway [-listen addr]

  env: PODSBX_RUNTIME (krun) PODSBX_GW_LISTEN (0.0.0.0:7777) PODSBX_GW_HOST (host.containers.internal)
       PODSBX_HOME (~/.podsbx) PODSBX_PODMAN (podman)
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
		err = one(a, func(n string) error { return podman("attach", n) })
	case "start":
		err = one(a, func(n string) error { return podman("start", "-ai", n) })
	case "exec":
		err = cmdExec(a)
	case "stop":
		err = podman(append([]string{"stop"}, a...)...)
	case "rm":
		err = cmdRm(a)
	case "mcp":
		err = cmdMCP(a)
	case "secret":
		err = cmdSecret(a)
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
	noMCP := fs.Bool("no-mcp", false, "no MCP")
	var mcps, secrets multi
	fs.Var(&mcps, "mcp", "MCP servers (default: all registered)")
	fs.Var(&secrets, "secret", "podman secrets to expose as env")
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
	wsAbs, err := filepath.Abs(*ws)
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

	sb := Sandbox{Name: *name, Agent: an, Token: token(), MCP: sel, Workspace: wsAbs, Created: time.Now().UTC()}
	url := ""
	if len(sel) > 0 {
		if err := ensureGateway(); err != nil {
			return err
		}
		url = fmt.Sprintf("http://%s:%s/s/%s/mcp", gwHost(), gwPort(), sb.Name)
	}

	rt := ociRuntime()
	pa := []string{"run", "-d", "-it", "--name", sb.Name, "--hostname", sb.Name,
		"--label", "podsbx=1", "--label", "podsbx.agent=" + an, "--runtime", rt,
		"--userns=keep-id", "-v", wsAbs + ":/workspace:z", "-w", "/workspace",
		"-v", "podsbx-home-" + an + ":/home/agent:U", "-e", "HOME=/home/agent"}
	if rt == "krun" {
		pa = append(pa, "--annotation", "krun.cpus="+strconv.Itoa(*cpus), "--annotation", "krun.ram_mib="+strconv.Itoa(*mem))
	} else {
		pa = append(pa, "--cpus", strconv.Itoa(*cpus), "--memory", strconv.Itoa(*mem)+"m")
	}
	if url != "" {
		pa = append(pa, "-e", "PODSBX_MCP_URL="+url, "-e", "PODSBX_MCP_TOKEN="+sb.Token)
	}
	if ag.env != nil {
		for k, v := range ag.env(url, sb.Token) {
			pa = append(pa, "-e", k+"="+v)
		}
	}
	for _, s := range secrets {
		if !secretExists(s) {
			return fmt.Errorf("podman secret %q not found (podsbx secret set %s)", s, s)
		}
	}
	for _, s := range append(slices.Clone(ag.secrets), secrets...) {
		if secretExists(s) && !slices.Contains(pa, s+",type=env,target="+s) {
			pa = append(pa, "--secret", s+",type=env,target="+s)
		}
	}
	pa = append(pa, *image)
	pa = append(pa, ag.cmd(url, sb.Token)...)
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
	c := exec.Command(podmanBin(), pa...)
	c.Stdin, c.Stderr = os.Stdin, os.Stderr
	if err := c.Run(); err != nil {
		updateSandboxes(func(m map[string]Sandbox) error { delete(m, sb.Name); return nil })
		return err
	}
	if *detach {
		fmt.Println(sb.Name)
		return nil
	}
	fmt.Fprintf(os.Stderr, "podsbx: %s (detach: ctrl-p ctrl-q, reattach: podsbx attach %s)\n", sb.Name, sb.Name)
	return podman("attach", sb.Name)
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

func cmdRm(a []string) error {
	if len(a) == 0 {
		return errors.New("usage: podsbx rm NAME...")
	}
	err := podman(append([]string{"rm", "-f"}, a...)...)
	if e := updateSandboxes(func(m map[string]Sandbox) error {
		for _, n := range a {
			delete(m, n)
		}
		return nil
	}); e != nil {
		return e
	}
	return err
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
			c := exec.Command(podmanBin(), "secret", "create", "--replace", n, "-")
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
