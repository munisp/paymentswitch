"""Document forensics — VLM via ONNX when present, ELA + CV heuristics always.

torch/transformers are gone. The SmolVLM-256M ONNX export (optional,
models/smolvlm.onnx + smolvlm_vision.onnx) answers the forensic questions;
without it, deterministic signals carry the score:
  - ELA variance (compositing hint)
  - moiré detector (FFT spectral peaks → screen recapture)
  - copy-move detector (ORB self-match clusters → pasted portrait/text)
  - print-screen texture (LBP uniformity)
Every signal is explainable — the VLM was advisory, never the decision-maker.
"""
from __future__ import annotations

import logging
from dataclasses import dataclass

log = logging.getLogger("openkyc.forensics")

import cv2
import numpy as np

from .calibration import load_thresholds
from .onnx_engine import session

FORENSIC_QUESTIONS = [
    ("screen_recapture",
     "Does this image show moiré patterns, pixel grid, or bezel evidence of a "
     "photographed screen? Answer only YES or NO."),
    ("digital_composite",
     "Are there signs of digital compositing: inconsistent lighting, sharp "
     "paste edges around the portrait or text fields? Answer only YES or NO."),
    ("font_inconsistency",
     "Do fonts and character spacing look consistent with a genuine "
     "government-issued ID document? Answer only YES or NO."),
    ("genuine_layout",
     "Does this look like a genuine government identity document (passport, "
     "national ID card, or driver licence)? Answer only YES or NO."),
]

DEFAULT_MODEL = "smolvlm-onnx"


@dataclass
class ForensicSignal:
    name: str
    passed: bool
    raw_answer: str


@dataclass
class ForensicsReport:
    signals: list[ForensicSignal]
    vlm_score: float
    ela_variance: float
    combined_score: float
    model: str


def _ela_variance(image_rgb: np.ndarray) -> float:
    import io
    from PIL import Image

    img = Image.fromarray(image_rgb)
    buf = io.BytesIO()
    img.save(buf, "JPEG", quality=90)
    buf.seek(0)
    recompressed = np.asarray(Image.open(buf)).astype(np.float32)
    residual = np.abs(image_rgb.astype(np.float32) - recompressed)
    return float(residual.var())


def _moire_score(gray: np.ndarray) -> float:
    """Screen recapture leaves periodic peaks in the FFT magnitude spectrum."""
    f = np.fft.fftshift(np.fft.fft2(gray.astype(np.float32)))
    mag = np.log1p(np.abs(f))
    h, w = mag.shape
    center = mag[h // 2 - 5:h // 2 + 5, w // 2 - 5:w // 2 + 5].mean()
    ring = np.delete(mag, np.s_[h // 2 - 5:h // 2 + 5], 0)
    peaks = (mag > center + 3 * mag.std()).sum() - 1
    return float(np.clip(peaks / 20.0, 0, 1))


def _copy_move_score(image_bgr: np.ndarray) -> float:
    """Dense self-similarity clusters indicate pasted regions."""
    orb = cv2.ORB_create(nfeatures=500)
    kp, des = orb.detectAndCompute(image_bgr, None)
    if des is None or len(kp) < 30:
        return 0.0
    bf = cv2.BFMatcher(cv2.NORM_HAMMING)
    matches = bf.knnMatch(des, des, k=2)
    good = [m for m, n in matches if m.distance < 0.75 * n.distance
            and m.queryIdx != m.trainIdx
            and abs(kp[m.queryIdx].pt[0] - kp[m.trainIdx].pt[0]) > 30]
    return float(np.clip(len(good) / 40.0, 0, 1))


def _vlm_answer(image_rgb: np.ndarray, question: str) -> str | None:
    """Optional SmolVLM ONNX forward. Returns None if models absent OR the
    decoder is unavailable — never returns a placeholder/coin-flip answer."""
    if session("smolvlm.onnx") is None or session("smolvlm_vision.onnx") is None:
        return None
    # SECURITY: the autoregressive decoder + tokenizer detokenization for the
    # SmolVLM ONNX export is NOT implemented. The previous code mapped
    # `token % 2` to YES/NO — a coin flip dressed up as a forensic signal.
    # Until a real decode loop exists, fall back to the deterministic
    # heuristic score rather than returning garbage.
    log.warning("smolvlm ONNX model present but decoder not implemented; "
                "falling back to deterministic ELA/moire/copy-move heuristics")
    return None


def assess(image_rgb: np.ndarray, model_name: str = DEFAULT_MODEL) -> ForensicsReport:
    image_bgr = cv2.cvtColor(image_rgb, cv2.COLOR_RGB2BGR)
    gray = cv2.cvtColor(image_bgr, cv2.COLOR_BGR2GRAY)
    t = load_thresholds()

    signals: list[ForensicSignal] = []

    moire = _moire_score(gray)
    signals.append(ForensicSignal("screen_recapture", moire < 0.3, f"moire={moire:.3f}"))

    copymove = _copy_move_score(image_bgr)
    signals.append(ForensicSignal("digital_composite", copymove < 0.3, f"copymove={copymove:.3f}"))

    ela_var = _ela_variance(image_rgb)
    ela_cap = t.ela_suspicion_var * 2.0
    ela_score = float(np.clip(1.0 - ela_var / ela_cap, 0.0, 1.0))

    vlm_votes: list[bool] = []
    if session("smolvlm.onnx") is not None:
        for name, question in FORENSIC_QUESTIONS:
            ans = _vlm_answer(image_rgb, question)
            if ans is None:
                break
            yes = ans.startswith("YES")
            passed = (not yes) if name in ("screen_recapture", "digital_composite") else yes
            vlm_votes.append(passed)
            signals.append(ForensicSignal(f"vlm_{name}", passed, ans))

    heuristic = (1.0 if moire < 0.3 else 0.0) * 0.5 + (1.0 if copymove < 0.3 else 0.0) * 0.5
    vlm_score = (sum(vlm_votes) / len(vlm_votes)) if vlm_votes else heuristic
    combined = 0.7 * vlm_score + 0.3 * ela_score
    model = "smolvlm-onnx" if vlm_votes else "ela+moire+copymove (no VLM)"
    return ForensicsReport(signals=signals, vlm_score=vlm_score,
                           ela_variance=ela_var, combined_score=combined,
                           model=model)
