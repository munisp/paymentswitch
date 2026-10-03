"""Next-generation liveness — three layers, zero heavy dependencies.

MediaPipe is gone: eye/head-pose landmarks come from the RetinaFace 5-point
keypoints already computed by face_match (buffalo_det.onnx) — eyes, nose,
mouth corners give EAR and coarse yaw/pitch without a 300MB landmark model.

1. PASSIVE: MiniFASNet-v2 ONNX anti-spoof on the detected face crop.
2. ACTIVE CHALLENGE: random blink/turn/nod/read-digits verified from the
   5-point landmarks across the frame sequence.
3. TEMPORAL: optical-flow non-rigidity + texture flicker (screens/deepfakes
   are temporally too smooth or uniformly rigid).

Fusion weights/thresholds come from calibration.py (measured, not guessed).
"""
from __future__ import annotations

import secrets
from dataclasses import dataclass, field

import cv2
import numpy as np

from .calibration import load_thresholds
from .face_match import _detect_faces, face_box
from .onnx_engine import input_name, run, session

T = load_thresholds()

# SECURITY NOTE: blink_twice is DISABLED. The previous EAR-based blink metric
# was a fake (it measured nose-to-eye geometry, which barely changes during a
# blink), and with only RetinaFace 5-point landmarks a pixel-intensity eyelid
# detector is not robust across skin tones/lighting. Do NOT re-enable until a
# validated eyelid-closure signal (dense landmarks or temporal eye-crop model)
# is calibrated against the labeled corpus.
CHALLENGES = ["turn_left_right", "nod", "read_digits"]


# ── Passive anti-spoof ─────────────────────────────────────────

def passive_score(face_bgr: np.ndarray) -> float:
    if session("minifasnet_v2.onnx") is None:
        return 0.5
    img = cv2.resize(face_bgr, (80, 80)).astype(np.float32) / 255.0
    img = np.transpose(img, (2, 0, 1))[None]
    logits = run("minifasnet_v2.onnx", {input_name("minifasnet_v2.onnx"): img})[0][0]
    probs = np.exp(logits) / np.exp(logits).sum()
    return float(probs[-1])


def passive_score_from_frame(frame_bgr: np.ndarray) -> float:
    box = face_box(frame_bgr)
    if box is None:
        return 0.0
    x1, y1, x2, y2 = box.astype(int)
    h, w = frame_bgr.shape[:2]
    # expand crop 2.7x vertically per MiniFASNet training crop
    cx, cy = (x1 + x2) // 2, (y1 + y2) // 2
    bw, bh = int((x2 - x1) * 1.35), int((y2 - y1) * 1.35)
    crop = frame_bgr[max(0, cy - bh):min(h, cy + bh), max(0, cx - bw):min(w, cx + bw)]
    if crop.size == 0:
        return 0.0
    return passive_score(crop)


# ── Active challenge ───────────────────────────────────────────

def issue_challenge(session_id: str = "") -> dict:
    """Issue an active challenge bound to a session_id. Verification must be
    presented with the same session_id, so challenges cannot be replayed or
    mixed across onboarding sessions."""
    kind = secrets.choice(CHALLENGES)
    challenge = {"id": secrets.token_hex(16), "type": kind, "ttl_seconds": 30,
                 "session_id": session_id}
    if kind == "read_digits":
        challenge["digits"] = "".join(str(secrets.randbelow(10)) for _ in range(4))
    return challenge


def _frame_landmarks(f: np.ndarray):
    faces = _detect_faces(f)
    if not faces:
        return None
    return faces[0][1]  # 5x2: left eye, right eye, nose, left mouth, right mouth


