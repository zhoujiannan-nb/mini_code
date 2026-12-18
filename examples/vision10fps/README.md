# Qwen3.8-Flash-Next-W4A16 视觉增强版（vision-10fps）

在 gpu8（8×RTX 4090 24GB）上，把 Qwen3.8-Flash-Next W4A16 的**视觉编码器与 LLM 解耦**，
实现约 **10 fps 采集 + 低延迟实时视频理解**，支持 RTSP/RTMP/HTTP/本地文件/摄像头接入，
并控制多模态 KV 占用。附带一个配套 Agent Demo（工具调用 + Web 控制台）。

---

## 1. 方案设计

### 1.1 为什么要改编码器和输入方式

原模型是端到端多模态（Qwen4ExpForConditionalGeneration，27 层 ViT + MoE LLM，hidden 2560，48 层）。
如果每个 10fps 的视频帧都走「送 vLLM → 内置 ViT 编码 → 拼进 prompt」的常规路径：

* vLLM 引擎需要反复做图像预处理 + ViT 前向，挤占 KV cache 和前缀缓存，延迟抖动大；
* 10fps 产生大量**高度冗余**的帧，语义 token 迅速撑爆上下文/KV；
* 视频流是持续不断输入的，不是一次性离线推理。

### 1.2 改造后的架构

```
RTSP/文件/合成源 (10fps 采集线程)
        │  最新帧（只保留最新）
        ▼
关键帧门控 KeyframeGate  ← 64×36 灰度缩略图；global(全局均值差) + local(8×6 分块最大差)
        │  只有"真的变了"的帧才编码；静态场景 5s 保活；硬上限 max_encode_fps=3
        ▼
独立 Sidecar（FastAPI, 端口 9011, GPU0）
   VisionEncoder: transformers Qwen4ExpVisionModel 只加载视觉塔（333 tensors ≈0.9GB bf16，
     来自 model-00015-of-00017.safetensors 的 model.visual.*），编码为预计算 embedding
     [n_tokens, 2560] bf16，约 22–65 ms/帧（64 token 预算 → px=65536 → grid[1,12,18] → 54 tokens）
   每个流维护：关键帧环形缓冲（默认 64 帧，含 JPEG 供 UI）、事件/问答文本时间线
        ▼
vLLM 主服务（端口 9007, TP4×PP2+EP, 8 卡, MTP 投机解码）
   通过 `--enable-mm-embeds --enable-prompt-embeds` 接收 content part
     {"type":"image_embeds","image_embeds":{"image_embeds":<base64 torch.save>,"image_grid_thw":[t,h,w]}}
   跳过内置 ViT，直接进入 LLM prefill → 文本回答
```

**多模态 KV 控制**由三层组成：

1. **采集层不解码成 LLM 输入**：10fps 采集，但只把「最新帧」交给门控。
2. **门控层**：仅当画面显著变化或达到保活间隔才编码；快速运动时 `max_encode_fps=3` 硬限流。
   默认 `static_thresh=0.040`、`change_thresh=0.120`，`score=max(global, local)` 兼顾全屏变化和局部小运动。
3. **窗口层**：每次提问只取最近 `window=3` 个关键帧，并在 `window_span=4.0s` 上均匀抽样（避免 3 帧挤在同一瞬间）；
   同时受 `max_window_tokens=512` 硬预算约束（每帧 54 tokens，3 帧 = 162 tokens）。
   更早的历史以**纯文本事件时间线**（≤12 条、每条 ≤120 字）注入 prompt，几乎不占 KV。

结果：一条 10fps 动态视频流，LLM 侧每次只消耗 ~162 个多模态 token（4 路并发时 GPU KV 占用 4.8%）。

---

## 2. 部署与使用

部署目录：`/data/models/deploy/Qwen3.8-Flash-Next-W4A16-AutoRound-server-vision10fps/`

| 文件 | 说明 |
|------|------|
| `start_vllm.sh` | 启动 vLLM 主服务（9007, MTP 默认开，`MTP=false` 可关） |
| `start_sidecar.sh` | 启动 sidecar（9011, GPU0, 端口/URL 可用环境变量覆盖） |
| `deploy.sh` | `up / down / status / wait / logs [n]` |
| `encoder.py` | 视觉编码器（加载视觉塔权重 + 预热 + 编码） |
| `keyframe.py` | 关键帧门控（global + 局部块差异） |
| `source.py` | RTSP/文件/合成源与采集线程（断线自动重连、10fps 节流） |
| `runtime.py` | 单流运行时：门控→编码→关键帧窗口/时间线→问答/自动解说 |
| `vllm_client.py` | vLLM 客户端（image_embeds 多帧提问、纯文本工具调用） |
| `app.py` | FastAPI（REST + Agent + Web 控制台 `/demo`） |

