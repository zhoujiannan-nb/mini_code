# MiniCode Omni —— 屏幕控制会话（WebSocket）

Omni 的目标是让用户在一个窗口里说一句“帮我打开 XX 网页 / 玩下扫雷 / 操作 XX 软件”，
Agent 根据最新画面和这句指令连续操作任意窗口或整个桌面。当前有两条入口，**原生窗口
操作已经嵌入 MiniCode 原本的聊天会话**，不再只能通过独立 `/omni` 页面的 sidecar 视觉代理：

```
① 原 MiniCode 聊天会话（Windows，核心工具 session/prompt.go 默认注册）
   用户消息 → 模型调用 omni_windows / omni_look / omni_act / omni_stop
        │ Go tools/omni.go，本地 HTTP（默认 127.0.0.1:9022）
        ▼
   Omni engine 的 SessionService / SessionStream
        │ WGC 抓所选的单个窗口（带 0..1000 坐标网格和虚拟动作回显）；输入默认投递窗口消息
        ▼
   omni_look / omni_act 的工具结果 = 文字 + data:image/jpeg image part
        └─ 直接进入当前聊天会话的上下文；没有第二个模型、没有 read_image 步骤

② /omni 仪表盘（保留）：仍是 7501 页面 + 9022 engine + 9011 sidecar
   /omni 页面 ──本地 HTTP──▶ SessionService ──WS 二进制帧 + JSON──▶ sidecar
                                                     (vision10fps/session.py)
                                                           └─▶ vLLM
```

①和②共用 9022 上**同一个** SessionService 和同一条本地抓帧流；同一时刻只有一个本地
目标。`omni_look` 换窗口会结束旧流；不要在一条 `/omni` sidecar 任务运行时从原会话同时
操控同一目标。①的原生工具不会调用 sidecar 推理，也不使用 `/omni` 页面的系统输入授权。
不是 RTSP 链路，也不是客户端直连 vLLM。旧 `/live/*` HTTP 询问实现和 `/streams` REST
仍保留兼容，但新 `/omni` 页面不再使用它们。

## 原会话里的 `omni_*` 工具（Windows）

`tools/omni.go` 在 `registerDefaultTools` 里随普通工具一起注册，所以不需要打开 `/omni`
页面、不需要额外插件或独立会话：

| 工具 | 作用 |
|---|---|
| `omni_windows` | 列出可见顶层窗口的 hwnd / 标题 / 进程 / 尺寸 / 是否最小化，给 `omni_look` 选目标 |
| `omni_look` | 选 `hwnd`，或 `window` / `proc` 标题/进程子串；空选择可以复用当前后台目标。启动/复用一个**后台** `SessionService` 流并返回照片（image part）+ `Snapshot token` |
| `omni_act` | 必填 `snapshot_token` + `action`。向该快照对应的窗口投递一个 click / double_click / right_click / drag / type / key / scroll / wait，再取**动作后的新帧和下一个 token**，作为同一个工具结果的 image part 返回 |
| `omni_tree` | 读取当前后台窗口的 Windows UI Automation 无障碍树，返回紧凑文本（元素编号 `e1`…、控件类型、名称、automation_id、disabled/offscreen、可选 `actions=` 提示）和 `tree_id`；不返回图片，不消耗 image token。可限 `max_depth`（默认 6）/ `max_elements`（默认 150）；`details=true` 才逐元素探测支持的 UIA 动作（较慢） |
| `omni_element` | 对最近一次 `omni_tree` 快照里的一个元素执行 `op=invoke`（按 Invoke → Toggle → SelectionItem → ExpandCollapse → Legacy DoDefaultAction 依次尝试）或 `op=set_value`（需 `text`；按 Value → RangeValue → Legacy SetValue 尝试）。只走 UIA 模式，不动鼠标、不切前台；成功后快照作废，需重新 `omni_tree` |
| `omni_stop` | 结束后台抓帧/窗口消息流，不关闭用户的应用 |

`omni_look` / `omni_act` 的工具结果文字是给模型的说明，紧跟着的 JPEG image part
就是当前画面的观测（图上叠了坐标网格，不是可点击链接、不含 sidecar 推理）；模型直接在本会话上下文
里决定下一步。坐标是 **0–1000 的归一化坐标**，相对于同一张截图及其几何：WGC 帧用
DWM 可见帧矩形，PrintWindow 回退帧用 `GetWindowRect`；两者绑定在同一帧 metadata 里，
不会混用。用过期的 token、窗口移动/缩放、最小化、流处于
`system_gated` 或截图失败时工具会拒绝，不会静默改用系统输入。一个 `omni_act` 的
`dispatched/executed=true` 只说明窗口消息已投递，**不是界面已变化的证明**；模型要看
下一张图（或工具文字中的 stale 提示）确认。

`omni_tree` / `omni_element` 是截图路径之外的文本化快捷路径：按钮、菜单、列表、表单、
输入框优先用无障碍树直接调用 UIA 模式，一次工具结果只有文本；需要看布局、画布、图形
或点击坐标时继续用 `omni_look` / `omni_act`。引擎侧实现在
`examples/plugins/computer-use/ax_tree.py`，HTTP 路由为 `POST /live/session/tree` 与
`POST /live/session/element`。快照只保存纯数据（子索引路径、runtime id、控件类型），
不跨请求持有 COM 对象；每次动作都在新的 UIA 线程上下文里按 hwnd 重取控件并校验
runtime id / 控件类型 / 窗口矩形，不一致返回 `ELEMENT_STALE` 或 `WINDOW_CHANGED`，
不会误点已经变化的控件。快照不绑定截图 token，但任何一次成功的 `omni_element`、
`omni_act`、切换窗口、窗口移动/关闭或 `omni_stop` 都会使其失效。`invoke` 只使用
UIA pattern（不发送鼠标消息），不支持的控件返回 `UNSUPPORTED_ACTION`，应回退到截图
工具，绝不静默切换成系统输入。`details=true` 的 `actions` 仅作提示：Legacy
`set_value` 只在 Edit/ComboBox/Document 等可编辑类型上标出。

