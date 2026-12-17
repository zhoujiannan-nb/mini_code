# Start the MiniCode Omni computer-use console (port 7510) with an isolated
# MINICODE_HOME, plus its local computer-use engine (port 9022).
# Does not touch the live 7500 instance or ~/.mini_code.
param(
  [int]$Port = 7510,
  [int]$EnginePort = 9022,
  [int]$TunnelPort = 19007,
  [string]$Remote = "127.0.0.1:9007",
  [string]$Exe = "$PSScriptRoot\build\omni\mini_code_omni.exe",
  [string]$Home2 = "$PSScriptRoot\build\omni\home",
  [string]$EngineDir = "$PSScriptRoot\examples\plugins\computer-use"
)
$ErrorActionPreference = "Stop"

function Test-Url([string]$url) {
  try {
    $r = Invoke-WebRequest -Uri $url -TimeoutSec 3 -UseBasicParsing
    return $r.StatusCode -eq 200
  } catch { return $false }
}

if (-not (Test-Path $Exe)) {
  Write-Host "building omni binary..."
  Push-Location $PSScriptRoot
  New-Item -ItemType Directory -Force -Path (Split-Path $Exe) | Out-Null
  go build -o $Exe .
  Pop-Location
}
New-Item -ItemType Directory -Force -Path $Home2 | Out-Null

# shared vision-model env for both the engine and the omni console
$env:OMNI_BASE_URL = "http://127.0.0.1:$TunnelPort/v1"
$env:OMNI_ENGINE_URL = "http://127.0.0.1:$EnginePort"
$env:OMNI_MODEL = "qwen3.8-flash-next"
$env:OMNI_API_KEY = "demo"

# 1) tunnel to the gpu8 vision vLLM (9007 -> 19007)
if (-not (Test-Url "http://127.0.0.1:$TunnelPort/v1/models")) {
  Start-Process -WindowStyle Hidden -FilePath "ssh.exe" -ArgumentList "-o","ExitOnForwardFailure=yes","-o","ServerAliveInterval=30","-N","-L","${TunnelPort}:${Remote}","gpu8"
  Start-Sleep -Seconds 3
}

# 2) computer-use engine (HTTP JSON service on 9022)
if (-not (Test-Url "http://127.0.0.1:$EnginePort/health")) {
  Start-Process -WindowStyle Hidden -FilePath "python" -ArgumentList "engine.py","serve","--port","$EnginePort" -WorkingDirectory $EngineDir
  Start-Sleep -Seconds 2
}

# 3) omni console instance (isolated home, port 7510)
if (-not (Test-Url "http://127.0.0.1:$Port/healthz")) {
  $env:MINICODE_HOME = $Home2
  Start-Process -WindowStyle Hidden -FilePath $Exe -ArgumentList "web","-p","$Port" -WorkingDirectory $PSScriptRoot
  Start-Sleep -Seconds 3
}
Write-Host "Omni computer-use console: http://127.0.0.1:$Port/omni  (engine :$EnginePort)"
