/**
 * OpenKYC provider — adapter for the self-hosted open-source KYC stack
 * (PaddleOCR + Docling + VLM forensics + InsightFace + MiniFASNet/FaceMesh
 * liveness). Zero per-call vendor fees, PII never leaves the platform's
 * infrastructure. Preferred over Smile Identity wherever deployed; Smile
 * remains in the chain as fallback.
 *
 * Config: OPENKYC_URL (default http://openkyc:8095)
 */

import { createHash } from "crypto";
import type {
  IdentityProvider,
  IdentityVerificationRequest,
  IdentityVerificationResult,
  NationalIdType,
} from "./identityProvider";

const OPENKYC_URL = process.env.OPENKYC_URL ?? "http://openkyc:8095";
const HTTP_TIMEOUT_MS = Number(process.env.OPENKYC_TIMEOUT_MS ?? "15000");

const OPENKYC_VERSION = "openkyc-1.0-paddleocr-docling-vlm";

export class OpenKycProvider implements IdentityProvider {
  readonly id = "openkyc";
  readonly version = OPENKYC_VERSION;
  readonly countries: string[] | '*' = '*';
  readonly idTypes: NationalIdType[] = [
    "PASSPORT", "DRIVERS_LICENSE", "NATIONAL_ID", "BVN", "NIN",
    "NIN_SLIP", "VOTER_CARD", "BVN_SLIP", "BIRTH_CERTIFICATE", "RESIDENCE_PERMIT",
  ];

  private async post(path: string, form: FormData): Promise<any> {
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), HTTP_TIMEOUT_MS);
    try {
      const resp = await fetch(`${OPENKYC_URL}${path}`, {
        method: "POST",
        body: form,
        signal: controller.signal,
      });
      if (!resp.ok) throw new Error(`openkyc http ${resp.status}: ${(await resp.text()).slice(0, 200)}`);
      return await resp.json();
    } finally {
      clearTimeout(timer);
    }
  }

  /**
   * Document-based verification. Requires the caller to pass the document
   * image via req.documentImage (bytes/base64 wiring done at the API layer).
   */
  async verify(req: IdentityVerificationRequest): Promise<IdentityVerificationResult> {
    const base: IdentityVerificationResult = {
      provider: this.id,
      providerVersion: this.version,
      verified: false,
      confidenceScore: 0,
      verifiedAttributes: {},
      attributesHash: "",
      completedAt: new Date(),
    };

    const documentImage = (req as any).documentImage as string | undefined;
    if (!documentImage) {
      return { ...base, failureReason: "openkyc requires a document image (documentImage field)" };
    }

    const form = new FormData();
    const bytes = Buffer.from(documentImage, "base64");
    form.append("document", new Blob([bytes]), "document.jpg");
    form.append("claims", JSON.stringify({
      firstName: req.firstName,
      lastName: req.lastName,
      dateOfBirth: req.dateOfBirth,
      idNumber: req.idNumber,
    }));
    form.append("country", req.country);
    form.append("doc_type", req.idType);

    const doc = await this.post("/v1/document/verify", form);
    const f = doc.extractedFields ?? {};
    const verified = Boolean(doc.verified);

    return {
      ...base,
      verified,
      confidenceScore: Math.round((doc.confidence ?? 0) * 100),
      verifiedAttributes: {
        firstName: f.given_names ?? req.firstName,
        lastName: f.surname ?? req.lastName,
        dateOfBirth: req.dateOfBirth,
        nationality: f.nationality,
      },
      attributesHash: createHash("sha256")
        .update(JSON.stringify({ idType: req.idType, idNumber: req.idNumber, doc: f.document_number }))
        .digest("hex"),
      failureReason: verified
        ? undefined
        : doc.reason ??
          `score=${doc.confidence} mismatches=${(doc.fieldMatch?.mismatches ?? []).join(",")} mrz=${doc.mrz?.checks_passed}`,
    };
  }

  async healthCheck(): Promise<boolean> {
    try {
      const controller = new AbortController();
      const timer = setTimeout(() => controller.abort(), 3000);
      const resp = await fetch(`${OPENKYC_URL}/health`, { signal: controller.signal });
      clearTimeout(timer);
      return resp.ok;
    } catch {
      return false;
    }
  }
}
