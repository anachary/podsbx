# Start an agent on the current folder, from PowerShell with Docker Desktop:
#   .\start.ps1 [claude|codex|opencode|shell] [args]
$img = if ($env:PODSBX_BOX) { $env:PODSBX_BOX } else { 'podsbx-box' }
$src = (Get-Location).ProviderPath
$dst = '/work/' + ($src -replace ':', '' -replace '\\', '/').TrimStart('/')
$kvm = @()
docker run --rm --device /dev/kvm --entrypoint true $img 2>$null
if ($LASTEXITCODE -eq 0) { $kvm = '--device', '/dev/kvm' }
docker run --rm -it --name podsbx-box @kvm --device /dev/fuse --device /dev/net/tun `
	--security-opt seccomp=unconfined --security-opt apparmor=unconfined --security-opt systempaths=unconfined `
	-e ANTHROPIC_API_KEY -e CLAUDE_CODE_OAUTH_TOKEN -e OPENAI_API_KEY -e PODSBX_RUNTIME `
	-v podsbx-state:/state --mount "type=bind,source=$src,target=$dst" -w $dst $img @args
exit $LASTEXITCODE
