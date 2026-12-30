---
name: podsbx
description: Set up and run podsbx, which runs a coding agent (Claude Code, Codex, OpenCode) in its own Podman microVM with no network and no real API keys. Use when the user wants to sandbox or isolate a coding agent, run Claude Code with all permissions more safely, install podsbx on Linux, macOS or Windows (WSL2), or fix a podsbx setup that fails.
---

# podsbx

podsbx (https://github.com/anachary/podsbx, MIT) runs a coding agent in a krun microVM. The VM has no network. A gateway on the host is the only way out: it adds the real API key, filters MCP tools and blocks every host that the user has not allowed.

It is a learning project with no independent security review. Tell the user this once, before the install.

**Needs:** Linux with KVM, Podman, the krun runtime and Go 1.24 or later. On Windows: Windows 11 with WSL2 already turned on. This skill bundles no executables, only a readable setup script.

## 1. Find the system, then read one file

Run `uname -s; uname -r; ls -l /dev/kvm`. If `uname` does not exist, this is Windows.

| Result | Read |
|---|---|
| `Linux`, and the release contains `microsoft` | `references/windows.md` |
| Windows (PowerShell, Git Bash, `MINGW`, `MSYS`) | `references/windows.md` |
| `Linux`, anything else | `references/linux.md` |
| `Darwin` | `references/macos.md` |

If a step fails, read `references/troubleshoot.md`. Read only the file you need.

## 2. Rules

- Aim for a setup without interruptions: show the whole plan, get one yes, then run it to the end. Ask again only for something that was not in the plan.
- Never ask for an API key in the chat, and never read, print or pass one. The user types it in their own terminal, into `podsbx-start` or `podsbx secret set`.
- `PODSBX_RUNTIME=crun` replaces the VM with a normal container that shares the kernel. Never set it by yourself. Say that it is weaker and let the user decide.
- Allow a host only if the user names it or agrees to it. The agent can send data to every host that is allowed.
- Point `-w` at one project folder, never at the home folder.

## 3. Use

A sandbox is removed when its agent exits; the project and the agent's home stay. `run -keep` keeps it for `podsbx start NAME`.

An agent session needs a real terminal, so give the user the command to run and do not run it in your own shell.

```bash
podsbx run -w ~/my-project claude     # or codex, opencode, shell
podsbx ls                             # sandboxes
podsbx attach NAME                    # come back (leave with ctrl-p ctrl-q)
podsbx rm NAME                        # stop and delete one that still runs
podsbx net allow github.com           # open one host
podsbx mcp add -url URL -allow 'read_*' NAME
tail ~/.podsbx/audit.jsonl            # what was allowed and blocked
```

## 4. Prove that it is isolated

Have the user start `podsbx run -w ~/my-project shell` and type:

```bash
uname -r                       # a different kernel from the host's: it is a VM
tail -n +3 /proc/net/dev       # only lo: it has no network
curl -sS https://example.com   # 403 from the gateway: the host is blocked
```

If the kernel is the same as on the host, the agent is not in a VM. Say so.
