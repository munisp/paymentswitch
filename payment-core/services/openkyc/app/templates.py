"""Per-country document templates for non-MRZ IDs.

MRZ-bearing documents (passports, newer national IDs) get deterministic
check-digit validation. Older cards — voter cards, many driver licences,
legacy national IDs — have no MRZ, so verification falls back to template
matching: expected field labels, their relative positions, regex formats,
and layout anchors. A document that claims to be a Nigerian driver licence
but has no licence-number pattern in the expected zone scores poorly even if
OCR is clean.

Templates are data, not code — new countries are added by dropping a JSON
file into templates/ (hot-reloaded, same discipline as the fee-config store).
"""
from __future__ import annotations

import json
import os
import re
import threading
from dataclasses import dataclass, field

_lock = threading.Lock()
_cache: dict[str, "DocumentTemplate"] = {}
_mtimes: dict[str, float] = {}

TEMPLATE_DIR = os.environ.get("OPENKYC_TEMPLATE_DIR",
                              os.path.join(os.path.dirname(__file__), "..", "templates"))


@dataclass
class FieldSpec:
    name: str
    labels: list[str]          # OCR label aliases, e.g. ["DATE OF BIRTH", "DOB"]
    pattern: str               # regex the extracted value must match
    required: bool = True


@dataclass
class DocumentTemplate:
    country: str               # ISO alpha-2
    doc_type: str              # e.g. "DRIVERS_LICENSE", "VOTER_CARD", "NATIONAL_ID"
    fields: list[FieldSpec] = field(default_factory=list)
    keywords: list[str] = field(default_factory=list)   # layout anchors, any-of


