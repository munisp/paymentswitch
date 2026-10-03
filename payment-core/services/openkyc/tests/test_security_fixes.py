"""Regression tests for the identity/KYC security fixes.

Model-independent: nothing here requires ONNX model files.
"""
from __future__ import annotations

import logging

import numpy as np
import pytest

from app import challenge_store, doc_parser, liveness, vlm_forensics
from app.main import (FieldClaims, _id_match, _match_fields, _name_match,
                      _norm_id, _norm_name, _parse_dob)


# ── A1: idNumber normalization fail-open ─────────────────────────

def test_norm_id_keeps_alnum():
    assert _norm_id("a12-b3<C") == "A12B3C"
    assert _norm_name("A12-B3") == "ab"


def test_id_exact_match():
    assert _id_match("X1234567", "x1234567")


def test_id_empty_never_matches():
    # the old bug: _norm stripped digits -> "" and "".endswith("") == True
    assert not _id_match("123456", "abcdef")
    assert not _id_match("123", "")
    assert not _id_match("", "ABC123")
    assert not _id_match("!!!", "...")


def test_id_containment_min_length():
    assert _id_match("N12345678", "123456")          # short side >= 6
    assert not _id_match("N12345X", "12345")          # short side < 6 -> no


def test_mrz_numeric_idnumber_not_autopass():
    fields = {"document_number": "L898902C"}
    _, checked, mm = _match_fields(FieldClaims(idNumber="902"), fields)
    assert checked == 1 and "idNumber" in mm


# ── A2: DOB parsing ──────────────────────────────────────────────

def test_parse_dob_forms():
    assert _parse_dob("900101").isoformat() == "1990-01-01"   # MRZ
    assert _parse_dob("100101").isoformat() == "2010-01-01"   # pivot <= 49
    assert _parse_dob("01/01/1990").isoformat() == "1990-01-01"
    assert _parse_dob("1990-01-01").isoformat() == "1990-01-01"


def test_parse_dob_malformed_returns_none():
    assert _parse_dob("not-a-date") is None
    assert _parse_dob("1990-13-40") is None
    assert _parse_dob("") is None


def test_dob_malformed_claim_is_mismatch_not_error():
    fields = {"birth_date": "900101"}
    m, c, mm = _match_fields(FieldClaims(dateOfBirth="garbage"), fields)
    assert c == 1 and m == 0 and "dateOfBirth" in mm


def test_dob_iso_claim_matches_mrz():
    fields = {"birth_date": "900101"}
    m, c, mm = _match_fields(FieldClaims(dateOfBirth="1990-01-01"), fields)
    assert (m, c, mm) == (1, 1, [])


# ── A3: token-set name match ─────────────────────────────────────

def test_name_token_containment():
    assert _name_match("Jane", "JANE MARY")
    assert _name_match("Jane Mary", "MARY JANE")
    assert not _name_match("Ali", "ALIKO")       # substring trap now rejected
    assert not _name_match("Jane", "JOHN")
    assert not _name_match("X", "XAVIER")        # 'x' below min length -> empty claim set


def test_name_match_fields():
    fields = {"given_names": "JOHN MICHAEL", "surname": "DOE"}
    m, c, mm = _match_fields(FieldClaims(firstName="John", lastName="Doe"), fields)
    assert (m, c, mm) == (2, 2, [])
    m, c, mm = _match_fields(FieldClaims(firstName="Jon", lastName="Doe"), fields)
    assert "firstName" in mm


# ── A4: MRZ check digits ─────────────────────────────────────────

def _td3_line2(docnum="L898902C", docchk=None, dob="740812", dobchk=None,
               exp="120415", expchk=None, opt="", optchk="<", comp=None):
    cd = doc_parser._check_digit
    docnum9 = docnum.ljust(9, "<")
    docchk = str(cd(docnum9)) if docchk is None else docchk
    dobchk = str(cd(dob)) if dobchk is None else dobchk
    expchk = str(cd(exp)) if expchk is None else expchk
    opt14 = opt.ljust(14, "<")
    if comp is None:
        body = (docnum9 + docchk + "UTO" + dob + dobchk + "F" + exp + expchk
                + opt14 + optchk)
        comp = str(cd(body[0:10] + body[13:20] + body[21:43]))
    return (docnum9 + docchk + "UTO" + dob + dobchk + "F"
            + exp + expchk + opt14 + optchk + comp)


