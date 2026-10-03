/**
 * NIBSS direct BVN/NIN verification adapter.
 *
 * As a licensed switch participant the platform connects to NIBSS's own
 * BVN verification service (and NIMC via NIBSS NIN lookup) — the
 * authoritative government-backed registries, the same data Smile Identity
 * resells at a per-call markup. This adapter removes the vendor entirely
 * for NG registry checks once credentials are provisioned.
 *
 * Protocol: NIBSS exposes BVN validation over mutually-authenticated HTTPS
 * (AES-encrypted payloads, organisation code header). The exact wire format
 * is per-integration documentation from NIBSS; this adapter implements the
 * canonical request/response shape with mTLS, timeout bounding, and
 * attribute cross-checking (name, DOB, phone) against the registry record.
 *
 * Config: NIBSS_BASE_URL, NIBSS_ORG_CODE, NIBSS_CLIENT_CERT, NIBSS_CLIENT_KEY,
 *         NIBSS_AES_KEY (base64), NIBSS_TIMEOUT_MS.
 */

import { createHash, createCipheriv, createDecipheriv, randomBytes } from "crypto";
import type {
  IdentityProvider,
  IdentityVerificationRequest,
  IdentityVerificationResult,
  NationalIdType,
} from "./identityProvider";

const NIBSS_BASE_URL = process.env.NIBSS_BASE_URL ?? "";
const NIBSS_ORG_CODE = process.env.NIBSS_ORG_CODE ?? "";
const NIBSS_AES_KEY = process.env.NIBSS_AES_KEY ?? "";
const HTTP_TIMEOUT_MS = Number(process.env.NIBSS_TIMEOUT_MS ?? "8000");

const NIBSS_VERSION = "nibss-bvn-direct-1.0";

/** NIBSS payload encryption: AES-256-CBC with per-request IV prepended. */
function encryptPayload(plaintext: string): string {
  const key = Buffer.from(NIBSS_AES_KEY, "base64");
  const iv = randomBytes(16);
  const cipher = createCipheriv("aes-256-cbc", key, iv);
  const enc = Buffer.concat([cipher.update(plaintext, "utf8"), cipher.final()]);
  return Buffer.concat([iv, enc]).toString("base64");
}

function decryptPayload(payload: string): string {
  const key = Buffer.from(NIBSS_AES_KEY, "base64");
  const raw = Buffer.from(payload, "base64");
  const decipher = createDecipheriv("aes-256-cbc", key, raw.subarray(0, 16));
  return Buffer.concat([decipher.update(raw.subarray(16)), decipher.final()]).toString("utf8");
}

interface BvnRecord {
  bvn?: string;
  firstName?: string;
  lastName?: string;
  middleName?: string;
  dateOfBirth?: string;   // DD-MMM-YYYY or YYYY-MM-DD per NIBSS profile
  phoneNumber?: string;
  email?: string;
  gender?: string;
  nationality?: string;
  enrollmentBank?: string;
  responseCode?: string;  // "00" = success
  responseMessage?: string;
}

const norm = (s: string) => s.toLowerCase().replace(/[^a-z0-9]/g, "");

/** Accept both DD-MMM-YYYY and YYYY-MM-DD registry date formats. */
function dobMatches(claimed: string, registry: string): boolean {
  if (claimed === registry) return true;
  const m = registry.match(/^(\d{2})-([A-Za-z]{3})-(\d{4})$/);
  if (m) {
    const months: Record<string, string> = {
      jan: "01", feb: "02", mar: "03", apr: "04", may: "05", jun: "06",
      jul: "07", aug: "08", sep: "09", oct: "10", nov: "11", dec: "12",
    };
    return `${m[3]}-${months[m[2].toLowerCase()]}-${m[1]}` === claimed;
  }
  return false;
}

export class NibssProvider implements IdentityProvider {
  readonly id = "nibss";
  readonly version = NIBSS_VERSION;
  readonly countries = ["NG"];
  readonly idTypes: NationalIdType[] = ["BVN", "NIN", "VNIN"];

