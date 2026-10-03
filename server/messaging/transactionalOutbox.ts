import crypto from 'crypto';
import { EventEmitter } from 'events';
import { getPool } from '../db';
import { createChildLogger } from '../lib/logger';

const log = createChildLogger('transactional-outbox');

/**
 * Postgres-backed transactional outbox (table: outbox_events, migration 0052).
 *
 * Durability contract:
 *  - addMessage() INSERTs and only returns after the row is durable.
 *  - processMessages() claims rows atomically (FOR UPDATE SKIP LOCKED),
 *    publishes, then marks published_at — a crash never loses a message,
 *    it is simply re-claimed and republished (consumers dedupe via inbox).
 *  - Dead letters stay in outbox_events with last_error; nothing lives only
 *    in process memory.
 */

export interface OutboxMessage {
  id: string;
  aggregateType: string;
  aggregateId: string;
  eventType: string;
  payload: Record<string, any>;
  destination: string;
  status: OutboxStatus;
  retryCount: number;
  maxRetries: number;
  createdAt: Date;
  processedAt?: Date;
  lastError?: string;
  metadata?: Record<string, any>;
}

export type OutboxStatus = 'pending' | 'processing' | 'sent' | 'failed' | 'dead_letter';

export interface InboxMessage {
  id: string;
  messageId: string;
  eventType: string;
  consumerId: string;
  processedAt: Date;
  idempotencyKey: string;
}

export interface OutboxConfig {
  pollIntervalMs: number;
  batchSize: number;
  maxRetries: number;
  retryDelayMs: number;
  deadLetterAfterRetries: number;
}

interface OutboxRow {
  id: string;
  aggregate_type: string;
  aggregate_id: string;
  event_type: string;
  payload: any;
  deduplication_key: string | null;
  created_at: Date;
  published_at: Date | null;
  retry_count: number;
  last_error: string | null;
  destination?: string;
}

function rowToMessage(r: OutboxRow): OutboxMessage {
  const payload = typeof r.payload === 'string' ? JSON.parse(r.payload) : r.payload;
  return {
    id: String(r.id),
    aggregateType: r.aggregate_type,
    aggregateId: r.aggregate_id,
    eventType: r.event_type,
    payload,
    destination: payload?.__destination ?? 'default',
    status: r.published_at ? 'sent' : (r.retry_count > 0 ? 'failed' : 'pending'),
    retryCount: r.retry_count,
    maxRetries: 5,
    createdAt: r.created_at,
    processedAt: r.published_at ?? undefined,
    lastError: r.last_error ?? undefined,
  };
}

const consumerIdClaim = `node-${process.pid}-${crypto.randomUUID().slice(0, 8)}`;

export class TransactionalOutbox extends EventEmitter {
  private config: OutboxConfig;
  private isRunning: boolean = false;
  private pollInterval: NodeJS.Timeout | null = null;
  private publishers: Map<string, (message: OutboxMessage) => Promise<void>> = new Map();

  constructor(config?: Partial<OutboxConfig>) {
    super();
    this.config = {
      pollIntervalMs: config?.pollIntervalMs || 1000,
      batchSize: config?.batchSize || 100,
      maxRetries: config?.maxRetries || 5,
      retryDelayMs: config?.retryDelayMs || 5000,
      deadLetterAfterRetries: config?.deadLetterAfterRetries || 10
    };
  }

  registerPublisher(destination: string, publisher: (message: OutboxMessage) => Promise<void>): void {
    this.publishers.set(destination, publisher);
  }

  async addMessage(params: {
    aggregateType: string;
    aggregateId: string;
    eventType: string;
    payload: Record<string, any>;
    destination: string;
    metadata?: Record<string, any>;
  }): Promise<OutboxMessage> {
    const pool = await getPool();
    const dedupeKey = crypto.randomUUID();
    // Destination rides inside the payload so we need no schema change.
    const storedPayload = { ...params.payload, __destination: params.destination, __metadata: params.metadata };
    const res = await pool.query(
      `INSERT INTO outbox_events (aggregate_type, aggregate_id, event_type, payload, deduplication_key)
       VALUES ($1, $2, $3, $4, $5)
       ON CONFLICT (deduplication_key) DO NOTHING
       RETURNING id, created_at`,
      [params.aggregateType, params.aggregateId, params.eventType, JSON.stringify(storedPayload), dedupeKey],
    );
    const message: OutboxMessage = {
      id: String(res.rows[0]?.id ?? dedupeKey),
      aggregateType: params.aggregateType,
      aggregateId: params.aggregateId,
      eventType: params.eventType,
      payload: params.payload,
      destination: params.destination,
      status: 'pending',
      retryCount: 0,
      maxRetries: this.config.maxRetries,
      createdAt: res.rows[0]?.created_at ?? new Date(),
      metadata: params.metadata
    };
    this.emit('messageAdded', message);
    return message;
  }

