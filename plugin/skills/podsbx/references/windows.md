# Windows, with WSL2

podsbx runs inside a Fedora distribution in WSL2, because Fedora packages krun. WSL2 passes the CPU's virtualization through, so the agent still gets its own VM. Other distributions, such as Ubuntu, stay as they are. This works the same from PowerShell, Git Bash, Ubuntu or another distribution.

**Needs WSL2 turned on**, and Windows 11 on an Intel or AMD CPU. On Windows 10 and on ARM, `/dev/kvm` is often missing.

## 1. Look

```bash
wsl.exe -l -v              # installed distributions
wsl.exe --list --online    # available ones
```

In a Linux shell or Git Bash, add `| tr -d '\0'`, because `wsl.exe` prints UTF-16. In Git Bash, first run `export MSYS_NO_PATHCONV=1`. If `wsl.exe` is not found inside WSL, Windows interop is off: the user must start you from PowerShell.

If WSL is not installed or not turned on, stop here. This skill does not turn it on, because that needs administrator rights and usually a restart. Tell the user to:

1. Open PowerShell as administrator and run `wsl --install --no-distribution`.
2. Restart Windows.
3. Open you again and ask to set up podsbx.

If WSL then reports that virtualization is off, they turn on VT-x or AMD-V in the PC's BIOS or UEFI.

`NN` below is an installed `FedoraLinux-NN` with version 2, or else the highest number in the online list.

## 2. Ask once

Tell the user the whole plan and get one yes for all of it:

> I will install FedoraLinux-NN in WSL if it is missing, create a user there without a password and make it the default, install Podman, krun, Go and Git, and build podsbx. It takes some minutes and some GB. Your other distributions are not changed. podsbx is a learning project without a security review. OK?

Then do step 3 to the end without more questions, unless something fails.

## 3. Set up

`setup.sh` is in this skill's `scripts` folder. Give it to Fedora on standard input, so that no path has to be translated.

```bash
wsl.exe --install FedoraLinux-NN --no-launch      # only if it is missing
wsl.exe -d FedoraLinux-NN -u root -e bash -s system NAME < scripts/setup.sh
wsl.exe --terminate FedoraLinux-NN                # stops only Fedora
wsl.exe -d FedoraLinux-NN --cd '~' -e bash -s user < scripts/setup.sh
```

- NAME is the user's Windows or Linux username. It is ignored if Fedora already has a user.
- PowerShell has no `<`. Run each line that has one through cmd: `cmd /c "wsl.exe ... < scripts\setup.sh"`.
- `--terminate` matters: only after it does Fedora start as the new user and not as root. If the last command says `run this part as an ordinary user`, terminate and repeat it.
- If bash reports `\r` or `invalid option name`, the file has Windows line endings. Feed it through `tr -d '\r'`.
- `--no-launch` and `-u root -e` matter: an interactive first start would stop and ask for a username.
- The image build is long. Give the last command a timeout of at least 15 minutes, or run it in the background.

It must end with `READY`. If not, read `troubleshoot.md`.

## 4. Choose the project

Ask one question: **"Use the project where it is now, or work on a copy inside Fedora?"** Recommend the copy, and skip the question if the user already said which one.

| | Copy in Fedora (recommended) | Existing Windows folder |
|---|---|---|
| Speed | Full | Slow, mostly with many small files such as `node_modules` |
| Changes | Stay in Fedora until the user pushes or copies them | Appear in Windows at once, in the real files |
| Status | The normal way | Not tested with the microVM yet. If it fails, use the copy. |

**Copy, from a git remote.** Uncommitted work is not included, so check `git status` first.

```bash
wsl.exe -d FedoraLinux-NN --cd '~' -e git clone URL PROJECT
```

A private repository needs a login in Fedora. If that is a problem, copy the folder instead.

**Copy, from a Windows folder.** This takes everything, also uncommitted work and files such as `.env`, which the agent can then read. Tell the user.

```bash
wsl.exe -d FedoraLinux-NN --cd '~' -e cp -r /mnt/c/path/to/project PROJECT
```

**Copy, from Ubuntu.** Fedora cannot see Ubuntu's files, so an Ubuntu project always needs a copy. Run this in Ubuntu:

```bash
tar -C ~/project -c . | wsl.exe -d FedoraLinux-NN --cd '~' -e bash -c 'mkdir PROJECT && tar -x -C PROJECT'
```

**Existing Windows folder.** Translate the path: `C:\Users\me\code\app` is `/mnt/c/Users/me/code/app`. Use one project folder, never a drive or a whole user folder: the agent can read and change everything in it.

## 5. Start

PATH is `~/PROJECT` for a copy, or the `/mnt/c/...` path. Tell the user first to have a key ready. With a Claude subscription, they run `claude setup-token` in a normal terminal, not inside Claude Code. The browser shows a code that goes back into that terminal. Only then does it print the token, which starts with `sk-ant-` and may wrap onto a second line. They copy all of that. Then open a new window for them:

```bash
cmd.exe /c start wsl.exe -d FedoraLinux-NN --cd '~' -e bash -lc 'exec ~/.local/bin/podsbx-start PATH claude'
```

If PATH contains a space, write a backslash before it. The first time, the window asks for the key. The paste stays invisible, so they paste once and press Enter. Then Claude Code starts in its VM. If no window opens, give the user the command from `wsl.exe` on. Never ask for the key in the chat.

Do not use `PODSBX_RUNTIME=crun` with an old Podman here: with Podman 4.9.3, a normal container on WSL2 could open `vsock` connections to Windows past the gateway. Podman 6.2.1 blocks this.
