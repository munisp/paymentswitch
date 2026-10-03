"""OpenKYC — self-hosted open-source KYC verification service.

Stack: PaddleOCR (text) · Docling (structure) · VLM (forensics) ·
InsightFace (face match) · MiniFASNet + FaceMesh + temporal analysis
(next-gen liveness: passive + active challenge + replay/deepfake layer).

Endpoints:
  POST /v1/document/verify   OCR + MRZ + Docling + VLM forensics + field match
  POST /v1/face/match        doc portrait vs selfie
  POST /v1/liveness/challenge         issue active challenge
  POST /v1/liveness/verify   passive + temporal + challenge verification
  POST /v1/verify            full pipeline in one call
  GET  /health               config liveness (models load lazily)
  GET  /health/warm          force model load (readiness gate)
"""
from __future__ import annotations

import os
import re
import time
from typing import Optional

import cv2
import numpy as np
from fastapi import FastAPI, File, Form, HTTPException, UploadFile
from pydantic import BaseModel

from . import challenge_store, doc_parser, face_match, liveness, ocr_engine, templates, vlm_forensics
from .onnx_engine import session

app = FastAPI(title="OpenKYC", version="1.0.0")
VLM_MODEL = os.environ.get("OPENKYC_VLM_MODEL", "smolvlm-onnx")


def _decode(data: bytes) -> np.ndarray:
    img = cv2.imdecode(np.frombuffer(data, np.uint8), cv2.IMREAD_COLOR)
    if img is None:
        raise HTTPException(400, "undecodable image")
    return img


def _norm_name(s: str) -> str:
    """Letters-only normalization for human names."""
    return re.sub(r"[^a-z]", "", s.lower())


def _norm_id(s: str) -> str:
    """Uppercase-alphanumeric normalization for document/id numbers."""
    return re.sub(r"[^A-Z0-9]", "", s.upper())


def _parse_dob(s: str) -> Optional["date"]:
    """Parse DOB in MRZ YYMMDD, DD/MM/YYYY or ISO YYYY-MM-DD form.
    Returns None when malformed (never raises)."""
    from datetime import date
    s = s.strip()
    try:
        if re.fullmatch(r"\d{6}", s):  # MRZ YYMMDD
            yy, mm, dd = int(s[0:2]), int(s[2:4]), int(s[4:6])
            year = 2000 + yy if yy <= 49 else 1900 + yy  # ICAO 9303 pivot
            return date(year, mm, dd)
        if re.fullmatch(r"\d{2}/\d{2}/\d{4}", s):  # DD/MM/YYYY
            dd, mm, yyyy = (int(p) for p in s.split("/"))
            return date(yyyy, mm, dd)
        if re.fullmatch(r"\d{4}-\d{2}-\d{2}", s):  # ISO
            yyyy, mm, dd = (int(p) for p in s.split("-"))
            return date(yyyy, mm, dd)
    except ValueError:
        return None
    return None


def _name_tokens(s: str) -> set[str]:
    """Normalized name tokens, min length 2 (initials/punctuation dropped)."""
    return {t for t in (_norm_name(w) for w in re.split(r"[^A-Za-z]+", s))
            if len(t) >= 2}


def _id_match(claimed: str, extracted: str) -> bool:
    """Exact equality of non-empty normalized IDs, or containment with a
    minimum length of 6 (guard against empty/filler OCR artifacts)."""
    a, b = _norm_id(claimed), _norm_id(extracted)
    if not a or not b:
        return False
    if a == b:
        return True
    shorter, longer = (a, b) if len(a) <= len(b) else (b, a)
    return len(shorter) >= 6 and shorter in longer


class FieldClaims(BaseModel):
    firstName: Optional[str] = None
    lastName: Optional[str] = None
    dateOfBirth: Optional[str] = None      # YYYY-MM-DD
    idNumber: Optional[str] = None


def _name_match(claimed: str, extracted: str) -> bool:
    """Token-set containment: every claim token (min length 2) must appear in
    the extracted tokens. Substring matching is unsafe ('Ali' ⊂ 'Aliko')."""
    claim_tokens = _name_tokens(claimed)
    if not claim_tokens:
        return False
    return claim_tokens.issubset(_name_tokens(extracted))


def _match_fields(claims: FieldClaims, fields: dict[str, str]) -> tuple[int, int, list[str]]:
    """Score claimed PII against document-extracted fields. Returns
    (matched, checked, mismatches). Each check is exception-safe — a
    malformed claim yields a mismatch, never a 500."""
    matched = checked = 0
    mismatches: list[str] = []

    def _guard(fn) -> bool:
        try:
            return fn()
        except Exception:
            return False

    if claims.firstName and fields.get("given_names"):
        checked += 1
        ok = _guard(lambda: _name_match(claims.firstName or "", fields["given_names"]))
        matched += ok
        if not ok: mismatches.append("firstName")
    if claims.lastName and fields.get("surname"):
        checked += 1
        ok = _guard(lambda: _name_match(claims.lastName or "", fields["surname"]))
        matched += ok
        if not ok: mismatches.append("lastName")
    if claims.dateOfBirth and fields.get("birth_date"):
        checked += 1
        def _dob_ok() -> bool:
            claim_d = _parse_dob(claims.dateOfBirth or "")
            doc_d = _parse_dob(fields["birth_date"])
            return claim_d is not None and doc_d is not None and claim_d == doc_d
        ok = _guard(_dob_ok)
        matched += ok
        if not ok: mismatches.append("dateOfBirth")
    if claims.idNumber and fields.get("document_number"):
        checked += 1
        ok = _guard(lambda: _id_match(claims.idNumber or "", fields["document_number"]))
        matched += ok
        if not ok: mismatches.append("idNumber")
    return matched, checked, mismatches


