# Start the MiniCode Omni demo on port 7510 with an isolated MINICODE_HOME.
# Does not touch the live 7500 instance or ~/.mini_code.
param(
  [int]$Port = 7510,
  [int]$TunnelPort = 19007,
  [string]$Remote = "127.0.0.1:9007",
  [string]$Exe = "$PSScriptRoot\build\omni\mini_code_omni.exe",
  [string]$Home2 = "$PSScriptRoot\build\omni\home"
)
$ErrorActionPreference = "Stop"

if (-not (Test-Path $Exe)) {
  Write-Host "building omni binary..."
  Push-Location $PSScriptRoot
  New-Item -ItemType Directory -Force -Path (Split-Path $Exe) | Out-Null
  go build -o $Exe .
  Pop-Location
}
New-Item -ItemType Directory -Force -Path $Home2 | Out-Null

# tunnel: reuse if already listening
$tunnelUp = $false
try {
  $r = Invoke-WebRequest -Uri "http://127.0.0.1:$TunnelPort/v1/models" -TimeoutSec 3 -UseBasicParsing
  if ($r.StatusCode -eq 200) { $tunnelUp = $true }
} catch {}
if (-not $tunnelUp) {
  Start-Process -WindowStyle Hidden -FilePath "ssh.exe" -ArgumentList "-o","ExitOnForwardFailure=yes","-o","ServerAliveInterval=30","-N","-L","${TunnelPort}:${Remote}","gpu8"
  Start-Sleep -Seconds 3
}

# already running on the port?
$up = $false
try {
  $h = Invoke-WebRequest -Uri "http://127.0.0.1:$Port/healthz" -TimeoutSec 3 -UseBasicParsing
  if ($h.StatusCode -eq 200) { $up = $true }
} catch {}
if (-not $up) {
  $env:MINICODE_HOME = $Home2
  $env:OMNI_BASE_URL = "http://127.0.0.1:$TunnelPort/v1"
  $env:OMNI_MODEL = "qwen3.8-flash-next"
  $env:OMNI_API_KEY = "demo"
  Start-Process -WindowStyle Hidden -FilePath $Exe -ArgumentList "web","-p","$Port" -WorkingDirectory $PSScriptRoot
  Start-Sleep -Seconds 3
}
Write-Host "Omni demo: http://127.0.0.1:$Port/omni"
