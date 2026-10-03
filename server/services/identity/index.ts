/**
 * Identity layer — adapter registration and preference chains.
 *
 * Routing policy:
 *  - Nigeria (NG), BVN/NIN: openkyc (self-hosted, document+biometric) first,
 *    Smile Identity as vendor fallback, manual review last.
 *  - MOSIP-adopting countries (*): eSignet OIDC for MOSIP_UIN/MOSIP_VID/
 *    NATIONAL_ID, manual fallback.
 *  - PASSPORT/DRIVERS_LICENSE anywhere: openkyc → manual.
 *
 * The registry circuit-breaks each provider independently — a sick vendor
 * never stalls onboarding, it just fails over down the chain.
 */

import { identityRegistry } from "./identityProvider";
import { OpenKycProvider } from "./openkycProvider";
import { NibssProvider } from "./nibssProvider";
import { SmileIdentityProvider } from "./smileProvider";
import { ESignetProvider } from "./esignetProvider";
import { ManualReviewProvider } from "./manualProvider";

identityRegistry.register(new OpenKycProvider());
identityRegistry.register(new NibssProvider());
identityRegistry.register(new SmileIdentityProvider());
identityRegistry.register(new ESignetProvider());
identityRegistry.register(new ManualReviewProvider());

// Explicit preference overrides.
// BVN/NIN: authoritative registry first (nibss direct), vendor fallback
// (smile), manual last. openkyc handles the document+biometric leg, which
// complements (not replaces) the registry check.
identityRegistry.setPreferenceChain("NG", "BVN", ["nibss", "smile", "manual"]);
identityRegistry.setPreferenceChain("NG", "NIN", ["nibss", "smile", "manual"]);
identityRegistry.setPreferenceChain("NG", "PASSPORT", ["openkyc", "manual"]);
identityRegistry.setPreferenceChain("NG", "DRIVERS_LICENSE", ["openkyc", "manual"]);
// Full Nigeria document set (CBN CDD Regs 2023)
identityRegistry.setPreferenceChain("NG", "NIN_SLIP", ["openkyc", "manual"]);
identityRegistry.setPreferenceChain("NG", "VNIN", ["nibss", "manual"]); // token verified via NIMC channel
identityRegistry.setPreferenceChain("NG", "VOTER_CARD", ["openkyc", "manual"]);
identityRegistry.setPreferenceChain("NG", "BVN_SLIP", ["nibss", "openkyc", "manual"]);
identityRegistry.setPreferenceChain("NG", "BIRTH_CERTIFICATE", ["openkyc", "manual"]);
identityRegistry.setPreferenceChain("NG", "RESIDENCE_PERMIT", ["openkyc", "manual"]);
identityRegistry.setPreferenceChain("*", "MOSIP_UIN", ["esignet", "manual"]);
identityRegistry.setPreferenceChain("*", "MOSIP_VID", ["esignet", "manual"]);
identityRegistry.setPreferenceChain("*", "NATIONAL_ID", ["esignet", "openkyc", "manual"]);
identityRegistry.setPreferenceChain("*", "PASSPORT", ["openkyc", "manual"]);
identityRegistry.setPreferenceChain("*", "DRIVERS_LICENSE", ["openkyc", "manual"]);

export { identityRegistry };
export * from "./identityProvider";
export { OpenKycProvider } from "./openkycProvider";
export { NibssProvider } from "./nibssProvider";
export { SmileIdentityProvider } from "./smileProvider";
export { ESignetProvider } from "./esignetProvider";
export { ManualReviewProvider } from "./manualProvider";
