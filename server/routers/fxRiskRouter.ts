import { z } from 'zod';
import { router, protectedProcedure } from '../_core/trpc';
import { TRPCError } from '@trpc/server';
import { createChildLogger } from '../lib/logger';
import { getFXRiskManagementService } from '../services/fxRiskManagement';
import { getPool } from '../db';

const log = createChildLogger('fxRisk');

const adminProcedure = protectedProcedure.use(({ ctx, next }) => {
  if (ctx.user.role !== 'admin') {
    throw new TRPCError({ code: 'FORBIDDEN', message: 'Admin access required' });
  }
  return next({ ctx });
});

// Market rates simulation
const currentRates: Record<string, number> = {
  'NGN/USD': 1580.50,
  'NGN/GBP': 1995.25,
  'NGN/EUR': 1720.80,
  'USD/GBP': 0.79,
  'USD/EUR': 0.92,
};

// R12: Postgres-backed rate locks. A rate lock is a priced commitment to a
// customer — losing it on restart means reneging on a quoted rate, so it must
// never live in process memory.
export interface RateLock {
  id: string;
  customerId: string;
  sourceCurrency: string;
  targetCurrency: string;
  lockedRate: number;
  amount: number;
  status: 'active' | 'used' | 'expired' | 'cancelled';
  expiresAt: string;
  createdAt: string;
}

let rateLockTableReady: Promise<void> | null = null;
function ensureRateLockTable(): Promise<void> {
  if (!rateLockTableReady) {
    rateLockTableReady = (async () => {
      const pool = await getPool();
      await pool.query(`
        CREATE TABLE IF NOT EXISTS fx_rate_locks (
          id TEXT PRIMARY KEY,
          customer_id TEXT NOT NULL,
          source_currency TEXT NOT NULL,
          target_currency TEXT NOT NULL,
          locked_rate DOUBLE PRECISION NOT NULL,
          amount DOUBLE PRECISION NOT NULL,
          status TEXT NOT NULL DEFAULT 'active',
          expires_at TIMESTAMPTZ NOT NULL,
          created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        );
        CREATE INDEX IF NOT EXISTS idx_fx_rate_locks_customer ON fx_rate_locks(customer_id, status);
      `);
    })();
    rateLockTableReady.catch(() => { rateLockTableReady = null; });
  }
  return rateLockTableReady;
}

