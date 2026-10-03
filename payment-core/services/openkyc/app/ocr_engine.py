"""OCR engine — PP-OCRv4 ONNX pipeline (det → cls → rec), no PaddlePaddle.

Implements the standard PP-OCR inference chain directly:
  1. DBNet detection → text polygons (sorted boxes, DB postprocess)
  2. Per-crop angle classification (0/180) — optional model
  3. SVTR recognition → CTC greedy decode with the PP-OCRv4 dictionary

The dictionary (ppocr_keys_v1.txt, 6623 chars) ships in models/. This is the
same math PaddleOCR runs, minus the 600MB framework.
"""
from __future__ import annotations

import math
import os
from dataclasses import dataclass, field

import cv2
import numpy as np

from .onnx_engine import input_name, run, session

DET_LIMIT = 960
DET_THRESH = 0.3
BOX_THRESH = 0.6
UNCLIP = 1.5
REC_H, REC_W = 48, 320
DICT_PATH = os.path.join(os.environ.get("OPENKYC_MODELS_DIR", "models"),
                         "ppocr_keys_v1.txt")

_dict: list[str] | None = None


def _load_dict() -> list[str]:
    global _dict
    if _dict is None:
        with open(DICT_PATH, encoding="utf-8") as f:
            _dict = ["blank"] + [l.rstrip("\n") for l in f]
    return _dict


@dataclass
class OcrLine:
    text: str
    confidence: float
    box: list[list[float]] = field(default_factory=list)


@dataclass
class OcrResult:
    lines: list[OcrLine]
    mean_confidence: float

    @property
    def full_text(self) -> str:
        return "\n".join(l.text for l in self.lines)


# ── Detection (DBNet) ──────────────────────────────────────────

def _detect(img_bgr: np.ndarray) -> list[np.ndarray]:
    h, w = img_bgr.shape[:2]
    scale = DET_LIMIT / max(h, w)
    rh, rw = max(32, int(h * scale) // 32 * 32), max(32, int(w * scale) // 32 * 32)
    x = cv2.resize(img_bgr, (rw, rh)).astype(np.float32) / 255.0
    x = (x - [0.485, 0.456, 0.406]) / [0.229, 0.224, 0.225]
    x = np.transpose(x, (2, 0, 1))[None]
    prob = run("ppocr_det.onnx", {input_name("ppocr_det.onnx"): x})[0][0, 0]

    mask = (prob > DET_THRESH).astype(np.uint8)
    contours, _ = cv2.findContours(mask, cv2.RETR_LIST, cv2.CHAIN_APPROX_SIMPLE)
    boxes = []
    for c in contours[:1000]:
        rect = cv2.minAreaRect(c)
        if min(rect[1]) < 3:
            continue
        pts = cv2.boxPoints(rect)
        if prob[mask.astype(bool)].mean() < BOX_THRESH:
            continue
        # unclip: expand box by UNCLIP factor
        cx, cy = pts.mean(axis=0)
        pts = (pts - [cx, cy]) * UNCLIP + [cx, cy]
        pts[:, 0] = np.clip(pts[:, 0] / scale, 0, w - 1)
        pts[:, 1] = np.clip(pts[:, 1] / scale, 0, h - 1)
        boxes.append(pts.astype(np.float32))
    return boxes


def _crop(img: np.ndarray, pts: np.ndarray) -> np.ndarray:
    w = int(max(np.linalg.norm(pts[0] - pts[1]), np.linalg.norm(pts[2] - pts[3])))
    h = int(max(np.linalg.norm(pts[0] - pts[3]), np.linalg.norm(pts[1] - pts[2])))
    dst = np.array([[0, 0], [w, 0], [w, h], [0, h]], np.float32)
    M = cv2.getPerspectiveTransform(pts, dst)
    return cv2.warpPerspective(img, M, (max(w, 1), max(h, 1)))


# ── Recognition (CTC greedy decode) ────────────────────────────

def _recognize(crop_bgr: np.ndarray) -> tuple[str, float]:
    h, w = crop_bgr.shape[:2]
    nw = min(int(REC_H * w / max(h, 1)), REC_W)
    x = cv2.resize(crop_bgr, (nw, REC_H)).astype(np.float32) / 255.0
    x = (x - 0.5) / 0.5
    if nw < REC_W:
        pad = np.full((REC_H, REC_W - nw, 3), -1.0, np.float32)
        x = np.concatenate([x, pad], axis=1)
    x = np.transpose(x, (2, 0, 1))[None]
    logits = run("ppocr_rec.onnx", {input_name("ppocr_rec.onnx"): x})[0][0]
    chars = _load_dict()
    idx = logits.argmax(axis=1)
    probs = logits.max(axis=1)
    text, conf = [], []
    prev = -1
    for i, p in zip(idx, probs):
        if i != 0 and i != prev and i < len(chars):
            text.append(chars[i])
            conf.append(float(p))
        prev = i
    return "".join(text), (float(np.mean(conf)) if conf else 0.0)


def extract_text(image_bgr: np.ndarray) -> OcrResult:
    if session("ppocr_det.onnx") is None or session("ppocr_rec.onnx") is None:
        return OcrResult(lines=[], mean_confidence=0.0)  # models not deployed
    boxes = _detect(image_bgr)
    boxes.sort(key=lambda b: (b[:, 1].mean(), b[:, 0].mean()))  # reading order
    use_cls = session("ppocr_cls.onnx") is not None
    lines: list[OcrLine] = []
    for pts in boxes:
        crop = _crop(image_bgr, pts)
        if crop.size == 0:
            continue
        if use_cls and crop.shape[0] / max(crop.shape[1], 1) > 1.5:
            crop = cv2.rotate(crop, cv2.ROTATE_90_CLOCKWISE)
        if use_cls:
            cx = cv2.resize(crop, (192, 48)).astype(np.float32) / 255.0
            cx = (cx - 0.5) / 0.5
            cx = np.transpose(cx, (2, 0, 1))[None]
            rot = run("ppocr_cls.onnx", {input_name("ppocr_cls.onnx"): cx})[0][0]
            if rot.argmax() == 1 and rot.max() > 0.9:
                crop = cv2.rotate(crop, cv2.ROTATE_180)
        text, conf = _recognize(crop)
        if text.strip():
            lines.append(OcrLine(text=text, confidence=conf, box=pts.tolist()))
    mean_conf = float(np.mean([l.confidence for l in lines])) if lines else 0.0
    return OcrResult(lines=lines, mean_confidence=mean_conf)
