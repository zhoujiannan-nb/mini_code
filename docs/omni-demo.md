# MiniCode Omni —— 实时视频流 Computer-Use Agent

在 `omni` 分支上新增，不影响 `main`。核心是一个**常驻视频流 + 文本指令触发**的电脑操作 Agent：

- 一个新的 MiniCode 客户端（独立构建、占 **7501** 端口、隔离 `MINICODE_HOME`）切换到支持视频输入的模型（gpu8 上的 `qwen3.8-flash-next`，经 19007 隧道到 9007）；
- Agent 端以 ~10fps 抓取**用户自己**的 Chrome 窗口画面（非无头、可见真实窗口、复用已登录 profile），缩成一帧并**叠加 0–1000 坐标参考网格**后持续推给 gpu8 侧视频编码服务（sidecar）；
- 流一直在喂，但**模型只在收到文本指令时才被调用**：文本指令 → 取最新帧 → 模型输出一个极简 JSON 动作 → 宿主机真实执行 → 再看最新帧，直到 `done`；
- 指令完成后（或还没有指令时）持续输出**等待信号**；等待产生的 KV 缓存按 **16 个 token 为一组**丢弃，避免占满上下文。

> 旧的 7510 摄像头 / 屏幕共享控制台已按要求删除。

## 两个入口，同一套执行器

| 入口 | 位置 | 说明 |
|---|---|---|
| 实时 Agent 控制台 | `http://127.0.0.1:7501/omni` | 独立实例（隔离 home）+ 实时画面 + 一句话指令 + 等待心跳/步骤日志 |
| 插件工具 | `~/.mini_code/plugins/computer-use/` | `cu_live` / `cu_task`（以及原有 `cu_windows` / `cu_screen` / `cu_act` / `cu_run`），配合 7501 客户端使用 |

两者共用 `examples/plugins/computer-use/engine.py`（抓窗 / 动作执行）与 `live.py`（视频流 / 侧车 / Agent / 等待心跳）。

## 启动

```powershell
.\omni_live.ps1
# 1) ssh -N -L 19007:127.0.0.1:9007 gpu8        （gpu8 视觉 vLLM 隧道）
# 2) python engine.py serve --port 9022          （computer-use 引擎 + 实时视频流服务）
# 3) mini_code_omni.exe web -p 7501              （实时 Agent 客户端，隔离 MINICODE_HOME）
```

浏览器打开：**http://127.0.0.1:7501/omni**

- 点「打开我的 Chrome（可见）」→ `POST /api/omni/live/browser`
- 点「启动视频流」→ `POST /api/omni/live/start`
- 输入一句话指令 → `POST /api/omni/live/task`

脚本只启动缺失的组件（端口探测），不会碰 7500 线上实例和 `~/.mini_code`。
7501 客户端的视觉模型配置在 `build\omni\home7501\config.json`（`vllm` / `http://127.0.0.1:19007/v1` / `qwen3.8-flash-next`）。

## 实时视频流是怎么工作的

1. **常驻流** `LiveStream`（`live.py`）：独立线程 ~10fps 用 `PrintWindow(PW_RENDERFULLCONTENT)` 抓目标窗口 → 缩到最长边 1080 → 用 `draw_reference_grid()` 叠 0–1000 参考网格（每 100 单位一条细线，顶端黄色数字=横坐标、左端青色数字=纵坐标）→ JPEG → `POST /streams/desktop-live/frame` 推给 sidecar。
2. **侧车门控编码**：sidecar（`http://115.231.162.180:9011`，`/streams`、`/streams/{id}`、`/streams/{id}/frame`、`/streams/{id}/ask`）按静态/变化阈值与 `max_encode_fps` 决定是否重编码，`frame_tokens=448`（约 432–437 个视觉 token），保证模型始终拿到**最新帧**。
3. **空闲不调模型**：没有文本指令时一次 LLM 调用都不发，只有抓帧与推帧。
4. **文本指令才行动**：`/live/task` 启动 `LiveAgent` 循环——`ask_fresh()` 等常驻流自己编码出一帧「动作之后」的新关键帧（轮询 sidecar `keyframe.last.ts`，不再手动 push）→ sidecar `/ask`（~320–650ms）→ 解析一个 JSON 动作 → `execute_action()` 真实 `SetCursorPos + SendInput` → 下一步。
5. **完成后待命**：`LiveAgent` 回到 `待命`，视频流继续推；`WaitHeartbeat` 每 2s 产生一次 waiting 信号，事件流 `/live/events` 可观测。