# Built-in templates (also the schema reference). JSON files override/extend.
#
# Nigeria coverage — every identity document accepted under CBN CDD Regs 2023
# and the 3-tier KYC framework:
#   • NIN slip (standard + premium, NIMC)         — no MRZ
#   • Virtual NIN (vNIN, 16-char token)           — digital, verified via NIMC API
#   • National e-ID card (newer issues have MRZ — handled by doc_parser)
#   • Permanent Voter's Card (PVC, INEC)
#   • Driver licence (FRSC)
#   • International passport                       — MRZ (doc_parser), template
#     below covers the visual data page when MRZ OCR fails
#   • BVN slip (NIBSS enrolment printout)
#   • Birth certificate (NPC) — supporting doc for minors
#   • CERPAC residence permit — foreign nationals resident in Nigeria
BUILTIN_TEMPLATES: list[DocumentTemplate] = [
    # ── Nigeria ──────────────────────────────────────────────
    DocumentTemplate(
        country="NG", doc_type="NIN_SLIP",      # standard + premium NIMC slip
        keywords=["NATIONAL IDENTIFICATION NUMBER", "NIMC", "NIN"],
        fields=[
            FieldSpec("nin", ["NIN", "NATIONAL IDENTIFICATION NUMBER"],
                      r"^\d{11}$"),
            FieldSpec("surname", ["SURNAME"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("given_names", ["FIRST NAME", "OTHER NAMES"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("birth_date", ["DATE OF BIRTH", "DOB"],
                      r"^\d{2}[-/]\d{2}[-/]\d{4}$|^\d{4}-\d{2}-\d{2}$"),
            FieldSpec("gender", ["GENDER", "SEX"], r"^[MF]$", required=False),
            FieldSpec("phone", ["PHONE", "MOBILE"], r"^0[789]\d{9}$", required=False),
        ],
    ),
    DocumentTemplate(
        country="NG", doc_type="NATIONAL_ID",   # NIMC national e-ID (non-MRZ issues)
        keywords=["NATIONAL IDENTITY CARD", "NATIONAL IDENTIFICATION", "NIMC"],
        fields=[
            FieldSpec("nin", ["NIN", "NATIONAL IDENTIFICATION NUMBER"],
                      r"^\d{11}$"),
            FieldSpec("surname", ["SURNAME"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("given_names", ["FIRST NAME", "OTHER NAMES"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("birth_date", ["DATE OF BIRTH", "DOB"],
                      r"^\d{2}[-/]\d{2}[-/]\d{4}$|^\d{4}-\d{2}-\d{2}$"),
            FieldSpec("expiry_date", ["EXP", "EXPIRY"],
                      r"^\d{2}[-/]\d{2}[-/]\d{4}$", required=False),
        ],
    ),
    DocumentTemplate(
        country="NG", doc_type="VNIN",          # virtual NIN token printout
        keywords=["VIRTUAL NIN", "VNIN", "TOKEN"],
        fields=[
            FieldSpec("vnin", ["VIRTUAL NIN", "VNIN", "TOKEN"],
                      r"^[A-Z0-9]{16}$"),
        ],
    ),
    DocumentTemplate(
        country="NG", doc_type="VOTER_CARD",    # INEC permanent voter's card
        keywords=["VOTER", "INEC", "PVC", "PERMANENT VOTER"],
        fields=[
            FieldSpec("vin", ["VIN", "VOTER IDENTIFICATION"],
                      r"^[A-Z0-9]{19}$"),
            FieldSpec("surname", ["SURNAME"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("given_names", ["FIRST NAME", "OTHER NAMES"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("birth_date", ["DATE OF BIRTH", "DOB"],
                      r"^\d{2}[-/]\d{2}[-/]\d{4}$|^\d{4}-\d{2}-\d{2}$", required=False),
            FieldSpec("state", ["STATE"], r"^[A-Z ]{3,}$", required=False),
            FieldSpec("lga", ["LGA", "LOCAL GOVERNMENT"], r"^[A-Z /-]{3,}$", required=False),
        ],
    ),
    DocumentTemplate(
        country="NG", doc_type="DRIVERS_LICENSE",   # FRSC
        keywords=["DRIVER", "LICENCE", "FRSC"],
        fields=[
            FieldSpec("licence_number", ["LICENCE NO", "LICENSE NO", "DL NO"],
                      r"^[A-Z]{3}\d{6,9}[A-Z]{0,2}$"),
            FieldSpec("surname", ["SURNAME"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("given_names", ["FIRST NAME", "OTHER NAMES"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("birth_date", ["DATE OF BIRTH", "DOB"],
                      r"^\d{2}[-/]\d{2}[-/]\d{4}$|^\d{4}-\d{2}-\d{2}$"),
            FieldSpec("expiry_date", ["EXP", "EXPIRY", "VALID TILL"],
                      r"^\d{2}[-/]\d{2}[-/]\d{4}$", required=False),
        ],
    ),
    DocumentTemplate(
        country="NG", doc_type="PASSPORT",      # fallback when MRZ OCR fails
        keywords=["INTERNATIONAL PASSPORT", "NIGERIA IMMIGRATION SERVICE", "ECOWAS"],
        fields=[
            FieldSpec("passport_number", ["PASSPORT NO", "PASSPORT NUMBER"],
                      r"^[A-Z]\d{8}$"),
            FieldSpec("surname", ["SURNAME"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("given_names", ["GIVEN NAMES", "FIRST NAME"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("birth_date", ["DATE OF BIRTH", "DOB"],
                      r"^\d{2}[-/]\d{2}[-/]\d{4}$|^\d{4}-\d{2}-\d{2}$"),
            FieldSpec("expiry_date", ["DATE OF EXPIRY", "EXPIRY"],
                      r"^\d{2}[-/]\d{2}[-/]\d{4}$", required=False),
        ],
    ),
    DocumentTemplate(
        country="NG", doc_type="BVN_SLIP",      # NIBSS BVN enrolment printout
        keywords=["BANK VERIFICATION NUMBER", "BVN", "NIBSS"],
        fields=[
            FieldSpec("bvn", ["BVN", "BANK VERIFICATION NUMBER"],
                      r"^\d{11}$"),
            FieldSpec("surname", ["SURNAME", "LAST NAME"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("given_names", ["FIRST NAME", "OTHER NAMES"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("birth_date", ["DATE OF BIRTH", "DOB"],
                      r"^\d{2}[-/]\d{2}[-/]\d{4}$|^\d{4}-\d{2}-\d{2}$", required=False),
            FieldSpec("phone", ["PHONE", "MOBILE"], r"^0[789]\d{9}$", required=False),
        ],
    ),
    DocumentTemplate(
        country="NG", doc_type="BIRTH_CERTIFICATE",  # NPC attestation (minors)
        keywords=["BIRTH CERTIFICATE", "NATIONAL POPULATION COMMISSION", "ATTESTATION OF BIRTH"],
        fields=[
            FieldSpec("entry_number", ["ENTRY NO", "CERTIFICATE NO"],
                      r"^\d{4,10}$"),
            FieldSpec("child_name", ["NAME OF CHILD", "NAME"], r"^[A-Z ,.'-]{3,}$"),
            FieldSpec("birth_date", ["DATE OF BIRTH"],
                      r"^\d{2}[-/]\d{2}[-/]\d{4}$|^\d{4}-\d{2}-\d{2}$"),
        ],
    ),
    DocumentTemplate(
        country="NG", doc_type="RESIDENCE_PERMIT",   # CERPAC — foreign residents
        keywords=["CERPAC", "RESIDENCE PERMIT", "COMBINED EXPATRIATE"],
        fields=[
            FieldSpec("cerpac_number", ["CERPAC NO", "PERMIT NO"],
                      r"^[A-Z0-9]{8,14}$"),
            FieldSpec("surname", ["SURNAME"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("given_names", ["FIRST NAME", "OTHER NAMES"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("nationality", ["NATIONALITY"], r"^[A-Z ]{3,}$"),
            FieldSpec("expiry_date", ["EXP", "EXPIRY", "VALID TILL"],
                      r"^\d{2}[-/]\d{2}[-/]\d{4}$"),
        ],
    ),
    # ── Ghana ────────────────────────────────────────────────
    DocumentTemplate(
        country="GH", doc_type="NATIONAL_ID",   # Ghana Card (no MRZ on older issues)
        keywords=["GHANA CARD", "REPUBLIC OF GHANA", "NATIONAL IDENTIFICATION"],
        fields=[
            FieldSpec("personal_id", ["PERSONAL ID NUMBER", "ID NO"],
                      r"^GHA-\d{9}-\d$"),
            FieldSpec("surname", ["SURNAME"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("given_names", ["FIRST NAME", "OTHER NAMES"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("birth_date", ["DATE OF BIRTH", "DOB"],
                      r"^\d{2}[-/]\d{2}[-/]\d{4}$|^\d{4}-\d{2}-\d{2}$"),
        ],
    ),
    # ── Kenya ────────────────────────────────────────────────
    DocumentTemplate(
        country="KE", doc_type="NATIONAL_ID",   # Kenyan ID (no MRZ)
        keywords=["REPUBLIC OF KENYA", "JAMHURI YA KENYA", "IDENTITY CARD"],
        fields=[
            FieldSpec("id_number", ["ID NUMBER", "SERIAL NO"],
                      r"^\d{7,8}$"),
            FieldSpec("surname", ["SURNAME"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("given_names", ["FIRST NAME", "OTHER NAMES"], r"^[A-Z ,.'-]{2,}$"),
            FieldSpec("birth_date", ["DATE OF BIRTH", "DOB"],
                      r"^\d{2}[-/]\d{2}[-/]\d{4}$|^\d{4}-\d{2}-\d{2}$"),
        ],
    ),
]


def _load_json_templates() -> list[DocumentTemplate]:
    out: list[DocumentTemplate] = []
    if not os.path.isdir(TEMPLATE_DIR):
        return out
    for fn in os.listdir(TEMPLATE_DIR):
        if not fn.endswith(".json"):
            continue
        path = os.path.join(TEMPLATE_DIR, fn)
        mt = os.path.getmtime(path)
        cache_key = f"json:{fn}"
        if cache_key in _cache and _mtimes.get(cache_key) == mt:
            out.append(_cache[cache_key])
            continue
        with open(path) as f:
            data = json.load(f)
        tpl = DocumentTemplate(
            country=data["country"], doc_type=data["doc_type"],
            keywords=data.get("keywords", []),
            fields=[FieldSpec(**fs) for fs in data.get("fields", [])],
        )
        with _lock:
            _cache[cache_key] = tpl
            _mtimes[cache_key] = mt
        out.append(tpl)
    return out


def all_templates() -> list[DocumentTemplate]:
    return BUILTIN_TEMPLATES + _load_json_templates()


def detect_template(country: str, doc_type: str,
                    ocr_text_upper: str) -> DocumentTemplate | None:
    """Pick the template whose layout anchors appear in the OCR text."""
    for tpl in all_templates():
        if tpl.country != country.upper() or tpl.doc_type != doc_type:
            continue
        if any(k in ocr_text_upper for k in tpl.keywords):
            return tpl
    return None


@dataclass
class TemplateMatch:
    template_found: bool
    fields_extracted: dict[str, str]
    required_matched: int
    required_total: int
    score: float             # 0..1


def apply_template(tpl: DocumentTemplate, ocr_lines: list[str]) -> TemplateMatch:
    """Extract fields by label proximity and validate against patterns."""
    upper = [l.upper() for l in ocr_lines]
    extracted: dict[str, str] = {}
    req_matched = req_total = 0

    for spec in tpl.fields:
        value = None
        for i, line in enumerate(upper):
            if any(lbl in line for lbl in spec.labels):
                # value may be after ':' on the label line, or on the next
                # line(s) that actually matches the field pattern (labels and
                # values frequently interleave on real cards)
                candidates: list[str] = []
                after = re.split(r"[:：]", line, maxsplit=1)
                if len(after) > 1 and after[1].strip():
                    candidates.append(after[1].strip())
                candidates.extend(l.strip() for l in upper[i + 1:i + 3])
                for candidate in candidates:
                    if re.match(spec.pattern, candidate):
                        value = candidate
                        break
                    m = re.search(spec.pattern.strip("^$"), candidate)
                    if m:
                        value = m.group(0)
                        break
                break
        if spec.required:
            req_total += 1
            if value:
                req_matched += 1
        if value:
            extracted[spec.name] = value

    score = req_matched / req_total if req_total else 0.0
    # bonus for optional fields found
    opt_found = len(extracted) - req_matched
    opt_total = len(tpl.fields) - req_total
    if opt_total:
        score = 0.8 * score + 0.2 * (opt_found / opt_total)
    return TemplateMatch(template_found=True, fields_extracted=extracted,
                         required_matched=req_matched, required_total=req_total,
                         score=round(score, 4))