def _td3_lines(**kw):
    l1 = "P<UTOERIKSSON<<ANNA<MARIA".ljust(44, "<")
    assert len(l1) == 44
    l2 = _td3_line2(**kw)
    assert len(l2) == 44
    return [l1, l2]


def test_mrz_soft_failure_on_nondigit_check_position():
    lines = _td3_lines(dobchk="<")  # OCR couldn't read the DOB check digit
    mrz = doc_parser.parse_mrz(lines)
    assert mrz is not None
    assert any("birth date" in w for w in mrz.warnings)
    assert not any("birth date" in e for e in mrz.errors)
    # soft failure must NOT fail checks_passed by itself
    assert mrz.checks_passed is True


def test_mrz_digit_mismatch_is_error():
    wrong = str((doc_parser._check_digit("740812") + 1) % 10)
    lines = _td3_lines(dobchk=wrong)  # wrong digit -> hard forgery signal
    mrz = doc_parser.parse_mrz(lines)
    assert mrz is not None
    assert not mrz.checks_passed
    assert any("birth date check digit failed" in e for e in mrz.errors)


def test_mrz_bad_doc_number_fails():
    good = doc_parser._check_digit("L898902C<")
    lines = _td3_lines(docchk=str((good + 1) % 10))
    mrz = doc_parser.parse_mrz(lines)
    assert not mrz.checks_passed
    assert any("document number" in e for e in mrz.errors)


def test_td3_optional_and_composite_checks():
    cd = doc_parser._check_digit
    optchk = str(cd("ZE184226B".ljust(14, "<")))
    lines = _td3_lines(opt="ZE184226B", optchk=optchk)
    mrz = doc_parser.parse_mrz(lines)
    assert mrz is not None and mrz.checks_passed, (mrz.errors, mrz.warnings)

    # corrupt optional-data check digit
    bad_optchk = str((int(optchk) + 1) % 10)
    l2_bad = _td3_line2(opt="ZE184226B", optchk=bad_optchk)
    l2_bad = l2_bad[:43] + str(cd(l2_bad[0:10] + l2_bad[13:20] + l2_bad[21:43]))
    mrz2 = doc_parser.parse_mrz([_td3_lines()[0], l2_bad])
    assert not mrz2.checks_passed
    assert any("optional data" in e for e in mrz2.errors)

    # corrupt composite check digit only
    good = _td3_line2(opt="ZE184226B", optchk=optchk)
    l2_badcomp = good[:43] + str((int(good[43]) + 1) % 10)
    mrz3 = doc_parser.parse_mrz([_td3_lines()[0], l2_badcomp])
    assert not mrz3.checks_passed
    assert any("composite" in e for e in mrz3.errors)


# ── A5: liveness challenges ──────────────────────────────────────

def test_blink_removed_from_rotation():
    assert "blink_twice" not in liveness.CHALLENGES
    for _ in range(50):
        assert liveness.issue_challenge("sess")["type"] != "blink_twice"


def test_issue_challenge_binds_session():
    c = liveness.issue_challenge("sess-123")
    assert c["session_id"] == "sess-123"
    assert {"id", "type", "ttl_seconds", "session_id"} <= set(c)


def test_blink_challenge_fails_closed():
    frames = [np.zeros((64, 64, 3), np.uint8) for _ in range(6)]
    res = liveness.verify_challenge("blink_twice", frames)
    assert res["passed"] is False
    assert "disabled" in res["reason"]


