/**
 * Manual review provider — always-available last-resort adapter. Never throws,
 * never verifies: it parks the request in a persistent review queue and
 * returns verified=false so the registry chain always terminates gracefully
 * instead of erroring the onboarding hot path.
 *
 * The queue is an append-only JSONL file (one record per line, fsync'd) at
 * REVIEW_QUEUE_PATH (default /var/log/paymentswitch/manual-review.jsonl,
 * falling back to ./manual-review.jsonl when the default directory is not
 * writable). A compliance console tails/consumes this file; the provider
 * itself is write-only.
 */

import { appendFileSync, closeSync, constants as fsConstants, existsSync,
         mkdirSync, openSync, readFileSync, fsyncSync, writeSync } from "fs";
import { dirname, resolve } from "path";
import { createHash } from "crypto";
import type {
  IdentityProvider,
  IdentityVerificationRequest,
  IdentityVerificationResult,
  NationalIdType,
} from "./identityProvider";

const DEFAULT_QUEUE_PATH = "/var/log/paymentswitch/manual-review.jsonl";
const FALLBACK_QUEUE_PATH = resolve("./manual-review.jsonl");

interface ReviewRecord {
  timestamp: string;          // ISO-8601
  referenceId: string;
  idType: NationalIdType;
  reason: string;
  attributesHash: string;     // never raw PII
  provider: string;
}

function resolveQueuePath(): string {
  const configured = process.env.REVIEW_QUEUE_PATH || DEFAULT_QUEUE_PATH;
  try {
    mkdirSync(dirname(configured), { recursive: true });
    const fd = openSync(configured, "a");
    closeSync(fd);
    return configured;
  } catch {
    mkdirSync(dirname(FALLBACK_QUEUE_PATH), { recursive: true });
    return FALLBACK_QUEUE_PATH;
  }
}

export class ManualReviewProvider implements IdentityProvider {
  readonly id = "manual";
  readonly version = "manual-1.1";
  readonly countries: string[] | '*' = '*';
  readonly idTypes: NationalIdType[] = [
    "BVN", "NIN", "PASSPORT", "DRIVERS_LICENSE", "NATIONAL_ID", "MOSIP_UIN", "MOSIP_VID",
  ];

  private queuePath: string | null = null;

  private path(): string {
    if (!this.queuePath) this.queuePath = resolveQueuePath();
    return this.queuePath;
  }

  /** Append one record with fsync so a crash cannot lose queued reviews. */
  private enqueue(record: ReviewRecord): void {
    const line = JSON.stringify(record) + "\n";
    try {
      const fd = openSync(this.path(), fsConstants.O_WRONLY | fsConstants.O_APPEND);
      try {
        writeSync(fd, line);
        fsyncSync(fd);
      } finally {
        closeSync(fd);
      }
    } catch (err) {
      // Last-resort: retry against the cwd fallback path, then give up loudly.
      console.error("[manual-review] queue write failed:", err);
      this.queuePath = FALLBACK_QUEUE_PATH;
      appendFileSync(FALLBACK_QUEUE_PATH, line);
    }
  }

  /** Approximate queue depth (unconsumed JSONL lines). */
  private queueDepth(): number {
    try {
      const p = this.path();
      if (!existsSync(p)) return 0;
      const content = readFileSync(p, "utf8");
      return content.split("\n").filter((l) => l.trim().length > 0).length;
    } catch {
      return -1;
    }
  }

  async verify(req: IdentityVerificationRequest): Promise<IdentityVerificationResult> {
    const attributesHash = createHash("sha256")
      .update(JSON.stringify({ idType: req.idType, idNumber: req.idNumber, ref: req.referenceId }))
      .digest("hex");

    const reason = "routed to manual document review";
    this.enqueue({
      timestamp: new Date().toISOString(),
      referenceId: req.referenceId,
      idType: req.idType,
      reason,
      attributesHash,
      provider: this.id,
    });

    return {
      provider: this.id,
      providerVersion: this.version,
      verified: false,
      confidenceScore: 0,
      verifiedAttributes: {},
      attributesHash,
      failureReason: reason,
      completedAt: new Date(),
      metadata: {
        reviewQueuePath: this.path(),
        reviewQueueDepth: this.queueDepth(),
      },
    };
  }

  async healthCheck(): Promise<boolean> {
    return true;
  }
}