async function insertRateLock(lock: RateLock): Promise<void> {
  await ensureRateLockTable();
  const pool = await getPool();
  await pool.query(
    `INSERT INTO fx_rate_locks (id, customer_id, source_currency, target_currency, locked_rate, amount, status, expires_at, created_at)
     VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
    [lock.id, lock.customerId, lock.sourceCurrency, lock.targetCurrency, lock.lockedRate, lock.amount, lock.status, lock.expiresAt, lock.createdAt],
  );
}

async function getLocksForCustomer(customerId: string, activeOnly = true): Promise<RateLock[]> {
  await ensureRateLockTable();
  const pool = await getPool();
  // Lazily expire matured locks so state is correct even after downtime.
  await pool.query(
    `UPDATE fx_rate_locks SET status='expired' WHERE status='active' AND expires_at < NOW()`,
  );
  const res = await pool.query(
    `SELECT id, customer_id, source_currency, target_currency, locked_rate, amount, status, expires_at, created_at
     FROM fx_rate_locks WHERE customer_id=$1 ${activeOnly ? "AND status='active'" : ''} ORDER BY created_at DESC`,
    [customerId],
  );
  return res.rows.map(rowToLock);
}

async function setLockStatus(id: string, customerId: string, status: RateLock['status']): Promise<RateLock | null> {
  await ensureRateLockTable();
  const pool = await getPool();
  const res = await pool.query(
    `UPDATE fx_rate_locks SET status=$3
     WHERE id=$1 AND customer_id=$2 AND status='active'
     RETURNING id, customer_id, source_currency, target_currency, locked_rate, amount, status, expires_at, created_at`,
    [id, customerId, status],
  );
  return res.rows[0] ? rowToLock(res.rows[0]) : null;
}

async function countLocks(where: string, params: unknown[] = []): Promise<number> {
  await ensureRateLockTable();
  const pool = await getPool();
  const res = await pool.query(`SELECT COUNT(*)::int AS c FROM fx_rate_locks ${where}`, params);
  return res.rows[0]?.c ?? 0;
}

function rowToLock(r: any): RateLock {
  return {
    id: r.id,
    customerId: r.customer_id,
    sourceCurrency: r.source_currency,
    targetCurrency: r.target_currency,
    lockedRate: Number(r.locked_rate),
    amount: Number(r.amount),
    status: r.status,
    expiresAt: new Date(r.expires_at).toISOString(),
    createdAt: new Date(r.created_at).toISOString(),
  };
}

export const fxRiskRouter = router({
  lockRate: protectedProcedure
    .input(z.object({
      sourceCurrency: z.string(),
      targetCurrency: z.string(),
      amount: z.number().positive(),
      durationMinutes: z.number().min(5).max(1440).optional().default(30),
    }))
    .mutation(async ({ ctx, input }) => {
      const pair = `${input.sourceCurrency}/${input.targetCurrency}`;
      const rate = currentRates[pair] || (1 / (currentRates[`${input.targetCurrency}/${input.sourceCurrency}`] || 1));

      // Apply spread based on amount
      const spread = input.amount > 10000000 ? 0.001 : input.amount > 1000000 ? 0.003 : 0.005;
      const lockedRate = rate * (1 + spread);

      const lock: RateLock = {
        id: `RL-${Date.now().toString(36).toUpperCase()}-${Math.random().toString(36).slice(2, 8).toUpperCase()}`,
        customerId: String(ctx.user.id),
        sourceCurrency: input.sourceCurrency,
        targetCurrency: input.targetCurrency,
        lockedRate,
        amount: input.amount,
        status: 'active',
        expiresAt: new Date(Date.now() + input.durationMinutes * 60000).toISOString(),
        createdAt: new Date().toISOString(),
      };
      try {
        await insertRateLock(lock);
      } catch (err) {
        log.error({ err, pair, userId: ctx.user.id }, 'Rate lock persistence failed — refusing to quote an unpersisted lock');
        throw new TRPCError({ code: 'INTERNAL_SERVER_ERROR', message: 'Rate lock unavailable, please retry' });
      }
      log.info({ lockId: lock.id, pair, rate: lockedRate, userId: ctx.user.id }, 'Rate locked');

      return lock;
    }),

  getActiveLocks: protectedProcedure.query(async ({ ctx }) => {
    return getLocksForCustomer(String(ctx.user.id), true);
  }),

  cancelLock: protectedProcedure
    .input(z.object({ lockId: z.string() }))
    .mutation(async ({ ctx, input }) => {
      const lock = await setLockStatus(input.lockId, String(ctx.user.id), 'cancelled');
      if (!lock) {
        // Either not found or already non-active — distinguish for the client.
        const existing = (await getLocksForCustomer(String(ctx.user.id), false)).find(l => l.id === input.lockId);
        if (!existing) throw new TRPCError({ code: 'NOT_FOUND' });
        throw new TRPCError({ code: 'BAD_REQUEST', message: `Lock is ${existing.status}` });
      }
      log.info({ lockId: input.lockId, userId: ctx.user.id }, 'Rate lock cancelled');
      return { success: true };
    }),

  getExposure: adminProcedure.query(() => {
    try {
      const service = getFXRiskManagementService();
      return service.getExposures();
    } catch {
      return Object.entries(currentRates).map(([pair, rate]) => ({
        currencyPair: pair,
        netExposure: 0,
        dailyVolume: 0,
        currentRate: rate,
        hedgeRatio: 0,
      }));
    }
  }),

  getVolatilityAlerts: adminProcedure.query(() => {
    return [
      { pair: 'NGN/USD', change24h: -2.1, volatility: 'HIGH', currentRate: currentRates['NGN/USD'], alert: 'Naira weakening against USD' },
      { pair: 'NGN/GBP', change24h: -1.8, volatility: 'MEDIUM', currentRate: currentRates['NGN/GBP'], alert: null },
      { pair: 'NGN/EUR', change24h: 0.5, volatility: 'LOW', currentRate: currentRates['NGN/EUR'], alert: null },
    ];
  }),

  getRiskMetrics: adminProcedure.query(async () => ({
    totalExposure: 15200000000,
    hedgedExposure: 9800000000,
    unhedgedExposure: 5400000000,
    hedgeRatio: 0.645,
    activeLocks: await countLocks(`WHERE status='active' AND expires_at > NOW()`),
    expiredLocks24h: await countLocks(`WHERE status='expired' AND expires_at > NOW() - INTERVAL '24 hours'`),
    var95: 450000000,
    var99: 780000000,
  })),

  getRateHistory: protectedProcedure
    .input(z.object({
      sourceCurrency: z.string(),
      targetCurrency: z.string(),
      period: z.enum(['1h', '24h', '7d', '30d']).optional().default('24h'),
    }))
    .query(({ input }) => {
      const pair = `${input.sourceCurrency}/${input.targetCurrency}`;
      const baseRate = currentRates[pair] || 1;
      const points = input.period === '1h' ? 60 : input.period === '24h' ? 288 : input.period === '7d' ? 168 : 720;
      const interval = input.period === '1h' ? 60000 : input.period === '24h' ? 300000 : input.period === '7d' ? 3600000 : 3600000;

      const history = [];
      for (let i = points; i >= 0; i--) {
        const variation = Math.sin(i * 0.1) * baseRate * 0.005;
        history.push({
          timestamp: new Date(Date.now() - i * interval).toISOString(),
          rate: baseRate + variation,
        });
      }
      return { pair, period: input.period, data: history };
    }),
});
