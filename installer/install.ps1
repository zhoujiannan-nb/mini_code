$ErrorActionPreference = 'Stop'
$src = Split-Path -Parent $MyInvocation.MyCommand.Path
$exeSrc = Join-Path $src 'mini_code.exe'
if (-not (Test-Path $exeSrc)) {
    Write-Host '安装包不完整: 找不到 mini_code.exe' -ForegroundColor Red
    exit 1
}

$target = 'D:\mini_code-work\MiniCode'
New-Item -ItemType Directory -Force -Path $target | Out-Null

$exeDst = Join-Path $target 'mini_code.exe'
Get-Process mini_code -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $exeDst } | Stop-Process -Force
Start-Sleep -Milliseconds 500

Copy-Item $exeSrc $exeDst -Force
Write-Host "已安装到 $target" -ForegroundColor Green

$desktop = [Environment]::GetFolderPath('Desktop')
$lnk = Join-Path $desktop 'MiniCode.lnk'
$ws = New-Object -ComObject WScript.Shell
$sc = $ws.CreateShortcut($lnk)
$sc.TargetPath = Join-Path $target 'mini_code.exe'
$sc.Arguments = 'desktop'
$sc.WorkingDirectory = $target
$sc.IconLocation = (Join-Path $target 'mini_code.exe') + ',0'
$sc.Description = 'MiniCode Agent'
$sc.Save()
Write-Host "桌面快捷方式已创建: $lnk" -ForegroundColor Green

$cfgDir = Join-Path $env:USERPROFILE '.mini_code'
New-Item -ItemType Directory -Force -Path $cfgDir | Out-Null
$cfgPath = Join-Path $cfgDir 'config.json'

$model = [ordered]@{
    name           = 'qwen3.8-flash-next'
    provider       = 'vllm'
    base_url       = 'http://ubasic.yuanshi-sec.com:5708/proxy/model/qwen3.8-flash-next-g8'
    api_key        = 'sk-6d7bc115d07dee9582cd5da0080855f2'
    model_name     = 'qwen3.8-flash-next'
    max_tokens     = 32768
    context_window = 262144
    temperature    = 0
    top_p          = 0
    reserve_tokens = 0
}

if (Test-Path $cfgPath) {
    $cfg = Get-Content $cfgPath -Raw | ConvertFrom-Json
    if (-not $cfg.models) { $cfg | Add-Member -NotePropertyName models -NotePropertyValue @() }
    $models = @($cfg.models)
    $hit = $models | Where-Object { $_.name -eq $model.name }
    if ($hit) {
        foreach ($k in $model.Keys) { $hit.$k = $model[$k] }
    } else {
        $models += [pscustomobject]$model
    }
    $cfg.models = $models
    if (-not $cfg.default_model) { $cfg | Add-Member -NotePropertyName default_model -NotePropertyValue $model.name -Force }
    if (-not $cfg.web_port) { $cfg | Add-Member -NotePropertyName web_port -NotePropertyValue 7500 -Force }
} else {
    $cfg = [pscustomobject][ordered]@{
        models        = @([pscustomobject]$model)
        default_model = $model.name
        web_port      = 7500
    }
}
$cfg | ConvertTo-Json -Depth 10 | Set-Content $cfgPath -Encoding UTF8
Write-Host "默认模型已写入: $cfgPath" -ForegroundColor Green

$running = Get-Process mini_code -ErrorAction SilentlyContinue | Where-Object { $_.Path -ne $exeDst }
if ($running) {
    Write-Host '检测到已有 MiniCode 在运行(旧位置), 跳过启动避免端口冲突; 关掉旧的后用桌面快捷方式启动新装版本' -ForegroundColor Yellow
} else {
    Start-Process $exeDst -ArgumentList 'desktop' -WorkingDirectory $target
    Write-Host '安装完成, MiniCode 已启动' -ForegroundColor Green
}
