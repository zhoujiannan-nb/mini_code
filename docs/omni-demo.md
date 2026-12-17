# MiniCode Omni —— 摄像头 / 屏幕共享视觉输入 Demo

在 `omni` 分支上新增，不影响 `main`（7500 端口线上实例）的任何行为。
Demo 独立运行在 **7510** 端口，使用隔离配置目录 `MINICODE_HOME=build/omni/home`。

## 启动

```powershell
# 1) 通过 SSH 隧道把 gpu8 上的视觉 vLLM(9007) 映射到本机 19007
ssh -N -L 19007:127.0.0.1:9007 gpu8

# 2) 启动 omni 实例（独立 home，7510 端口）
$env:MINICODE_HOME = "D:\project_ai\mini_code\build\omni\home"
$env:OMNI_BASE_URL = "http://127.0.0.1:19007/v1"
$env:OMNI_MODEL    = "qwen3.8-flash-next"
$env:OMNI_API_KEY  = "demo"
.\build\omni\mini_code_omni.exe web -p 7510
```

或直接运行 `.\omni_demo.ps1`（自动拉起隧道 + 实例）。

浏览器打开：**http://127.0.0.1:7510/omni**

## 功能

### 1. 摄像头（`GET /omni` 左栏，getUserMedia）
每 N 秒抓一帧降采样 JPEG → `POST /api/omni/frame {"mode":"camera"}` → 后端转发给
视觉模型 → 返回 1–2 句中文即时描述（"拍到的即刻描述"）。

### 2. 屏幕共享（`GET /omni` 右栏，getDisplayMedia）
抓当前屏幕帧 → `POST /api/omni/frame {"mode":"screen","prompt":"...","width":..,"height":..}` →
模型只输出**极简 JSON 控制字段**：

```json
{"action":"click","x":933,"y":325}
{"action":"double_click","x":400,"y":200}
{"action":"right_click","x":10,"y":20}
{"action":"type","text":"Hello"}
{"action":"key","key":"Enter"}
{"action":"scroll","x":400,"y":300,"dy":-3}
{"action":"wait"}
{"action":"done","summary":"已完成"}
```

后端会解析字段（容忍 ```json 围栏或前后废话），前端按钮 `下发执行` 调用
`POST /api/omni/control/execute`。**Demo 阶段只在本页面内执行**（落在"页面内演示输入区"：
click 显示落点并记住为 target，type 填充文本框，key 记录按键；scroll/wait/done 只确认），
**不会触碰操作系统键鼠 / SendInput**。真实执行层（SendInput / xdotool）留作后续接入点。

### 三个 API

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/omni/status` | 视觉服务可达性 + 模型名 |
| GET/PUT | `/api/omni/config` | 运行时改 `base_url` / `model` / `max_tokens`（不落盘） |
| POST | `/api/omni/frame` | `{"mode":"camera"|"screen","image":"data:image/jpeg;base64,...","prompt":"...","width":W,"height":H}` |
| POST | `/api/omni/control/execute` | 执行（demo：页面内演示输入区）解析后的控制 JSON |
| GET | `/omni` | 独立 Demo 页面（摄像头 + 屏幕共享 + 事件流 + 指标） |

环境变量：`OMNI_BASE_URL`、`OMNI_API_KEY`、`OMNI_MODEL`、`OMNI_MAX_TOKENS`、`OMNI_TIMEOUT_SEC`。

## 配置隔离

`config.GetConfigDir()` 支持 `MINICODE_HOME`：设置后配置/user-data/db/插件/日志全部写入该目录，
未设置时行为与原来完全一致（`~/.mini_code`）。因此线上 7500 实例的配置与数据库不受影响。

## 测试

```powershell
go test ./config ./web -count=1
```
`web/omni_test.go` 覆盖：控制 JSON 解析、frame 转发（system/user/image_url/鉴权/模型名）、
camera 模式不产生 action、输入校验、demo 执行器语义（click→target→type）、页面/状态接口。
