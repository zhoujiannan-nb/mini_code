# deepseek-harness 对比与改进落地（执行效率 / 多智能体协作 / Computer Use）

> 对比对象：
> - 本地 MiniCode：`D:\project_ai\mini_code`（Go 1.24，Windows）
> - 本地克隆 deepseek-harness：`D:\project_ai\deepseek-harness`（TypeScript）
>
> 范围：只处理**执行效率、多智能体协作、computer use** 三个方向。
> 按用户要求 **workflow 不做**（既不恢复也不做替代实现），详见「有意保留差距」。
> 本轮在保留工作区原有未提交改动（请求体预算 / 413 恢复 / 历史图片缩放等）的基础上叠加。

## 1. 结论摘要

- **执行效率**：provider 层与 session 外层重试已按 harness `llm-retry` 思路统一——
  `Retry-After` / `retry-after-ms` 优先、500 ms 起指数退避 + ±10% jitter、硬上限 10 s、
  context 可取消、非可恢复 4xx/413 不重试；外层 loop 识别 `IsRetriesExhausted` 后不再重试，
  消除了原先单次调用最多 4×4=16 个请求的重试相乘。正常路径的并发工具调度、流式解析、
  图片/上下文裁剪逻辑均未引入额外串行化，执行效率不下降；限流与取消场景明显更快。
- **多智能体协作**：对齐 harness subagent 的**整树命名空间 + 跨分支通信 + 祖先中断 +
  深度上限 + 容量感知**。agent 有从 root 起算的斜杠 path（root 隐式 `lead`），
  `list_agents` 返回整树与 capacity，`send_message` 可跨分支/向上发消息，
  新增 `interrupt_agent`（仅祖先可中断后代，前台/后台子代理都支持取消），
  新增默认 `maxDepth=1`（可用 `MINICODE_SUBAGENT_MAX_DEPTH` 调整或 `unlimited`）。
  子代理与 root 共享协作控制工具（`send_message` / `list_agents` / `wait_agent` /
  `interrupt_agent`），委派工具（`subagent` / `subagent_fork`）仅在深度上限允许时暴露；
  已通过 4 条真实 `Session.Prompt → AgentLoop → 工具 → 子 Session` 端到端测试验证触发链路。
- **Computer Use**：新增 Windows UI Automation 无障碍树文本路径——
  `omni_tree`（不超过 max_depth / max_elements 的紧凑文本树 + `tree_id`）与
  `omni_element`（按 UIA pattern 执行 `invoke` / `set_value`），不返回图片、不消耗
  image token、不动鼠标/键盘、不切前台。快照只保存纯数据（子索引路径 + runtime id +
  控件类型），每次动作在新 UIA 线程上下文重取控件并校验身份；不一致返回
  `ELEMENT_STALE` / `WINDOW_CHANGED`，不会操作已变化的控件。
- 测试：Go 全包测试全绿（见 §4），Python computer-use 测试 61 条全绿（新增
  `test_ax_tree.py` 25 条），并用真实 Win32 子窗口完成 UIA `omni_tree` → `invoke`
  Button → `set_value` Edit → 关闭窗口后 `WINDOW_GONE` 的端到端冒烟验证。

## 2. 三方向差距与改动

### 2.1 执行效率

| 项目 | deepseek-harness | MiniCode 改动前 | 本轮落地 |
|---|---|---|---|
| LLM 重试退避 | `packages/llm/llm-retry` / `retry-policy.ts`：`Retry-After` 优先、指数退避+jitter、可取消 | `provider/client.go`、`provider/stream.go` 各自 `time.Sleep(1+rand.Intn(3) 秒)`；忽略 `Retry-After`；不可取消；413 也重试 | 新增 `provider/retry.go` 统一策略：`retry-after-ms` > `Retry-After`（秒/HTTP-date）> 指数退避；默认 3 次重试、500 ms 起始、10 s 硬上限、±10% jitter、Retry-After 上限 60 s；`sleepWithContext` 可即时取消；环境变量 `MINICODE_LLM_MAX_RETRIES` / `MINICODE_LLM_RETRY_BASE_MS` 可调 |
| 不可重试判定 | 认证/请求错误不重试 | 401/402/422 不重试，但 413 与请求体超限错误会盲目重试 | 413 加入 `isNonRetryableStatus`；`IsRequestBodyLimitError` 命中直接返回，交给已有请求体预算逻辑缩减，不再浪费重试 |
| 内外层重试相乘 | 单一重试预算 | provider 内 3 次 × `session/loop.go` 外层 3 次，传输失败最多 16 个请求；外层等待 1 s / 3 s | provider 耗尽后返回 `retriesExhaustedError`（`IsRetriesExhausted`）；`chatWithRetry` 遇到即返回；只有 200 后流中断等外层可恢复错误才外层重试，等待改为 1 s / 2 s 且 ctx-aware |
| 请求体 / 图片预算 | 有 spill / compaction / 图片老化 | 上一轮已有 request body budget、413 恢复、`ageHistoryImages`（保留） | 本轮未回滚；与重试策略配合，413 不再重试而是先缩减 payload |
| 工具并发 / 循环 | 并发子代理、流式工具调用 | 已有 `executeToolsConcurrent`、流式 tool call、后台子代理并发 `maxConcurrentBg=4` | 本轮**未改动**并发调度热路径；仅给 `list_agents` 增加 capacity 可见性；新增 `omni_tree`/`omni_element` 为可选工具，不影响既有工具执行路径 |

