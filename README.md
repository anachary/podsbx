# podsbx

Run AI coding agents (Claude Code, Codex, OpenCode) in Podman microVMs. The VM has no network. One gateway on the host is the only way out, and the real API keys stay on the host.

> **Learning project.** It has had no independent security review. For enterprise use, see [Docker Sandboxes](https://docs.docker.com/ai/sandboxes/).

```
agent in a krun microVM ──> relay ──unix socket──> gateway on the host ──> model API   (adds the real key)
                                                                      ├──> MCP servers (allow/deny per tool)
                                                                      └──> allowed hosts (HTTPS only)
```

## Requirements

Linux with KVM, Podman, the `krun` runtime and Go 1.24 or later. On Fedora:

```bash
sudo dnf install podman crun-krun golang
```

`PODSBX_RUNTIME=crun` runs the agent in a normal container instead of a VM. That is weaker. On WSL2 with Podman 4.9.3 (Ubuntu 24.04), such a container could open `vsock` connections to Windows past the gateway. Podman 6.2.1 blocks this.

## Use

```bash
go build
./podsbx build                           # build the agent image
./podsbx secret set ANTHROPIC_API_KEY    # or CLAUDE_CODE_OAUTH_TOKEN, OPENAI_API_KEY
./podsbx net allow github.com            # all other hosts stay blocked
./podsbx run -w ~/my-project claude
```

Store the key before you create the sandbox. Run `./podsbx help` for all commands. Every model call, tool call and connection attempt is logged in `~/.podsbx/audit.jsonl`.

## Skill for Claude Code

It finds your system, sets podsbx up and helps when a step fails:

```
/plugin marketplace add anachary/podsbx
/plugin install podsbx@podsbx
```

On Windows you need:

- Windows 11 with WSL2 turned on. If it is not, run `wsl --install --no-distribution` in PowerShell as administrator, then restart.
- Git, for the plugin install: `winget install --id Git.Git -e`, then open a new terminal.

## All in one container

`box/` packs Linux, Podman, krun and podsbx into one container, so the host needs only Docker:

```bash
docker build -f box/Containerfile -t podsbx-box .
cd ~/my-project && ~/podsbx/box/start.sh claude      # box/start.ps1 in PowerShell
```

The agent gets its own VM only if Docker's host has `/dev/kvm`. A container cannot install KVM. Without it, as on macOS, the box stops unless you set `PODSBX_RUNTIME=crun`, which is weaker.

## Known limits

- The agent can send data to every host that you allow, and to the model API.
- The agent can edit the project folder, including scripts that you run later. Sandboxes of the same project and agent share a home volume.
- `podsbx exec` does not work with `krun`.
- Claude Code closed immediately in 2 of about 65 interactive test starts. The cause is not known.
- It was tested with a fake model API, in a Fedora 45 container on WSL2.

## How it was built

The MCP gateway was mostly pair programming with Claude Code. Claude Code also wrote the network proxy and the unit tests.

## License

[MIT](LICENSE)
