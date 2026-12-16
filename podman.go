package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

func podmanBin() string  { return envOr("PODSBX_PODMAN", "podman") }
func ociRuntime() string { return envOr("PODSBX_RUNTIME", "krun") }

func runtimeArgs() []string {
	a := []string{"--runtime", ociRuntime()}
	if a[1] == "krun" {
		// On Debian and Ubuntu only the kvm group may open /dev/kvm. Keep that membership.
		a = append(a, "--group-add", "keep-groups")
	}
	return a
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func podman(args ...string) error {
	c := exec.Command(podmanBin(), args...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c.Run()
}

func podmanOut(args ...string) (string, error) {
	var eb bytes.Buffer
	c := exec.Command(podmanBin(), args...)
	c.Stderr = &eb
	out, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("podman %s: %v: %s", args[0], err, strings.TrimSpace(eb.String()))
	}
	return string(out), nil
}

func secretExists(n string) bool { return exists("secret", n) }

func exists(kind, n string) bool {
	return exec.Command(podmanBin(), kind, "exists", n).Run() == nil
}

var refRe = regexp.MustCompile(`\$\{(secret|env):([A-Za-z0-9_.-]+)\}`)

// expand resolves ${secret:NAME} (podman secret) and ${env:NAME} on the host.
func expand(s string) (string, error) {
	var ferr error
	out := refRe.ReplaceAllStringFunc(s, func(m string) string {
		p := refRe.FindStringSubmatch(m)
		if p[1] == "env" {
			return os.Getenv(p[2])
		}
		v, err := podmanOut("secret", "inspect", "--showsecret", "--format", "{{.SecretData}}", p[2])
		if err != nil {
			ferr = fmt.Errorf("secret %s: %w", p[2], err)
		}
		return strings.TrimRight(v, "\r\n")
	})
	return out, ferr
}
