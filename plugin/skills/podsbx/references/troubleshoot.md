# Troubleshooting

Collect the facts first. This command changes nothing and prints no keys:

```bash
uname -r; id; ls -l /dev/kvm; test -w /dev/kvm && echo "kvm ok"
grep -cE 'vmx|svm' /proc/cpuinfo
podman --version; command -v krun crun; go version
podman info --format '{{.Host.Security.Rootless}} {{.Store.GraphDriverName}}'
podman secret ls --format '{{.Name}}'; podman image exists localhost/podsbx-agent:latest && echo "image ok"
tail -n 20 ~/.podsbx/gateway.log; tail -n 5 ~/.podsbx/audit.jsonl
```

Explain the cause in one sentence, propose one fix, and check again after it.

| Sign | Cause and fix |
|---|---|
| **No /dev/kvm**, and the `vmx\|svm` count is 0 | The CPU's virtualization is off or not passed through. PC: turn on VT-x or AMD-V in the firmware. VM: turn on nested virtualization on its host. WSL2: see below. |
| No /dev/kvm, but the count is above 0 | The module is not loaded: `sudo modprobe kvm_intel` or `kvm_amd` |
| /dev/kvm is not writable | `sudo usermod -aG kvm $USER`, then sign in again |
| WSL2 without /dev/kvm | In `%UserProfile%\.wslconfig`, below `[wsl2]`, set `nestedVirtualization=true`. Then `wsl.exe --shutdown` (it stops every distribution, and also this session if it runs in WSL, so the user does it in PowerShell). Check `wsl -l -v` for version 2. If Windows 11 itself runs in a VM, WSL may still refuse. |
| `krun` not found | Fedora: `sudo dnf install crun-krun` |
| `"/" is not a shared mount` | A warning on WSL2. If mounts fail: `sudo mount --make-rshared /` |
| `cannot start the relay` | The agent image is missing or old: `podsbx build` |
| `no key is stored` | `podsbx secret set NAME`, then make a new sandbox. An old one does not pick it up. |
| `... is blocked` or a 403 from the proxy | It works as intended. If the user wants that host: `podsbx net allow HOST` |
| 401 or `invalid bearer token` | The stored key is wrong, cut off or expired. `podsbx secret set` keeps only the first line of a token that wrapped when it was copied. Check the length, which prints no secret: `podman secret inspect --showsecret --format '{{.SecretData}}' CLAUDE_CODE_OAUTH_TOKEN \| tr -d '[:space:]' \| wc -c`. About 108 is normal. The user stores it again with `tr -d '[:space:]' \| podsbx secret set CLAUDE_CODE_OAUTH_TOKEN`: paste, Enter, Ctrl+D. |
| `the agent could read your secrets` | `-w` points at the home folder or a hidden folder. Use a project folder. |
| `gateway did not start` | Read `~/.podsbx/gateway.log` |
| `podsbx exec` fails | It does not work with krun. Start a `shell` sandbox. |
| Claude Code closes at once | Known and rare, cause unknown. Start it again. |

If nothing fits, help the user write an issue for https://github.com/anachary/podsbx/issues with the output above. Read it with them first, so that it holds nothing private.