原会话工具只走 `input_mode=background`：`allow_system_input:false`、`grid:true`、
抓图优先 WGC（`windows-capture==2.0.1`）、不可用时回退 non-blank PrintWindow。
窗口消息投递默认不移动系统指针、不进系统键盘队列，
也不激活窗口。系统输入（真实指针/键盘）只可能来自 `/omni` 页面用户显式勾选
“允许窗口目标使用系统鼠标键盘”（或整个桌面目标），并先等 500 ms 无本机键鼠输入、
最多等 1 s；用户仍在操作时该动作返回 `USER_ACTIVE` 且无副作用。系统键盘输入最后
会要求目标成为前台；这一步只在显式系统模式发生。

窗口抓取走 Windows Graphics Capture（WGC）：只抓目标窗口自己的表面，被其他窗口遮住
也成立。几何用 `DwmGetWindowAttribute(DWMWA_EXTENDED_FRAME_BOUNDS=9)` 的物理可见
帧矩形，正好对齐 WGC 像素；WGC 不可用/帧超过 1.5 秒/尺寸不匹配时回退到非黑的
`PrintWindow`。**不再**用前景屏幕截图裁剪一个被遮挡的窗口来冒充它的画面。整个桌面
目标仍用 `ImageGrab`（会包含其他窗口）。`/live/session/frame` 的
`X-Omni-Snapshot-Ts` / `Seq` / `Frame-Width` / `Height` / `Window-Rect` / `Hwnd` /
`Input-Mode` / `Capture-Backend` 头与响应体来自同一个快照，`omni_*` 用它把图、token 和几何绑定起来。

实测限制：WGC 仍可能被 DRM/独占全屏或窗口最小化挡住；UWP、WPF、WinUI 等可能忽略
后台窗口消息。本轮 WinForms fixture 中，**标准 Button** 在窗口退到后台时收到了
鼠标消息也取得了焦点，但 `Click` 事件没有提交；把 fixture 切到前台后同一窗口消息
能点击（普通 Panel 的 drag、ListBox 的 wheel、TextBox 的 type 在 WPS 仍是前台时
都已成功）。因此不要承诺所有 Win32 控件都接受后台点击，也不要用 `executed=true`
取代对下一张截图的验收。原生工具不是虚拟机/沙箱隔离：它只是不抢前台、不注入系统
键鼠的同桌面窗口消息路径。

## 启动

```powershell
cd D:\project_ai\mini_code
python -m pip install -r examples\plugins\computer-use\requirements.txt  # Windows: includes windows-capture
.\omni_live.ps1
# 默认：UI 7501，engine 9022，MINICODE_HOME=build\omni\home7501
# 默认 sidecar：http://115.231.162.180:9011（可用 -Sidecar 或 OMNI_SIDECAR 覆盖）
```

原 MiniCode 会话**不需要**执行上面的脚本才出现 Omni 工具；Windows 下默认工具列表里就有
`omni_windows` / `omni_look` / `omni_act` / `omni_tree` / `omni_element` / `omni_stop`
（见上一节）。只要 9022 的 computer-use engine 在跑，普通聊天里直接让模型用这些工具即可。

浏览器打开 **http://127.0.0.1:7501/omni**：

1. 刷新窗口列表，选一个窗口或「整个桌面（所有屏幕，可跨应用操作）」，点击「开始会话」；
   要跨应用打开网页/软件，选整个桌面最省事。选窗口的会话固定在该窗口。
2. 输入一句话指令，例如「帮我打开 XX 网页」「玩下扫雷」「在记事本里写……」，点击发送。
   新指令会替换旧任务；「中止任务」停止当前任务但保留画面/会话，「结束会话」关闭 WS 和抓帧。
3. 页面实时显示最新帧、采集/推送帧率、sidecar 关键帧门控、历史成本、步骤与事件。

窗口目标默认是后台窗口消息，不动系统鼠标键盘；只有显式勾选“允许窗口目标使用系统鼠标键盘”
才走会让路的系统输入。**整个桌面目标没有窗口消息路径，始终会移动鼠标和键盘**。开始前
确认目标窗口/整个桌面就是你要交给 Agent 的屏幕。

`omni_live.ps1` 默认 `Port=7501`。**7500 是另行运行的主分支实例，不要动它**；本脚本
不会探测或结束 7500 的进程。如果 7501 被一个不是新版 `/omni` 的进程占用，脚本只打印
PID/程序名后退出，**不会自动结束用户进程**。要给新分支开其他实例，用
`-Port <port> -Home2 <独立目录>`，不同实例不要混用会话。

### gpu8 sidecar 部署

服务端文件在
`/data/models/deploy/Qwen3.8-Flash-Next-W4A16-AutoRound-server-vision10fps/`（挂载到容器
`/app/vision10fps`）。改动 `app.py`、`runtime.py`、`source.py`、`session.py` 后：

```bash
# 在本地 scp 这四个文件到上述 gpu8 目录
ssh gpu8 'bash /data/models/deploy/Qwen3.8-Flash-Next-W4A16-AutoRound-server-vision10fps/restart_sidecar.sh'
curl -s http://115.231.162.180:9011/health
# 期望包含 "encoder_ready":true, "sessions":...
```

## 一帧从抓取到行动的生命周期

1. **本地抓帧与默认输入**：窗口优先用 Windows Graphics Capture（`windows-capture==2.0.1`）
   抓窗口自己的表面，覆盖也能抓到；用 DWM 可见帧矩形（不是含不可见阴影的
   `GetWindowRect`）作为截图几何。WGC 不可用、最新帧超过 1.5 s 或尺寸不匹配时回退
   non-blank `PrintWindow`；不会用前景屏幕裁剪来冒充被遮窗口的内容。整个桌面始终用
   `ImageGrab` 抓虚拟桌面。缩到最长边 1080 后叠 0–1000 参考网格（原会话的
   `omni_look`/`omni_act` 也 `grid:true`），并在上一步动作后叠 `VIRTUAL` 指针/按键回显；
   JPEG 约 10fps。JPEG 头是 `!dI`
   （大端 float64 采集时间、uint32 序号）。本地状态 `capture_backend` 现在会显示
   `wgc` / `printwindow` / `screen-grab`。窗口目标默认 `input_mode=background`，
   用窗口消息投递；只有用户显式允许才 `system_gated`，桌面目标始终系统输入且带让路
   检查（细节见上一节）。
