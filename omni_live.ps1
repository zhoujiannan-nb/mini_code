# Start the MiniCode Omni live video-stream agent client (port 7501) with an
# isolated MINICODE_HOME, plus its local computer-use engine (port 9022) and
# the gpu8 vision tunnel (19007 -> 9007).
# Does not touch the live 7500 instance or ~/.mini_code.
param(
  [int]$Port = 7501,
  [int]$EnginePort = 9022,
  [int]$TunnelPort = 19007,
  [string]$Remote = "127.0.0.1:9007",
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

if (-not (Test-Path $Exe)) {
  Write-Host "building omni binary..."
  Push-Location $PSScriptRoot
  New-Item -ItemType Directory -Force -Path (Split-Path $Exe) | Out-Null
  go build -o $Exe .
  Pop-Location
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

# 3) omni live client instance (isolated home, port 7501)
if (-not (Test-Url "http://127.0.0.1:$Port/healthz")) {
  $env:MINICODE_HOME = $Home2
  Start-Process -WindowStyle Hidden -FilePath $Exe -ArgumentList "web","-p","$Port" -WorkingDirectory $PSScriptRoot
  Start-Sleep -Seconds 3
}
Write-Host "Omni live client: http://127.0.0.1:$Port/omni  (engine :$EnginePort)"