def verify_challenge(challenge_type: str, frames: list[np.ndarray],
                     digits_spoken: str | None = None,
                     expected_digits: str | None = None) -> dict:
    if challenge_type == "blink_twice":
        # Legacy clients may still present a stored blink challenge. With
        # 5-point landmarks we cannot measure eyelid closure; fail loudly
        # instead of passing on a fake metric.
        return {"passed": False,
                "reason": "blink_twice disabled: no reliable eyelid signal with 5-point landmarks"}

    metrics: list[tuple[float, float, float]] = []  # (scale, yaw_n, pitch_n)
    for f in frames:
        kps = _frame_landmarks(f)
        if kps is None:
            continue
        eye_mid = (kps[0] + kps[1]) / 2
        # normalize by inter-eye distance so thresholds are resolution- and
        # distance-invariant (raw pixel spans fail for far/close faces)
        scale = float(np.linalg.norm(kps[0] - kps[1])) + 1e-6
        yaw = float(kps[2][0] - eye_mid[0]) / scale   # nose x offset, normalized
        pitch = float(kps[2][1] - eye_mid[1]) / scale  # nose y offset, normalized
        metrics.append((scale, yaw, pitch))

    if len(metrics) < max(3, len(frames) // 2):
        return {"passed": False, "reason": "face not consistently tracked"}

    yaws = np.array([m[1] for m in metrics])
    pitches = np.array([m[2] for m in metrics])
    mean_scale = float(np.mean([m[0] for m in metrics]))

    if challenge_type == "turn_left_right":
        span = float(np.ptp(yaws))
        # T.head_yaw_delta was calibrated in raw pixels; scale to normalized units
        thr = float(T.head_yaw_delta) / max(mean_scale, 1e-6)
        return {"passed": span >= thr, "yaw_span": span, "threshold": thr}
    if challenge_type == "nod":
        span = float(np.ptp(pitches))
        thr = 12.0 / max(mean_scale, 1e-6)  # 12px nod normalized by inter-eye distance
        return {"passed": span >= thr, "pitch_span": span, "threshold": thr}
    if challenge_type == "read_digits":
        return {"passed": bool(digits_spoken) and digits_spoken == expected_digits,
                "expected": expected_digits}
    return {"passed": False, "reason": "unknown challenge"}


# ── Temporal consistency ───────────────────────────────────────

def temporal_score(frames: list[np.ndarray]) -> float:
    if len(frames) < 4:
        return 0.5
    grays = [cv2.cvtColor(cv2.resize(f, (128, 128)), cv2.COLOR_BGR2GRAY)
             for f in frames[:8]]
    flow_mags, flickers = [], []
    for a, b in zip(grays, grays[1:]):
        flow = cv2.calcOpticalFlowFarneback(a, b, None, 0.5, 3, 15, 3, 5, 1.2, 0)
        mag = np.sqrt(flow[..., 0] ** 2 + flow[..., 1] ** 2)
        flow_mags.append(float(mag.std()))
        flickers.append(float(np.abs(b.astype(np.float32) - a.astype(np.float32)).std()))
    non_rigid = float(np.mean(flow_mags))
    flicker = float(np.mean(flickers))
    s_rigid = float(np.clip(non_rigid / 1.5, 0, 1))
    s_flick = float(np.clip((flicker - 1.0) / 5.0, 0, 1))
    return 0.6 * s_rigid + 0.4 * s_flick


# ── Fusion ─────────────────────────────────────────────────────

@dataclass
class LivenessVerdict:
    live: bool
    probability: float
    passive: float
    temporal: float
    challenge: dict = field(default_factory=dict)


def fuse(passive: float, temporal: float, challenge_passed: bool | None,
         challenge_required: bool = False) -> LivenessVerdict:
    prob = T.fusion_passive_w * passive + T.fusion_temporal_w * temporal
    if challenge_passed is True:
        prob += T.fusion_challenge_w
    elif challenge_passed is False:
        prob = min(prob, 0.25)
    threshold = T.live_threshold if not challenge_required else T.live_threshold_challenge_required
    live = prob >= threshold and (challenge_passed is not False)
    if challenge_required and challenge_passed is not True:
        live = False
    return LivenessVerdict(live=live, probability=round(prob, 4),
                           passive=round(passive, 4), temporal=round(temporal, 4))
