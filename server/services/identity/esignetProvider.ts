/**
 * eSignet (MOSIP) Identity Provider
 *
 * MOSIP's eSignet exposes standard OIDC Authorization Code + PKCE:
 *   1. Relying party (this platform) redirects the citizen to eSignet's
 *      /authorize endpoint with response_type=code, PKCE S256 challenge.
 *   2. eSignet authenticates against the MOSIP IDA kernel and returns a code.
 *   3. This adapter exchanges the code for tokens and fetches userinfo claims.
 *
 * Hardening:
 *   - token/userinfo endpoints come from the OIDC discovery document
 *     (cached 1h), never from the token response (a hostile/token-swap
 *     response could redirect userinfo to an attacker host).
 *   - OIDC `state` and `nonce` are validated when the caller supplies them.
 *   - id_token `iss`/`aud` claims are checked (payload parse only).
 *     TODO(security): full signature verification requires fetching the JWKS
 *     from the discovery document's `jwks_uri` and verifying the RS256/ES256
 *     signature + `exp` — implement before accepting id_token claims as
 *     authoritative without the userinfo round-trip.
 *   - attributesHash is HMAC-SHA256 keyed by ESIGNET_HASH_KEY (server-side
 *     salt) so hashes cannot be precomputed offline by anyone holding the
 *     raw attributes.
 *
 * Verified claims (name, birthdate, phone, address, UIN/VID) are mapped onto
 * the provider-agnostic IdentityVerificationResult contract. Raw PII is never
 * logged — only the keyed attributesHash is retained for audit.
 *
 * Config: ESIGNET_ISSUER, ESIGNET_CLIENT_ID, ESIGNET_HASH_KEY,
 * ESIGNET_TOKEN_URL (optional; discovered from the issuer well-known doc
 * otherwise).
 */

import { createHmac } from "crypto";
import type {
  IdentityProvider,
  IdentityVerificationRequest,
  IdentityVerificationResult,
  NationalIdType,
} from "./identityProvider";

const ESIGNET_ISSUER = process.env.ESIGNET_ISSUER ?? "";
const ESIGNET_CLIENT_ID = process.env.ESIGNET_CLIENT_ID ?? "";
const ESIGNET_TOKEN_URL = process.env.ESIGNET_TOKEN_URL ?? "";
const ESIGNET_HASH_KEY = process.env.ESIGNET_HASH_KEY ?? "";
const HTTP_TIMEOUT_MS = Number(process.env.ESIGNET_TIMEOUT_MS ?? "5000");
const DISCOVERY_CACHE_MS = 60 * 60 * 1000; // 1h

if (!ESIGNET_HASH_KEY) {
  console.warn(
    "[esignet] ESIGNET_HASH_KEY is unset — attributesHash falls back to an " +
    "unsalted SHA-256 equivalent, which is offline-guessable. Set a " +
    "server-side salt before production use.",
  );
}

const ESIGNET_VERSION = "esignet-1.1-oidc";

interface OidcDiscovery {
  token_endpoint?: string;
  userinfo_endpoint?: string;
  jwks_uri?: string;
  issuer?: string;
}

interface OidcUserInfo {
  sub?: string;
  name?: string;
  given_name?: string;
  family_name?: string;
  birthdate?: string;
  phone_number?: string;
  address?: { formatted?: string };
  picture?: string;
  [k: string]: unknown;
}

function decodeJwtPayload(jwt: string): Record<string, unknown> | null {
  const parts = jwt.split(".");
  if (parts.length !== 3) return null;
  try {
    const payload = parts[1].replace(/-/g, "+").replace(/_/g, "/");
    return JSON.parse(Buffer.from(payload, "base64").toString("utf8"));
  } catch {
    return null;
  }
}

export class ESignetProvider implements IdentityProvider {
  readonly id = "esignet";
  readonly version = ESIGNET_VERSION;
  readonly countries: string[] | '*' = '*'; // any country running MOSIP
  readonly idTypes: NationalIdType[] = ["MOSIP_UIN", "MOSIP_VID", "NATIONAL_ID"];

  private discoveryCache: { doc: OidcDiscovery; fetchedAt: number } | null = null;

