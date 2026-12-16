package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed Containerfile
var containerfile []byte

const defaultImage = "localhost/podsbx-agent:latest"

// link is what an agent needs to reach the gateway.
type link struct {
	base string // http://127.0.0.1:7777/s/NAME
	mcp  string // MCP endpoint, "" if the sandbox has no MCP servers
	tok  string
	key  map[string]string // provider -> podman secret that the gateway will use for it
}

type agentDef struct {
	providers []string // model APIs this agent may use
	cmd       func(l link) []string
	env       func(l link) map[string]string
}

func js(v any) string { b, _ := json.Marshal(v); return string(b) }

var agents = map[string]agentDef{
	"claude": {
		providers: []string{"anthropic"},
		cmd: func(l link) []string {
			// Before a web fetch, claude asks api.anthropic.com about the host. The gateway blocks
			// that direct call, and its own allow list decides instead.
			c := []string{"claude", "--dangerously-skip-permissions", "--settings", `{"skipWebFetchPreflight":true}`}
			if l.mcp != "" {
				c = append(c, "--mcp-config", js(map[string]any{"mcpServers": map[string]any{
					"podsbx": map[string]any{"type": "http", "url": l.mcp, "headers": map[string]string{"Authorization": "Bearer " + l.tok}},
				}}))
			}
			return c
		},
		env: func(l link) map[string]string {
			m := map[string]string{"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1"}
			switch l.key["anthropic"] {
			case "ANTHROPIC_API_KEY":
				m["ANTHROPIC_BASE_URL"], m["ANTHROPIC_AUTH_TOKEN"] = l.base+"/anthropic", l.tok
			case "CLAUDE_CODE_OAUTH_TOKEN": // claude adds the headers a subscription needs
				m["ANTHROPIC_BASE_URL"], m["CLAUDE_CODE_OAUTH_TOKEN"] = l.base+"/anthropic", l.tok
			}
			return m
		},
	},
	"codex": {
		providers: []string{"openai"},
		cmd: func(l link) []string {
			c := []string{"codex", "--dangerously-bypass-approvals-and-sandbox"}
			if l.key["openai"] != "" {
				c = append(c, "-c", `model_provider="podsbx"`, "-c", `model_providers.podsbx.name="podsbx"`,
					"-c", fmt.Sprintf("model_providers.podsbx.base_url=%q", l.base+"/openai/v1"),
					"-c", `model_providers.podsbx.env_key="PODSBX_TOKEN"`)
			}
			if l.mcp != "" {
				c = append(c, "-c", fmt.Sprintf("mcp_servers.podsbx.url=%q", l.mcp),
					"-c", `mcp_servers.podsbx.bearer_token_env_var="PODSBX_TOKEN"`)
			}
			return c
		},
	},
	"opencode": {
		providers: []string{"anthropic", "openai"},
		cmd:       func(link) []string { return []string{"opencode"} },
		env: func(l link) map[string]string {
			prov := map[string]any{}
			for p := range l.key {
				prov[p] = map[string]any{"options": map[string]string{"baseURL": l.base + "/" + p + "/v1", "apiKey": l.tok}}
			}
			cfg := map[string]any{"provider": prov}
			if len(prov) > 0 { // else opencode may select its own hosted model, which is blocked
				cfg["disabled_providers"] = []string{"opencode"}
			}
			if l.mcp != "" {
				cfg["mcp"] = map[string]any{
					"podsbx": map[string]any{"type": "remote", "url": l.mcp, "headers": map[string]string{"Authorization": "Bearer " + l.tok}},
				}
			}
			return map[string]string{"OPENCODE_CONFIG_CONTENT": js(cfg)}
		},
	},
	"shell": {cmd: func(link) []string { return []string{"bash"} }},
}
