#!/bin/bash
# ===========================================================================
# Qwen3.8-Flash-Next-W4A16 视觉增强版（vision-10fps）一键部署 / gpu8
#
#   bash deploy.sh up         启动 vLLM(9007) + sidecar(9011)
#   bash deploy.sh down       停止两者
#   bash deploy.sh status     查看状态
#   bash deploy.sh wait       等待 vLLM 与 sidecar 就绪
#   bash deploy.sh logs [n]   查看日志（默认 80 行）
#
# 前置：gpu8 上 9007 端口空闲（若旧版 qwen9007w4a16 或 maya-router 在运行，
#       先 `docker stop qwen9007w4a16` 或 `/data/maya-deploy/start.sh dual-down`）。
# ===========================================================================
set -e
BASE=/data/models/deploy/Qwen3.8-Flash-Next-W4A16-AutoRound-server-vision10fps
MODE=${1:-up}

case "$MODE" in
  up)
    bash "$BASE/start_vllm.sh"
    bash "$BASE/start_sidecar.sh"
    ;;
  down)
    docker stop qwen-vision10fps-sidecar qwen-vision10fps >/dev/null 2>&1 || true
    docker rm qwen-vision10fps-sidecar qwen-vision10fps >/dev/null 2>&1 || true
    echo "stopped"
    ;;
  status)
    docker ps --format '{{.Names}} | {{.Status}}' | grep -E 'qwen-vision10fps' || echo "not running"
    echo -n "vllm 9007: "; curl -s -m 3 http://127.0.0.1:9007/v1/models | head -c 120; echo
    echo -n "sidecar 9011: "; curl -s -m 3 http://127.0.0.1:9011/health; echo
    ;;
  logs)
    N=${2:-80}
    echo "=== vllm ==="; docker logs --tail "$N" qwen-vision10fps 2>&1 | tail -"$N"
    echo "=== sidecar ==="; docker logs --tail "$N" qwen-vision10fps-sidecar 2>&1 | tail -"$N"
    ;;
  wait)
    ok=0
    for i in $(seq 1 120); do
      if curl -s -m 3 http://127.0.0.1:9007/v1/models | grep -q 'qwen3.8-flash-next'; then ok=1; break; fi
      sleep 5
    done
    [ "$ok" = 1 ] && echo "vllm 9007 ready" || { echo "vllm 9007 NOT ready"; exit 1; }
    ok=0
    for i in $(seq 1 60); do
      if curl -s -m 3 http://127.0.0.1:9011/health | grep -q '"encoder_ready":true'; then ok=1; break; fi
      sleep 2
    done
    [ "$ok" = 1 ] && echo "sidecar 9011 ready" || { echo "sidecar 9011 NOT ready"; exit 1; }
    ;;
  *)
    echo "usage: bash deploy.sh up|down|status|wait|logs [n]"; exit 1 ;;
esac
