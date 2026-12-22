# Installs oops for the current user. No administrator rights needed.
$ErrorActionPreference = 'Stop'
$repo = 'dev-adalz/oops'
$arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
$file = "oops-windows-$arch.exe"
$url = if ($env:OOPS_URL) { $env:OOPS_URL } else { "https://github.com/$repo/releases/latest/download" }
$dir = Join-Path $env:LOCALAPPDATA 'Programs\oops'
New-Item -ItemType Directory -Force $dir | Out-Null
$new = Join-Path $dir 'oops.new.exe'
Invoke-WebRequest -UseBasicParsing "$url/$file" -OutFile $new
$sums = Join-Path $dir 'SHA256SUMS'
Invoke-WebRequest -UseBasicParsing "$url/SHA256SUMS" -OutFile $sums
$want = ((Get-Content $sums | Where-Object { $_ -match " $([regex]::Escape($file))$" }) -split ' ')[0]
Remove-Item $sums
if (-not $want -or (Get-FileHash $new -Algorithm SHA256).Hash -ne $want) { Remove-Item $new; throw 'Checksum does not match, nothing installed.' }
Move-Item -Force $new (Join-Path $dir 'oops.exe')
$path = [Environment]::GetEnvironmentVariable('Path', 'User')
if (($path -split ';') -notcontains $dir) { [Environment]::SetEnvironmentVariable('Path', "$path;$dir", 'User') }
Write-Host 'Installed. Open a new terminal and try: oops demo'
