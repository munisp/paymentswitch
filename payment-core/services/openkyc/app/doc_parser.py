"""Document understanding — zone-aware parse + ICAO-9303 MRZ decoding.

Docling was dropped (300MB+torch for ~5% usage): for ID documents the layout
is known a priori — that's exactly what per-country templates encode. This
module keeps the part that mattered: MRZ check-digit validation (the
strongest deterministic forgery signal) and structured OCR-line grouping.
"""
from __future__ import annotations

import re
from dataclasses import dataclass, field

MRZ_CHARS = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ<"


def _check_digit(data: str) -> int:
    weights = [7, 3, 1]
    total = sum(MRZ_CHARS.index(c) * weights[i % 3] for i, c in enumerate(data))
    return total % 10


@dataclass
class MrzData:
    format: str                       # TD1 | TD3
    document_number: str = ""
    birth_date: str = ""              # YYMMDD
    expiry_date: str = ""
    nationality: str = ""
    surname: str = ""
    given_names: str = ""
    sex: str = ""
    checks_passed: bool = False
    errors: list[str] = field(default_factory=list)
    warnings: list[str] = field(default_factory=list)  # soft check failures


def _verify_check(mrz: MrzData, label: str, data: str, check_pos_char: str) -> None:
    """Check one ICAO 9303 check digit.

    - digit + mismatch  → hard error (forgery signal), fails checks_passed.
    - non-digit ('<', OCR garbage) → SOFT failure: the check cannot be
      evaluated, so it must not silently pass. Recorded as a warning and
      exposed to callers; strict callers should treat warnings as failures.
    """
    if check_pos_char.isdigit():
        if _check_digit(data) != int(check_pos_char):
            mrz.errors.append(f"{label} check digit failed")
    else:
        mrz.warnings.append(f"{label} check digit unreadable (got {check_pos_char!r})")


def parse_mrz(lines: list[str]) -> MrzData | None:
    candidates = [re.sub(r"[^0-9A-Z<]", "", l.upper()) for l in lines]
    candidates = [c for c in candidates if len(c) >= 28 and "<" in c]

    for i, c in enumerate(candidates):
        # TD3 passport: 2 lines of 44
        if len(c) == 44 and c.startswith("P<") and i + 1 < len(candidates) and len(candidates[i + 1]) == 44:
            l2 = candidates[i + 1]
            mrz = MrzData(format="TD3")
            name_field = c[5:44].split("<<")
            mrz.surname = name_field[0].replace("<", " ").strip()
            mrz.given_names = name_field[1].replace("<", " ").strip() if len(name_field) > 1 else ""
            mrz.document_number = l2[0:9].rstrip("<")
            mrz.nationality = l2[10:13].rstrip("<")
            mrz.birth_date = l2[13:19]
            mrz.sex = l2[20]
            mrz.expiry_date = l2[21:27]
            # Document number check is mandatory for checks_passed
            # (fail-closed); DOB/expiry/optional/composite digit mismatches are
            # errors, unreadable positions are warnings (see _verify_check).
            ok = True
            if not (l2[9].isdigit() and _check_digit(l2[0:9]) == int(l2[9])):
                mrz.errors.append("document number check digit failed"); ok = False
            _verify_check(mrz, "birth date", l2[13:19], l2[19])
            _verify_check(mrz, "expiry", l2[21:27], l2[27])
            # TD3 optional personal data (pos 28 check over 28:43) and the
            # composite check (pos 43 over doc-number+check, DOB+check,
            # expiry+check, optional+check) — verify when digits are present.
            if l2[42].strip("<"):
                _verify_check(mrz, "optional data", l2[28:42], l2[42])
            if l2[43].isdigit():
                composite = l2[0:10] + l2[13:20] + l2[21:43]
                if _check_digit(composite) != int(l2[43]):
                    mrz.errors.append("composite check digit failed")
            mrz.checks_passed = ok and not mrz.errors
            return mrz

        # TD1 card: 3 lines of 30
        if len(c) == 30 and c[0] in "IAC" and i + 2 < len(candidates) \
                and len(candidates[i + 1]) == 30 and len(candidates[i + 2]) == 30:
            l2, l3 = candidates[i + 1], candidates[i + 2]
            mrz = MrzData(format="TD1")
            mrz.document_number = c[5:14].rstrip("<")
            mrz.birth_date = l2[0:6]
            mrz.sex = l2[7]
            mrz.expiry_date = l2[8:14]
            mrz.nationality = l2[15:18].rstrip("<")
            name_field = l3.split("<<")
            mrz.surname = name_field[0].replace("<", " ").strip()
            mrz.given_names = name_field[1].replace("<", " ").strip() if len(name_field) > 1 else ""
            ok = True
            if not (c[14].isdigit() and _check_digit(c[5:14]) == int(c[14])):
                mrz.errors.append("document number check digit failed"); ok = False
            _verify_check(mrz, "birth date", l2[0:6], l2[6])
            _verify_check(mrz, "expiry", l2[8:14], l2[14])
            # TD1 composite check (l2 pos 29) over line1[5:30], line2[0:7],
            # line2[8:15] and line2[18:29].
            if l2[29].isdigit():
                composite = c[5:30] + l2[0:7] + l2[8:15] + l2[18:29]
                if _check_digit(composite) != int(l2[29]):
                    mrz.errors.append("composite check digit failed")
            mrz.checks_passed = ok and not mrz.errors
            return mrz
    return None


@dataclass
class DocumentParse:
    structured_text: str
    fields: dict[str, str]
    mrz: MrzData | None
    layout_zones: int


def parse_document(file_path: str, ocr_lines: list[str]) -> DocumentParse:
    """Group OCR lines into vertical zones (columns/regions) and decode MRZ.
    file_path kept for interface compatibility."""
    zones = 0
    if ocr_lines:
        zones = 1 + sum(1 for a, b in zip(ocr_lines, ocr_lines[1:]) if not b.strip())
    mrz = parse_mrz(ocr_lines)
    fields: dict[str, str] = {}
    if mrz:
        fields.update({
            "document_number": mrz.document_number,
            "surname": mrz.surname,
            "given_names": mrz.given_names,
            "birth_date": mrz.birth_date,
            "expiry_date": mrz.expiry_date,
            "nationality": mrz.nationality,
        })
    return DocumentParse(structured_text="\n".join(ocr_lines), fields=fields,
                         mrz=mrz, layout_zones=zones)