### 2.2 多智能体协作

| 能力 | deepseek-harness | MiniCode 改动前 | 本轮落地 |
|---|---|---|---|
| 命名 / 树结构 | `subagent/src/names.ts`、`list-children.ts`：root 为 `lead`，path 从 root 起斜杠分隔，整树 preorder | 只有父会话内局部名；无跨分支寻址；`list_agents` 不含完整树与 path | `SubagentJob.Path`；`agentPath` 生成 `a/b`；`Resolve` 支持 `lead/...` 前缀、session ID、完整 path、唯一局部名，重名返回歧义并列出候选 path；root 调 `Resolve(root,"lead")` 保持既有测试语义 |
| 列表与容量 | `list_agents` 整树 + capacity | 只列局部 jobs，无容量 | `SubagentService.List` 从 root 走整棵后代树（visited 防环），填 path；`Capacity` 返回 root 树内 running 数与 `maxConcurrentBg`；`list_agents` 输出带 path 行，容量行仅在 limit>0 时显示 |
| 跨分支 / 向上通信 | `send_message` 支持跨树；`wait_agent` | 目标解析只在局部/父链，不能跨分支，不能给 lead 发 | `Send` 支持跨分支与向 root（lead）投递；禁止给自己发；`relayText` 的 sender 使用 path（root 显示 `lead`）；resume/wake 用局部 name + Path |
| 中断 | `interrupt_agent` 仅祖先可中断后代；不阻塞等待 | 无 | 新增 `InterruptAgentTool`（`interrupt_agent`），`SubagentService.Interrupt` 校验 Resolve → 禁止自中断 → 校验 ancestor → Cancel 并返回 path；前台子代理改为可取消 ctx；`settleJob`/前台返回把 canceled 标成 `canceled`；非运行态返回 `agent %q is not running`；未知 agent 提示用 path |
| 深度上限 | `maxDepth` 默认 1，超限 `DEPTH_EXCEEDED` | 无 | `defaultMaxSubagentDepth=1`；`Dispatch` 入口计算 `agentDepth(parent)+1` 超限报 `subagent depth %d exceeds maxDepth %d; this agent cannot delegate further`；`MINICODE_SUBAGENT_MAX_DEPTH` 支持 0..N（0 禁止委派）、`unlimited`（-1），非法值回退 1 |
| 权限与工具注册 | subagent 控制工具受权限控制，子代理同样可发现/联系协作者 | 无 `interrupt_agent`；agent 工具只注册给 root primary 会话，子代理拿不到任何协作工具 | `EnableAgentTools` 注册 `interrupt_agent`；新增 `EnableAgentControlTools`（4 个协作控制工具）与 `EnableDelegationTools`（2 个委派工具）；`preparePromptTools` 对非 super 子代理注册控制工具，并用 `SubagentService.canDelegate` 按深度上限决定是否注册委派工具；`agent/agent.go` basePermissions `allow`，`SuperAgentConfig` `deny`；`agent/prompts/worker.txt` 同步说明子代理可用的协作/委派能力 |

### 2.3 Computer Use

| 能力 | deepseek-harness | MiniCode 改动前 | 本轮落地 |
|---|---|---|---|
| 可见性 | UIA 无障碍树（元素 id、文本层级、invoke 等 pattern）作为截图外的结构化观察 | 只有截图：`omni_windows / omni_look / omni_act / omni_stop` | 新增 `omni_tree` / `omni_element`，共 6 个 omni 工具，默认在 Windows 注册；`basePermissions allow`，`SuperAgentConfig deny` |
| 树抓取 | `getAccessibilityTree` 稳定快照、元素 id | 无 | `examples/plugins/computer-use/ax_tree.py`：`ControlFromHandle` + DFS preorder，`e1…` 元素 id，深度默认 6（1..12）、元素数默认 150（1..400），超限节点带 `…`/`truncated`；文本行含类型/名称/automation_id/`[disabled]`/`[offscreen]`；`details=true` 才额外探测 class 与支持的 `actions=invoke/toggle/set_value`（每节点缓存 pattern 探测结果，默认 false 避免额外 UIA 调用） |
| 元素动作 | `invoke`、值设置等；较安全的后台路径优先 | 只能截图后发窗口消息点击/键入，依赖几何与动画 settle | `omni_element`：`invoke` 按 Invoke → Toggle → SelectionItem → ExpandCollapse（按当前状态展开/折叠）→ LegacyIAccessible DoDefaultAction 依次回退；`set_value` 按 Value → RangeValue（数字文本）→ Legacy SetValue 回退；只使用 UIA pattern，不发送鼠标消息、不进系统输入 |
| 快照一致性 | 稳定快照与权限 | 截图 token 绑定几何 | 快照不跨请求持有 COM 对象；只存 path/runtime id/control_type；每次动作按 hwnd 在新 UIA 线程上下文重取控件，校验 path、控件类型、runtime id、窗口矩形；不一致返回 `ELEMENT_STALE` / `WINDOW_CHANGED`；关闭窗口返回 `WINDOW_GONE`；成功动作/`omni_act`/切窗口/`omni_stop` 都会使快照失效 |
| 安全边界 | 后台优先，应用级授权/权限存储 | 原会话工具强制 `background`（无 system input） | `omni_tree`/`omni_element` 同样强制 `background`：拒绝 `virtual_input`（浏览器 CDP 会话）、`system_gated`、整桌面目标与无窗口目标；不修改 `/omni` 系统输入授权；Go 工具永远不切换到真实系统输入，错误提示回退 `omni_look + omni_act` |
| 引擎接口 | — | 只有 `/live/session/start|state|frame|act|task|abort|stop` | `SessionService.tree()` / `element()`，POST `/live/session/tree`、`/live/session/element`；`state()` 暴露 `ax_tree` 概要；`requirements.txt` 增加 `uiautomation>=2.0.29; win32` |

