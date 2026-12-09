package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed Containerfile
var containerfile []byte

const defaultImage = "localhost/podsbx-agent:latest"

type agentDef struct {
	secrets []string
	cmd     func(url, tok string) []string
	env     func(url, tok string) map[string]string
}

func js(v any) string { b, _ := json.Marshal(v); return string(b) }

var agents = map[string]agentDef{
	"claude": {
		secrets: []string{"ANTHROPIC_API_KEY"},
		cmd: func(url, tok string) []string {
			c := []string{"claude", "--dangerously-skip-permissions"}
			if url != "" {
				c = append(c, "--mcp-config", js(map[string]any{"mcpServers": map[string]any{
					"podsbx": map[string]any{"type": "http", "url": url, "headers": map[string]string{"Authorization": "Bearer " + tok}},
				}}))
			}
			return c
		},
	},
	"codex": {
		secrets: []string{"OPENAI_API_KEY"},
		cmd: func(url, _ string) []string {
			c := []string{"codex", "--dangerously-bypass-approvals-and-sandbox"}
			if url != "" {
				c = append(c, "-c", fmt.Sprintf("mcp_servers.podsbx.url=%q", url),
					"-c", `mcp_servers.podsbx.bearer_token_env_var="PODSBX_MCP_TOKEN"`)
			}
			return c
		},
	},
	"opencode": {
		secrets: []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY"},
		cmd:     func(string, string) []string { return []string{"opencode"} },
		env: func(url, tok string) map[string]string {
			if url == "" {
				return nil
			}
			return map[string]string{"OPENCODE_CONFIG_CONTENT": js(map[string]any{"mcp": map[string]any{
				"podsbx": map[string]any{"type": "remote", "url": url, "headers": map[string]string{"Authorization": "Bearer " + tok}},
			}})}
		},
	},
	"shell": {cmd: func(string, string) []string { return []string{"bash"} }},
}
