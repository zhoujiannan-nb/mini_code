# MiniCode Omni —— Computer Use 控制台（接管应用窗口）

在 `omni` 分支上新增，不影响 `main`。把原来的摄像头 / 屏幕共享 Demo 升级为
**computer use**：模型看某一个应用窗口的画面，只输出极简 JSON 控制字段，
由宿主机真实执行点击 / 输入 / 按键 / 滚动。

> 摄像头模块已按用户要求**彻底移除**（页面与后端都不再出现 getUserMedia / camera 模式）。

## 两个入口，同一套执行器

| 入口 | 位置 | 说明 |
|---|---|---|
| 控制台页面 | `http://127.0.0.1:7510/omni` | 独立实例（隔离 home），窗口选择 + 实时画面 + 单步/自动循环 |
| 7500 线上实例的插件工具 | `~/.mini_code/plugins/computer-use/` | `cu_windows` / `cu_screen` / `cu_act` / `cu_run`，**零重启热加载** |

两者共用 `examples/plugins/computer-use/engine.py`（截屏 / 动作解析 / SendInput 真实执行）。

## 启动

```powershell
.\omni_demo.ps1
# 1) ssh -N -L 19007:127.0.0.1:9007 gpu8        （gpu8 视觉 vLLM 隧道）
# 2) python engine.py serve --port 9022          （computer-use 引擎）
# 3) mini_code_omni.exe web -p 7510              （控制台，隔离 MINICODE_HOME）
```

浏览器打开：**http://127.0.0.1:7510/omni**

7500 实例的插件安装（不重启 7500）：

```powershell
$dst = "$env:USERPROFILE\.mini_code\plugins\computer-use"
New-Item -ItemType Directory -Force -Path $dst | Out-Null
Copy-Item examples\plugins\computer-use\{plugin.json,adapter.py,engine.py} $dst -Force
# cu.json 写视觉模型端点（默认 http://127.0.0.1:19007/v1, qwen3.8-flash-next）
```

MiniCode 每次构建会话提示词都会重新 `plugin.Load()`，所以新目录会立刻出现在
插件中心并注入 `cu_*` 工具，**无需重启 7500**。

## 控制字段（模型只输出这一个 JSON）

```json
{"action":"click","x":933,"y":325}
{"action":"double_click","x":400,"y":200}
{"action":"right_click","x":10,"y":20}
{"action":"drag","x":100,"y":100,"x2":400,"y2":300}
{"action":"type","text":"Hello 世界"}
{"action":"key","key":"Ctrl+A"}
{"action":"scroll","x":400,"y":300,"dy":-3}
{"action":"wait"}
{"action":"done","summary":"已完成"}
```

坐标是**窗口截图帧**里的像素（用户消息里带帧宽高）；引擎按
`窗口rect × 帧缩放` 反算成屏幕物理像素，再做 `SetCursorPos + SendInput`。
支持 DPI 多屏；测试时把目标窗口放到**副屏**，避免干扰主屏操作。

## 控制台 API（7510）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/omni/status` | 引擎健康 + 视觉模型可达性 |
| GET/PUT | `/api/omni/config` | 改 `engine_url / base_url / model / max_tokens`（不落盘），并推给引擎 |
| GET | `/api/omni/windows` | 枚举可见顶层窗口（hwnd / 标题 / 进程 / rect） |
| POST | `/api/omni/select` | `{"hwnd":123}` 或 `{"window":"Chrome"}` 或 `{"proc":"notepad"}` 接管窗口 |
| POST | `/api/omni/shot` | 截取当前目标窗口一帧 JPEG |
| POST | `/api/omni/step` | `{"prompt":"点击登录","execute":true}` 单步：截屏→模型→执行 |
| POST | `/api/omni/run` | `{"goal":"...","max_steps":8}` 后台自动循环（看→决策→执行→再看） |
| POST | `/api/omni/stop` | 停止自动循环 |
| GET | `/api/omni/state` | 循环状态 / 步骤 / 最近一帧（`?image=1` 带图） |
| GET | `/omni` | Computer Use 控制台页面 |

以上全部是薄代理，转到 `OMNI_ENGINE_URL`（默认 `http://127.0.0.1:9022`）的引擎 HTTP 服务。

## 引擎（engine.py）

- 窗口枚举 `list_windows()`、按 hwnd / 标题片段 / 进程名选择 `find_window()`
- 截屏 `capture_window()`：`PrintWindow(PW_RENDERFULLCONTENT)` 优先，空白帧回退 `ImageGrab`
- 动作解析 `parse_control_json()`（容忍 ```json 围栏和前后废话）
- 真实执行 `execute_action()`：`SetCursorPos` / `SendInput` / `mouse_event`（Unicode 文本可输中文）
- 单步 `Engine.step()`；自动循环 `Engine.start_run()`（`done` 结束、连续 3 次同动作停止、可 `stop`）
- HTTP 服务 `engine.py serve --port 9022`（`/health /windows /select /shot /step /run /stop /state /config`）

## 插件工具（7500）

| 工具 | 作用 |
|---|---|
| `cu_windows` | 列出可见窗口（JSON） |
| `cu_screen` | 截目标窗口 → 存 `shots/screen_<hwnd>.jpg`，供 `read_image` 查看 |
| `cu_act` | 在目标窗口上执行一个控制动作（帧坐标） |
| `cu_run` | 自动循环（看→决策→执行），返回每步动作 + 执行结果 + 截图路径 |

`shots/last.json` 记住最近截图的窗口与帧大小：后续 `cu_act` / `cu_run` 不带窗口
参数时自动复用，并沿用同一 `max_side` 做坐标映射。

## 环境变量

`OMNI_BASE_URL`（默认 `http://127.0.0.1:19007/v1`）、`OMNI_ENGINE_URL`（默认 `http://127.0.0.1:9022`）、
`OMNI_API_KEY`、`OMNI_MODEL`、`OMNI_MAX_TOKENS`、`OMNI_TIMEOUT_SEC`。
插件侧还可写 `cu.json`（同名字段）。

## 测试

```powershell
go test ./config ./web -run 'TestOmni' -count=1
```

`web/omni_test.go` 用一个假引擎覆盖：状态（引擎/模型可达性）、windows 代理、
select/shot/step/run/stop 转发与字段透传、引擎不可达 502、config 推送、页面
**不含摄像头** 且包含 computer-use 必需端点。

真实端到端验证（副屏的 tkinter 测试窗）：

- 真实点击（`click x=293 y=277` → 按钮文字变成 `CLICKED`）
- 真实输入（`type "hello 欧米伽 123"` → 输入框内容一致，Unicode 正常）
- 真实组合键（`Ctrl+A` + `Backspace` 清空输入框）
- 自动循环（`cu_run`：click 输入框 → type → done，模型 3 步 2.9s 完成）
- 单步延迟：模型 530–700ms，总 1.1–1.5s（截屏 40–200ms）

## 安全说明

- 控制台「真实执行动作」勾选框控制 dry-run；`cu_run` 的 `execute=false` 同样只让模型决策不落键鼠。
- 动作只作用于选定窗口（每次执行前 `SetForegroundWindow` 聚焦目标窗口）。
- 无摄像头、无屏幕录制 API，仅截取目标窗口。
- 测试或演示时把目标窗口放到副屏；主屏正在用的应用不会被碰到。
