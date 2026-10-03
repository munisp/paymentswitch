"""Face detection + 1:1 matching — buffalo_l ONNX models directly.

InsightFace-the-library is dropped (it drags in mxnet-style deps). We run the
same two ONNX files from the buffalo_l pack — RetinaFace detection
(det_10g.onnx) and ArcFace R100 embedding (w600k_r50.onnx) — with the standard
InsightFace preprocessing (112×112 alignment via 5-point landmarks).

Detection: RetinaFace stride pyramid {8,16,32}, score threshold 0.5, NMS 0.4.
Embedding: L2-normalized 512-d, cosine similarity; threshold 0.45 @ FAR 1e-5.
"""
from __future__ import annotations

from dataclasses import dataclass

import cv2
import numpy as np

from .onnx_engine import input_name, run, session

MATCH_THRESHOLD = 0.45   # cosine similarity @ FAR 1e-5
DET_SCORE_THRESH = 0.5
NMS_THRESH = 0.4
INPUT_SIZE = 640
STRIDES = (8, 16, 32)
NUM_ANCHORS = 2

# Standard ArcFace reference landmarks for 112x112 alignment
ARCFACE_DST = np.array([
    [38.2946, 51.6963], [73.5318, 51.5014], [56.0252, 71.7366],
    [41.5493, 92.3655], [70.7299, 92.2041]], dtype=np.float32)


def _distance2bbox(points: np.ndarray, distance: np.ndarray) -> np.ndarray:
    x1 = points[:, 0] - distance[:, 0]
    y1 = points[:, 1] - distance[:, 1]
    x2 = points[:, 0] + distance[:, 2]
    y2 = points[:, 1] + distance[:, 3]
    return np.stack([x1, y1, x2, y2], axis=-1)


def _distance2kps(points: np.ndarray, distance: np.ndarray) -> np.ndarray:
    return np.stack([points[:, i % 2] + distance[:, i] for i in range(10)], axis=-1)


def _nms(boxes: np.ndarray, scores: np.ndarray) -> list[int]:
    order = scores.argsort()[::-1]
    keep: list[int] = []
    while order.size:
        i = order[0]
        keep.append(int(i))
        xx1 = np.maximum(boxes[i, 0], boxes[order[1:], 0])
        yy1 = np.maximum(boxes[i, 1], boxes[order[1:], 1])
        xx2 = np.minimum(boxes[i, 2], boxes[order[1:], 2])
        yy2 = np.minimum(boxes[i, 3], boxes[order[1:], 3])
        w = np.maximum(0.0, xx2 - xx1)
        h = np.maximum(0.0, yy2 - yy1)
        inter = w * h
        iou = inter / ((boxes[i, 2] - boxes[i, 0]) * (boxes[i, 3] - boxes[i, 1])
                       + (boxes[order[1:], 2] - boxes[order[1:], 0])
                       * (boxes[order[1:], 3] - boxes[order[1:], 1]) - inter + 1e-9)
        order = order[1:][iou <= NMS_THRESH]
    return keep


def _detect_faces(img_bgr: np.ndarray) -> list[tuple[np.ndarray, np.ndarray, float]]:
    """Returns [(bbox xyxy, kps 5x2, score)] sorted by area desc."""
    h0, w0 = img_bgr.shape[:2]
    scale = INPUT_SIZE / max(h0, w0)
    nh, nw = int(h0 * scale), int(w0 * scale)
    resized = cv2.resize(img_bgr, (nw, nh))
    pad = np.zeros((INPUT_SIZE, INPUT_SIZE, 3), np.uint8)
    pad[:nh, :nw] = resized
    x = (pad.astype(np.float32) - 127.5) / 128.0
    x = np.transpose(x, (2, 0, 1))[None]

    det = session("buffalo_det.onnx")
    if det is None:
        return []
    outs = run("buffalo_det.onnx", {input_name("buffalo_det.onnx"): x})
    scores_all, boxes_all, kps_all = [], [], []
    for idx, stride in enumerate(STRIDES):
        scores = outs[idx].reshape(-1)
        bbox_pred = outs[idx + len(STRIDES)].reshape(-1, 4) * stride
        kps_pred = outs[idx + 2 * len(STRIDES)].reshape(-1, 10) * stride
        fh, fw = INPUT_SIZE // stride, INPUT_SIZE // stride
        ax, ay = np.meshgrid(np.arange(fw), np.arange(fh))
        points = np.stack([ax.ravel(), ay.ravel()], axis=-1).astype(np.float32) * stride
        points = np.repeat(points, NUM_ANCHORS, axis=0)
        keep = scores >= DET_SCORE_THRESH
        scores_all.append(scores[keep])
        boxes_all.append(_distance2bbox(points[keep], bbox_pred[keep]))
        kps_all.append(_distance2kps(points[keep], kps_pred[keep]))
    if not scores_all or not any(len(s) for s in scores_all):
        return []
    scores = np.concatenate(scores_all)
    boxes = np.concatenate(boxes_all) / scale
    kps = np.concatenate(kps_all) / scale
    out = []
    for i in _nms(boxes, scores):
        out.append((boxes[i], kps[i].reshape(5, 2), float(scores[i])))
    out.sort(key=lambda f: (f[0][2] - f[0][0]) * (f[0][3] - f[0][1]), reverse=True)
    return out


def _embedding(img_bgr: np.ndarray, kps: np.ndarray) -> np.ndarray | None:
    if session("buffalo_arc.onnx") is None:
        return None
    M, _ = cv2.estimateAffinePartial2D(kps, ARCFACE_DST, method=cv2.LMEDS)
    if M is None:
        return None
    aligned = cv2.warpAffine(img_bgr, M, (112, 112), borderValue=0.0)
    x = aligned.astype(np.float32)
    x = (x - 127.5) / 127.5
    x = np.transpose(x, (2, 0, 1))[None]
    emb = run("buffalo_arc.onnx", {input_name("buffalo_arc.onnx"): x})[0][0]
    return emb / np.linalg.norm(emb)


def _largest_face_embedding(image_bgr: np.ndarray) -> np.ndarray | None:
    faces = _detect_faces(image_bgr)
    if not faces:
        return None
    return _embedding(image_bgr, faces[0][1])


def face_box(image_bgr: np.ndarray) -> np.ndarray | None:
    """Largest face bbox (for the liveness passive crop)."""
    faces = _detect_faces(image_bgr)
    return faces[0][0] if faces else None


@dataclass
class FaceMatch:
    matched: bool
    similarity: float
    threshold: float
    doc_face_found: bool
    selfie_face_found: bool


def match(doc_bgr: np.ndarray, selfie_bgr: np.ndarray,
          threshold: float = MATCH_THRESHOLD) -> FaceMatch:
    doc_emb = _largest_face_embedding(doc_bgr)
    selfie_emb = _largest_face_embedding(selfie_bgr)
    if doc_emb is None or selfie_emb is None:
        return FaceMatch(matched=False, similarity=0.0, threshold=threshold,
                         doc_face_found=doc_emb is not None,
                         selfie_face_found=selfie_emb is not None)
    sim = float(np.dot(doc_emb, selfie_emb))
    return FaceMatch(matched=sim >= threshold, similarity=round(sim, 4),
                     threshold=threshold, doc_face_found=True, selfie_face_found=True)