@app.post("/v1/document/verify")
async def document_verify(
    document: UploadFile = File(...),
    claims: str = Form("{}"),
    with_vlm: bool = Form(True),
    country: str = Form(""),
    doc_type: str = Form(""),
):
    import json

    img = _decode(await document.read())
    field_claims = FieldClaims(**json.loads(claims))

    ocr = ocr_engine.extract_text(img)
    if not ocr.lines:
        return {"verified": False, "reason": "no text extracted", "confidence": 0.0}

    parsed = doc_parser.parse_document("", [l.text for l in ocr.lines])

    # Non-MRZ documents: per-country template matching fills the gap
    template_result = None
    if not parsed.mrz and country and doc_type:
        tpl = templates.detect_template(country, doc_type,
                                        "\n".join(l.text.upper() for l in ocr.lines))
        if tpl:
            template_result = templates.apply_template(tpl, [l.text for l in ocr.lines])
            for k, v in template_result.fields_extracted.items():
                parsed.fields.setdefault(k, v)

    forensics = None
    if with_vlm:
        forensics = vlm_forensics.assess(cv2.cvtColor(img, cv2.COLOR_BGR2RGB), VLM_MODEL)

    matched, checked, mismatches = _match_fields(field_claims, parsed.fields)

    # Weighted, explainable decision
    score = 0.0
    score += 0.20 * min(ocr.mean_confidence / 0.85, 1.0)              # OCR quality
    if parsed.mrz:
        score += 0.35 if parsed.mrz.checks_passed else -0.35           # MRZ check digits
    elif template_result:
        score += 0.35 * template_result.score                          # template match
    if checked:
        score += 0.25 * (matched / checked)                            # field match
    if forensics:
        score += 0.20 * forensics.combined_score                       # VLM + ELA
    else:
        score += 0.20 * 0.5

    # Without MRZ or a template there is no structural anchor — cap the score
    structural_anchor = bool(parsed.mrz) or bool(template_result)
    if not structural_anchor:
        score = min(score, 0.55)

    verified = score >= 0.70 and not mismatches and (
        parsed.mrz is None or parsed.mrz.checks_passed)

    return {
        "verified": verified,
        "confidence": round(max(score, 0.0), 4),
        "extractedFields": parsed.fields,
        "mrz": parsed.mrz.__dict__ if parsed.mrz else None,
        "template": {
            "matched": template_result.template_found,
            "score": template_result.score,
            "requiredMatched": template_result.required_matched,
            "requiredTotal": template_result.required_total,
        } if template_result else None,
        "ocr": {"lines": len(ocr.lines), "meanConfidence": round(ocr.mean_confidence, 4)},
        "forensics": {
            "vlmScore": forensics.vlm_score,
            "elaVariance": forensics.ela_variance,
            "combined": forensics.combined_score,
            "signals": [s.__dict__ for s in forensics.signals],
            "model": forensics.model,
        } if forensics else None,
        "fieldMatch": {"matched": matched, "checked": checked, "mismatches": mismatches},
        "layoutZones": parsed.layout_zones,
    }


@app.post("/v1/face/match")
async def face_match_endpoint(document: UploadFile = File(...),
                              selfie: UploadFile = File(...)):
    result = face_match.match(_decode(await document.read()),
                              _decode(await selfie.read()))
    return result.__dict__


@app.post("/v1/liveness/challenge")
async def liveness_challenge(session_id: str = Form(...)):
    if not session_id:
        raise HTTPException(400, "session_id required")
    c = liveness.issue_challenge(session_id)
    challenge_store.get_store().put(c["id"], c, c["ttl_seconds"])
    return c


@app.post("/v1/liveness/verify")
async def liveness_verify(
    frames: list[UploadFile] = File(...),
    challenge_id: Optional[str] = Form(None),
    digits_spoken: Optional[str] = Form(None),
    challenge_required: bool = Form(False),
    session_id: Optional[str] = Form(None),
):
    decoded = [_decode(await f.read()) for f in frames]
    if not decoded:
        raise HTTPException(400, "at least one frame required")

    # Consume & bind the challenge BEFORE spending compute on frames.
    challenge_result: dict = {}
    passed: bool | None = None
    if challenge_id:
        if not session_id:
            raise HTTPException(400, "session_id required to consume a challenge")
        c = challenge_store.get_store().consume(challenge_id)  # single-use
        if not c:
            raise HTTPException(400, "challenge expired or unknown")
        if c.get("session_id") != session_id:
            raise HTTPException(403, "challenge was issued to a different session")

    # passive on the sharpest frame (largest Laplacian variance)
    best = max(decoded, key=lambda f: cv2.Laplacian(f, cv2.CV_64F).var())
    if face_match.face_box(best) is None:
        return {"live": False, "probability": 0.0, "reason": "no face detected"}
    passive = liveness.passive_score_from_frame(best)
    temporal = liveness.temporal_score(decoded)

    if challenge_id:
        challenge_result = liveness.verify_challenge(
            c["type"], decoded, digits_spoken, c.get("digits"))
        passed = challenge_result.get("passed", False)

    verdict = liveness.fuse(passive, temporal, passed, challenge_required)
    return {**verdict.__dict__, "challenge": challenge_result}


