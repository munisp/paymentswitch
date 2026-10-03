"""Single ONNX runtime for every model — replaces Paddle, torch/transformers,
InsightFace-the-library, and MediaPipe.

Model files (all open-source weights, exported to ONNX):
  models/ppocr_det.onnx      text detection (DBNet, ~4.5MB)
  models/ppocr_rec.onnx      text recognition (SVTR/CRNN, ~10MB)
  models/ppocr_cls.onnx      angle classifier (~1.4MB, optional)
  models/buffalo_det.onnx    RetinaFace detector (from buffalo_l pack)
  models/buffalo_arc.onnx    ArcFace R100 embedding (from buffalo_l pack)
  models/minifasnet_v2.onnx  anti-spoof CNN (2.7MB)
  models/smolvlm.onnx        optional VLM forensics (else ELA-only)

Downloads: scripts/export_models.sh converts the original packs once at
build time; the runtime image ships only .onnx files. No DL framework on the
box, ever.
"""
from __future__ import annotations

import os
import threading

import numpy as np
import onnxruntime as ort

_lock = threading.Lock()
_sessions: dict[str, ort.InferenceSession] = {}

MODELS_DIR = os.environ.get("OPENKYC_MODELS_DIR", "models")
_OPTS = None


def _opts() -> ort.SessionOptions:
    global _OPTS
    if _OPTS is None:
        _OPTS = ort.SessionOptions()
        _OPTS.intra_op_num_threads = int(os.environ.get("OPENKYC_ORT_THREADS", "4"))
        _OPTS.graph_optimization_level = ort.GraphOptimizationLevel.ORT_ENABLE_ALL
    return _OPTS


def session(name: str) -> ort.InferenceSession | None:
    """Lazy-load a model by filename; returns None if the file is absent
    (optional models degrade gracefully)."""
    if name in _sessions:
        return _sessions[name]
    with _lock:
        if name in _sessions:
            return _sessions[name]
        path = os.path.join(MODELS_DIR, name)
        if not os.path.exists(path) or os.path.getsize(path) < 1024:
            _sessions[name] = None  # type: ignore[assignment]
            return None
        try:
            _sessions[name] = ort.InferenceSession(
                path, sess_options=_opts(), providers=["CPUExecutionProvider"])
        except Exception:
            # corrupt/partial model file — degrade gracefully, don't crash
            _sessions[name] = None  # type: ignore[assignment]
            return None
    return _sessions[name]


def run(name: str, feeds: dict[str, np.ndarray]) -> list[np.ndarray]:
    s = session(name)
    if s is None:
        raise RuntimeError(f"model {name} not available")
    return s.run(None, feeds)


def input_name(name: str) -> str:
    s = session(name)
    if s is None:
        raise RuntimeError(f"model {name} not available")
    return s.get_inputs()[0].name
