# Start the MiniCode Omni session agent client on its dedicated port 7501 with
# an isolated MINICODE_HOME, plus the local computer-use engine (port 9022).
# The browser UI uses a WebSocket session to the gpu8 sidecar (9011); the
# optional 19007 tunnel/model config remains only for the legacy /live/* API.
# Port 7500 is left alone: it belongs to the separately running main branch.
# Never kills an unknown process already listening on the requested port.
param(
  [int]$Port = 7501,
  [int]$EnginePort = 9022,
  [int]$TunnelPort = 19007,
  [string]$Remote = "127.0.0.1:9007",
  [string]$Sidecar = "http://115.231.162.180:9011",
  [string]$Exe = "$PSScriptRoot\build\omni\mini_code_omni.exe",
  [string]$Home2 = "$PSScriptRoot\build\omni\home7501",
  [string]$EngineDir = "$PSScriptRoot\examples\plugins\computer-use"
)
$ErrorActionPreference = "Stop"

function Test-Url([string]$url) {
  try {
    $r = Invoke-WebRequest -Uri $url -TimeoutSec 3 -UseBasicParsing
    return $r.StatusCode -eq 200
  } catch { return $false }
}

function Get-PortOwner([int]$p) {
  try {
    $c = Get-NetTCPConnection -State Listen -LocalPort $p -ErrorAction Stop | Select-Object -First 1
    if (-not $c) { return $null }
    return (Get-CimInstance Win32_Process -Filter "ProcessId=$($c.OwningProcess)" -ErrorAction Stop)
  } catch { return $null }
}

$needBuild = -not (Test-Path $Exe)
if (-not $needBuild) {
  $newestSource = Get-ChildItem -Path $PSScriptRoot -Recurse -File -Include *.go,go.mod,go.sum |
    Sort-Object LastWriteTimeUtc -Descending | Select-Object -First 1
  if ($newestSource -and $newestSource.LastWriteTimeUtc -gt (Get-Item $Exe).LastWriteTimeUtc) {
    $needBuild = $true
  }
}
if ($needBuild) {
  Write-Host "building omni binary..."
  Push-Location $PSScriptRoot
  New-Item -ItemType Directory -Force -Path (Split-Path $Exe) | Out-Null
  try {
    go build -o $Exe .
    if ($LASTEXITCODE -ne 0) { throw "go build failed" }
  } finally { Pop-Location }
}

# If the requested port is occupied, it must already be our new session UI.
# In particular, never touch the main branch's separately running 7500 instance.
$listener = Get-PortOwner $Port
if ($listener) {
  $pageOk = $false
  try {
    $r = Invoke-WebRequest -Uri "http://127.0.0.1:$Port/omni" -TimeoutSec 3 -UseBasicParsing
    $pageOk = ($r.StatusCode -eq 200 -and $r.Content -match 'api/omni/session/state')
  } catch {}
  if (-not $pageOk) {
    Write-Host ("Port {0} is occupied by another program: PID {1} {2}" -f $Port, $listener.ProcessId, $listener.Name)
    Write-Host "It is not the new Omni session instance. Close it first; this script does not kill unknown processes."
    exit 1
  }
  Write-Host "New Omni session UI is already running: http://127.0.0.1:$Port/omni"
  exit 0
}
New-Item -ItemType Directory -Force -Path $Home2 | Out-Null

# isolated config: vision-capable model (vLLM behind the 19007 tunnel)
$cfgPath = Join-Path $Home2 "config.json"
if (-not (Test-Path $cfgPath)) {
  @{
    plugin_repo = ""
    max_workers = 2
    web_port = $Port
    model = @{
      provider = "vllm"; base_url = "http://127.0.0.1:$TunnelPort/v1"; api_key = "demo"
      model_name = "qwen3.8-flash-next"; max_tokens = 4096; context_window = 262144
      temperature = 0; top_p = 0; reserve_tokens = 0
    }
    default_model = "qwen3.8-flash-next"
    models = @(@{
      name = "qwen3.8-flash-next"; provider = "vllm"; base_url = "http://127.0.0.1:$TunnelPort/v1"
      api_key = "demo"; model_name = "qwen3.8-flash-next"; max_tokens = 4096
      context_window = 262144; temperature = 0; top_p = 0; reserve_tokens = 0
    })
  } | ConvertTo-Json -Depth 6 | ForEach-Object { [System.IO.File]::WriteAllText($cfgPath, $_, (New-Object System.Text.UTF8Encoding($false))) }
}

# shared vision-model env for the engine and the omni console
$env:OMNI_BASE_URL = "http://127.0.0.1:$TunnelPort/v1"
$env:OMNI_ENGINE_URL = "http://127.0.0.1:$EnginePort"
$env:OMNI_MODEL = "qwen3.8-flash-next"
$env:OMNI_API_KEY = "demo"
$env:OMNI_SIDECAR = $Sidecar

# 1) legacy tunnel to the gpu8 vision vLLM (9007 -> 19007); the new session
#    UI does not use this path (frames/instructions go over OMNI_SIDECAR).
if (-not (Test-Url "http://127.0.0.1:$TunnelPort/v1/models")) {
  Start-Process -WindowStyle Hidden -FilePath "ssh.exe" -ArgumentList "-o","ExitOnForwardFailure=yes","-o","ServerAliveInterval=30","-N","-L","${TunnelPort}:${Remote}","gpu8"
  Start-Sleep -Seconds 3
}

# 2) computer-use engine (HTTP JSON service on 9022)
if (-not (Test-Url "http://127.0.0.1:$EnginePort/health")) {
  Start-Process -WindowStyle Hidden -FilePath "python" -ArgumentList "engine.py","serve","--port","$EnginePort" -WorkingDirectory $EngineDir
  Start-Sleep -Seconds 2
}

# 3) omni session client (isolated home, dedicated port 7501)
$env:MINICODE_HOME = $Home2
Start-Process -WindowStyle Hidden -FilePath $Exe -ArgumentList "web","-p","$Port" -WorkingDirectory $PSScriptRoot
Start-Sleep -Seconds 3
Write-Host "Omni session client: http://127.0.0.1:$Port/omni  (engine :$EnginePort, sidecar $Sidecar)"