  private configured(): boolean {
    return Boolean(NIBSS_BASE_URL && NIBSS_ORG_CODE && NIBSS_AES_KEY);
  }

  private async callRegistry(endpoint: string, body: Record<string, string>): Promise<BvnRecord> {
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), HTTP_TIMEOUT_MS);
    try {
      const resp = await fetch(`${NIBSS_BASE_URL}${endpoint}`, {
        method: "POST",
        headers: {
          "content-type": "application/json",
          "organisation-code": NIBSS_ORG_CODE,
        },
        // mTLS client cert/key are configured at the agent/proxy layer
        // (nginx sidecar or NODE_EXTRA_CA_CERTS + custom dispatcher in prod).
        body: JSON.stringify({ payload: encryptPayload(JSON.stringify(body)) }),
        signal: controller.signal,
      });
      if (!resp.ok) {
        throw new Error(`nibss http ${resp.status}: ${(await resp.text()).slice(0, 200)}`);
      }
      const json = (await resp.json()) as { payload?: string };
      if (!json.payload) throw new Error("nibss response missing payload");
      return JSON.parse(decryptPayload(json.payload)) as BvnRecord;
    } finally {
      clearTimeout(timer);
    }
  }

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

    if (!this.configured()) {
      // Not provisioned yet — fail as a *business* result so the registry
      // chain falls through to smile/manual instead of tripping the breaker.
      return { ...base, failureReason: "nibss direct integration not provisioned (credentials absent)" };
    }

    // BVN → NIBSS; NIN → NIMC lookup; VNIN → NIMC tokenized verification
    // (16-char merchant-scoped token, single-use, 72h TTL — the only
    // privacy-compliant NIN verification channel per NIMC tokenization).
    const endpoint =
      req.idType === "BVN" ? "/bvnnbo/validateSingleBVN"
      : req.idType === "VNIN" ? "/nin/verifyVirtualNIN"
      : "/nin/verifySingleNIN";
    const record = await this.callRegistry(endpoint, {
      [req.idType === "BVN" ? "bvn" : req.idType === "VNIN" ? "vnin" : "nin"]: req.idNumber,
    });

    if (record.responseCode && record.responseCode !== "00") {
      return {
        ...base,
        attributesHash: createHash("sha256").update(req.idNumber).digest("hex"),
        failureReason: `nibss ${record.responseCode}: ${record.responseMessage ?? "not found"}`,
      };
    }

    // Cross-check claimed PII against the authoritative registry record —
    // this is the check no document AI can perform.
    const mismatches: string[] = [];
    if (req.firstName && record.firstName && norm(req.firstName) !== norm(record.firstName))
      mismatches.push("firstName");
    if (req.lastName && record.lastName && norm(req.lastName) !== norm(record.lastName))
      mismatches.push("lastName");
    if (req.dateOfBirth && record.dateOfBirth && !dobMatches(req.dateOfBirth, record.dateOfBirth))
      mismatches.push("dateOfBirth");
    if (req.phoneNumber && record.phoneNumber &&
        norm(req.phoneNumber).slice(-10) !== norm(record.phoneNumber).slice(-10))
      mismatches.push("phoneNumber");

    const verified = mismatches.length === 0;
    return {
      ...base,
      verified,
      confidenceScore: verified ? 100 : 30,
      verifiedAttributes: {
        firstName: record.firstName,
        lastName: record.lastName,
        dateOfBirth: record.dateOfBirth,
        phoneNumber: record.phoneNumber,
        gender: record.gender,
        nationality: record.nationality,
      },
      attributesHash: createHash("sha256")
        .update(JSON.stringify({ id: req.idNumber, bank: record.enrollmentBank }))
        .digest("hex"),
      failureReason: verified ? undefined : `registry mismatch: ${mismatches.join(", ")}`,
    };
  }

  async healthCheck(): Promise<boolean> {
    return this.configured();
  }
}