2. **sidecar 门控**：每帧进该会话独立的 `StreamRuntime`；`KeyframeGate` 用 64×36 灰度
   全屏/分块差决定 change/moderate/keepalive/skip；当前快速默认 `target_fps=15`、
   `max_encode_fps=12`、`max_interval=0.20s`。只把编码成功的
   关键帧存入 16 帧环形缓存（`keep_keyframes=16`）。**空闲时不调用 LLM**。
   编码线程有外层异常守卫：异常会写入 `worker_errors`/`last_error` 并重启循环，避免线程
   静默死掉后表现成“动作执行成功但再也等不到新帧”。
3. **新指令才思考**：`task` 到来后 driver 只允许一个 in-flight 模型调用。当前帧用原始
   `frame_tokens=448`；默认 `history_frames=4` 张低清步快照（`history_tokens=64`，由
   sidecar 用缓存 JPEG 懒编码）。这些不是运行时环里几乎连在一起的动画帧：控制器从每次
   动作前的决策快照中选锚点（`_step_history` 保留最近 24 个），优先保留“动作前画面”和
   任务起点，其余在 `history_span_s=30` 的窗口内偏向最近时刻均匀抽样；任务起点即使超过
   窗口也会保留。默认视觉记忆成本 4×64=256 tokens；`history_frames=0` 可关闭。
   文字上下文包含用户指令、开局计划/完成标准、可选的简短进度，以及最近
   `recent_steps=4` 步动作/结果。
   任务开始时另有一次规划模型调用（`plan_calls`），把数量/对象/验收条件固定下来；
   动作输出使用 vLLM 的 `response_format=json_schema` 约束
   （`click/double_click/.../done`），`progress` 是可选字段，普通单步动作可以省略，
   控制器保留上一条进度，避免每步重复生成计划。结构化字段由 `ACTION_JSON_SCHEMA` 定义。
4. **结果过期保护**：新帧随时异步进入环形缓存，不进入推理快照。模型返回后若 ring 中
   出现 `ts > snapshot.ts` 的更新帧，直接用动作前快照的灰度缩略图与最新帧做 8×6 分块
   差分；`max(global_mean, local_tile_max) >= stale_thresh(0.012)` 时这个动作**不执行**，
   记一次 `stale_drops`，等 0.20s 后按最新画面重问，最多 5 次。连续动态导致超过次数
   就结束本次任务并要求重新下指令，不会静默执行过期坐标。比较的是“动作前快照 vs 最新帧”，
   不是门控相对“上一条编码帧”的 reason，避免页面加载期间的累积小变化被漏检。
5. **本地执行与几何校验**：action 带 `snapshot_ts`；本地只查该 ts 的短时几何元数据。
   窗口在快照后移动/缩放超过 2px、窗口消失或没有该快照元数据时，回 `executed:false`，
   sidecar 不更新“动作前”帧。动作执行完才把完成时间写进 `action_ts`（不是开始时间），
   避免长文本输入过程中的中间帧被误当成动作后状态。
6. **动作后必须有一帧**：`action_ts` 用本地执行**完成时间**。执行成功后 sidecar 调
   `runtime.request_keyframe(action_ts + fresh_grace_s)`：在目标时间之后的第一张捕获帧
   **无论像素是否变化都强制编码进环**（`reason=fresh`，计数 `fresh`），不等门控的
   keepalive/变化阈值。之后要求该帧 `ts > action_ts + fresh_grace_s(0.05s)`；
   `fresh_timeout_s=2s` 仍收不到帧才报错。这样静态画面点击也不会卡在等画面变化上。
   动作后旧 epoch 的帧不会当作新决策候选；`last_action_before` 只用于下一轮对比，下一轮
   重发其低清版本，不维护永久 KV 前缀。`done` **通过完成验收后**才结束任务，会话仍保持连接并继续安静抓帧。
7. **重复/邻近无效动作保护**：动作后第一帧（已被强制入环）显示无变化时，记录
   `post_reason/post_score` 和无变化计数；如果这是重复动作，快速默认再观察
   `post_settle_s(0.2s)` 给异步页面重绘留时间，出现过 `change/moderate` 就不算无变化。
   上一步已经无变化时，下一步若提交**完全相同**的动作，或同一鼠标动作点在
   `≤30`（0–1000 归一化）范围内的邻近坐标，sidecar **不把这次动作发给本地**：记
   `repeat_rejected`、`repeat_blocks`，在下一问的提示里加“系统拦截……本次未执行”，
   并要求模型 `wait` 或换控件/动作/滚动，不能只挪几个像素再点同一区域。
   连续被拦截 3 次才记 `repeat_stops` 结束本轮任务；`wait` 不计入，
   且若 `stale` 或迟到的变化出现，无变化计数会被清零。这样不会把“这一步暂时没看到进展”
   直接当成“整轮任务结束”，也堵住了改几个坐标绕过完全相同动作检查的路径。
8. **完成验收**：模型输出 `done` 时 sidecar 不直接结束，而是再调用一次严格验收模型
   （`COMPLETION_AUDIT_SYSTEM`，只返回 `complete/incomplete`）。验收输入包含原始任务、
   开局计划和验收条件、当前进度备忘、拟议 summary、最近 16 步真实动作记录/有无画面变化，
   以及当前画面。只有 `complete` 才发 `done`/`task_done`；`incomplete` 记 `done_rejections`，
   把缺口写进下一问的“系统验收”，要求继续补齐，连续 3 次自称完成但验收不通过才报错。
   验收调用只发生在 `done`，不影响普通动作间隔。`completion_audits`、
   `done_rejections`、`last_audit_latency_s` 可在 state 中看到。

