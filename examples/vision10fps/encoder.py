"""Vision encoder sidecar module: runs the model's own ViT (Qwen4ExpVisionModel)
separately from the vLLM LLM engine, producing pre-computed image embeddings
(what vLLM accepts as ``image_embeds`` with ``--enable-mm-embeds``).

Only the visual tower weights are loaded (333 tensors, ~0.9 GB bf16), from the
W4A16 checkpoint's shard. Everything else (LLM, MoE) stays in vLLM.
"""
from __future__ import annotations

import io
import os
import threading
import time
from typing import Any

import torch
from PIL import Image
from safetensors import safe_open
from transformers import AutoProcessor, Qwen4ExpConfig
from transformers.models.qwen4_exp.modeling_qwen4_exp import Qwen4ExpVisionModel

MODEL_DIR = os.environ.get("MODEL_DIR", "/data/models/Qwen3.8-Flash-Next-W4A16-AutoRound")
VISUAL_SHARD = os.environ.get("VISUAL_SHARD", "model-00015-of-00017.safetensors")
ENCODE_GPU = os.environ.get("ENCODE_GPU", "0")


def load_vision_model(model_dir: str = MODEL_DIR, shard: str = VISUAL_SHARD, device: str = "cuda:0"):
    cfg = Qwen4ExpConfig.from_pretrained(model_dir)
    model = Qwen4ExpVisionModel(cfg.vision_config).to(torch.bfloat16).to(device).eval()
    sd = {}
    with safe_open(os.path.join(model_dir, shard), framework="pt", device="cpu") as f:
        for k in f.keys():
            if k.startswith("model.visual."):
                sd[k[len("model.visual."):]] = f.get_tensor(k)
    model.load_state_dict(sd, strict=True)
    return model


class VisionEncoder:
    """Thread-safe wrapper. ``encode`` returns (embeds [n_tokens, 2560] bf16 cpu, grid [t,h,w], ms)."""

    def __init__(self):
        self.device = torch.device(f"cuda:{ENCODE_GPU}")
        self.proc = AutoProcessor.from_pretrained(MODEL_DIR, trust_remote_code=True)
        self.model = load_vision_model(device=str(self.device))
        self.lock = threading.Lock()
        self.merge_size = int(self.model.spatial_merge_size)
        # warm up CUDA kernels so the first real frame is not a cold start
        try:
            self.encode(Image.new("RGB", (224, 224), (64, 64, 64)), None)
        except Exception as e:  # pragma: no cover
            print(f"[warn] encoder warmup failed: {e}", flush=True)

    def _size_kwargs(self, frame_tokens: int | None) -> dict[str, Any]:
        if not frame_tokens:
            return {}
        # pixel budget ~= tokens * merge^2 * patch^2 ; patch=16, merge=2 -> *1024
        px = int(frame_tokens) * 1024
        px = max(1024, px)
        return {"size": {"shortest_edge": px, "longest_edge": px}}

    def encode(self, image: Image.Image, frame_tokens: int | None = None) -> tuple[torch.Tensor, list[int], float]:
        kw = self._size_kwargs(frame_tokens)
        out = self.proc(images=[image], return_tensors="pt", **kw)
        pv = out["pixel_values"].to(self.device, dtype=torch.bfloat16)
        thw = out["image_grid_thw"].to(self.device)
        t0 = time.perf_counter()
        with self.lock, torch.no_grad():
            res = self.model(pv, grid_thw=thw)
        dt = (time.perf_counter() - t0) * 1000.0
        emb = res.pooler_output.detach().to("cpu", dtype=torch.bfloat16)
        grid = [int(x) for x in thw[0].tolist()]
        return emb, grid, dt

    def encode_pil_bytes(self, data: bytes, frame_tokens: int | None = None):
        img = Image.open(io.BytesIO(data)).convert("RGB")
        return self.encode(img, frame_tokens)

    def num_tokens(self, grid: list[int]) -> int:
        m = self.merge_size
        return int(grid[0] * grid[1] * grid[2]) // (m * m)