  async processMessages(): Promise<number> {
    const pool = await getPool();
    const client = await pool.connect();
    let claimed: OutboxRow[] = [];
    try {
      await client.query('BEGIN');
      const res = await client.query(
        `SELECT id, aggregate_type, aggregate_id, event_type, payload, deduplication_key,
                created_at, published_at, retry_count, last_error
           FROM outbox_events
          WHERE published_at IS NULL
            AND retry_count < $1
            AND (claim_expires_at IS NULL OR claim_expires_at < NOW())
          ORDER BY created_at
          LIMIT $2
          FOR UPDATE SKIP LOCKED`,
        [this.config.deadLetterAfterRetries, this.config.batchSize],
      );
      claimed = res.rows;
      if (claimed.length > 0) {
        await client.query(
          `UPDATE outbox_events
              SET claimed_by = $1, claim_expires_at = NOW() + INTERVAL '60 seconds'
            WHERE id = ANY($2::bigint[])`,
          [consumerIdClaim, claimed.map(r => r.id)],
        );
      }
      await client.query('COMMIT');
    } catch (err) {
      await client.query('ROLLBACK').catch(() => {});
      throw err;
    } finally {
      client.release();
    }

    let processed = 0;
    for (const row of claimed) {
      const message = rowToMessage(row);
      try {
        const publisher = this.publishers.get(message.destination);
        if (!publisher) {
          throw new Error(`No publisher registered for destination: ${message.destination}`);
        }
        await publisher(message);
        await pool.query(
          `UPDATE outbox_events SET published_at = NOW(), claimed_by = NULL, claim_expires_at = NULL WHERE id = $1`,
          [row.id],
        );
        message.status = 'sent';
        message.processedAt = new Date();
        processed++;
        this.emit('messageSent', message);
      } catch (error) {
        const err = error as Error;
        const retries = row.retry_count + 1;
        const dead = retries >= this.config.deadLetterAfterRetries;
        await pool.query(
          `UPDATE outbox_events
              SET retry_count = $2, last_error = $3, claimed_by = NULL, claim_expires_at = NULL,
                  published_at = CASE WHEN $4 THEN 'epoch'::timestamptz ELSE NULL END
            WHERE id = $1`,
          [row.id, retries, err.message, dead],
        ).catch(e => log.error({ err: e, id: row.id }, 'failed to record outbox failure'));
        if (dead) {
          message.status = 'dead_letter';
          this.emit('messageDeadLettered', message);
        } else {
          message.status = 'failed';
          this.emit('messageFailed', message, error);
        }
      }
    }
    return processed;
  }

  start(): void {
    if (this.isRunning) return;
    
    this.isRunning = true;
    this.pollInterval = setInterval(async () => {
      try {
        await this.processMessages();
      } catch (error) {
        this.emit('error', error);
      }
    }, this.config.pollIntervalMs);
    
    this.emit('started');
  }

  stop(): void {
    if (!this.isRunning) return;
    
    this.isRunning = false;
    if (this.pollInterval) {
      clearInterval(this.pollInterval);
      this.pollInterval = null;
    }
    
    this.emit('stopped');
  }

  getStats(): Promise<{
    pending: number;
    processing: number;
    sent: number;
    failed: number;
    deadLetter: number;
  }> {
    return getPool().then(async pool => {
      const res = await pool.query(
        `SELECT
           COUNT(*) FILTER (WHERE published_at IS NULL AND retry_count = 0)::int AS pending,
           COUNT(*) FILTER (WHERE published_at IS NULL AND claim_expires_at > NOW())::int AS processing,
           COUNT(*) FILTER (WHERE published_at > 'epoch'::timestamptz)::int AS sent,
           COUNT(*) FILTER (WHERE published_at IS NULL AND retry_count > 0)::int AS failed,
           COUNT(*) FILTER (WHERE published_at = 'epoch'::timestamptz)::int AS dead_letter
         FROM outbox_events`,
      );
      const r = res.rows[0];
      return {
        pending: r.pending, processing: r.processing, sent: r.sent,
        failed: r.failed, deadLetter: r.dead_letter,
      };
    });
  }

