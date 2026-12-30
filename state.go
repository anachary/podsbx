package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Server is a registered MCP server. With Image set, Command holds the image args.
type Server struct {
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Command []string          `json:"command,omitempty"`
	Image   string            `json:"image,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Allow   []string          `json:"allow,omitempty"`
	Deny    []string          `json:"deny,omitempty"`
}

type Sandbox struct {
	Name      string    `json:"name"`
	Agent     string    `json:"agent"`
	Token     string    `json:"token"`
	MCP       []string  `json:"mcp"`
	Allow     []string  `json:"allow,omitempty"` // host rules for this sandbox only
	Workspace string    `json:"workspace"`
	Created   time.Time `json:"created"`
	Keep      bool      `json:"keep,omitempty"` // do not remove it when its agent exits
}

func home() string {
	d := os.Getenv("PODSBX_HOME")
	if d == "" {
		h, _ := os.UserHomeDir()
		d = filepath.Join(h, ".podsbx")
	}
	if a, err := filepath.Abs(d); err == nil {
		d = a
	}
	os.MkdirAll(d, 0o700)
	return d
}

func pathOf(n string) string { return filepath.Join(home(), n) }

func token() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func readJSON(name string, v any) error {
	b, err := os.ReadFile(pathOf(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func writeJSON(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := pathOf(name + ".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, pathOf(name))
}

func withLock(fn func() error) error {
	f, err := os.OpenFile(pathOf(".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

func loadServers() (map[string]Server, error) {
	m := map[string]Server{}
	err := readJSON("mcp.json", &m)
	if m == nil {
		m = map[string]Server{}
	}
	return m, err
}

func loadSandboxes() (map[string]Sandbox, error) {
	m := map[string]Sandbox{}
	err := readJSON("sandboxes.json", &m)
	if m == nil {
		m = map[string]Sandbox{}
	}
	return m, err
}

// loadAllow returns the host rules that apply to every sandbox.
func loadAllow() ([]string, error) {
	var l []string
	err := readJSON("net.json", &l)
	return l, err
}

func updateAllow(fn func([]string) []string) error {
	return withLock(func() error {
		l, err := loadAllow()
		if err != nil {
			return err
		}
		return writeJSON("net.json", fn(l))
	})
}

func updateServers(fn func(map[string]Server) error) error {
	return withLock(func() error {
		m, err := loadServers()
		if err != nil {
			return err
		}
		if err := fn(m); err != nil {
			return err
		}
		return writeJSON("mcp.json", m)
	})
}

func updateSandboxes(fn func(map[string]Sandbox) error) error {
	return withLock(func() error {
		m, err := loadSandboxes()
		if err != nil {
			return err
		}
		if err := fn(m); err != nil {
			return err
		}
		return writeJSON("sandboxes.json", m)
	})
}