@app.post("/v1/verify")
async def full_verify(
    document: UploadFile = File(...),
    selfie: UploadFile = File(...),
    claims: str = Form("{}"),
    country: str = Form(""),
    doc_type: str = Form(""),
):
    doc_bytes = await document.read()
    doc_img = _decode(doc_bytes)

    import json, io
    ocr = ocr_engine.extract_text(doc_img)
    if not ocr.lines:
        return {"verified": False, "reason": "no text extracted", "confidence": 0.0}
    parsed = doc_parser.parse_document("", [l.text for l in ocr.lines])
    template_result = None
    if not parsed.mrz and country and doc_type:
        tpl = templates.detect_template(country, doc_type,
                                        "\n".join(l.text.upper() for l in ocr.lines))
        if tpl:
            template_result = templates.apply_template(tpl, [l.text for l in ocr.lines])
            for k, v in template_result.fields_extracted.items():
                parsed.fields.setdefault(k, v)
    fm = face_match.match(doc_img, _decode(await selfie.read()))
    verified = bool(parsed.mrz and parsed.mrz.checks_passed) or bool(
        template_result and template_result.score >= 0.75)
    verified = verified and fm.matched
    return {"verified": verified, "document": {
                "fields": parsed.fields,
                "mrz": parsed.mrz.__dict__ if parsed.mrz else None,
                "template": template_result.__dict__ if template_result else None,
            }, "faceMatch": fm.__dict__}


@app.post("/v1/verify/biometric")
async def biometric_verify(
    document: UploadFile = File(...),
    selfie: UploadFile = File(...),
    frames: list[UploadFile] = File(...),
    session_id: str = Form(...),
    challenge_id: Optional[str] = Form(None),
    digits_spoken: Optional[str] = Form(None),
):
    """Atomic biometric verification: liveness on the frame sequence AND
    selfie-vs-document face match in a single call, bound to one session_id
    so results cannot be mixed across calls."""
    if not session_id:
        raise HTTPException(400, "session_id required")
    doc_img = _decode(await document.read())
    selfie_img = _decode(await selfie.read())
    decoded = [_decode(await f.read()) for f in frames]
    if not decoded:
        raise HTTPException(400, "at least one frame required")

    # liveness over the frames
    best = max(decoded, key=lambda f: cv2.Laplacian(f, cv2.CV_64F).var())
    if face_match.face_box(best) is None:
        return {"verified": False, "reason": "no face detected", "sessionId": session_id}
    passive = liveness.passive_score_from_frame(best)
    temporal = liveness.temporal_score(decoded)

    challenge_result: dict = {}
    passed: bool | None = None
    if challenge_id:
        c = challenge_store.get_store().consume(challenge_id)
        if not c:
            raise HTTPException(400, "challenge expired or unknown")
        if c.get("session_id") != session_id:
            raise HTTPException(403, "challenge was issued to a different session")
        challenge_result = liveness.verify_challenge(
            c["type"], decoded, digits_spoken, c.get("digits"))
        passed = challenge_result.get("passed", False)

    verdict = liveness.fuse(passive, temporal, passed, challenge_required=bool(challenge_id))
    fm = face_match.match(doc_img, selfie_img)
    verified = bool(verdict.live and fm.matched)
    return {
        "verified": verified,
        "sessionId": session_id,
        "liveness": {**verdict.__dict__, "challenge": challenge_result},
        "faceMatch": fm.__dict__,
    }


@app.get("/health")
async def health():
    from .onnx_engine import MODELS_DIR
    present = [f for f in ("ppocr_det.onnx", "ppocr_rec.onnx", "buffalo_det.onnx",
                           "buffalo_arc.onnx", "minifasnet_v2.onnx")
               if __import__("os").path.exists(__import__("os").path.join(MODELS_DIR, f))]
    return {"status": "ok", "models": present,
            "vlm": session("smolvlm.onnx") is not None}


@app.get("/health/warm")
async def warm():
    from .onnx_engine import session as _s
    t0 = time.time()
    for m in ("ppocr_det.onnx", "ppocr_rec.onnx", "ppocr_cls.onnx",
              "buffalo_det.onnx", "buffalo_arc.onnx", "minifasnet_v2.onnx"):
        _s(m)
    return {"status": "warm", "loadSeconds": round(time.time() - t0, 2)}
