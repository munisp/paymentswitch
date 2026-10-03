/**
 * Identity Provider Abstraction Layer
 *
 * Closes the roadmap gap identified in the audit: the platform had a single
 * hard-wired KYC vendor (Smile Identity) and no path to national digital-ID
 * schemes (MOSIP/eSignet) required by several adopting countries.
 *
 * Design:
 *  - One `IdentityProvider` interface; every national/vendor scheme is an adapter.
 *  - Adapters: `smile` (existing vendor, BVN/NIN/passport),
 *    `esignet` (MOSIP OIDC, for MOSIP-adopting countries),
 *    `manual` (document-review fallback, always available).
 *  - Provider registry routes by (country, idType) with an ordered
 *    preference chain and per-provider circuit breaking — the same
 *    discipline as the FX rate circuit breaker: a sick provider fails
 *    over, never stalls the KYC hot path.
 *  - Every verification decision records which provider + which adapter
 *    version produced it (regulator auditability).
 */

export type NationalIdType =
  | 'BVN'
  | 'NIN'
  | 'PASSPORT'
  | 'DRIVERS_LICENSE'
  | 'NATIONAL_ID'      // generic national ID (MOSIP UIN/VID, etc.)
  | 'MOSIP_UIN'
  | 'MOSIP_VID'
  // Nigeria full document set (CBN CDD Regs 2023)
  | 'NIN_SLIP'         // NIMC standard/premium slip
  | 'VNIN'             // NIMC virtual NIN (16-char token, 72h)
  | 'VOTER_CARD'       // INEC permanent voter's card (PVC)
  | 'BVN_SLIP'         // NIBSS BVN enrolment printout
  | 'BIRTH_CERTIFICATE'// NPC attestation (minors)
  | 'RESIDENCE_PERMIT';// CERPAC — foreign nationals resident in NG

export interface IdentityVerificationRequest {
  referenceId: string;          // business reference (remittanceId, onboarding id…)
  country: string;              // ISO-3166 alpha-2
  idType: NationalIdType;
  idNumber: string;
  firstName: string;
  lastName: string;
  dateOfBirth: string;          // YYYY-MM-DD
  phoneNumber?: string;
  /** OIDC authorization code + redirect URI (eSignet flow only) */
  oidcAuthorizationCode?: string;
  oidcRedirectUri?: string;
  /** PKCE verifier used when the authorization request was created */
  pkceCodeVerifier?: string;
  /** OIDC state/nonce sent when the authorization request was created
   *  (eSignet flow); validated against the callback/id_token when present. */
  oidcState?: string;
  oidcNonce?: string;
}

export interface IdentityVerificationResult {
  provider: string;             // adapter id, e.g. 'esignet'
  providerVersion: string;      // adapter version for audit
  verified: boolean;
  confidenceScore: number;      // 0..100
  verifiedAttributes?: {
    firstName?: string;
    lastName?: string;
    dateOfBirth?: string;
    phoneNumber?: string;
    address?: string;
    gender?: string;
    nationality?: string;
    photoBase64?: string;
  };
  /** Raw claims/attributes hash — store the hash, not the raw PII payload */
  attributesHash?: string;
  failureReason?: string;
  completedAt: Date;
  /** Provider-specific diagnostics (e.g. manual review queue depth). */
  metadata?: Record<string, unknown>;
}

export interface ProviderHealth {
  provider: string;
  state: 'closed' | 'open' | 'half_open';
  consecutiveFailures: number;
  totalFailures: number;
  totalSuccesses: number;
  lastSuccessAt?: Date;
}

/**
 * The contract every identity adapter implements. Adapters must be
 * timeout-bounded internally and must never throw for business-level
 * verification failures — those are `verified: false` results. Throws are
 * reserved for transport/config failures and trip the circuit breaker.
 */
export interface IdentityProvider {
  readonly id: string;
  readonly version: string;
  /** Countries this adapter can serve (ISO alpha-2), or '*' for global. */
  readonly countries: string[] | '*';
  /** ID types this adapter can verify. */
  readonly idTypes: NationalIdType[];
  verify(req: IdentityVerificationRequest): Promise<IdentityVerificationResult>;
  /** Cheap liveness/config probe used by health endpoints and half-open probes. */
  healthCheck(): Promise<boolean>;
}

// ─────────────────────────────────────────────────────────────
// Circuit breaker (same semantics as the FX provider breaker)
// ─────────────────────────────────────────────────────────────