## 3. 改动文件清单

- 执行效率
  - `provider/retry.go`（新）：统一重试策略、`Retry-After` 解析、`sleepWithContext`、`IsRetriesExhausted`。
  - `provider/client.go`、`provider/stream.go`：`Chat` / `ChatStream` 接入统一重试与 413 不可重试；`IsRequestBodyLimitError` 保留并叠加。
  - `session/loop.go`：`chatWithRetry` 识别已耗尽错误、缩短外层等待且 ctx-aware。
  - `provider/retry_test.go`（新）：Retry-After 解析/上限、退避边界、瞬时重试、ctx 取消、4xx 不重试、耗尽标记。
- 多智能体协作
  - `session/subagent.go`：Path/深度上限、整树 List、Resolve 全树寻址与歧义提示、Send 跨分支/lead、Interrupt、Capacity、canceled 结算。
  - `tools/agents.go`：`JobInfo.Path`、`AgentInterruptor`/`AgentCapacityReporter` 可选接口、`list_agents` 输出 path/capacity、`interrupt_agent` 工具。
  - `session/prompt.go`：注册 `interrupt_agent`；拆分 `EnableDelegationTools` / `EnableAgentControlTools`，`EnableAgentTools` 组合两者 + goal 工具。
  - `session/session.go`：`preparePromptTools` 为非 super 子代理启用协作控制工具，深度允许时启用委派工具。
  - `session/subagent.go`：新增 `canDelegate`（基于 `agentDepth` 与 `maxDepth`）。
  - `agent/agent.go`：`interrupt_agent`、`omni_tree`、`omni_element` 权限（base allow / super deny）；`agent/prompts/worker.txt` 更新为与协作/委派工具一致的说明。
  - `tools/agents_test.go`：新增 path/capacity 渲染、interrupt 校验/成功/不支持 dispatcher 测试。
  - `session/subagent_tree_test.go`（新）：树 path/lead 前缀/局部名消歧/跨分支与向上发消息、重名拒绝、深度上限、祖先中断（含 sibling 拒绝、嵌套 path、前台取消、重复中断）、capacity。
  - `session/subagent_e2e_test.go`（新）：4 条真实模型循环端到端触发测试（fake OpenAI-compatible SSE 服务驱动父/子 Session 真实 `AgentLoop` 与工具执行）。
- Computer Use
  - `examples/plugins/computer-use/ax_tree.py`（新）：UIA 树抓取、文本渲染、路径/runtime id 校验、invoke/set_value 模式回退、`capture_tree`/`perform_action` 每请求独立 UIA 线程上下文。
  - `examples/plugins/computer-use/session_live.py`：`_ax_snapshot` 生命周期；`tree`/`element` 服务方法；act/stop/切换窗口/侧边动作失效；`state.ax_tree`。
  - `examples/plugins/computer-use/engine.py`：POST `/live/session/tree`、`/live/session/element` 路由。
  - `tools/omni_tree.go`（新）：`OmniTreeTool`、`OmniElementTool`、`omniErrorHint`；`tools/omni.go` 的 `OmniTools()` 注册 6 工具。
  - `tools/omni_test.go`：fake 引擎补 tree/element 端点；新增转发/截断/details/校验/错误码提示测试；工具列表断言更新。
  - `session/default_tools_test.go`：Windows 默认可见 omni 工具列表更新为 6 个。
  - `examples/plugins/computer-use/tests/test_ax_tree.py`（新，25 条）：快照限制/裁剪/渲染、元素身份校验、pattern 优先级与回退、set_value 各分支、SessionService 快照生命周期与错误码。
  - `examples/plugins/computer-use/requirements.txt`：加入 uiautomation 依赖。
  - `docs/omni-demo.md`：工具表与行为/安全边界说明更新。

## 4. 测试与验证证据

已执行（Windows，工作目录 `D:\project_ai\mini_code`）：

1. 构建与 vet
   - `go build -mod=vendor ./agent ./approval ./channels ./config ./job ./plugin ./provider ./session ./tools ./util ./web .` → OK
   - `go vet -mod=vendor ./agent ./approval ./channels ./config ./job ./plugin ./provider ./session ./tools ./util ./web .` → OK
