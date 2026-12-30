# macOS

macOS has no KVM, and podsbx does not support Apple's Hypervisor.framework yet. So on a Mac podsbx runs inside the Linux VM of Docker Desktop, in one container that holds the whole setup.

Tell the user what this means before the install:
- The Mac is still behind a VM: Docker Desktop's.
- The agent does **not** get a VM of its own. It is in a normal container that shares a kernel with the gateway, which holds the key. The network block and the hidden key still apply.
- For full isolation, use a Linux computer or Windows 11 with WSL2.

If the user agrees:

```bash
git clone https://github.com/anachary/podsbx ~/podsbx-src
cd ~/podsbx-src && docker build -f box/Containerfile -t podsbx-box .
export PODSBX_RUNTIME=crun             # the weaker mode, which the user agreed to
cd ~/my-project && ~/podsbx-src/box/start.sh claude
```

The user sets `ANTHROPIC_API_KEY` or `CLAUDE_CODE_OAUTH_TOKEN` in their own terminal before the first start. It is then stored in the Docker volume `podsbx-state`. The first start builds the agent image and takes some minutes. Only one box runs at a time.

If `box/` is not in the repository, this version has no macOS support. Say so and stop.