## WebSocket 协议

- URL：`ws://<sidecar-host>:9011/ws/sessions/{sid}`。`sid` 由本地每次 start 生成：
  `omni-<10 hex>`。连接关闭/结束即销毁该会话 runtime。
- 二进制消息：`struct.pack("!dI", capture_ts, seq) + jpeg_bytes`。`capture_ts` 是本地
  抓帧时间，用于动作后新帧判断，不能用 sidecar 收到的时间替代。
- 文本 JSON：

| 方向 | type | 说明 |
|---|---|---|
| client→server | `hello` | `{protocol:1,options:{frame_tokens,history_frames,history_tokens,history_span_s,max_tokens,recent_steps,fresh_grace_s,post_settle_s,post_change_thresh,max_stale_retries,stale_thresh}}`，之后收到 `ready` |
| client→server | `task` | `{instruction:"..."}`；新 task 替换旧 task，旧 in-flight 结果丢弃 |
| client→server | `stop` | 中止当前任务、保留 WS |
| client→server | `action_result` | `{action_id,task_id,executed,exec,action_ts,error}` |
| client→server | `client_error` | 抓屏窗口关闭等致命错误 `{fatal:true,error}` |
| server→client | `ready`, `state`, `action`, `task_done`, `error` | `state` 约每 400ms 一次；`action` 需本地回报 `action_result` |

动作 JSON：`click/double_click/right_click`（x,y）、`drag`（x,y,x2,y2）、`type`（text）、
`key`（如 `Enter`、`Ctrl+A`、`Win`、`Esc`，可带 `repeat:1..20` 连按同一个键）、`scroll`（x,y,dy）、`wait`、`done`（summary）。
所有动作还可带可选的 `progress`（简短动态进度，普通单步动作可省略）和 `plan`（仅在需要
改写开局计划时出现）；两者不参与重复动作签名。坐标是 0–1000 归一化整数，不是像素。
`done` 由 sidecar 做完成验收，验收通过后才收尾，不需本地执行。

本地 engine 的 `/live/session/state` 返回 `active/link/stream/remote/local_events`；
Go 页面经 `/api/omni/session/{state,frame,start,task,abort,stop}` 代理，
`/api/omni/windows` 用来刷新目标列表。旧 `/api/omni/live/*` 路由仍存在，仅作旧接口兼容。

## 主要文件

| 文件 | 作用 |
|---|---|
| `examples/vision10fps/session.py` | `ActionSession`/`SessionManager`：门控 runtime、上下文选帧、单并发模型调用、stale、动作/新鲜帧等待、状态 |
| `examples/vision10fps/app.py` | `/ws/sessions/{sid}`、`GET /sessions`、`health.sessions` |
| `examples/vision10fps/source.py`, `runtime.py` | push 帧保存客户端采集时间；`StreamRuntime.push_jpeg(data, ts=)` |
| `examples/plugins/computer-use/session_live.py` | 本地 `SessionStream`、WebSocket client、`SessionService`、几何校验与动作执行 |
| `examples/plugins/computer-use/engine.py` | `make_handler(..., session=)`；`/live/session/*` 路由；`serve()` 建 `SessionService` |
| `examples/plugins/computer-use/input_background.py` | 窗口消息输入、500/1000ms 系统输入静默门、可注入的 `USER_ACTIVE`；只在显式授权路径使用 |
| `examples/plugins/computer-use/requirements.txt` | Windows 采集依赖 `windows-capture==2.0.1`、Pillow、psutil、pywin32 等 |
| `tools/omni.go`, `tools/omni_test.go` | 原聊天会话的 `omni_windows` / `omni_look` / `omni_act` / `omni_stop` 工具、JPEG image part、token 与单测 |
| `session/prompt.go` | Windows 下注册原会话 Omni 工具 |
| `agent/agent.go` | 默认 agent 权限 allowlist 放行四个 Omni 工具；super 调度 agent 显式 deny |
| `web/omni.go`, `web/web.go`, `web/omni_page.go` | 新代理、路由、`/omni` 会话页面（无旧等待心跳假象） |
| `omni_live.ps1` | 默认 7501/`home7501`、重建检测、占用不杀进程（不碰 7500 主分支） |

## 验证

```powershell
go test ./web -run TestOmni -count=1
```

`web/omni_test.go` 用假引擎覆盖旧 Omni 代理、新 `/api/omni/session/*` 代理，并断言页面包含
会话端点、整个桌面、历史低清等新文案且不包含旧“等待信号/16 tokens”。

### 原会话工具、后台输入与快照几何（2026-12-18 最新）

- **权限回归**：`agent.basePermissions` 已 allow 四个 omni 工具，`SuperAgentConfig` 对 super
  显式 deny；`session.TestDshSurfaceRegistered` 断言 `GetFilteredDefinitions(agent.BuildAgentConfig())`
  含这四个工具，非 Windows 不注册。修复前真实会话看不到工具（`context/detail?part=tools`
  中没有 omni）；修复后真实模型能正常调用。
- **单测**：`go test ./agent ./session ./tools ./web -count=1` 全过（session 45.8s、tools
  63.7s、web 89.0s）；`python -m py_compile engine.py session_live.py input_background.py`
  过。`tools/omni_test.go` 断言 look 的 ContentPart 同时含 text 和
  `data:image/jpeg` `image_url`，start 带 `allow_system_input=false` / `grid=true`，act
  用原 token 并返回下一帧新 token。