2. Go 全量包测试
   - `go test -mod=vendor -count=1 ./agent/... ./approval/... ./channels/... ./config/... ./job/... ./plugin/... ./provider/... ./session/... ./tools/... ./util/... ./web/...`
   - 结果：**全绿**（`channels` 12.5s、`config` 1.3s、`plugin` 11.9s、`provider` 2.9s、`session` 97.1s、`tools` 95.8s、`util` 0.7s、`web` 104.8s；`agent`/`approval`/`job` 无测试文件）。
   - 首轮全量时发现 `TestRetryDelayHonorsRetryAfterAndBoundsBackoff` 暴露 jitter 在硬上限之后仍可 +10%（10.39 s）；已把硬上限钳制放到 jitter 之后，`provider` 复测通过。
3. Python computer-use 测试
   - `python -m unittest discover -s examples/plugins/computer-use/tests -p "test_*.py"` → 61 tests OK（约 15 s，含新增 `test_ax_tree.py` 25 条）。
4. 真实 Windows UIA 冒烟（临时脚本，验证后已删除）
   - 启动真实 Win32 子窗口（`MiniCodeAxSmoke`，含标准 `BUTTON` id=101 与 `EDIT` id=102）；
   - `ax_tree.capture_tree(hwnd, details=True)`：9 个元素、127 ms、`tree_id` 正常，正确暴露 Button/Edit 及 `actions=invoke` / `actions=set_value`；
   - `perform_action(..., "invoke")` 命中 Button：子进程收到 `WM_COMMAND` / BN_CLICKED，`clicked=1`；
   - `perform_action(..., "set_value", "hello UIA")` 命中 Edit：`WM_GETTEXT` 与 `ValuePattern.Value` 都读到 `hello UIA`；
   - 关闭窗口后用旧条目再动作：返回 `error_code=WINDOW_GONE`，不会误操作/抛裸 COM 异常。
5. `TestOmniTreeAndElementForwarding` / `TestOmniTreeAndElementValidationAndErrors`：验证文本-only（无 image part）、参数转发、空字符串 `set_value`、错误码与提示、超限提示。
6. 多智能体协作真实触发端到端（`session/subagent_e2e_test.go`，`go test -mod=vendor -count=1 ./session -run 'TestSubagent.*EndToEnd' -v`）
   - `TestSubagentCollaborationEndToEnd`：真实 fake SSE 模型驱动 root `subagent` → 子 Session 独立 `AgentLoop` 运行并完成 → `wait_agent` 收到 settlement 注入（含子结果）→ `list_agents` 看到 `reviewer` → `send_message` 唤醒空闲子代理产生第二轮模型请求 → 父收到 follow-up settlement。
   - `TestSubagentNestedDelegationToolsEndToEnd`（`MINICODE_SUBAGENT_MAX_DEPTH=4`）：reviewer 子代理拿到 `subagent`/`subagent_fork`/`send_message`/`list_agents`/`wait_agent`/`interrupt_agent`，实际委派 `reviewer/checker`，`list_agents` 输出 `reviewer/checker` 整树 path，checker 结算注入 reviewer。
   - `TestSubagentCrossBranchAndLeadMessagingEndToEnd`（默认 `maxDepth=1`）：depth-1 子代理拿不到委派工具、但拿到 4 个协作控制工具；reviewer 用 `send_message` 跨分支发给正在运行的 fixer（steer + 下一轮注入），并向 `lead` 上报，root 收齐两名子代理 settlement 后完成。
   - `TestSubagentInterruptToolEndToEnd`：子代理模型请求进行中时 root 调 `interrupt_agent`，子请求 context 被取消、子代理结算为 `canceled`、settlement 注入 root。
   - 4 条测试全部 `PASS`（单次约 0.3–0.5 s/条）。
7. 前缀缓存稳定性（`session/subagent_prefix_test.go`，`TestSubagentToolsDoNotBreakPromptPrefixCache`）
   - root 的 system prompt 与有序 tool schema 多次渲染逐字节一致；root 派生子代理并结算后前缀不变；
   - depth-1 子代理跨回合 system prompt + tool schema 逐字节一致（含 4 个协作控制工具、无委派工具）；
   - `MINICODE_SUBAGENT_MAX_DEPTH=4` 时 depth-1 子代理含委派工具且跨回合稳定，再派生孙代理后自身前缀不变；
   - worker system prompt 为静态文本。子代理协作工具均为静态注册，不向 system prompt 注入每轮变化的时间戳/状态，不破坏 prompt prefix cache。

## 5. 效率不下降分析

- **正常聊天/工具路径**：未改动 `executeToolsConcurrent`、流式工具调用、子代理并发度；新增工具只在模型主动调用时工作。
- **LLM 重试**：
  - 旧实现每次退避固定 `1–3 s` 随机；新实现在无 `Retry-After` 时按 500 ms / 1 s / 2 s 指数退避（带 ±10% jitter，10 s 硬上限），首次重试最多等 550 ms 而非 1–3 s；
  - 有 `Retry-After` / `retry-after-ms` 时按服务端指示等待（测试里 60 ms 即恢复，旧实现要等 1–3 s），429 限流时不会提前重发；
  - 413/不可重试 4xx 不再做无意义的 1–3 s 退避重试；
  - `sleepWithContext` 取消立即返回（旧 `time.Sleep` 会卡满退避，测试验证 80 ms context deadline 在 1 s 内返回且只发 1 次请求）；
  - 取消内外层相乘：传输失败总请求数从最多 16 降为最多 4（provider 1 次 + 3 次重试），外层只对 200 后断流等错误重试；外层等待从 1 s / 3 s 降为 1 s / 2 s。
