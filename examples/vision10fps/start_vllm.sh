#!/bin/bash
# ===========================================================================
# Qwen3.8-Flash-Next-W4A16 视觉增强版（vision-10fps）—— vLLM 主服务 / gpu8
#
# 与旧 qwen_run.sh 的唯一区别：
#   * 增加 --enable-mm-embeds --enable-prompt-embeds，允许外部 sidecar 直接
#     传入预计算的图像嵌入（image_embeds），vLLM 跳过内置 ViT；
#   * 默认对外端口 9007（旧基础模型端口），容器名 qwen-vision10fps；
#   * 默认启用 MTP 投机解码（可用 MTP=false 关闭）。
#
# 用法：
#   bash start_vllm.sh                # 默认启动（9007）
#   PORT=9010 bash start_vllm.sh      # 换端口临时验证
#   MTP=false bash start_vllm.sh      # 关闭 MTP
#   EXTRA_ARGS="..." bash start_vllm.sh
# ===========================================================================
set -e

NAME=${NAME:-qwen-vision10fps}
PORT=${PORT:-9007}
MODEL=${MODEL:-/data/models/Qwen3.8-Flash-Next-W4A16-AutoRound}
SERVED=${SERVED:-qwen3.8-flash-next}
IMAGE=${IMAGE:-vllm-sm89:0.33.0}

OLD_BASE=/data/models/deploy/Qwen3.8-Flash-Next-W4A16-AutoRound-server
PATCH=${PATCH:-$OLD_BASE/qsa_patch_v033}
OPT=${OPT:-$OLD_BASE/opt_patch_20261125}

TP=${TP:-4}
PP=${PP:-2}
EP=${EP:-true}
MEM_UTIL=${MEM_UTIL:-0.86}
MAX_SEQS=${MAX_SEQS:-16}
MAX_BATCH=${MAX_BATCH:-8192}
MAX_LEN=${MAX_LEN:-262144}
CPU_GB=${CPU_GB:-64}
KV_XFER="{\"kv_connector\":\"SimpleCPUOffloadConnector\",\"kv_role\":\"kv_both\",\"kv_connector_extra_config\":{\"cpu_bytes_to_use_per_rank\":$((CPU_GB*1024*1024*1024)),\"lazy_offload\":false}}"
MTP=${MTP:-true}
EXTRA_ARGS=${EXTRA_ARGS:-}

VPKG=/usr/local/lib/python3.12/dist-packages/vllm

# ---- 启动前自检 -------------------------------------------------------------
for f in "$PATCH/qsa_attn.py" "$PATCH/qsa_kernel.py" "$OPT/model.py"; do
  [ -e "$f" ] || { echo "!!! 缺少补丁文件: $f"; exit 1; }
done
if [ "$MTP" = "true" ]; then
  [ -e "$OPT/mtp.py" ] || { echo "!!! 缺少 MTP 补丁文件: $OPT/mtp.py"; exit 1; }
fi
[ -d "$MODEL" ] || { echo "!!! 模型目录不存在: $MODEL"; exit 1; }

MOUNTS=( -v /data/models:/data/models
  -v "$PATCH/qsa_attn.py:$VPKG/models/qwen4_exp/nvidia/qsa.py:ro"
  -v "$PATCH/qsa_kernel.py:$VPKG/models/qwen4_exp/nvidia/ops/qsa.py:ro"
  -v "$OPT/model.py:$VPKG/models/qwen4_exp/nvidia/model.py:ro" )
ARGS=( -m vllm.entrypoints.openai.api_server
  --model "$MODEL"
  --served-model-name "$SERVED"
  --host 0.0.0.0 --port "$PORT"
  --trust-remote-code
  --max-model-len "$MAX_LEN"
  --tensor-parallel-size "$TP"
  --pipeline-parallel-size "$PP" )
[ "$EP" = "true" ] && ARGS+=( --enable-expert-parallel )
ARGS+=( --kv-cache-dtype fp8_e4m3
  --gpu-memory-utilization "$MEM_UTIL"
  --max-num-seqs "$MAX_SEQS"
  --max-num-batched-tokens "$MAX_BATCH"
  --kv-transfer-config "$KV_XFER"
  --mamba-cache-mode align --prefix-match-unit 4
  --enable-prompt-tokens-details
  --enable-mm-embeds --enable-prompt-embeds
  --limit-mm-per-prompt '{"image": {"count": 64, "width": 1024, "height": 1024}, "video": 0}'
  --mm-processor-kwargs '{"size": {"shortest_edge": 65536, "longest_edge": 1048576}}'
  --skip-mm-profiling
  --mm-processor-cache-gb 64
  --enable-auto-tool-choice --tool-call-parser qwen3_xml
  --reasoning-parser qwen3
  --no-enable-log-requests )

if [ "$MTP" = "true" ]; then
  MOUNTS+=( -v "$OPT/mtp.py:$VPKG/models/qwen4_exp/nvidia/mtp.py:ro" )
  ARGS+=( --speculative-config '{"method":"mtp","num_speculative_tokens":1,"use_local_argmax_reduction":true}'
          --enable-batch-sharded-sampling )
fi
[ -n "$EXTRA_ARGS" ] && eval "ARGS+=( $EXTRA_ARGS )"

echo "启动视觉版 vLLM: name=$NAME port=$PORT TP=$TP PP=$PP MTP=$MTP mem_util=$MEM_UTIL"
docker stop "$NAME" >/dev/null 2>&1 || true
docker rm "$NAME" >/dev/null 2>&1 || true

docker run -d --name "$NAME" --gpus all --ipc=host --shm-size=64g --ulimit memlock=-1:-1 \
  --network host --restart no \
  -e VLLM_PLE_CPU_OFFLOAD=1 \
  -e VLLM_SPARSE_INDEXER_MAX_LOGITS_MB=128 \
  -e VLLM_WORKER_MULTIPROC_METHOD=spawn \
  "${MOUNTS[@]}" \
  --entrypoint python3 "$IMAGE" "${ARGS[@]}" >/dev/null

echo "容器已拉起：docker logs -f $NAME"
echo "健康检查：curl -s http://127.0.0.1:$PORT/v1/models"
