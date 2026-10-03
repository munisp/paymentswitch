/**
 * Smile Identity adapter — wraps the existing kycService (BVN/NIN verification
 * for Nigeria) behind the provider-agnostic IdentityProvider contract so the
 * registry can route NG verifications to it with circuit-breaking and failover.
 * Smile is the vendor fallback when the self-hosted openkyc stack is down.
 */

import { createHash } from "crypto";
import { verifyBVNEnhanced, verifyNIN } from "../kycService";
import type {
  IdentityProvider,
  IdentityVerificationRequest,
  IdentityVerificationResult,
  NationalIdType,
} from "./identityProvider";

const SMILE_VERSION = "smile-identity-v1";

export class SmileIdentityProvider implements IdentityProvider {
  readonly id = "smile";
  readonly version = SMILE_VERSION;
  readonly countries = ["NG"];
  readonly idTypes: NationalIdType[] = ["BVN", "NIN", "PASSPORT", "DRIVERS_LICENSE"];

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
    if (!req.firstName || !req.lastName || !req.dateOfBirth || !req.phoneNumber) {
      return { ...base, failureReason: "smile requires firstName, lastName, dateOfBirth and phoneNumber" };
    }

    const common = {
      firstName: req.firstName,
      lastName: req.lastName,
      dateOfBirth: req.dateOfBirth,
      phoneNumber: req.phoneNumber,
      remittanceId: req.referenceId,
    };

    const result =
      req.idType === "BVN"
        ? await verifyBVNEnhanced({ ...common, bvn: req.idNumber })
        : await verifyNIN({ ...common, nin: req.idNumber });

    const verified = result.status === "approved";
    return {
      ...base,
      verified,
      confidenceScore: Math.round(result.confidenceScore ?? 0),
      verifiedAttributes: {
        firstName: result.verifiedData?.firstName ?? req.firstName,
        lastName: result.verifiedData?.lastName ?? req.lastName,
        dateOfBirth: result.verifiedData?.dateOfBirth ?? req.dateOfBirth,
        phoneNumber: result.verifiedData?.phoneNumber ?? req.phoneNumber,
        address: result.verifiedData?.address,
      },
      attributesHash: createHash("sha256")
        .update(JSON.stringify({ idType: req.idType, idNumber: req.idNumber, vid: result.verificationId }))
        .digest("hex"),
      failureReason: verified ? undefined : `smile status=${result.status} risk=${result.riskLevel}`,
    };
  }

  async healthCheck(): Promise<boolean> {
    return Boolean(process.env.SMILE_PARTNER_ID && process.env.SMILE_API_KEY);
  }
}
