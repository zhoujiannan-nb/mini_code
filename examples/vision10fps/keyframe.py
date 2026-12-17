"""Keyframe gating: at ~10 fps capture, only encode frames whose appearance
actually changed (cheap pixel-diff on a 64x36 grayscale thumbnail), with a
keep-alive cap so static scenes still get a fresh frame.

Two scores are used so that both full-frame changes and *small local* motions
(a person moving in a corner, a hand waving) are detected without encoding
compression noise:

* ``global`` = mean absolute difference over the whole thumbnail
* ``local``  = maximum per-tile mean absolute difference on an 8x6 tile grid

``score = max(global, local)`` drives the decision.

This is the first stage of KV control: redundant near-identical frames never
reach the vision encoder or the LLM context.
"""
from __future__ import annotations

import time
from dataclasses import dataclass

import numpy as np


@dataclass
class GateDecision:
    encode: bool
    score: float
    reason: str
    global_score: float = 0.0
    local_score: float = 0.0


class KeyframeGate:
    """Compares each captured frame against the last *encoded* frame.

    Parameters
    ----------
    min_interval: minimum seconds between encodes in normal (moderate change) mode
    min_interval_change: minimum seconds between encodes when a strong change is seen
    max_interval: encode at least once this often (keep-alive for static scenes)
    static_thresh: score above which a frame counts as changed
    change_thresh: score above which a frame is an important change
    """

    TILE_COLS = 8
    TILE_ROWS = 6

    def __init__(
        self,
        min_interval: float = 0.35,
        min_interval_change: float = 0.12,
        max_interval: float = 5.0,
        static_thresh: float = 0.040,
        change_thresh: float = 0.120,
    ) -> None:
        self.min_interval = min_interval
        self.min_interval_change = min_interval_change
        self.max_interval = max_interval
        self.static_thresh = static_thresh
        self.change_thresh = change_thresh
        self._ref: np.ndarray | None = None
        self._last_encode_t: float = -1e9

    @staticmethod
    def thumb(gray_bgr: np.ndarray, w: int = 64, h: int = 36) -> np.ndarray:
        import cv2

        g = cv2.cvtColor(gray_bgr, cv2.COLOR_BGR2GRAY) if gray_bgr.ndim == 3 else gray_bgr
        small = cv2.resize(g, (w, h), interpolation=cv2.INTER_AREA)
        return small.astype(np.float32) / 255.0

    def _scores(self, small: np.ndarray) -> tuple[float, float]:
        diff = np.abs(small - self._ref)  # type: ignore[operator]
        g = float(diff.mean())
        th, tw = diff.shape[0] // self.TILE_ROWS, diff.shape[1] // self.TILE_COLS
        tiles = diff.reshape(self.TILE_ROWS, th, self.TILE_COLS, tw).mean(axis=(1, 3))
        loc = float(tiles.max())
        return g, loc

    def observe(self, small: np.ndarray, now: float | None = None) -> GateDecision:
        now = time.monotonic() if now is None else now
        if self._ref is None:
            return GateDecision(True, 1.0, "first", 1.0, 1.0)
        g, loc = self._scores(small)
        score = max(g, loc)
        elapsed = now - self._last_encode_t
        if score >= self.change_thresh and elapsed >= self.min_interval_change:
            return GateDecision(True, score, "change", g, loc)
        if score >= self.static_thresh and elapsed >= self.min_interval:
            return GateDecision(True, score, "moderate", g, loc)
        if elapsed >= self.max_interval:
            return GateDecision(True, score, "keepalive", g, loc)
        return GateDecision(False, score, "skip", g, loc)

    def commit(self, small: np.ndarray, now: float | None = None) -> None:
        now = time.monotonic() if now is None else now
        self._ref = small
        self._last_encode_t = now

    @property
    def last_encode_t(self) -> float:
        return self._last_encode_t