### 秒级响应优化（第 3 轮）

目标：视频流 10fps 输入，每步响应压到秒级。定位到的瓶颈与处理：

| 旧开销 | 处理 | 节省 |
|---|---|---|
| 每步 `push_now()` 手动抓帧+上传 178–255ms，再等编码 ~130ms | `ask_fresh()` 改为 `wait_fresh()`：动作后只轮询 sidecar 的 `keyframe.last.ts`，等常驻流自己编码出更新时间戳的关键帧（实测 scroll 后 149–299ms 就有新关键帧）；仅当 0.9s 内没有新帧才手工 `push_now()` 兜底 | ~300ms/步 |
| `bring_to_front()` 无条件 sleep ~170ms | 已是前台且不要求 maximize 直接返回；末尾 sleep 0.12→0.03 | ~140ms/动作 |
| 每步固定 `settle=380ms`；各阶段还有 0.6–0.8s 的固定 sleep | 默认 `settle_ms` 380→120；动作后由 `wait_fresh()` 负责“等到画面变新”，其余固定 sleep 压到 40–120ms（`_open_box` 0.06、点赞确认后 0.05、`_finish_comment` 0.12/0.25） | ~250–600ms/步 |
| `max_encode_fps=5.0`、`max_interval=0.6`、`push_fps=8.0` | 默认值改为 `max_encode_fps=8.0`、`max_interval=0.25`（静默画面也 250ms 内有一帧新关键帧）、`push_fps=10.0`；`ensure_stream()` 三者任一不一致就重建侧车流 | 保证新帧等得到 |

实测单步拆解（真实知乎首页窗口，测试脚本 `bench_step.py`）：执行动作 `exec_ms` 95–144ms，等新关键帧 `fresh_ms` 149–299ms，模型 `ask_ms` 510–603ms（vLLM `latency_s` 0.38–0.60s，含 50–65ms RTT）——单步合计约 **0.8–1.0s**，整步数据记录在每步的 `exec.exec_ms` 与 `fresh_ms` 字段里。

其他稳定性处理：

- **页面判定**：`_on_zhihu_feed()` 要求窗口标题同时含「知乎」和「首页」，否则判定不在信息流页并导航回 `https://www.zhihu.com/`（从文章详情页起步也不会误判“已在目标页面”）。
- **导航**：优先 `os.startfile(url)` 让已在运行的用户 Chrome 直接打开该 URL（0.5–0.9s，复用登录态）；标题未变化时才退回 Ctrl+L / 输入 URL / Enter 的按键路径。
- **坏帧过滤** `_frame_looks_real()`：全黑（PrintWindow 抓到隐藏/最小化窗口）或近全白（空白页面/桌面锁定，平均亮度>235 且 80% 以上像素接近纯白）的帧不推给模型；PrintWindow 黑帧时先用同一矩形的真实抓屏兜底。
- **窗口消失即停流**：抓帧连续失败 ≥8 次且目标窗口句柄确实失效 → `window_gone=true`、停流、停 sidecar 流、Agent 立即中止，不再盲操作。
- **点赞二次确认**：点击后校验“已赞同/蓝色高亮”若为“否”，等 0.28s 让新关键帧出来再校验一次，避免刚点上就因为重绘延迟而认定失败、又滚走换一条。

### 固定窗口 / 固定控制矩形

为让「视觉坐标 → 屏幕像素」映射稳定，被操控的 Chrome 窗口每次都被约束到固定尺寸并停靠在副屏固定位置：

- `FIXED_WIN_W=1000`、`FIXED_WIN_H=1240`（env `OMNI_WIN_W` / `OMNI_WIN_H`）
- 控制矩形 `rect_frame = [2880, 163, 3880, 1403]`（副屏起点 `SECOND_SCREEN_X=2880, SECOND_SCREEN_Y=163`，env `OMNI_SCREEN_X/Y`），帧 871×1080
- `LiveStream.start()` 每次先 `constrain_window()`；执行动作时 `fixed_rect=True`，直接用这帧对应的矩形反算屏幕坐标，不重读可能被移动过的窗口 rect

测试/演示只碰副屏，主屏上正在用的应用不会被碰到。

## 控制字段（模型只输出这一个 JSON）

坐标是 **0–1000 归一化整数**（不是像素）：`x=0` 最左、`x=1000` 最右；`y=0` 最上、`y=1000` 最下。网格刻度与 `execute_action(..., coord_space="norm1000")` 使用同一套语义。