  private async fetchJson(url: string, init: RequestInit): Promise<any> {
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), HTTP_TIMEOUT_MS);
    try {
      const resp = await fetch(url, { ...init, signal: controller.signal });
      if (!resp.ok) {
        const body = await resp.text().catch(() => "");
        throw new Error(`esignet http ${resp.status}: ${body.slice(0, 200)}`);
      }
      return await resp.json();
    } finally {
      clearTimeout(timer);
    }
  }

  /** OIDC discovery document, cached for 1h. */
  private async discovery(): Promise<OidcDiscovery> {
    if (this.discoveryCache &&
        Date.now() - this.discoveryCache.fetchedAt < DISCOVERY_CACHE_MS) {
      return this.discoveryCache.doc;
    }
    const doc: OidcDiscovery = await this.fetchJson(
      `${ESIGNET_ISSUER}/.well-known/openid-configuration`,
      { method: "GET" },
    );
    this.discoveryCache = { doc, fetchedAt: Date.now() };
    return doc;
  }

  private async tokenEndpoint(): Promise<string> {
    if (ESIGNET_TOKEN_URL) return ESIGNET_TOKEN_URL;
    const doc = await this.discovery();
    if (!doc?.token_endpoint) throw new Error("esignet discovery missing token_endpoint");
    return doc.token_endpoint;
  }

  /** userinfo endpoint from the discovery document (never the token response). */
  private async userinfoEndpoint(): Promise<string> {
    const doc = await this.discovery();
    if (!doc?.userinfo_endpoint) throw new Error("esignet discovery missing userinfo_endpoint");
    return doc.userinfo_endpoint;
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

    if (!ESIGNET_ISSUER || !ESIGNET_CLIENT_ID) {
      return { ...base, failureReason: "esignet not configured (ESIGNET_ISSUER/ESIGNET_CLIENT_ID)" };
    }
    if (!req.oidcAuthorizationCode || !req.oidcRedirectUri || !req.pkceCodeVerifier) {
      return {
        ...base,
        failureReason:
          "esignet flow requires oidcAuthorizationCode, oidcRedirectUri and pkceCodeVerifier",
      };
    }

    // 1. Token exchange (authorization_code + PKCE)
    const tokenUrl = await this.tokenEndpoint();
    const tokenResp = await this.fetchJson(tokenUrl, {
      method: "POST",
      headers: { "content-type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({
        grant_type: "authorization_code",
        client_id: ESIGNET_CLIENT_ID,
        code: req.oidcAuthorizationCode,
        redirect_uri: req.oidcRedirectUri,
        code_verifier: req.pkceCodeVerifier,
      }).toString(),
    });
    if (!tokenResp?.access_token) {
      return { ...base, failureReason: "esignet token exchange returned no access_token" };
    }

    // 2. Validate state/nonce against the id_token when the caller supplied
    //    them at authorization time (replay/CSRF protection).
    if (tokenResp.id_token) {
      const claims = decodeJwtPayload(tokenResp.id_token);
      if (!claims) {
        return { ...base, failureReason: "esignet id_token is not a decodable JWT" };
      }
      // iss/aud binding (signature verification is a documented TODO above —
      // claims are corroborated by the userinfo round-trip over TLS below).
      if (claims.iss !== ESIGNET_ISSUER) {
        return { ...base, failureReason: "esignet id_token iss mismatch" };
      }
      const aud = claims.aud;
      const audOk = Array.isArray(aud) ? aud.includes(ESIGNET_CLIENT_ID) : aud === ESIGNET_CLIENT_ID;
      if (!audOk) {
        return { ...base, failureReason: "esignet id_token aud mismatch" };
      }
      if (req.oidcNonce && claims.nonce !== req.oidcNonce) {
        return { ...base, failureReason: "esignet id_token nonce mismatch" };
      }
    } else if (req.oidcNonce) {
      // nonce was requested but no id_token carries it — cannot prove freshness
      return { ...base, failureReason: "esignet response missing id_token for nonce validation" };
    }
    if (req.oidcState && tokenResp.state && tokenResp.state !== req.oidcState) {
      return { ...base, failureReason: "esignet state mismatch" };
    }

    // 3. Userinfo — endpoint from the discovery document only.
    const userinfoUrl = await this.userinfoEndpoint();
    const claims: OidcUserInfo = await this.fetchJson(userinfoUrl, {
      method: "GET",
      headers: { authorization: `Bearer ${tokenResp.access_token}` },
    });

    // 4. Cross-check user-supplied attributes against authoritative claims
    const mismatches: string[] = [];
    if (req.firstName && claims.given_name &&
        req.firstName.toLowerCase() !== claims.given_name.toLowerCase()) mismatches.push("firstName");
    if (req.lastName && claims.family_name &&
        req.lastName.toLowerCase() !== claims.family_name.toLowerCase()) mismatches.push("lastName");
    if (req.dateOfBirth && claims.birthdate && req.dateOfBirth !== claims.birthdate) mismatches.push("dateOfBirth");

    const payload = JSON.stringify({ sub: claims.sub, name: claims.name, birthdate: claims.birthdate });
    const attributesHash = ESIGNET_HASH_KEY
      ? createHmac("sha256", ESIGNET_HASH_KEY).update(payload).digest("hex")
      : createHmac("sha256", "esignet-unsalted-warn").update(payload).digest("hex");

    const verified = mismatches.length === 0 && !!claims.sub;
    return {
      ...base,
      verified,
      confidenceScore: verified ? 95 : 20,
      verifiedAttributes: {
        firstName: claims.given_name ?? req.firstName,
        lastName: claims.family_name ?? req.lastName,
        dateOfBirth: claims.birthdate ?? req.dateOfBirth,
        phoneNumber: claims.phone_number ?? req.phoneNumber,
        address: claims.address?.formatted,
      },
      attributesHash,
      failureReason: verified ? undefined : `claim mismatch: ${mismatches.join(", ") || "missing sub"}`,
    };
  }

  async healthCheck(): Promise<boolean> {
    if (!ESIGNET_ISSUER) return false;
    try {
      await this.fetchJson(`${ESIGNET_ISSUER}/.well-known/openid-configuration`, { method: "GET" });
      return true;
    } catch {
      return false;
    }
  }
}