- **真实原会话**（7501，qwen3.8-flash-next，session `a522ed92dcfd3ae090f83814`，completed，
  17 messages，12098 tokens）：模型依次 omni_windows → omni_look（data URL image part，
  96–110 KB）→ omni_act → omni_stop；点中 textbox 子窗口 `2689378`，type 30 字符后 fixture
  `state.text` 精确为 `OMNI_ORIGINAL_SESSION_20261218`，clicks/returns/wheel 均 0。
  - 该轮第一次 look 是 WGC 准备前的 PrintWindow（846×751），当时几何校验误用 DWM rect，
    第一次 click 得到 `WINDOW_CHANGED`；重新 look 拿到 WGC 824×740 后同一路径成功。这是
    本轮找出的真实 bug，不是 fixture 改尺寸。
  - 修正：`SessionStream._set_geometry_locked` 在每条 meta 记 `backend`；`act_local` 对
    WGC 用 `_visible_frame_rect`、对 PrintWindow 用 `GetWindowRect` 对比；
    `/live/session/frame` 带 `X-Omni-Capture-Backend`，原会话工具的文字从该帧回读。
    临时 9023 复现：seq1=printwindow(846×751) → seq2=wgc(824×740) 接管后，用 seq1 token
    点击返回 ok=true，且 fixture `focused=TextBox`。
- **修复部署后再跑真实原会话**（session `41a8aec957b7326983b2d54d`，completed，13 messages，
  12400 tokens）：`omni_windows → omni_look(PrintWindow image) → omni_act(click，旧 token
  已不再报 WINDOW_CHANGED) → omni_act(type) → omni_stop`；text 同样精确为
  `OMNI_ORIGINAL_SESSION_20261218`。foreground 发送前/后都是 Mini Code（hwnd 329604），
  engine 末次 `input_mode=background`，stop 后 active=false；tool messages 是
  text+image_url ContentPart，下一张图 824×740。
  - 模型这轮自己把 click 坐标选在蓝色 panel（post_recipient=659096，drag_downs=1），
    没有点中 textbox；type 成功是因为 fixture 的 Shown 本来就把焦点放进了 TextBox。
    `executed=true` 只说明消息已投递，不能当命中/效果验收；前一轮的模型 click 确实命中
    textbox。本轮模型读坐标的错误不是工具改坐标。
- **后台窗口输入实测**（真 engine + 真 WS + WinForms fixture）：click/type/scroll/drag 均
  `input_mode=background`；type 后文本一致，scroll dy=2 后 `top_index=3`，drag 计数
  1/12/1；invalid/missing token 被拒。标准 WinForms Button 在 WPS 保持前台时收到后台鼠标
  消息、焦点变化但未触发 Click；Panel 拖动、ListBox 滚轮、TextBox 输入在后台成功。WGC
  在目标被 WPS 遮挡时仍拿到内容（帧 824×740）。这是本 fixture 实测，不能外推到所有
  WinForms/第三方软件。
- **系统输入门**：hook 线程持续标记 activity 时，`system_gated` type 返回
  `executed=false, dispatched=false, error_code=USER_ACTIVE`，文本未变；静默 500ms 后
  显式允许才能写入 `GATED_OK`，随后恢复原前台。原会话 omni_act 不走系统路径（只
  background，拒 system_gated 流）。

### 上一轮（快速默认、动作后强制取帧、结构化输出）

- vLLM `0.33` 探针确认支持 `response_format={"type":"json_schema"}`；`session.py` 的动作
  请求加 schema 后，合成默认配置跑分 `prompt_calls=4`、`invalid_outputs=0`，三个动作的
  模型延迟为 `0.472/0.363/0.379s`，相邻动作 gap 为 `0.665/0.684s`（包含模型与本地确认；
  这是静态合成页，不代表真实知乎动态页的 stale 率）。
- 静态画面点击回归（`build/omni/session_e2e_nochange.py`）：`action_ts=1797499642.8209`，
  第一张动作后帧 `ts=1797499642.966`，即动作完成约 `0.145s` 后进环，`reason=fresh`、
  keyframe 指标 `fresh=1`；不再等 keepalive 或 2s timeout。动作前 5 个关键帧，动作后
  encoded 到 8，说明强制帧确实追加了。
- 静态重复点击回归（`build/omni/session_e2e_repeat.py`）：**上一版规则**下连续执行 3 次后在
  第 4 个同动作拦截，`repeat_blocks=1`、`repeat_stops=0`；该行为已在本次用户实测后加严
  （见下一节），不能再当成当前行为。
- 调试强制取帧时实际复现了编码线程静默死亡：漏导入 `GateDecision` 导致 action 后
  `_work` 抛 `NameError`，`captured` 继续增长但 `encoded/skipped` 冻结，最终 2s fresh
  timeout。已补导入，并加编码线程外层异常捕获（写 `worker_errors/last_error` 后重启
  循环）；回归中动作后 145ms 出 `fresh` 帧。
- stale 回归（`build/omni/session_e2e_stale.py`）：模型思考中切到 DONE 时仍产生
  `stale_drops=1`、旧 click 不执行、按新画面直接 `done`。
- `go test ./web -run TestOmni -count=1 -timeout 4m` 通过（1.121s）；相关改动 Python 文件
  均通过 `py_compile`。
- **真实知乎任务（17:05，快速默认）不可记为成功**：状态为 `prompt_calls=120`、
  `stale_drops=42`、`actions_sent=67`；`invalid_outputs` 当时显示 20，但旧代码在
  `_generate_action` 和 `_run_task` 各记一次，属于重复计数（本已修复为一次，实际约 10）。
  模型输出 `done` 自称 5 篇完成，但人工用 Chrome UIA/History 核验（核验期间手工切过
  标签并打开过文章，这些操作不计入 Agent 跑分）只看到 2 篇不同文章：
  第 1 篇评论区 3 条中没有本次评论，第 2 篇有 1 条“刚刚”的账号评论。也就是说模型的
  “5 篇完成”是假完成；这也说明「只优化速度」不够，完成声明需要独立证据。
  该轮在发现后停掉并关闭会话；上述人工操作不计入 Agent 跑分。改完强制取帧后
  尚未重新跑真实多篇任务，不能宣布 5 篇或 <1s 达标。

### 用户实测后修复（17:36–17:49 会话；真实知乎多篇任务尚未复测）

**用户现场的证据**