```json
{"action":"click","x":100,"y":160,"tag":"like"}
{"action":"click","x":280,"y":955,"tag":"comment"}
{"action":"click","x":788,"y":942,"tag":"publish"}
{"action":"scroll","x":435,"y":594,"dy":4}
{"action":"type","text":"写得不错，学习了"}
{"action":"key","key":"Ctrl+Enter"}
{"action":"wait"}
{"action":"done","summary":"已点赞 2/2 个；评论已发布"}
```

- 所有动作都校验目标窗口仍然存活（`alive()`）：窗口被关闭/不可见立即中止并停流。
- 点赞/评论按阶段用「问→点→再问一次画面校验」循环，避免盲点。
- 评论阶段不携带点赞动作历史，并显式提示「评论气泡图标在『赞同』右侧（x≈260–360）」，误点到左列（x<200）会被判定为点错并重试，另有确定性候选坐标回退。

## 等待信号与 16-token 分组丢弃

- `WAIT_TOKEN_GROUP = 16`，填充 token 串 `待`。
- `WaitHeartbeat`（默认 2s 一次，env `OMNI_WAIT_INTERVAL`）在 Agent 空闲/任务完成时产出一次 waiting 信号：同一时刻只有 **1 组 16 个 token** 在途，新组到达时旧组立即丢弃（`dropped_groups` / `dropped_tokens` 累加，`kept_tokens` 恒为 16）。
- 通过 `GET /api/omni/live/events?since=<seq>` 可看到 `waiting` 事件与最新 `waiting{interval_s, ticks, wait_tokens_emitted, dropped_groups, dropped_tokens, kept_tokens, last, age_s}`。

## API（7501 客户端 → 引擎 9022）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/omni/live/state` | 视频流状态 + Agent 状态 + 步骤 + 结果 + 等待心跳 |
| GET | `/api/omni/live/events?since=N` | 事件流（`task` / `waiting`），以及最新 waiting 统计 |
| GET | `/api/omni/live/frame` | 最新一帧 JPEG（带网格；流未启动时回退到一次截图） |
| POST | `/api/omni/live/browser` | 打开**用户自己的** Chrome profile（可见窗口）并导航（默认知乎） |
| POST | `/api/omni/live/start` | 启动视频流（可传 `hwnd/window/…`；默认自动选 Chrome 窗口并约束到固定矩形） |
| POST | `/api/omni/live/task` | 一句话指令：`{"instruction":"打开我的知乎刷下，点2个赞并评论"}`（可带 `comment_text`/`like_target`/`max_steps`/`url`/`nav_url`/`execute`） |
| POST | `/api/omni/live/abort` | 中止当前任务（保留视频流） |
| POST | `/api/omni/live/stop` | 停止任务与视频流 |
| GET | `/api/omni/processes?limit=N` | 进程列表（PID/名称/内存，用于验证客户端与引擎进程） |
| GET | `/omni` | 实时 Agent 控制台页面 |

同时保留原有的静态控制台代理：`/api/omni/{status,config,windows,select,shot,step,run,stop,state}`。

全部是薄代理，转发到 `OMNI_ENGINE_URL`（默认 `http://127.0.0.1:9022`）的引擎。

## 指令模式

`/live/task` 按指令内容选择执行方式：

- **社交流（知乎 / 含“点赞 N 个”“评论”）**：`_loop` 分阶段——`打开页面` → `刷一刷`（确定性滚动 2 次，无模型开销）→ `点赞 N 个`（每步：问→click→校验“已赞同/蓝色高亮”）→ `评论`（找气泡图标→校验输入框展开→`type` 文本→`Ctrl+Enter`→校验发布，失败则让模型找“发布”按钮再校验）。
- **通用指令**（其它任意一句话，如“打开百度搜上海天气并回车”）：`_run_generic` 每步把「用户指令 + 最近动作」交给模型，输出 `click/scroll/type/key/wait/done` 之一；`done` 即结束，连续 3 次相同动作或达到 `max_steps` 自动停止。

## 插件工具（零重启热加载）

安装到任意 MiniCode 实例（含 7500 线上实例，无需重启）：

```powershell
$dst = "$env:USERPROFILE\.mini_code\plugins\computer-use"
New-Item -ItemType Directory -Force -Path $dst | Out-Null
Copy-Item examples\plugins\computer-use\{plugin.json,adapter.py,engine.py,live.py} $dst -Force
```