- **Computer Use**：
  - `omni_tree` 返回纯文本而非 JPEG image part，对按钮/列表/表单场景减少上下文 token 与模型视觉处理；限制默认 150 元素/深度 6，避免大 UI 树失控；`details=false` 默认不探测 pattern，减少 UIA 往返；
  - `omni_element` 单次工具调用即可完成动作并返回结果，不等待 `omni_act` 的 400 ms 无变化判定/最多 3 s 的帧 settle，也不抓下一帧；真实冒烟 capture ~127 ms、单次 UIA pattern 动作约 0.5 s（含 COM/Provider 调用），仍显著小于「截图 + 动作 + 等帧 + 再截图」的链路；
  - 快照只在 `SessionService.lock` 内做短临界区读写，和现有 `act_local` 串行边界一致，未引入全局锁或后台轮询。

## 6. 有意保留差距 / 后续可选

- **workflow**：按用户明确要求不做；`EnableAgentTools` 不注册、无替代实现（与既有迁移台账 B4 一致）。
- **应用级授权 / 持久 allow-deny 存储**：harness `computer-use/cua` 有 `application-access.ts` / `permission-store.ts`；MiniCode 当前以「默认后台消息 / 新 UIA 工具仅 background」+ 权限表 allow/deny 控制，本轮未做按应用的持久授权 UI 与存储。若后续需要跨应用审批，可在 engine 侧加应用白名单并复用现有审批机制。
- **UIA 慢/挂起进程隔离**：当前 UIA 调用在请求线程内执行（与 `SessionService.lock` 串行），遇到无响应应用可能阻塞该次请求直至 UIA 超时；尚未做独立进程/线程超时隔离。现有 `omni_look` 的 WGC/帧等待同样有超时边界，后续可为树抓取加子进程/超时 wrapper。
- **子代理高级能力**：harness 的模型/预设按子代理选择、wait/park、out-of-process subagent、archive/catalog 等未移植；MiniCode 保留单进程内子代理与现有 `wait_agent` 语义。
- **浏览器/隔离浏览器无障碍树**：`omni_tree`/`omni_element` 只支持原生窗口后台会话；`/omni` 的 CDP 隔离浏览器继续走 `cu_live`/截图链路（`virtual_input` 会话会被明确拒绝并给出提示）。
- **前端**：本轮未改 `web/ui`，沿用现有工具展示；不需要重新构建前端。

## 7. 验证记录

- 最终一轮 `go test -mod=vendor -count=1 ./agent/... ./approval/... ./channels/... ./config/... ./job/... ./plugin/... ./provider/... ./session/... ./tools/... ./util/... ./web/...`：全绿（全部包 `ok` 或无测试文件）。
- `go build` / `go vet`（可构建包集）：exit 0。
- `python -m unittest discover -s examples/plugins/computer-use/tests -p "test_*.py"`：`Ran 61 tests ... OK`。
- 真实 Win32 UIA 冒烟：`SMOKE OK`（Button invoke 触发 `WM_COMMAND`；Edit set_value 后 `WM_GETTEXT` 与 `ValuePattern.Value` 均为 `hello UIA`；关闭窗口后 `WINDOW_GONE`）。
- 临时脚本目录 `_work_*_cu_smoke` 已在结束前删除。
- 多智能体协作端到端复测：`go test -mod=vendor -count=1 ./session -run 'TestSubagentCollaborationEndToEnd|TestSubagentNestedDelegationToolsEndToEnd|TestSubagentCrossBranchAndLeadMessagingEndToEnd|TestSubagentInterruptToolEndToEnd' -v` → 4/4 PASS；并复跑 `./session/...` 全量（见提交前测试输出），其余受影响包 `./tools/... ./channels/... ./provider/... ./config/... ./plugin/... ./util/...` 全绿。

## 8. 补充修复（新会话开启团队模式 + 桌面构建更新）

### 8.1 现象与根因

- 用户在「新建会话」界面无法开启多智能体协作（团队模式）：`web/ui/js/components/Topbar.js` 的 `showTeam` 要求 `!!current`，而新会话在发送第一条消息前没有会话 ID，环境面板里只有「子智能体 / 后台任务」两行，「共享任务」行（团队模式开关）不渲染；同时团队模式只能通过 `POST /api/sessions/{id}/team` 写到已存在的会话。
- 已安装/运行的桌面程序（`D:\mini-code-work\mini_code.exe`，由 `更新重启.bat` 从 `build\windows\mini_code.exe` 复制）构建于 2026-12-29 15:13，早于 `2959d80`（19:13）和 `ed5c115`（19:42）：旧二进制里的子代理拿不到任何协作工具、也没有整树寻址/跨分支通信/`interrupt_agent`/深度上限修复，因此「多智能体协作没法用」。

### 8.2 修复

