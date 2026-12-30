#!/bin/bash
# Start podsbx as an ordinary user, because Claude Code refuses to run as root.
set -euo pipefail
ws=$PWD
if [ "$(id -u)" = 0 ]; then
	uid=$(stat -c %u "$ws")
	[ "$uid" != 0 ] || uid=1000
	id "$uid" >/dev/null 2>&1 || useradd -M -d /state -u "$uid" agent
	user=$(id -nu "$uid")
	echo "$user:100000:65536" | tee /etc/subuid >/etc/subgid
	mkdir -p /state "/run/user/$uid"
	chown "$uid" /state "/run/user/$uid"
	chmod 700 "/run/user/$uid"
	for d in /dev/kvm /dev/fuse /dev/net/tun; do [ ! -e $d ] || chmod 666 $d; done
	export HOME=/state XDG_RUNTIME_DIR=/run/user/$uid
	exec setpriv --reuid "$uid" --regid "$(id -g "$user")" --init-groups "$0" "$@"
fi

[ -w "$ws" ] || { echo "podsbx: uid $(id -u) cannot write to $ws" >&2; exit 1; }
if [ -z "${PODSBX_RUNTIME:-}" ] && [ ! -w /dev/kvm ]; then
	cat >&2 <<-'M'
	podsbx: no /dev/kvm, so the agent cannot get its own VM.
	  Linux or WSL2 with KVM: start this container with --device /dev/kvm
	  Without KVM: add -e PODSBX_RUNTIME=crun. The agent then runs in a normal container, which is weaker.
	M
	exit 1
fi
for k in ANTHROPIC_API_KEY CLAUDE_CODE_OAUTH_TOKEN OPENAI_API_KEY; do
	[ -z "${!k:-}" ] || printf %s "${!k}" | podsbx secret set "$k"
	unset "$k"
done
case "${1:-claude}" in
claude | codex | opencode | shell) ;;
*) exec podsbx "$@" ;;
esac
podman image exists localhost/podsbx-agent:latest || podsbx build
name=box-$(tr -dc a-z0-9 </dev/urandom | head -c 6 || true)
trap 'podsbx rm "$name" >/dev/null 2>&1 || true' EXIT
agent=${1:-claude}
[ $# = 0 ] || shift
podsbx run -name "$name" -w "$ws" "$agent" -- "$@"