def test_nod_threshold_normalised(monkeypatch):
    nods = iter([0, 30, 0, 30, 0])  # 30px nod amplitude
    frames = [np.zeros((8, 8, 3), np.uint8) for _ in range(5)]

    def landmarks(eye_gap):
        def _lm(f):
            nod = next(nods)
            return np.array([[0, 0], [eye_gap, 0], [eye_gap / 2, nod]], float)
        return _lm

    # eyes 100px apart: normalized span 0.3, threshold 12/100=0.12 -> pass
    monkeypatch.setattr(liveness, "_frame_landmarks", landmarks(100))
    res = liveness.verify_challenge("nod", frames)
    assert res["passed"] is True and res["pitch_span"] == pytest.approx(0.3)

    # same 30px nod, eyes only 20px apart: threshold 12/20=0.6, span 1.5 -> pass
    nods = iter([0, 30, 0, 30, 0])
    monkeypatch.setattr(liveness, "_frame_landmarks", landmarks(20))
    assert liveness.verify_challenge("nod", frames)["passed"] is True

    # tiny 5px nod, eyes 100px apart: span 0.05 < 0.12 -> fail
    nods = iter([0, 5, 0, 5, 0])
    monkeypatch.setattr(liveness, "_frame_landmarks", landmarks(100))
    assert liveness.verify_challenge("nod", frames)["passed"] is False


# ── A6: VLM coin-flip removal ────────────────────────────────────

def test_vlm_present_but_no_decoder_falls_back(monkeypatch, caplog):
    monkeypatch.setattr(vlm_forensics, "session", lambda name: object())
    with caplog.at_level(logging.WARNING, logger="openkyc.forensics"):
        assert vlm_forensics._vlm_answer(np.zeros((32, 32, 3), np.uint8), "q") is None
    assert any("decoder not implemented" in r.message for r in caplog.records)


def test_vlm_absent_returns_none(monkeypatch):
    monkeypatch.setattr(vlm_forensics, "session", lambda name: None)
    assert vlm_forensics._vlm_answer(np.zeros((32, 32, 3), np.uint8), "q") is None


# ── A5b/A7: session binding & atomic biometric endpoint ─────────

@pytest.fixture()
def client():
    from fastapi.testclient import TestClient
    from app.main import app
    return TestClient(app)


def _png(img: np.ndarray) -> bytes:
    import cv2
    ok, buf = cv2.imencode(".png", img)
    assert ok
    return buf.tobytes()


def test_challenge_session_binding(client):
    r = client.post("/v1/liveness/challenge", data={"session_id": "s1"})
    assert r.status_code == 200
    c = r.json()
    assert c["session_id"] == "s1"

    frames = [("frames", ("f.png", _png(np.zeros((32, 32, 3), np.uint8)), "image/png"))
              for _ in range(3)]
    # wrong session -> 403
    r = client.post("/v1/liveness/verify",
                    data={"challenge_id": c["id"], "session_id": "other"},
                    files=frames)
    assert r.status_code == 403

    # re-issue and verify with correct session (no models -> no face -> live False but not 403)
    r = client.post("/v1/liveness/challenge", data={"session_id": "s1"})
    c = r.json()
    frames = [("frames", ("f.png", _png(np.zeros((32, 32, 3), np.uint8)), "image/png"))
              for _ in range(3)]
    r = client.post("/v1/liveness/verify",
                    data={"challenge_id": c["id"], "session_id": "s1"},
                    files=frames)
    assert r.status_code == 200


def test_biometric_endpoint_binds_session(client, monkeypatch):
    import app.main as m

    monkeypatch.setattr(m.face_match, "face_box", lambda f: np.array([1, 1, 20, 20]))
    monkeypatch.setattr(m.liveness, "passive_score_from_frame", lambda f: 0.9)
    monkeypatch.setattr(m.liveness, "temporal_score", lambda fs: 0.9)

    from types import SimpleNamespace
    monkeypatch.setattr(m.face_match, "match",
                        lambda d, s: SimpleNamespace(matched=True, score=0.9))

    img = _png(np.full((32, 32, 3), 200, np.uint8))
    files = [("document", ("d.png", img, "image/png")),
             ("selfie", ("s.png", img, "image/png"))] + [
             ("frames", (f"f{i}.png", img, "image/png")) for i in range(4)]
    r = client.post("/v1/verify/biometric", data={"session_id": "bio-1"}, files=files)
    assert r.status_code == 200
    body = r.json()
    assert body["sessionId"] == "bio-1"
    assert body["verified"] is True
    assert body["faceMatch"]["matched"] is True
    assert body["liveness"]["live"] is True