export interface CircuitBreakerOptions {
  failureThreshold: number;   // consecutive failures before opening
  openDurationMs: number;     // time before a half-open probe is allowed
}

const DEFAULT_CB: CircuitBreakerOptions = { failureThreshold: 3, openDurationMs: 30_000 };

interface CircuitEntry {
  consecutiveFailures: number;
  totalFailures: number;
  totalSuccesses: number;
  state: 'closed' | 'open' | 'half_open';
  openedAt: number;
  lastSuccessAt?: Date;
}

export class ProviderRegistry {
  private providers = new Map<string, IdentityProvider>();
  private circuits = new Map<string, CircuitEntry>();
  /** preference chains keyed `${country}:${idType}` */
  private preferenceChains = new Map<string, string[]>();

  constructor(private cbOptions: CircuitBreakerOptions = DEFAULT_CB) {}

  register(provider: IdentityProvider, preference: Partial<Record<string, string[]>> = {}): void {
    this.providers.set(provider.id, provider);
    this.circuits.set(provider.id, {
      consecutiveFailures: 0, totalFailures: 0, totalSuccesses: 0,
      state: 'closed', openedAt: 0,
    });
    // default chains: provider serves its declared countries/idTypes
    const countries = provider.countries === '*' ? ['*'] : provider.countries;
    for (const country of countries) {
      for (const idType of provider.idTypes) {
        const key = `${country.toUpperCase()}:${idType}`;
        if (!this.preferenceChains.has(key)) this.preferenceChains.set(key, []);
        this.preferenceChains.get(key)!.push(provider.id);
      }
    }
    // explicit preference overrides (ordered chains)
    for (const [key, chain] of Object.entries(preference)) {
      if (chain && chain.length > 0) this.preferenceChains.set(key.toUpperCase(), chain);
    }
  }

  setPreferenceChain(country: string, idType: NationalIdType, providerIds: string[]): void {
    this.preferenceChains.set(`${country.toUpperCase()}:${idType}`, providerIds);
  }

  private isAvailable(providerId: string): boolean {
    const c = this.circuits.get(providerId);
    if (!c) return false;
    if (c.state === 'closed' || c.state === 'half_open') return true;
    if (Date.now() - c.openedAt >= this.cbOptions.openDurationMs) {
      c.state = 'half_open';
      return true;
    }
    return false;
  }

  private recordSuccess(providerId: string): void {
    const c = this.circuits.get(providerId)!;
    c.consecutiveFailures = 0;
    c.totalSuccesses++;
    c.state = 'closed';
    c.lastSuccessAt = new Date();
  }

  private recordFailure(providerId: string): void {
    const c = this.circuits.get(providerId)!;
    c.consecutiveFailures++;
    c.totalFailures++;
    if (c.consecutiveFailures >= this.cbOptions.failureThreshold && c.state !== 'open') {
      c.state = 'open';
      c.openedAt = Date.now();
    }
  }

  /**
   * Verify with automatic failover through the preference chain for
   * (country, idType). Throws only when every provider in the chain fails
   * at the transport level or all circuits are open.
   */
  async verify(req: IdentityVerificationRequest): Promise<IdentityVerificationResult> {
    const key = `${req.country.toUpperCase()}:${req.idType}`;
    const chain =
      this.preferenceChains.get(key) ??
      this.preferenceChains.get(`*:${req.idType}`) ??
      [];

    const errors: string[] = [];
    for (const providerId of chain) {
      if (!this.isAvailable(providerId)) {
        errors.push(`${providerId}: circuit open`);
        continue;
      }
      const provider = this.providers.get(providerId)!;
      try {
        const result = await provider.verify(req);
        this.recordSuccess(providerId);
        return result;
      } catch (err) {
        this.recordFailure(providerId);
        errors.push(`${providerId}: ${(err as Error).message}`);
      }
    }
    throw new Error(
      `identity verification unavailable for ${key}: all providers failed or circuit-open [${errors.join('; ')}]`
    );
  }

  health(): ProviderHealth[] {
    return Array.from(this.circuits.entries()).map(([provider, c]) => ({
      provider,
      state: c.state,
      consecutiveFailures: c.consecutiveFailures,
      totalFailures: c.totalFailures,
      totalSuccesses: c.totalSuccesses,
      lastSuccessAt: c.lastSuccessAt,
    }));
  }
}

/** Module-level registry — adapters self-register at import time. */
export const identityRegistry = new ProviderRegistry();