- 前端 `Topbar.js`：`showTeam` 不再要求存在 `current`，新会话（根会话、非 super）同样显示「共享任务」行。
- 前端 `actions.js`：`setTeamEnabled` 在无当前会话时把开关写入 `state.team.enabled` 作为新会话草稿（不调用 `/team` API）；`send()` 在创建新会话的首条消息里携带 `team: true`；`adoptNewSession` 清空 `parentId/currentRole` 并调用 `loadTeam()` 读取服务端投影；`loadTeam` 在无当前会话时不再清空草稿。
- 前端 `TeamPanel.js`：新会话草稿态显示「团队模式已开启 — 发送第一条消息后生效」/「发送第一条消息时生效」提示。
- 后端 `web/web.go`：`SendMessageRequest` 新增 `team` 字段，仅对无 `session_id` 的新会话透传 `Message.Team`。
- 后端 `channels/channels.go`：`Message.Team`；`resolveSession` 在创建会话后、发出 `session_created` 事件之前调用 `mgr.Teams().TeamSetEnabled(created.ID(), true)`，保证第一条 `Prompt` 就带上 `team_task_*` 工具与团队策略。
- 重新构建 `build\windows\mini_code.exe`（含 `2959d80` + `ed5c115` + 本次修复）；运行中的 7500 桌面实例未重启，需运行 `更新重启.bat`（或关闭后重新打开）才会切换到新构建。

### 8.3 新增测试

- `channels/hub_test.go` `TestHubNewSessionTeamFlag`：`Message.Team=true` 的新会话在第一条模型请求里即包含 `team_task_create` 与 `Agent Teams is available in this session.` 策略，Team 模式已持久化；不带标记的新会话保持关闭且不泄露团队工具。
- `web/team_api_test.go` `TestSendMessageTeamFlagCreatesTeamSession`：`POST /api/messages {"content":..., "team":true}` 创建的新会话 `GET /api/sessions/{id}/team` 返回 `enabled: true`。
- `web/ui/test/team.test.mjs`：新会话环境面板可见「共享任务」行并可切换团队模式草稿、首条消息 body 携带 `team: true`、关闭草稿后不再携带；`adoptNewSession` 读取服务端团队投影并清空父子状态。

### 8.4 验证记录

- 新增定向测试：`go test -mod=vendor -count=1 ./channels -run TestHubNewSessionTeamFlag -v`、`./web -run 'TestSendMessageTeamFlagCreatesTeamSession|TestTeamAPI' -v` 全部 PASS。
- UI：`node --import ./test/helpers/register.mjs --test test/team.test.mjs` 10/10 PASS；`test/render.test.mjs` 39/39 PASS。
- 全量：Go 全部包 `ok`（`channels` 10.1s、`config` 0.8s、`plugin` 11.7s、`provider` 1.3s、`session` 111.2s、`tools` 116.5s、`util` 0.5s、`web` 122.8s；`agent`/`approval`/`job` 无测试文件）；UI `npm test` 127 条 126 pass / 1 fail，唯一失败是已知的 `vendor.test.mjs` CRLF 字节差（与基线一致）。
- `go vet -mod=vendor ./agent ./approval ./channels ./config ./job ./plugin ./provider ./session ./tools ./util ./web .` 与 `go build -mod=vendor -tags desktop_default -ldflags="-H windowsgui -s -w" -o build\windows\mini_code.exe .` 均通过；新 exe 内已确认包含 `interrupt_agent`、`EnableAgentControlTools`、`canDelegate` 与「新会话将开启团队模式」等新代码/新 UI 文案。

## 9. 多智能体协作易用性与 harness 对齐（与 ds-harness 逐项比对后的补充）

### 9.1 与 deepseek-harness 的差异定位

- harness 的 Team 模式默认关闭（`packages/team/agent-team` 的 `defaultEnabled: false`），开启后只注入 `teamPolicy`（本仓库已逐字对齐），由模型自行决定是否使用 `subagent` + `team_task_*` 协作；harness 没有“先建任务板再并行委派”的强制流程提示，也没有在输入区放团队开关（入口在模型/思考菜单里）。
- MiniCode 改动前的问题：
  1. 团队开关只藏在右侧「环境」面板的「共享任务」行里，新会话/主会话输入区看不到，不好用；
  2. Team 模式提示原本只有 harness 的 `teamPolicy`；中间版本曾额外加入“先建共享任务再派子代理”的主动强制流程，现已按要求移除，完全对齐 harness 非强制语义；
  3. 子代理没有身份说明（在名字、父代理、root 是谁），也没有深度上限提示；列表/任务板里只显示子会话标题和通用 `work` 角色，看不出 teammate 名称和职责；
  4. `wait_agent` 连续阻塞等待会被通用重复调用检测误判为卡死循环并注入 nudge；后台子代理启动回执过长，挤占上下文；
  5. 默认 maxDepth=1 时，取消/中断只停直接子代理，嵌套孙代理任务/外部任务不会一并取消。

### 9.2 改动