### 2.1 启停

```bash
D=/data/models/deploy/Qwen3.8-Flash-Next-W4A16-AutoRound-server-vision10fps
bash $D/deploy.sh up        # 启动 vLLM(9007) + sidecar(9011)
bash $D/deploy.sh wait      # 等待就绪（vLLM 约 2~3 分钟）
bash $D/deploy.sh status
bash $D/deploy.sh down
```

前置条件：9007 端口空闲（旧 `qwen9007w4a16` 容器和 maya-router 已停止；
如需恢复 maya：`/data/maya-deploy/start.sh single-up`）。

### 2.2 对外入口

* **LLM / 多模态（兼容 OpenAI API）**：`http://<gpu8>:9007/v1`，模型名 `qwen3.8-flash-next`
  * 普通文本对话：直接 `/v1/chat/completions`
  * 传预计算图像嵌入：content part `type: image_embeds`（见 `vllm_client.py` 示例），跳过 ViT，延迟最低
  * 也兼容原生 `image_url` / `video`（走内置 ViT，`--limit-mm-per-prompt image 64`）
* **视频流 Sidecar**：`http://<gpu8>:9011`
* **Agent Demo Web 控制台**：浏览器打开 `http://<gpu8>:9011/demo`

### 2.3 Sidecar REST API

```bash
# 1) 创建 RTSP 流（url 支持 rtsp:// rtmp:// http:// 本地文件路径 /dev/video0，或 "synthetic" 合成演示流）
curl -s -X POST http://127.0.0.1:9011/streams -H 'Content-Type: application/json' -d '{
  "id":"cam1", "url":"rtsp://user:pass@192.168.1.10:554/stream1", "target_fps":10,
  "frame_tokens":64, "window":3, "max_window_tokens":512, "window_span":4.0,
  "max_encode_fps":3.0, "narration_interval":0
}'

# 2) 查看状态（采集帧率、编码帧率、单帧耗时、关键帧时间线、token 预算等）
curl -s http://127.0.0.1:9011/streams/cam1

# 3) 就画面提问（只发送最近窗口关键帧 + 事件时间线）
curl -s -X POST http://127.0.0.1:9011/streams/cam1/ask -H 'Content-Type: application/json' \
  -d '{"question":"画面里有什么？发生了什么变化？","k":3,"max_tokens":96}'

# 4) Agent 问答（自动调用 ask_stream / get_state 工具，最多 4 轮）
curl -s -X POST http://127.0.0.1:9011/agent/chat -H 'Content-Type: application/json' \
  -d '{"stream_id":"cam1","message":"现在画面在发生什么？"}'

# 5) 其他
curl -s http://127.0.0.1:9011/streams/cam1/snapshot -o snap.jpg     # 最新帧
curl -s http://127.0.0.1:9011/streams/cam1/keyframes?n=8           # 最近关键帧（JPEG+元数据）
curl -s http://127.0.0.1:9011/streams/cam1/events                   # 事件时间线
curl -s -X POST http://127.0.0.1:9011/streams/cam1/stop             # 停止
```

`StreamCreate` 主要参数（默认值）：

| 参数 | 默认 | 说明 |
|------|------|------|
| `target_fps` | 10 | 采集帧率（对快源做节流，慢源自动跟随） |
| `frame_tokens` | 64 | 每帧视觉 token 预算（px = tokens×1024；64→54 tokens）。过低（如 12）会明显掉准确率 |
| `window` | 3 | 每次提问发送的关键帧数上限 |
| `max_window_tokens` | 512 | 多模态 token 硬预算（关键帧不会超过它） |
| `window_span` | 4.0 | 关键帧在时间窗上均匀抽样的跨度（秒），0 = 取最近 k 帧 |
| `max_encode_fps` | 3.0 | 编码帧率硬上限（保护 GPU 和 KV） |
| `static_thresh` / `change_thresh` | 0.040 / 0.120 | 门控阈值（global/local 取最大） |
| `max_interval` | 5.0 | 静态场景保活编码间隔（秒） |
| `narration_interval` | 0 | >0 时后台自动生成事件解说（秒），写入事件时间线 |

### 2.4 环境变量

