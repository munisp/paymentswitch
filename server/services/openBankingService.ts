/**
 * Open Banking / Account Aggregation hub — PSD2-style consent-based account
 * data sharing. Positions the switch as the national open-banking hub ahead of
 * CBN's open-banking rollout.
 *
 * Consent is first-class and enforced (permify): a third-party provider (TPP)
 * can only read the specific accounts/scopes a customer explicitly granted,
 * for the consent's lifetime, and every read is audit-logged. No consent → no
 * data, fail-closed.
 */

import { createHash, randomBytes } from "crypto";

export type ConsentScope =
  | "accounts:read"
  | "balances:read"
  | "transactions:read"
  | "identity:read";

export interface Consent {
  consentId: string;
  customerId: string;
  tppId: string;                 // licensed third-party provider
  scopes: ConsentScope[];
  accountIds: string[];
  createdAt: Date;
  expiresAt: Date;
  revokedAt?: Date;
  status: "active" | "expired" | "revoked";
}

export interface AccountInfo {
  accountId: string;
  maskedNumber: string;          // first6…last4
  currency: string;
  type: string;
  bankCode: string;
}

export interface BalanceInfo {
  accountId: string;
  availableKobo: number;
  ledgerKobo: number;
  asOf: Date;
}

export interface TransactionLine {
  reference: string;
  amountKobo: number;
  direction: "credit" | "debit";
  narrationHash: string;         // hashed, not raw PII narration
  bookedAt: Date;
  counterpartyMasked: string;
}

/**
 * Consent store — durable Postgres-backed (table: consents). One row per
 * consent×account grant; consent lifecycle survives restarts. Consent is a
 * regulatory record — it must never live only in process memory.
 */
import { getPool } from "../db";

interface ConsentRow {
  id: string;          // consentId (one row per account)
  tpp_id: string;
  account_id: string;
  permissions: string[];
  status: string;
  expires_at: Date | null;
  created_at: Date;
  customer_id?: string | null;
  revoked_at?: Date | null;
}

export class ConsentStore {
  private ensured = false;

  private async ensure(): Promise<void> {
    if (this.ensured) return;
    const pool = await getPool();
    await pool.query(`ALTER TABLE consents ADD COLUMN IF NOT EXISTS customer_id TEXT`);
    await pool.query(`ALTER TABLE consents ADD COLUMN IF NOT EXISTS revoked_at TIMESTAMPTZ`);
    await pool.query(`CREATE INDEX IF NOT EXISTS consents_consent_idx ON consents (id)`);
    this.ensured = true;
  }

  async create(c: Omit<Consent, "consentId" | "createdAt" | "status">): Promise<Consent> {
    await this.ensure();
    const pool = await getPool();
    const consentId = randomBytes(16).toString("hex");
    const client = await pool.connect();
    try {
      await client.query("BEGIN");
      for (const accountId of c.accountIds) {
        await client.query(
          `INSERT INTO consents (id, tpp_id, account_id, permissions, status, expires_at, customer_id)
           VALUES ($1, $2, $3, $4, 'active', $5, $6)`,
          [consentId, c.tppId, accountId, JSON.stringify(c.scopes), c.expiresAt, c.customerId],
        );
      }
      await client.query("COMMIT");
    } catch (err) {
      await client.query("ROLLBACK").catch(() => {});
      throw err;
    } finally {
      client.release();
    }
    return { ...c, consentId, createdAt: new Date(), status: "active" };
  }

  async get(consentId: string): Promise<Consent | undefined> {
    await this.ensure();
    const pool = await getPool();
    const res = await pool.query(
      `SELECT id, tpp_id, account_id, permissions, status, expires_at, created_at, customer_id, revoked_at
         FROM consents WHERE id = $1`,
      [consentId],
    );
    if (res.rows.length === 0) return undefined;
    const rows = res.rows as ConsentRow[];
    const first = rows[0];
    return {
      consentId: first.id,
      customerId: first.customer_id ?? "",
      tppId: first.tpp_id,
      scopes: (typeof first.permissions === "string" ? JSON.parse(first.permissions) : first.permissions) as ConsentScope[],
      accountIds: rows.map(r => r.account_id),
      createdAt: first.created_at,
      expiresAt: first.expires_at ?? new Date(0),
      revokedAt: first.revoked_at ?? undefined,
      status: first.status as Consent["status"],
    };
  }

  async revoke(consentId: string): Promise<boolean> {
    await this.ensure();
    const pool = await getPool();
    const res = await pool.query(
      `UPDATE consents SET status = 'revoked', revoked_at = NOW() WHERE id = $1 AND status = 'active'`,
      [consentId],
    );
    return (res.rowCount ?? 0) > 0;
  }
}

/** Audit sink — every data access is logged with the consent that authorized it. */
export interface AuditSink {
  log(entry: {
    consentId: string;
    tppId: string;
    scope: ConsentScope;
    accountId: string;
    at: Date;
  }): void;
}

export class OpenBankingService {
  constructor(
    private store: ConsentStore,
    private audit: AuditSink,
    // data providers wired to the core ledger/account services
    private fetchAccounts: (customerId: string, accountIds: string[]) => Promise<AccountInfo[]>,
    private fetchBalance: (accountId: string) => Promise<BalanceInfo>,
    private fetchTransactions: (accountId: string, limit: number) => Promise<TransactionLine[]>,
  ) {}

  /** Validate consent for a scope + account, fail-closed. */
  private async authorize(consentId: string, scope: ConsentScope, accountId: string): Promise<Consent> {
    const c = await this.store.get(consentId);
    if (!c) throw new Error("consent not found");
    if (c.status === "revoked") throw new Error("consent revoked");
    if (new Date() > c.expiresAt) {
      throw new Error("consent expired");
    }
    if (!c.scopes.includes(scope)) throw new Error(`scope ${scope} not granted`);
    if (!c.accountIds.includes(accountId)) throw new Error("account not in consent");
    this.audit.log({ consentId, tppId: c.tppId, scope, accountId, at: new Date() });
    return c;
  }

  async getAccounts(consentId: string): Promise<AccountInfo[]> {
    const c = await this.store.get(consentId);
    if (!c) throw new Error("consent not found");
    if (!c.scopes.includes("accounts:read")) throw new Error("accounts:read not granted");
    const out: AccountInfo[] = [];
    for (const accId of c.accountIds) {
      await this.authorize(consentId, "accounts:read", accId);
    }
    return this.fetchAccounts(c.customerId, c.accountIds);
  }

  async getBalance(consentId: string, accountId: string): Promise<BalanceInfo> {
    await this.authorize(consentId, "balances:read", accountId);
    return this.fetchBalance(accountId);
  }

  async getTransactions(consentId: string, accountId: string, limit = 50): Promise<TransactionLine[]> {
    await this.authorize(consentId, "transactions:read", accountId);
    return this.fetchTransactions(accountId, Math.min(limit, 500));
  }

  /** hash a narration for privacy-preserving display */
  static hashNarration(narration: string): string {
    return createHash("sha256").update(narration).digest("hex").slice(0, 16);
  }
}
