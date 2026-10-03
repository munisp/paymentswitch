/**
 * Pre-authorization transaction-limit enforcement.
 *
 * Closes audit finding: "limits are defined but the hard pre-auth
 * enforcement point is not evidenced". This service is called by payment
 * initiation routers BEFORE funds are reserved. It enforces:
 *
 *   1. per_transaction — single-amount ceiling
 *   2. daily / weekly / monthly — cumulative usage ceilings
 *
 * Usage is derived from actual posted transactions (status success/
 * processing) in the rolling window — not a separately-maintained counter,
 * so limits can never drift from reality. The per-tx check and window
 * usage read happen in one DB transaction with the user's limit rows
 * locked (FOR UPDATE) so concurrent initiations serialise.
 *
 * Fail-closed: any DB error rejects the transaction. A payments switch
 * must never fail open on a control whose purpose is loss limitation.
 */

import { and, eq, gte, sql } from "drizzle-orm";
import { TRPCError } from "@trpc/server";
import { transactionLimits, transactions } from "../../drizzle/schema";
import { requireDb } from "../db";

export interface LimitCheckRequest {
  userId: number;
  /** Amount in the platform's smallest unit or decimal string — matched
   *  to the transaction_limits.maxAmount representation (decimal string). */
  amountDecimal: string;
  currency: string;
}

export interface LimitCheckResult {
  allowed: boolean;
  violatedLimit?: string;
  maxAmount?: string;
  currentUsage?: string;
}

const WINDOW_INTERVAL: Record<string, string> = {
  daily: "1 day",
  weekly: "7 days",
  monthly: "30 days",
};

export async function enforceTransactionLimits(
  req: LimitCheckRequest
): Promise<LimitCheckResult> {
  if (!req.userId || !req.amountDecimal) {
    throw new TRPCError({
      code: "BAD_REQUEST",
      message: "userId and amount are required for limit enforcement",
    });
  }
  const db = await requireDb();

  return db.transaction(async (tx: any) => {
    // Lock this user's limit rows for consistent read during initiation.
    const limits = await tx
      .select()
      .from(transactionLimits)
      .where(
        and(
          eq(transactionLimits.userId, req.userId),
          eq(transactionLimits.currency, req.currency)
        )
      )
      .for("update");

    if (limits.length === 0) {
      // No limits configured: apply the platform standard tier defaults
      // rather than allowing unbounded initiation (fail-safe default).
      const STANDARD_PER_TX = "500000.00";
      if (Number(req.amountDecimal) > Number(STANDARD_PER_TX)) {
        throw limitViolation("per_transaction", STANDARD_PER_TX, "0");
      }
      return { allowed: true };
    }

    // 1. Per-transaction ceiling (cheapest check first)
    const limitRows = limits as { limitType: string; maxAmount: string }[];
    const perTx = limitRows.find((l) => l.limitType === "per_transaction");
    if (perTx && Number(req.amountDecimal) > Number(perTx.maxAmount)) {
      throw limitViolation("per_transaction", perTx.maxAmount, req.amountDecimal);
    }

    // 2. Rolling-window cumulative ceilings
    for (const windowType of ["daily", "weekly", "monthly"] as const) {
      const limit = limitRows.find((l) => l.limitType === windowType);
      if (!limit) continue;

      const interval = WINDOW_INTERVAL[windowType];
      const rows = await tx.execute(sql`
        SELECT COALESCE(SUM(amount), 0)::text AS used
        FROM ${transactions}
        WHERE ${transactions.merchantId} IN (
          SELECT id FROM merchants WHERE user_id = ${req.userId}
        )
          AND ${transactions.currency} = ${req.currency}
          AND ${transactions.status} IN ('success', 'processing', 'pending')
          AND ${transactions.createdAt} >= NOW() - INTERVAL '${sql.raw(interval)}'
      `);
      const used = (rows.rows?.[0] as { used?: string } | undefined)?.used ?? "0";

      if (Number(used) + Number(req.amountDecimal) > Number(limit.maxAmount)) {
        throw limitViolation(windowType, limit.maxAmount, used);
      }
    }

    return { allowed: true };
  });
}

function limitViolation(
  limitType: string,
  maxAmount: string,
  currentUsage: string
): TRPCError {
  return new TRPCError({
    code: "FORBIDDEN",
    message:
      `Transaction exceeds ${limitType} limit of ${maxAmount} ` +
      `(current usage: ${currentUsage}). Request a limit increase if needed.`,
    cause: { code: "LIMIT_EXCEEDED", limitType, maxAmount, currentUsage },
  });
}