* `start_vllm.sh`：`PORT=9007 NAME=qwen-vision10fps TP=4 PP=2 MEM_UTIL=0.86 MTP=true EXTRA_ARGS=...`
* `start_sidecar.sh`：`PORT=9011 GPU=0 VLLM_URL=http://127.0.0.1:9007`
* `encoder.py`：`MODEL_DIR`、`VISUAL_SHARD`、`ENCODE_GPU`

---

## 3. 验证结果（gpu8 实测）

### 3.1 单项能力

| 项目 | 结果 |
|------|------|
| 视觉编码器独立加载（仅视觉塔） | 约 0.9 GB bf16 显存，333 tensors |
| 单帧编码耗时 | 约 21–28 ms（模型前向），端到端（含预处理+JPEG）约 40–65 ms |
| 640×480 → 54 tokens（grid [1,12,18]），224px→64 tokens；识别结果与 `image_url` 原生路径一致 | 正确 |
| 文本请求（17 prompt / 39 completion，MTP 开） | 中位 0.39 s |
| `image_url` 8 并发 224px 图像 | 0.88 s 完成 |
| 纯文本工具调用（agent 一轮） | 约 1.5–1.9 s |
| 带 1–3 帧图像嵌入的 `ask` | 中位 0.5–0.7 s（162 多模态 tokens） |

### 3.2 RTSP 端到端（本机 GStreamer 搭建 RTSP 测试源，10fps H.264）

* **静态画面流**（`videotestsrc ball`，640×480@10fps）：
  * 采集稳定 9.87–9.90 fps；门控只编码首帧 + 每 5s 保活（编码 0.2 fps）；
  * 编码耗时 42–55 ms，采集→编码完成延迟（lag）约 55–65 ms；
  * `ask` 0.545 s（识别「黑色背景上有一个白色圆点」，108 多模态 tokens）；Agent 1.85 s。
* **真实运动流**（移动白色方块 + 红绿闪烁灯，10fps H.264）：
  * 采集 9.87–9.92 fps；门控编码 2.4–2.6 fps（动态帧约 85% 被跳过）；
  * 单帧编码 40–65 ms，采集→编码完成延迟 50–80 ms；
  * `ask` 0.55–0.81 s，答「白色方块在左右移动」「圆点在红绿切换」等，正确；
  * Agent 1.5–1.7 s，工具调用 1 次。
* **噪声/雪花流**：正确识别「无信号雪花噪点」，不误报。
* **4 路 RTSP 并发**：
  * 4 流同时 10fps 采集，编码各 2.4–2.6 fps（共享单张视觉塔 GPU0，编码耗时升到 87–190 ms，lag 98–205 ms，仍满足 10fps 采集不丢帧）；
  * 顺序 `ask` 中位 0.52 s（0.49–0.64 s）；
  * 4 路同时 `ask`：wall 2.69 s（每请求约 2.6 s），4 路输出全部正确；
  * 4 路同时 `agent`：wall 7.5 s（每请求 4.1–7.5 s）。
* **无效 RTSP 地址**：`connected=False`，采集线程按 2s 重连、不崩溃、不阻塞其他流。
* **本地 mp4 文件源**：10fps 采集、关键帧约 2fps、单帧编码 65 ms、`ask` 0.74 s，流程正常。
* **合成流（`synthetic`）**：10fps 采集、2–2.6fps 编码、`ask` 0.72 s、Agent 1.73 s，UI 演示用。

### 3.3 关键帧门控调参依据

* 全局均值差对局部小运动不敏感（测试中 640×480 白色方块移动时 global 仅 0.01–0.07），
  因此加入 8×6 分块最大差 `local`；测试中 local 0.10–0.77，能稳定触发。
* 纯视频压缩噪声（雪花/低码率）global/local 均在 0.03 以下，会被 `static_thresh=0.040` 过滤掉。
* `window_span=4.0` 让动态场景的 3 帧覆盖约 4 秒，避免三帧几乎相同导致模型说「没有变化」。

### 3.4 KV / 显存占用

* vLLM 启动 `MEM_UTIL=0.86`，8 卡分别占用约 18.1 GB（GPU1-3）和 20.9 GB（GPU4-7）与 19.6 GB（GPU0 含视觉塔 0.9GB）；
* 4 路并发提问时 vLLM 日志显示 `GPU KV cache usage: 4.8%`（每路 162 视觉 tokens）；
* 未编码帧不产生任何 KV；历史信息走文本时间线。MTP 投机解码实测 draft acceptance 约 62–90%。

---

## 4. 与旧部署的关系 / 注意事项

