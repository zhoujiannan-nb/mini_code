# 视频理解 10fps 改造 —— 结论摘要

完整文档见 gpu8：`/data/models/deploy/Qwen3.8-Flash-Next-W4A16-AutoRound-server-vision10fps/README.md`

## 方案
10fps 采集 → 关键帧门控（64×36 缩略图，global 全局均值差 + local 8×6 分块最大差，
静态 5s 保活、编码帧率硬上限 3fps）→ 独立 sidecar 用 transformers 只加载视觉塔
（Qwen4ExpVisionModel，333 tensors ≈0.9GB，来自 model-00015-of-00017.safetensors）
把关键帧编码成预计算 embedding（54 tokens/帧，40–65ms）→ vLLM 通过
`--enable-mm-embeds` 的 `image_embeds` content part 直接吃嵌入，跳过内置 ViT →
每次提问只取最近 3 个关键帧并在 4s 窗口均匀抽样、受 512 token 硬预算约束，
更早历史以文本事件时间线注入。

## 上线状态（gpu8，已运行）
- vLLM 视觉版：`qwen-vision10fps`，端口 **9007**，TP4×PP2+EP，KV fp8，MEM_UTIL 0.86，MTP 投机解码开
- Sidecar：`qwen-vision10fps-sidecar`，端口 **9011**（GPU0 跑视觉塔）
- Web 控制台：`http://<gpu8>:9011/demo`
- 部署目录：`/data/models/deploy/Qwen3.8-Flash-Next-W4A16-AutoRound-server-vision10fps/`
  （`deploy.sh up|down|status|wait|logs`、`start_vllm.sh`、`start_sidecar.sh`、README.md）
- 旧部署目录与 maya 部署脚本未改动；maya 处于停止状态（`/data/maya-deploy/start.sh single-up` 可恢复，但会与 9007 冲突）
- 机器重启后不自动拉起（`--restart no`），需重跑 `deploy.sh up`

## 实测
- 单帧编码 21–28ms（模型），端到端含预处理/JPEG 40–65ms；采集→编码完成延迟 50–80ms
- 真实运动 RTSP 流：采集 9.87–9.92fps，门控编码 2.4–2.6fps（约 85% 冗余帧被丢弃）
- `ask`（3 帧=162 视觉 token）0.55–0.81s；Agent 工具调用 1.5–1.9s
- 文本请求（17/39 tokens，MTP）中位 0.39s
- 4 路 RTSP 并发：采集各 9.9fps 不丢帧，顺序 ask 中位 0.52s，4 路同时 ask wall 2.69s，vLLM KV 占用 4.8%
- 无效 RTSP 自动重连不崩溃；雪花噪声流正确识别为无信号；本地 mp4 / synthetic 源均正常

## 已知限制
- 4 路并发同时提问时单请求延迟升到 ~2.6s（单卡视觉塔串行编码 + 单引擎排队）；如需更多路数可把
  `ENCODE_GPU` 换卡或加 sidecar 副本
- `frame_tokens` 低于 ~64（如 12 tokens）识别准确率明显下降，不建议
- 64 token/帧的画质对"读仪表盘小字/远距离人脸"这类细粒度任务偏弱，可按需提高到 128–256
