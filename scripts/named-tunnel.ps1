# Give this Windows PC a stable claude-remote URL (a Cloudflare named tunnel),
# installing or upgrading claude-remote from the latest GitHub release.
#
#   & ([scriptblock]::Create((irm https://raw.githubusercontent.com/ducnhd/claude-remote/master/scripts/named-tunnel.ps1))) -Tunnel claude-remote-win -Hostname win.example.com
#
# The tunnel is created (and its DNS record added) if it does not exist yet.
# Its token never leaves this machine: cloudflared fetches it with the
# certificate `cloudflared tunnel login` saves after you approve in the browser.
param(
    [Parameter(Mandatory)] [string] $Tunnel,
    [Parameter(Mandatory)] [string] $Hostname,
    [string] $Repo = 'ducnhd/claude-remote'
)
$ErrorActionPreference = 'Stop'

$bin = Join-Path $HOME 'bin'
$exe = Join-Path $bin 'claude-remote.exe'
$data = Join-Path $HOME '.claude-remote'
$configPath = Join-Path $data 'config.json'

# --- cloudflared ---------------------------------------------------------
function Find-Cloudflared {
    $c = (Get-Command cloudflared -ErrorAction SilentlyContinue).Source
    if ($c) { return $c }
    foreach ($p in @("${env:ProgramFiles(x86)}\cloudflared\cloudflared.exe", "$env:ProgramFiles\cloudflared\cloudflared.exe")) {
        if (Test-Path $p) { return $p }
    }
    return $null
}
$cf = Find-Cloudflared
if (-not $cf) {
    winget install --id Cloudflare.cloudflared --silent --accept-package-agreements --accept-source-agreements
    $cf = Find-Cloudflared
    if (-not $cf) { throw 'cloudflared not found after winget install: open a new terminal and run this again' }
}

if (-not (Test-Path (Join-Path $HOME '.cloudflared\cert.pem'))) {
    Write-Host 'Approve cloudflared in the browser (pick your zone)...'
    & $cf tunnel login
    if ($LASTEXITCODE -ne 0) { throw 'cloudflared tunnel login failed' }
}

$names = (& $cf tunnel list --output json 2>$null | ConvertFrom-Json) | ForEach-Object { $_.name }
if ($names -notcontains $Tunnel) {
    & $cf tunnel create $Tunnel
    if ($LASTEXITCODE -ne 0) { throw "cannot create tunnel $Tunnel" }
    & $cf tunnel route dns $Tunnel $Hostname
    if ($LASTEXITCODE -ne 0) { throw "cannot route $Hostname to $Tunnel" }
}
$token = (& $cf tunnel token $Tunnel 2>$null | Select-Object -Last 1).Trim()
if (-not $token) { throw "no token for tunnel $Tunnel" }

# --- claude-remote from the latest release ------------------------------
$release = Invoke-RestMethod "https://api.github.com/repos/$Repo/releases/latest"
$asset = $release.assets | Where-Object { $_.name -like '*_windows_amd64.zip' } | Select-Object -First 1
if (-not $asset) { throw "no Windows build in release $($release.tag_name)" }
$tmp = Join-Path ([IO.Path]::GetTempPath()) ("claude-remote-" + [guid]::NewGuid())
New-Item -ItemType Directory -Force $tmp | Out-Null
$zip = Join-Path $tmp $asset.name
Invoke-WebRequest $asset.browser_download_url -OutFile $zip
Expand-Archive $zip -DestinationPath $tmp
$src = Get-ChildItem $tmp -Directory | Select-Object -First 1

New-Item -ItemType Directory -Force $bin | Out-Null
# Windows will not overwrite a running exe: stop the task and the server.
cmd /c "schtasks /End /TN claude-remote >nul 2>&1"
Get-Process claude-remote -ErrorAction SilentlyContinue |
    Where-Object { $_.Path -eq $exe } |
    Stop-Process -Force -ErrorAction SilentlyContinue
for ($i = 0; ; $i++) {
    try { Copy-Item (Join-Path $src.FullName 'claude-remote.exe') $exe -Force; break }
    catch { if ($i -ge 10) { throw "cannot replace $exe (still running?): $_" }; Start-Sleep -Seconds 1 }
}
$static = Join-Path $bin 'static'
New-Item -ItemType Directory -Force $static | Out-Null
Copy-Item (Join-Path $src.FullName 'static\*') $static -Recurse -Force
Remove-Item $tmp -Recurse -Force

# --- config --------------------------------------------------------------
New-Item -ItemType Directory -Force $data | Out-Null
$config = if (Test-Path $configPath) { Get-Content $configPath -Raw | ConvertFrom-Json } else { [pscustomobject]@{} }
$config | Add-Member -Force -NotePropertyName tunnel -NotePropertyValue ([pscustomobject]@{ mode = 'named'; hostname = $Hostname; token = $token })
# UTF-8 without a BOM: Go's JSON decoder rejects one.
[IO.File]::WriteAllText($configPath, ($config | ConvertTo-Json -Depth 10), (New-Object Text.UTF8Encoding $false))

# A secret already there keeps paired phones paired; setup would replace it.
if (-not (Test-Path (Join-Path $data 'secret.key'))) { & $exe setup }
& $exe install
if ($LASTEXITCODE -ne 0) { throw 'claude-remote install failed' }
Start-Sleep -Seconds 5
& $exe doctor
Write-Host ''
Write-Host "Phone URL: https://$Hostname   (pair once with: $exe qr)"