* 旧基础模型部署脚本目录 `/data/models/deploy/Qwen3.8-Flash-Next-W4A16-AutoRound-server/` **未改动**，
  新脚本复用了它的 `qsa_patch_v033` 和 `opt_patch_20261125` 补丁。
* 新服务容器名 `qwen-vision10fps`，端口 9007（取代旧 `qwen9007w4a16` 的位置）；sidecar 容器名
  `qwen-vision10fps-sidecar`，端口 9011。两者 `--restart no`，机器重启后需重跑 `deploy.sh up`。
* 如果之后又启动旧 `qwen9007w4a16` 或 maya，会与 9007 端口冲突；
  同时运行请给新服务换端口：`PORT=9010 bash $D/start_vllm.sh && VLLM_URL=http://127.0.0.1:9010 bash $D/start_sidecar.sh`。
* Sidecar 使用 GPU0 承载视觉塔（0.9 GB）并做采集/编码；需要更高编码帧率时可将 `max_encode_fps` 调高
  （单帧仅 20–60 ms，3fps 远未打满），或把 `ENCODE_GPU=1` 换到空闲 GPU。
* `--video-pruning-rate`（EVS/VidCom2）等 vLLM 内置视频裁剪未启用；本方案用「外部预计算嵌入 + 窗口预算」替代。

---

## 5. 快速冒烟

```bash
# 合成流 + 提问（无需任何摄像头）
curl -s -X POST http://127.0.0.1:9011/streams -H 'Content-Type: application/json' \
  -d '{"id":"demo","url":"synthetic","kind":"synthetic","target_fps":10}'
sleep 4
curl -s -X POST http://127.0.0.1:9011/streams/demo/ask -H 'Content-Type: application/json' \
  -d '{"question":"画面里有什么？"}'
curl -s -X POST http://127.0.0.1:9011/agent/chat -H 'Content-Type: application/json' \
  -d '{"stream_id":"demo","message":"现在画面在发生什么变化？"}'
curl -s -X POST http://127.0.0.1:9011/streams/demo/stop
```

---

## 6. 会话 WebSocket API（Omni 电脑控制）

`app.py` 新增了用于桌面 Agent 的有状态 WebSocket 会话，和上面的
`/streams` REST 流相互独立：

```text
ws://<gpu8>:9011/ws/sessions/{sid}
```

* 二进制消息 = `struct.pack("!dI", capture_ts, seq) + jpeg_bytes`。`capture_ts` 必须用
  客户端**采集时**的 epoch 时间（不是 sidecar 接收时间），这样动作后能判断关键帧是否
  真的在动作之后采集。
* 文本 JSON：`hello`（选项）→ `ready`；`task`（一句话指令）→ 多条 `action`；
  本地逐条回 `action_result`（含 `executed` 和完成时间 `action_ts`）→ `task_done`。
  `stop` 中止任务但不断 WS；`state` 约每 400ms 推一份统计/步骤/事件。
* sidecar 为每个 session 创建独立 `StreamRuntime`：快速默认 15fps push 输入、`frame_tokens=448`、
  门控（change/moderate/keepalive/fresh，`max_encode_fps=12`、`max_interval=0.20s`）后
  最多保留 16 个关键帧。
  没有 `task` 时不调用模型。
* 快速默认 `history_frames=0`、`max_tokens=64`、`recent_steps=4`；历史开启时每张低清帧
  64 tokens、时间窗 1.2s，历史图由缓存 JPEG 懒编码并缓存在 session 中。动作请求使用
  结构化输出（`response_format=json_schema`）约束成合法动作 JSON。
* 模型返回后若动作前快照与最新帧的灰度缩略图分块差分达到 `stale_thresh`，旧结果直接
  丢弃并用最新帧重问，最多 5 次；过期动作不会被发去执行。动作成功后显式请求
  `request_keyframe(action_ts + fresh_grace_s)`，即使画面完全没变也强制把动作后第一帧
  以 `reason=fresh` 收入环，再等 `ts > action_ts + 0.05s`（默认 2s 超时）决定下一步。
* `GET /sessions` 可看当前活会话摘要；`/health` 多返回 `sessions` 数量。旧 REST
  `/streams`、`/ask` 等保持原样。

实现：`session.py`（`ActionSession`/`SessionManager`）；接入：`app.py` 的
`@app.websocket("/ws/sessions/{sid}")`。桌面端和 UI 说明见
`docs/omni-demo.md` 与 `examples/plugins/computer-use/session_live.py`。