- **合并后的模式与团队菜单**：`web/ui/js/components/Composer.js` 把原来并排的「选择模式」和「团队协作」两个 chip 合并为一个 `模式 · 团队开/关` 入口（`#btn-mode`，显示当前是完整/谨慎模式以及团队开/关，团队开启时整颗高亮），点击弹出统一菜单：上半部分是执行模式（完整模式/谨慎模式，沿用 `#mode-menu .mdm-item`），分隔线下方是团队协作开关（整行可点、`role="switch"`、`aria-checked`，`#btn-team-mode`）；切换团队模式不会关闭菜单，点击菜单外关闭。子会话（`parentId`）与 `super` 会话隐藏团队状态和菜单里的团队分区，只保留执行模式。沿用 `setTeamEnabled`（新会话走草稿并在首条消息携带 `team: true`，已有会话走 `POST /api/sessions/{id}/team`）。`web/ui/css/layers.css` 增加 `.chip-btn.mode-chip`、`.mode-chip-sep`、`.mdm-head`、`.mdm-sep`、`.mdm-team-item`、`.mdm-switch`、`.sr-only` 样式并移除旧 `.team-chip` 样式。
- **Team 策略只保留 harness 逐字内容，不强制模型**：`session/prompt.go` 移除 `teamProactivePolicy` 与 system prompt 的「团队主动协作」part，Team 模式下只注入 harness 逐字 `teamPolicy`（part「团队协作」）；`teamPolicyReminder(true)` 只包裹 `teamPolicy`，`teamPolicyReminderForHistory` 移除旧 proactive head 特判；关闭 Team 的退役通知改为 harness `disabled` 默认文案 `The earlier instructions from team:policy no longer apply.`（自定义退休文案属于 harness `unloaded` 卸载场景，MiniCode 无运行时卸载）。`agent/prompts/build.txt` 移除 1-4 步“多工作流必须主动委派/先建共享任务/立即启动 subagent”的强制段落，恢复 harness 的中性委派指导（同一消息并行委派、等待、收齐结果）；`worker.txt` 仅保留中性的深度提示。
- **Team 开关在运行中下一步生效（对齐 harness「后续步骤」语义）**：原来 `preparePromptTools` 只在 `Prompt` 开始时读一次 Team 状态，运行中切换开关要等下一个任务才生效，导致用户中途开启团队后模型在同一次任务里看不到团队工具。现在：
  - `session/loop.go` 新增 `stepSync` 钩子，在每个模型步骤开始前（注入用户消息之后、压缩/计数之前）调用，可刷新 messages、工具定义和 system prompt；
  - `session/session.go` 的 `Prompt` 注册该钩子：检测 `Teams().TeamEnabled(s.ID())` 与当前状态不一致时，开启调用 `pb.EnableTeamTools`（注册 4 个 `team_task_*`）、关闭调用 `pb.DisableTeamTools`（配合 `tools.ToolRegistry.Unregister` 从定义和可执行表中移除），重新过滤工具定义与 system prompt，并在对话尾部追加 `teamPolicyReminder(true)` 或关闭退役提醒；不重写缓存中的 system head；
  - 这样用户中途开启/关闭团队后，当前运行任务的下一步就能看到/失去团队工具和策略，不强迫模型必须使用。
- **子代理身份与深度提示（动态身份，对齐 harness `subagent:identity`）**：`agentIdentityText`（`session/prompt.go`）按 harness 原文生成 root/child 身份说明（root 为 `lead`；child 说明由谁委派、自己的名字、root 是 `lead`、`send_message`/`list_agents` 用法）；Team 关闭时 child 的汇报句与 harness 逐字一致（`When you finish, use send_message to send a self-contained result to the agent that delegated you. ...`），Team 开启时省略该句。`subagentDepthNotice` 在达到 maxDepth 时提示不要继续调用 `subagent`。`preparePromptTools` 为 root 和子代理设置，并在 system prompt 中新增「智能体身份」「委派深度」part。Team 模式切换改变 child 身份指引时（`Prompt` 跨轮次与 `stepSync` 运行中），在下一次请求尾部追加 `<agent-identity-update>` 身份快照，不重写缓存 system head；压缩时同时剥离 Team 策略提醒与身份快照，并用当前状态重建 system prompt。root 身份与深度提示本身不依赖 Team 模式。
- **并发与取消**：`session/subagent.go` 将 `maxConcurrentBg` 从 4 提到 8（与 harness `maxActiveSubagents` 默认一致）；`CancelAll` 改为 BFS 递归取消所有后代；`channels/channels.go` 的 `CancelTask` 同样递归取消所有后代外部任务（含孙代理）。
- **等待/死循环检测**：`session/loop.go` 新增 `allWaitAgentCalls`，当一批工具调用全是 `wait_agent` 时清零重复/交替计数并直接返回，合法连续阻塞等待不再触发重复 nudge。
- **启动回执瘦身**：`tools/agents.go` 后台启动返回收敛为 `started subagent <name> (role <role>, session <id>)`，与 harness `started subagent ${name}` 风格一致，避免长说明挤占上下文。
- **名称/描述透出**：`session/store.go` 的 `ListChildren` SQL 通过 `json_extract(metadata, '$.agent_name'/'$.agent_description')` 读取；`web/web.go` 的 `SessionSummary` 新增 `agent_name`/`agent_description`（`summarize` 与 `summarizeSummary` 均填充）；`session/subagent.go` 子会话标题优先取 `spec.Description`（再退 Goal、name，截 50 runes）；`web/ui/js/components/panels/TasksPanel.js` 用 `agent_description` 作标题、`agent_name` 作 kind，tooltip 带 agent_name。

### 9.3 新增/更新测试