| 工具 | 作用 |
|---|---|
| `cu_live` | 打开/聚焦用户可见 Chrome 并启动常驻视频流（`url` 可选），返回流状态（帧率、帧尺寸、控制矩形、等待心跳） |
| `cu_task` | 一句话实时任务：`{"instruction":"打开我的知乎刷下，点2个赞并评论"}` → 复用常驻流执行并等待结果，返回 `result`（`done/summary/likes/commented/elapsed_s`）与逐步 `steps` |

## 环境变量

`OMNI_ENGINE_URL`（默认 `http://127.0.0.1:9022`）、`OMNI_SIDECAR`（默认 `http://115.231.162.180:9011`）、
`OMNI_BASE_URL`（默认 `http://127.0.0.1:19007/v1`）、`OMNI_API_KEY`、`OMNI_MODEL`、`OMNI_MAX_TOKENS`、`OMNI_TIMEOUT_SEC`、
`OMNI_WIN_W`、`OMNI_WIN_H`、`OMNI_SCREEN_X`、`OMNI_SCREEN_Y`、`OMNI_WAIT_INTERVAL`、`OMNI_CHROME`、`OMNI_CHROME_PROFILE`。

## 测试

```powershell
go test ./web -run 'TestOmni' -count=1
```

`web/omni_test.go` 用假引擎覆盖：状态 / 窗口 / 选窗 / 单步 / 循环代理、live 端点（state/events/frame/start/task/stop/abort/browser）转发与 RawQuery 透传、引擎不可达 502、config 推送、页面包含实时视频流必需端点且无摄像头。

真实端到端验证（副屏真实 Chrome 窗口，知乎已登录）：

| 轮次 | 结果 | 耗时 | 步数 | 备注 |
|---|---|---|---|---|
| 第 1 轮 | 点赞 2/2，评论未确认（`commented:false`） | 23.06s | 18 | 评论阶段复用了点赞坐标 (100,315)，误点左列，未打开评论框 |
| 第 2 轮（修复后） | 点赞 2/2 + 评论已发布（`commented:true`） | 14.51s | 13 | 单步 ask 320–650ms，校验类 ask ~330ms |
| 第 3 轮（延迟优化后） | 单步降到 ~0.95s（优化前 ~1.9s/步）；整任务验证被桌面锁定打断 | — | — | 见下方「第 3 轮实测」 |

第 3 轮实测（真实知乎窗口，测试脚本逐步计时）：

- 动作执行 `exec_ms`：95–144ms（click/scroll，含 `bring_to_front` 快路径）
- 等常驻流新关键帧 `fresh_ms`：149–299ms（scroll 后 149/242/273/299ms）；仅静默画面走到 0.9s 超时才手工 push
- 模型 `ask_ms`：510–603ms（定位/描述类 200 token），校验类（8 token）320–380ms
- 结论：**单步 0.8–1.0s**，整步（定位→点击→校验→下一步）在秒级

第 3 轮遇到的两个真实环境问题（均已加防护）：

1. 任务从**文章详情页**起步，标题也含「知乎」，旧判定误认为已在信息流 → 修 `_on_zhihu_feed()`（要求含「首页」）。
2. 运行中桌面被系统锁屏：抓到的帧变成一张近全白的空白页（平均亮度 242、92% 像素接近纯白），模型如实回答“画面一片空白”，点赞/评论自然全部落空。已加 `_frame_looks_real()` 过滤坏帧，并在文档中注明此环境限制。

第 2 轮关键步骤（0–1000 归一化坐标）：

1. `刷一刷`：scroll ×2（确定性）
2. `点赞`：click (100,160) → 校验“是”；click (100,260) → 校验“是”
3. `评论`：click (280,955)（气泡图标）→ 校验“是”（评论框展开）
4. `评论`：`type "写得不错，学习了"` + `Ctrl+Enter` → 校验“否”
5. `评论`：click (788,942)（发布按钮）→ 校验“是” → `commented:true`

等待心跳实测：`/api/omni/live/events` 返回 waiting 事件，`group_size=16`，`dropped_tokens` 每 tick 递增 16，`dropped_groups` 同步递增，`kept_tokens` 保持 16。

## 安全说明

- 被操控的是**用户自己的真实 Chrome**（可见窗口，非无头，复用已登录 profile），不新建隔离浏览器。
- 只抓目标窗口；测试窗口约束在副屏固定矩形，不去碰主屏正在用的应用。
- `execute=false`（或控制台取消勾选）时只决策不落键鼠。
- 每个动作前校验目标窗口存活；窗口被关闭立即停止并不再动作。
- 模型仅在文本指令到达时调用；空闲时只有抓帧/推帧与 16-token 等待心跳。