  async getDeadLetterQueue(): Promise<OutboxMessage[]> {
    const pool = await getPool();
    const res = await pool.query(
      `SELECT id, aggregate_type, aggregate_id, event_type, payload, deduplication_key,
              created_at, published_at, retry_count, last_error
         FROM outbox_events
        WHERE published_at = 'epoch'::timestamptz
        ORDER BY created_at LIMIT 500`,
    );
    return res.rows.map(rowToMessage);
  }

  async retryDeadLetter(messageId: string): Promise<boolean> {
    const pool = await getPool();
    const res = await pool.query(
      `UPDATE outbox_events
          SET published_at = NULL, retry_count = 0, last_error = NULL,
              claimed_by = NULL, claim_expires_at = NULL
        WHERE id = $1 AND published_at = 'epoch'::timestamptz`,
      [messageId],
    );
    const ok = (res.rowCount ?? 0) > 0;
    if (ok) this.emit('deadLetterRetried', { id: messageId });
    return ok;
  }
}

export class ConsumerDeduplication {
  private consumerId: string;
  private ensured = false;

  constructor(consumerId: string) {
    this.consumerId = consumerId;
  }

  private async ensureTable(): Promise<void> {
    if (this.ensured) return;
    const pool = await getPool();
    await pool.query(
      `CREATE TABLE IF NOT EXISTS inbox_events (
         dedupe_key TEXT PRIMARY KEY,
         message_id TEXT NOT NULL,
         event_type TEXT NOT NULL,
         consumer_id TEXT NOT NULL,
         processed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
       )`,
    );
    this.ensured = true;
  }

  async isDuplicate(messageId: string, idempotencyKey?: string): Promise<boolean> {
    await this.ensureTable();
    const pool = await getPool();
    const res = await pool.query(
      'SELECT 1 FROM inbox_events WHERE dedupe_key = $1',
      [this.getDedupeKey(messageId, idempotencyKey)],
    );
    return (res.rowCount ?? 0) > 0;
  }

  async markProcessed(messageId: string, eventType: string, idempotencyKey?: string): Promise<void> {
    await this.ensureTable();
    const pool = await getPool();
    await pool.query(
      `INSERT INTO inbox_events (dedupe_key, message_id, event_type, consumer_id)
       VALUES ($1, $2, $3, $4) ON CONFLICT (dedupe_key) DO NOTHING`,
      [this.getDedupeKey(messageId, idempotencyKey), messageId, eventType, this.consumerId],
    );
  }

  async processWithDeduplication<T>(
    messageId: string,
    eventType: string,
    processor: () => Promise<T>,
    idempotencyKey?: string
  ): Promise<{ processed: boolean; result?: T; duplicate: boolean }> {
    if (await this.isDuplicate(messageId, idempotencyKey)) {
      return { processed: false, duplicate: true };
    }

    const result = await processor();
    await this.markProcessed(messageId, eventType, idempotencyKey);
    
    return { processed: true, result, duplicate: false };
  }

  private getDedupeKey(messageId: string, idempotencyKey?: string): string {
    return `${this.consumerId}:${idempotencyKey || messageId}`;
  }
}

export function createKafkaPublisher(kafkaProducer: any): (message: OutboxMessage) => Promise<void> {
  return async (message: OutboxMessage) => {
    await kafkaProducer.send({
      topic: message.destination,
      messages: [{
        key: message.aggregateId,
        value: JSON.stringify({
          id: message.id,
          type: message.eventType,
          aggregateType: message.aggregateType,
          aggregateId: message.aggregateId,
          payload: message.payload,
          timestamp: message.createdAt.toISOString(),
          metadata: message.metadata
        }),
        headers: {
          'event-type': message.eventType,
          'aggregate-type': message.aggregateType,
          'message-id': message.id
        }
      }]
    });
  };
}

let outboxInstance: TransactionalOutbox | null = null;

export function getTransactionalOutbox(): TransactionalOutbox {
  if (!outboxInstance) {
    outboxInstance = new TransactionalOutbox();
  }
  return outboxInstance;
}

export default TransactionalOutbox;