- `session/agent_identity_test.go`（新）：身份/深度文案（对齐 harness 原文）、PromptBuilder 身份与 Team 策略 part（无「团队主动协作」part、无强制流程措辞）、身份快照 reminder 往返、root 与 child 的 `preparePromptTools`（子会话 title=description、identity/depth 存在、无 `subagent` 工具）。
- `session/team_prompt_test.go`：`TestCompactionRebuildsSystemPromptForTeamPolicy` 覆盖启用时补发 reminder、system head 已含策略时不重复补发、禁用时退役通知；新增 `TestTeamToggleAppliesOnNextStepWithinSameRun`（运行中开启/关闭 Team 后，同一次任务的下一步请求立即出现/移除 4 个 `team_task_*` 工具并携带 reminder/retirement，system head 不变且 reminder 落盘）；新增 `TestChildIdentityUpdatesWhenTeamTogglesAcrossPrompts` 与 `TestChildIdentityUpdatesWhenTeamTogglesMidRun`（子代理身份随 Team 开关在下一请求追加 `agent-identity-update` 快照、不重写 system head、落盘）；新增 `TestRebuildContextStripsAgentIdentityReminder`（压缩剥离身份快照与策略提醒）。
- `tools/registry_test.go`：`TestUnregisterRemovesToolFromDefinitionsAndExecution`（Unregister 同时移除定义、查询和执行）。
- `session/loop_repeat_test.go`：`TestNoNudgeOnRepeatedWaitAgent`（连续 4 次 `wait_agent` 不触发 repeat/alternate nudge）。
- `tools/agents_test.go`：后台启动回执收敛断言（`started subagent reviewer`、<=120 字、不含子结果）。
- `web/team_api_test.go`：`TestChildrenAPIExposesAgentIdentity`（children API 与 `/api/sessions/{id}` 返回 `agent_name`/`agent_description`）。
- `web/ui/test/team.test.mjs`：合并后的模式与团队菜单（未打开菜单不渲染开关、打开后菜单含完整/谨慎两项与团队开关、新会话草稿切换且不请求团队 API、子会话与 super 隐藏团队项）。

### 9.4 实机验证（历史记录：移除强制流程前；隔离 7501，默认模型 DeepSeek-V4.1-Flash）

> 以下实测发生在 `134df5a`/`7c2c7a5` 带主动流程提示的版本。对齐 harness 后已移除强制提示，是否使用 Team 工具取决于模型自身判断；本节仅保留当时的任务板/子代理/UI 链路实测记录。

- 隔离环境：`MINICODE_HOME` 指向临时目录，`web -p 7501`，工作区含 3 个有缺陷模块与 7 个 unittest（基线 4 fail）；7500 实例未触碰。
- **Team 模式自然 prompt**（`team: true`，不额外提示“用多智能体”）：Lead 先并行 `team_task_create` 3 个任务（各自 writeScopes 为 `modules/auth.py`/`billing.py`/`report.py`），紧接着下一条 assistant message 并行启动 `auth-dev`/`billing-dev`/`report-dev` 三个子代理；三者各自 claim→修复→complete，Lead 连续 3 次 `wait_agent` 未被 nudge，最后读文件复核并跑通 7/7 测试；children API 返回 `agent_name` 与 `agent_description`，任务板 3 个任务全部 completed。
- **非 Team 默认模式回归**：同一 prompt 下模型仍可正常串行修复并跑通 7/7，`children=[]`、`team.enabled=false`，无回归；这符合 harness 默认关闭 Team 的设计，同时输入区现在可一键开启团队协作。
- **测量**：Team 流程从发送到全部子代理收敛并完成验证约 30–40 s（3 个 teammate 并行），任务板、子代理列表和最终验证链路全部打通。

### 9.5 测试结果

- 定向：`go test -mod=vendor -count=1 -run "TestAgentIdentity|TestPromptBuilderIdentity|TestContextPlanIdentity|TestNoNudgeOnRepeatedWaitAgent|TestTeamPolicy|TestCompactionRebuildsSystemPromptForTeamPolicy|TestTeam" ./session` → OK；`./tools`、`./web` 新增用例通过。
- 全量：`ok`（channels/config/plugin/provider/session/super/tools/util/web）；其中 `session` 全量复跑通过（一次并行全量时 `TestTitleRequestTurnsThinkingOff` 偶发超时，单独复跑 `ok`）。
- UI：`npm test` 128 tests / 127 pass / 1 fail，唯一失败仍是已知 `vendor.test.mjs` CRLF 字节差（与基线一致）；`test/team.test.mjs` 11/11 pass。
- `go vet` 与 `go build -mod=vendor -tags desktop_default -ldflags="-H windowsgui -s -w" -o build\windows\mini_code.exe .` 通过。
- 验证结束后已停止 7501 实例并删除临时测试目录。
- 对齐 harness / 移除强制流程后复测：`go vet -mod=vendor ./agent ./approval ./channels ./config ./job ./plugin ./provider ./session ./tools ./util ./web .` 通过；`go test -mod=vendor -count=1 ./session` 全量通过（98.4s）；定向 `session`（身份/Team 策略 part、无强制措辞、retirement 文案、运行中切换、子代理身份跨轮与运行中更新、压缩剥离身份快照）通过；`channels`（`TestHubNewSessionTeamFlag`）、`tools`（`TestUnregisterRemovesToolFromDefinitionsAndExecution`）、`web`（Team/Children/Agent API）定向通过；桌面 exe 重建通过。未触碰 7500 运行实例。