- 7501 会话 `omni-c8e9ecad3a`。17:36:33 的“看下 openai 的帖子，收藏 5 篇”到
  17:44:27 已被新任务替换，跑了近 8 分钟仍未完成；17:46:53 的最后任务原文是
  “帮我找 5 篇 openai 的文章，然后收藏下”。
- 17:47:33 模型发出 `done`，summary 为“已成功将文章收藏至‘OpenAI’收藏夹，任务完成。”
  但该会话最后一轮的 Canvas/stats 是 39 秒内 24 个动作、15 次 `stale_drops`、
  1 次重复拦截。会话累计 `prompt_calls=193`、`stale_drops=66`、`actions_sent=116`、
  `actions_executed=116`、`repeat_blocks=10`、`repeat_stops=2`，收到约 1.13 GB 帧。
- 只读复制 Chrome History 核验：17:46:57/17:47:00 两次知乎搜索后，17:47:22 只打开了
  一篇详情页《OpenAI被困在增长里 - 知乎》。因此最后这轮只处理了 **1 篇**，不是 5 篇；
  这不是任务歧义，是明确的假完成。17:49:03 目标窗口关闭，会话结束。

**原因**

1. `done` 之前没有独立验收。旧 prompt 还留有“只是把结果告诉用户也可 done”的口子，模型
   只收藏 1 篇就自己写了完成结论；最近动作只有 4 步、没有持久计划/数量，长任务很容易
   丢掉“还差几篇”。
2. 每步都付一次模型调用；这次最后任务 24 步里 15 次 stale 还会丢弃结果并重问。
   本地 `wait` 固定睡 500ms，`scroll` 每个轮齿睡 20ms（`dy=300` 本身约 0.6s），
   动作间的本地等待把慢放大了。
3. 模型在搜索/收藏界面反复点 `(450,350)` 及 `(450,300/320/310)` 这类邻近坐标；
   旧的重复保护只比较完全相同的动作，改几个像素就绕过。
4. 仅靠 448-token 全屏缩略图对密集中文/小图标不够稳；这是下一层要补的 UIA/DOM
   结构化文本或 OCR/局部放大，不能用合成页的成绩替代。

**本轮已改并部署**

- 任务开始先做一次规划调用（`plan_calls`），固定计划、数量/对象和 `plan_criteria`；
  之后每步 prompt 都带计划和验收条件。该调用只发生一次，结果写入 state。
- `progress` 改为可选短进度（普通单步可省略，控制器保留上一次），避免每步重写计划。
  实测加了计划后，单步模型调用从必须写进度时约 0.6s 回到约 0.5s。
- `done` 必须通过严格验收：独立模型看当前画面、原始任务、计划/验收条件、进度、
  拟议 summary 和最近 16 步动作。`incomplete` 时删掉 `done` 不生效，把缺口写进下一问；
  连续 3 次仍不通过才报错。`done` 验收通过才发 `task_done`。
- 上一步无变化时，下一步“完全相同”或同一鼠标动作落在 ≤30（0–1000）邻近坐标的点击
  都不发给本地，并把“本次未执行”反馈给模型；重复保护还在 `ACTION_JSON_SCHEMA`
  里排除了随步骤变化的 `progress/plan`，防止绕过。
- 本地 `wait` 500→250ms、滚动每齿 20→10ms（`dy=300` 约 0.6→0.32s）；动作后强制帧
  仍保留，且 `wait` 的 250ms 仅作为页面等待，不替代帧确认。

**验证（均为合成/单元测试，不等于真实知乎）**

- 真实 sidecar 模型 + 5 个 SAVE 按钮的合成端到端
  （`build/omni/session_e2e_five.py`，1000×1000 画面、本地假执行）：
  计划给出 5 条逐篇验收条件，模型依次点中 5 个 SAVE，页面到 5/5 后 `done` 验收通过。
  `actions=5`、`action_gaps_s=[0.856,0.976,0.897,0.939]`、总耗时 7.337s（含
  `last_plan_latency_s=1.329`）、`prompt_calls=8`、`completion_audits=1`、
  `done_rejections=0`、`stale_drops=0`、`invalid_outputs=0`。这些 gap 不含真实本地
  鼠标执行和真实网络，因此不能据此宣布真实任务稳定 <1s。
- 验收器反例（`build/omni/audit_mock_1of5.py`，画面明确写“已收藏 1/5”，摘要却说完成）：
  返回 `{"verdict":"incomplete","reason":"...当前画面明确显示已收藏文章：1/5..."}`。
- 控制器单元（`build/omni/audit_reject_flow.py`）：连续 3 次 `done` 都被验收拒绝时
  不会产生 `task_done`，第 3 次按设计报“未通过验收”。
- 重复保护（`session_e2e_repeat.py`）现在只执行首次点击，第二次同坐标点击即被拦截，
  模型收到拦截提示后改成了 `wait`，没有继续点击。
- 既有回归 `session_e2e_nochange.py`、`session_e2e_stale.py`、`session_e2e_fast3.py`
  通过；`py_compile` 通过；本地 `wait` 实测 `waited_ms=250`、耗时 0.25s。
- **尚未重新跑真实知乎多篇任务**。5 篇/收藏的成功目前只在合成页证明“控制器和
  验收逻辑能完成计数任务”；知乎的密集中文、滚动/加载、stale 率和真实本地执行仍需
  用户下一次实测。当前不能宣布真实知乎 5 篇达标，也不能宣布稳定 <1s。

### 早期合成/真实链路记录（保留；配置与上节不同）

合成 WebSocket 端到端（不发真实键鼠）：

- 发送 10fps 的 1000×700 合成画面：START 按钮 → 模型返回
  `click (500,530)`，本地回 `executed:true`，画面切到 DONE；下一步模型返回 `done`。
  `window_tokens=533`、`history_frames=2`（当前 448 + 2 张 64 预算低清历史）。
- 在模型思考期间把画面切到 DONE：sidecar 记 `stale_drops=1`，**没有发出旧 click**，重新
  用 DONE 画面问后直接 `done`。
