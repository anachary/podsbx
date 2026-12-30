#!/bin/bash
# Set up podsbx on Fedora. Safe to run again: it skips what is done.
#   setup.sh system [USER]   as root: packages, a user if there is none, access to /dev/kvm
#   setup.sh user            as that user: build podsbx and the agent image
#   setup.sh check           changes nothing
set -euo pipefail
say() { echo "podsbx-setup: $*"; }
die() { say "ERROR: $*" >&2; exit 1; }

# A new WSL distribution starts as root, because the username prompt was skipped.
default_user() { # FILE USER
	if grep -qiE '^[[:space:]]*default[[:space:]]*=' "$1" 2>/dev/null; then return; fi
	if grep -q '^\[user\]' "$1" 2>/dev/null; then
		sed -i "/^\[user\]/a default=$2" "$1"
	else
		printf '\n[user]\ndefault=%s\n' "$2" >>"$1"
	fi
	say "WSL now starts this distribution as $2, after a restart of it"
}

system() {
	[ "$(id -u)" = 0 ] || die "run this part as root"
	grep -q '^ID=fedora' /etc/os-release || die "this is not Fedora"
	local user
	user=$(getent passwd 1000 | cut -d: -f1 || true)
	if [ -z "$user" ]; then # a new WSL distribution: its first start then asks for no username
		user=$(printf %s "${1:-dev}" | tr 'A-Z' 'a-z' | tr -cd 'a-z0-9_-' | sed 's/^[^a-z]*//' | cut -c1-30)
		[ -n "$user" ] || user=dev
		! id "$user" >/dev/null 2>&1 || user=dev
		useradd -m -s /bin/bash -u 1000 -G wheel "$user"
		say "created the user $user, without a password"
	fi
	if grep -qi microsoft /proc/version; then default_user /etc/wsl.conf "$user"; fi
	say "installing packages"
	dnf -y install podman crun-krun golang git-core
	if [ -e /dev/kvm ] && ! runuser -u "$user" -- test -w /dev/kvm; then
		usermod -aG kvm "$user"
		say "added $user to the group kvm; restart the distribution or sign in again"
	fi
	say "system part done for the user $user"
}

user() {
	[ "$(id -u)" != 0 ] || die "run this part as an ordinary user"
	local src=$HOME/.local/share/podsbx/src bin=$HOME/.local/bin
	mkdir -p "$bin" "$(dirname "$src")"
	if [ -d "$src/.git" ]; then git -C "$src" pull -q --ff-only; else git clone -q --depth 1 https://github.com/anachary/podsbx "$src"; fi
	(cd "$src" && go build -o "$bin/podsbx" .)
	cat >"$bin/podsbx-start" <<-'S'
	#!/bin/bash
	# Ask for a key if none is stored, then start an agent:  podsbx-start PROJECT [AGENT]
	set -euo pipefail
	export PATH=$HOME/.local/bin:$PATH
	dir=${1:?usage: podsbx-start PROJECT [claude|codex|opencode|shell]} agent=${2:-claude}
	case $dir in "~/"*) dir=$HOME/${dir#"~/"} ;; esac
	case $dir in
	/mnt/[a-z]*)
		dir=$(realpath -m "$dir")
		if [[ $dir =~ ^/mnt/[a-z](/[Uu]sers(/[^/]+)?)?$ ]]; then
			echo "$dir is a whole drive or user folder. The agent could read everything in it. Choose one project." >&2; exit 1
		fi
		[ -d "$dir" ] || { echo "There is no folder $dir" >&2; exit 1; }
		echo "This project is on the Windows side, so file access is slow." ;;
	*) mkdir -p "$dir" ;;
	esac
	has() { podman secret exists "$1"; }
	need() {
		case $agent in
		claude) ! has ANTHROPIC_API_KEY && ! has CLAUDE_CODE_OAUTH_TOKEN ;;
		codex) ! has OPENAI_API_KEY ;;
		opencode) ! has ANTHROPIC_API_KEY && ! has OPENAI_API_KEY ;;
		*) false ;;
		esac
	}
	# Keep the window open after an error, or nobody can read it.
	trap 'c=$?; [ $c = 0 ] || { echo; echo "podsbx stopped with an error. If it was a 401, run: podsbx secret rm ${name:-CLAUDE_CODE_OAUTH_TOKEN}  and start again."; read -rp "Press Enter to close. " || true; }' EXIT
	no() { echo "Not saved: $*"; echo; }
	while need; do
		echo "Paste an API key. For a Claude subscription, paste the token that 'claude setup-token' prints."
		IFS= read -rsp "Key (paste once, it stays invisible, then press Enter): " key || exit 1
		echo
		while IFS= read -rs -t 0.5 more; do key+=$more; done # a wrapped token has several lines
		while [[ $key == sk-ant-* && ${#key} -lt 100 ]]; do # the last line still waits for Enter
			echo "Only ${#key} characters so far, a whole key has about 108. Press Enter again."
			IFS= read -rs more && [ -n "$more" ] || break
			key+=$more
		done
		key=${key//[[:space:]]/}
		echo "Got ${#key} characters."
		if [[ $key == *sk-*sk-ant-* ]]; then no "it was pasted twice. Paste it once."; continue; fi
		if [[ $key == sk-ant-* && ${#key} -lt 100 ]]; then
			no "the end is missing. Make the other window wider and copy the whole key, also when it wraps onto a second line."; continue
		fi
		case $key in
		sk-ant-oat*) name=CLAUDE_CODE_OAUTH_TOKEN ;;
		sk-ant-*) name=ANTHROPIC_API_KEY ;;
		sk-*) name=OPENAI_API_KEY ;;
		*) no "this is not an Anthropic or OpenAI key. The code from the browser goes back into claude setup-token, which then prints the token. It starts with sk-ant-."; continue ;;
		esac
		case $agent:$name in
		claude:OPENAI* | codex:ANTHROPIC* | codex:CLAUDE* | opencode:CLAUDE*) no "$agent cannot use a $name."; continue ;;
		esac
		printf %s "$key" | podsbx secret set "$name"
		unset key
	done
	podsbx run -w "$dir" "$agent"
	S
	chmod 755 "$bin/podsbx-start"
	if ! podman image exists localhost/podsbx-agent:latest; then
		say "building the agent image, this takes some minutes"
		"$bin/podsbx" build
	fi
	check
}

check() {
	local bad=0
	ok() { if "${@:2}" >/dev/null 2>&1; then say "ok       $1"; else say "MISSING  $1"; bad=1; fi; }
	ok "/dev/kvm" test -e /dev/kvm
	ok "/dev/kvm is writable" test -w /dev/kvm
	ok "podman" command -v podman
	ok "krun" command -v krun
	ok "podsbx" test -x "$HOME/.local/bin/podsbx"
	ok "agent image" podman image exists localhost/podsbx-agent:latest
	[ $bad = 0 ] && say "READY" || { say "NOT READY"; return 1; }
}

case "${1:-}" in
system | user | check) "$@" ;;
*) die "usage: setup.sh system [USER] | user | check" ;;
esac
