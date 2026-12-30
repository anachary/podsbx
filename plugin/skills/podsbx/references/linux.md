# Linux

## Fedora: use the script

Tell the user the plan (packages Podman, krun, Go and Git, then build podsbx) and get one yes. `setup.sh` is in this skill's `scripts` folder. If `sudo` needs a password, the user runs the first line.

```bash
sudo bash scripts/setup.sh system
bash scripts/setup.sh user         # some minutes; must end with READY
```

The user then starts it in their own terminal: `~/.local/bin/podsbx-start ~/my-project claude`. It asks for the key once. If the script added the group kvm, they sign in again first.

## Other distributions, or by hand

1. Check KVM: `ls -l /dev/kvm`. If it is missing, see `troubleshoot.md`.
2. Install the packages. On Fedora:
   ```bash
   sudo dnf install podman crun-krun golang git
   ```
   On another distribution, look for a package that provides `krun`. Ubuntu 24.04 has none in its own repositories. Do not build krun from source unless the user asks for it.
3. Check: `podman --version; command -v krun; go version`
4. Build podsbx:
   ```bash
   git clone https://github.com/anachary/podsbx ~/podsbx-src
   cd ~/podsbx-src && go build -o podsbx .
   mkdir -p ~/.local/bin && install -m 755 podsbx ~/.local/bin/
   podsbx build        # the agent image, takes some minutes
   ```
   If `podsbx` is not found, `~/.local/bin` is not in PATH.
5. The user stores one key, in their own terminal. The input is hidden.
   ```bash
   podsbx secret set ANTHROPIC_API_KEY
   ```
   With a Claude subscription, run `claude setup-token` and store the result as `CLAUDE_CODE_OAUTH_TOKEN`. For Codex, store `OPENAI_API_KEY`. Store the key before the first sandbox is made.
6. Start: `podsbx run -w ~/my-project claude`. Then do the proof in `SKILL.md`.