- 本地真实链路（临时 Tk 窗只在**右副屏**，真实移动鼠标点击窗内唯一绿色按钮）：模型第一
  步 `click (500,666)` 命中按钮，按钮变成 CLICKED，下一步 `done`；`post_reason=change`、
  `post_score≈0.24`。执行后只产生 1 个 action，没有再点击其他窗口。右副屏窗口 rect 为
  `[3000,500,3846,1131]`。
- DPI 排查：主屏 200% 缩放下 DPI-unaware Tk 窗（旧测试）的 `PrintWindow` 图里按钮位于
  左上小半区，归一化“按钮中心”错误地变成约 `(250,285)`，导致点不中。现在这类窗口走
  `window-grab-dpi` 的物理矩形 `ImageGrab`（取到的图与窗口大小/内容一致），per-monitor
  aware 窗口仍走 PrintWindow；右副屏的 aware Tk 真实点击测试走 `printwindow`。
- 右副屏 DPI-unaware Tk 复测（窗口 `500x500+3000+500`，`capture_backend=window-grab-dpi`，
  画面 516×539）：模型 `click (500,578)` 的第一次点击只激活了窗口（`post_reason=keepalive`），
  同坐标第二次命中，按钮变 CLICKED（`post_reason=change`, `score=0.056`），随后 `done`。
  修复后的截图中按钮中心约为归一化 `(498,561)`，与模型坐标一致；`repeat_stops=0`
  （第二次已经看到变化，不属于被拦截的无效重复）。
- `go test ./web -count=1 -timeout 10m` 通过（82.5s）；`go test ./web -run TestOmni -v`
  的 11 个 Omni 测试通过（1.2s）。
- 旧 sidecar 容器和 `/streams` API 未破坏；部署后 `/health` 中 `sessions` 字段可用。
- 重复保护修复后的合成 E2E（1000×700 静止画面，点 START 的画面故意不变化）：模型连续
  6 次 `click (500,530)` 都被真实回 `executed:true`，第 7 个同坐标提案被拦截，事件
  `repeat_rejected 1/3`、`repeat_blocks=1`、`repeat_stops=0`；拦截后 `prompt_calls`
  从 7 继续增长，`task.active=true`，模型收到了新的截图和“系统拦截”提示。旧逻辑在
  同样场景会直接 `repeat_stopped`/结束任务。随后重跑原 START→DONE 合成 E2E，仍然
  一步命中并 `done`。
- 知乎中断现场（16:24）：第 4 步起模型连续 5 次 `click (924,137)`。第 6 步后的画面
  差为 `moderate 0.0243`（低于 `change_thresh=0.04`，不能证明任务有进展，却把无变化
  计数清零），第 7、8 步都是 `keepalive 0.0`，旧保护就累计到 2 并直接结束了整轮任务。
  现改为：重复动作的 `keepalive` 先多等 `post_settle_s`（当时默认 0.8s，现快速默认 0.2s）
  看延迟重绘；仍无变化时
  只拦截这一次重复动作、把 `repeat_rejected`/“本次未执行”反馈给模型重新决策，连续
  3 次被拒才结束。`stale` 或迟到的 `change/moderate` 会清掉无变化计数。

已测环境的注意点：

- `http://115.231.162.180:9011` 是对公网开放的 sidecar，目前没有鉴权；只应临时暴露，生产
  前应加 firewall/反向代理鉴权，不要在不可信网络长期裸露。
- 锁定桌面、窗口最小化、全屏独占/DRM 画面可能截不到真实内容。截屏连续失败或窗口
  消失时本地会 `client_error(fatal)`，不会继续点击旧坐标。
- 一台机可以并发多个 session，各 session 各自 capture/runtime/ring/task/in-flight 锁；
  同一时刻每个 session 只运行一个模型调用。不同 session 的鼠标键盘会互相竞争，
  不让两个 Agent 同时控制同一桌面。
- `live.py` 的旧 `WaitHeartbeat` 16-token“等待缓存”只是本地计数，不是真实 vLLM KV
  驱逐；新 `/omni` 页面不再显示或依赖它。

### 隔离浏览器目标（虚拟鼠标/键盘，不调用 SendInput）

“隔离浏览器”不是把普通 Chrome 窗口交给旧的 `SendInput` 路径，而是新增了独立的
目标类型：

- `browser_live.py` 启动一个专用 Chrome：独立 `--user-data-dir`、仅回环的 CDP 端口
  （默认 9333）。窗口仍然可见，但使用 `--disable-backgrounding-occluded-windows` 等
  参数；启动时不会主动 `SetForegroundWindow`。
- 帧来自 CDP 的页面截图（只含页面视口，不含浏览器 chrome/真实桌面），沿用 0–1000
  网格、JPEG 编码、重采样和 sidecar 流协议。
- `click/double_click/right_click/drag/type/key/scroll/wait` 改为 Playwright/CDP 页面
  级输入。`type` 用 `Input.insertText`（中文可用），换行/Tab 转为 Enter/Tab；滚轮沿用
  旧的 30-notch 上限；按键支持旧的 Ctrl/Alt/Shift/Win/Esc 等名称。**这条路径没有
  `SendInput`、`SetCursorPos`、`bring_to_front`，不要求窗口在前台。**
- `SessionService.start({browser:true,browser_url:"..."})` 接同一个 sidecar 会话、
  plan/no-change/stale/done 审计逻辑。`SessionStream.lookup_meta` 的几何检查对
  browser 目标跳过，只保留快照时间戳匹配；动作返回仍带 `action_ts`，便于 sidecar 等
  动作后的新帧。
- 专用 Chrome 在 Omni 会话结束后**不关闭**：`BrowserStream.stop()` 只断开 Playwright，
  下次会话重连同一页面。浏览器首次没有现成页面时打开本地内嵌“Omni 隔离浏览器”
  首页（可输入网址/搜索）；也可以用 Omni 页面的“隔离浏览器启动网址”指定 URL。
  UI 的“刷新窗口”列表多了这个目标选项，普通窗口/整个桌面目标保持原行为。

