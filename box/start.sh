#!/bin/sh
# Start an agent on the current folder:  start.sh [claude|codex|opencode|shell] [args]
# For Linux, macOS and a WSL2 shell. The project keeps its own path below /work, because
# podsbx makes one agent home per path.
set -eu
docker=${PODSBX_DOCKER:-docker} img=${PODSBX_BOX:-podsbx-box}
kvm=
# Ask the engine, not this computer: on macOS and Windows it runs in a VM of its own.
if "$docker" run --rm --device /dev/kvm --entrypoint true "$img" 2>/dev/null; then kvm="--device /dev/kvm"; fi
exec "$docker" run --rm -it --name podsbx-box $kvm --device /dev/fuse --device /dev/net/tun \
	--security-opt seccomp=unconfined --security-opt apparmor=unconfined --security-opt systempaths=unconfined \
	-e ANTHROPIC_API_KEY -e CLAUDE_CODE_OAUTH_TOKEN -e OPENAI_API_KEY -e PODSBX_RUNTIME \
	-v podsbx-state:/state -v "$PWD:/work$PWD" -w "/work$PWD" "$img" "$@"
