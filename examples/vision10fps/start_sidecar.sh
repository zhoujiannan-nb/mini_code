#!/bin/bash
# Launch the vision10fps sidecar (encoder + RTSP/stream agent demo) on gpu8.
# Uses the same vllm-sm89 image for torch/transformers/cv2/fastapi; shares GPU 0
# with the vLLM engine (only the ~0.9GB visual tower + tiny per-frame activations).
set -e
NAME=${NAME:-qwen-vision10fps-sidecar}
PORT=${PORT:-9011}
GPU=${GPU:-0}
BASE=/data/models/deploy/Qwen3.8-Flash-Next-W4A16-AutoRound-server-vision10fps
MODEL=/data/models/Qwen3.8-Flash-Next-W4A16-AutoRound
VLLM_URL=${VLLM_URL:-http://127.0.0.1:9007}
IMAGE=vllm-sm89:0.33.0

docker rm -f "$NAME" >/dev/null 2>&1 || true
docker run -d --name "$NAME" --gpus "device=$GPU" --ipc=host --shm-size=8g \
  --network host --restart no \
  -e VLLM_URL="$VLLM_URL" \
  -e VLLM_MODEL=qwen3.8-flash-next \
  -e MODEL_DIR="$MODEL" \
  -e ENCODE_GPU=0 \
  -e PYTHONUNBUFFERED=1 \
  -v /data/models:/data/models \
  -v "$BASE":/app/vision10fps:ro \
  --entrypoint python3 "$IMAGE" \
  -m uvicorn vision10fps.app:app --app-dir /app --host 0.0.0.0 --port "$PORT" --workers 1
echo "sidecar started: $NAME port=$PORT vllm=$VLLM_URL"