已做的验证（日期 2026-12-18）：

- `build/omni/browser_chess_e2e.py`：真实 sidecar 模型 + 本地国际象棋测试页 +
  **无头测试 Chrome**的 BrowserStream。模型点击白兵（实际落点 d2，模型文字误写 e2），
  再点合法目标 d4，页面历史出现 `You: d4 (d2-d4)` 与 `Computer: Nh6 (g8-h6)`；
  `done` 审计通过。`prompt_calls=6`、`actions_sent=3`、`actions_executed=3`、
  `stale_drops=0`、`plan_calls=1`、`completion_audits=1`、`done_rejections=0`；
  step 延迟约 `0.62/0.685/0.461s`。这是本地测试页，不是在线棋站，也不是“棋力”评测。
- `BrowserStream` 独立回归（无头）：点击计数、中文输入 `abc 中文`、Enter、滚轮均被
  页面 DOM 记录；期间 monkeypatch `E.execute_action/_click/_drag/send_text/
  send_key_combo` 全部禁止调用，仍成功。停止后 CDP 端口仍活着，页面/标题保留。
- 可见窗口路径：headful Chrome 启动后 `GetForegroundWindow` 仍是原前景窗口；CDP
  点击页面成功，前景未变。用 `WH_MOUSE_LL` 记录系统鼠标事件时，8 次 CDP 点击期间
  只有用户自己的 151 个非注入事件（`LLMHF_INJECTED=0`），**注入的 OS 鼠标事件为
  0**；这证明输入走页面通道而不是系统鼠标。该探针是临时内联测试，未复命名为仓库
  文件。
- 窗口最小化限制：Chrome 最小化后 `Page.screenshot` 会等待渲染而超时（约 5s），
  进程和 CDP 仍在。现会在 state/UI 明确报错“窗口最小化或无法渲染…恢复后重新开始
  会话”，并提示必须保持可见（可以不在前台）。这个限制与 VM/VNC 通道不同。
- `python -m py_compile session_live.py browser_live.py`、`go test ./web -run TestOmni
  -count=1` 通过（82.7s）；`omni_live.ps1` 已重建并启动 7501/9022（7500 仍是
  PID 25232，未动）。

### 原会话 Omni：历史图、重复动作与动作后的稳定帧（2026-12-18 续测）

- 复查原失败会话 `22845fddae0728706d557075`：98 条消息、46 张工具截图（每张
  `987x845` 等，约 1050 视觉 token，共约 48,300 图像 token），并不是“历史只有
  action、没有图片”；但“全进太大”成立。现在只对 `omni_*` 工具的历史图分层：
  最新 2 张原尺寸，再 2 张长边 512，更早长边 320，并加一行无尺寸变化提示。
  用该原会话消息测量 `CountMessagesTokens`：`64195 → 24189`（98 条消息、
  changed_images=44，约省 62.3%）。
- `omni_act` 的 `repeat` 为 1..20；带新 `snapshot_token` 的同方向连续动作不再被
  “交替检测”误判。原会话 action 46 次、模型正文/推理为 0、平均 2.26s 一次，
  说明“慢”主要不在浏览器动作本身。
- **重要修复（动作后画面新鲜度）**：此前 55ms 起轮询，只要
  `seq` 新且 `ts > action_ts` 就接受，实测 fps=8 时拿到的是动作前旧棋盘
  （仅虚拟按键叠层变了：平均灰度差 0.028、162 个变化像素）；真正移动从
  +0.223s（平均差 0.441）开始，+0.364s 才稳定（0.573）。模型因此以为按键
  没生效而重复/撤销。现在 `tools/omni.go` 比较动作后的**连续帧**：第一次
  可见变化只算动画开始，必须等下一帧与上一帧基本一致才返回；无可见变化则
  最多等 400ms 并明确警告，整体封顶 3s。叠层在连续帧中不变，不会把虚拟按键
  误当页面变化。阈值/灰度比较在 `tools/omni_visual.go`，
  `TestOmniActWaitsForAnimationToSettle` 覆盖“时间戳新但画面旧 → 动画中 →
  稳定”三阶段。
- 本轮 `go test ./session ./tools ./web -count=1` 全过；重建 7501 后直接调用
  真实 `omni_act`（非模型）确认：等待 527ms 返回无警告的稳定帧，DOM 步数
  `0→1`。但**用原会话的 `thinking:"disabled"` 做完整第二关重测仍未确认通关**：
  前一轮修复后 64 次动作只有 moves=7、pushes=2、winPanel.hidden=true，
  会话最终为 failed；该轮还暴露出“是第一帧可见变化但动画未结束”。所以
  这里不把第二关写成“已通过”，后续还需用同一配置复测稳定帧版本。

## 当前边界与未完成项

- **窗口消息不是 VM 隔离**：它只是不抢前台鼠标键盘的同桌面输入。UWP/WPF/WinUI、
  DirectInput/Raw Input 游戏等可能忽略 `PostMessage`；标准 WinForms Button 在本 fixture
  的后台点击只改变了焦点，事件没有提交，需要用系统输入或 VM 路线。文档中的成功数据仅
  针对上面写明的 fixture/窗口。
- WGC 要求窗口保持可见；最小化、不会渲染的窗口或 DRM 可能有黑帧/无帧。WGC 不可用时
  只回退 non-blank `PrintWindow`，不再用前台屏幕裁剪冒充后台内容；两者都失败就明确报错。
- 原会话 `omni_act` **只有 background 窗口消息**；`/omni` 页面窗口目标可显式勾选系统输入，
  整个桌面目标始终是系统输入。系统输入先等 500ms 静默（最多 1000ms），有活动就报
  `USER_ACTIVE` 且不放事件；这条路径仍会和用户抢前台，不能承诺无扰。
- 通用隔离答案是 VM（独立 guest，画面/输入走 VNC/QMP 等通道）；当前实现不是整机隔离。
  浏览器隔离/CDP、后台窗口消息、显式系统输入和 VM 是不同等级，不能互相冒充。
