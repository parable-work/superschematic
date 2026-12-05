/*
Zero-backchannel remote agent execution lifecycle (#930).

For `executionMode: "remote-body"`, the app's own API (Presence + Lease +
MCP) is the sole tether between the dispatcher and the remote agent body:
- Launch is a one-way idempotent handoff (`RemoteAgentLauncher.launch`); the
  dispatcher never polls `status()` or calls a substrate `cancel()` RPC.
- Availability is reported by periodic `Presence` heartbeats; an abrupt kill
  clears the body's availability within `ttlMs` (bounded staleness).
- Graceful stop and steering flow via `Lease` directives (`stop`): the body
  finishes its current turn, posts a farewell status, releases its `Lease`,
  and exits cleanly.
- An independent inactivity timer inside the runner triggers the same
  graceful exit after `idleShutdownSeconds` of silence.
- A mandatory substrate TTL backstop (`maxLifetimeSeconds`) terminates wedged
  processes that can no longer run their own inactivity timer.

Nothing here imports from `node:`, so Cloudflare Workers bundles stay clean.
*/

export type AgentExecutionMode = 'turn-loop' | 'acp-session' | 'remote-body';

export const AGENT_EXECUTION_MODES: readonly AgentExecutionMode[] = ['turn-loop', 'acp-session', 'remote-body'];

/**
 * Validates an agent definition's executionMode and mandatory substrate TTL
 * backstop (#930). Returns an error message when invalid, or null when valid.
 */
export function validateAgentExecutionConfig(input: {
  readonly executionMode?: unknown;
  readonly maxLifetimeSeconds?: unknown;
  readonly idleShutdownSeconds?: unknown;
}): string | null {
  const mode = input.executionMode === undefined || input.executionMode === null || input.executionMode === ''
    ? 'turn-loop'
    : String(input.executionMode);
  if (!AGENT_EXECUTION_MODES.includes(mode as AgentExecutionMode)) {
    return `executionMode ${JSON.stringify(mode)} is none of ${AGENT_EXECUTION_MODES.join(', ')} (#930)`;
  }
  if (input.idleShutdownSeconds !== undefined && input.idleShutdownSeconds !== null) {
    const idle = Number(input.idleShutdownSeconds);
    if (!Number.isFinite(idle) || idle <= 0) {
      return 'idleShutdownSeconds must be a positive number (#930)';
    }
  }
  if (mode === 'remote-body') {
    const maxLife = input.maxLifetimeSeconds !== undefined && input.maxLifetimeSeconds !== null ? Number(input.maxLifetimeSeconds) : NaN;
    if (!Number.isFinite(maxLife) || maxLife <= 0) {
      return 'executionMode "remote-body" requires a positive maxLifetimeSeconds as a mandatory substrate TTL backstop (#930)';
    }
  } else if (input.maxLifetimeSeconds !== undefined && input.maxLifetimeSeconds !== null) {
    const maxLife = Number(input.maxLifetimeSeconds);
    if (!Number.isFinite(maxLife) || maxLife <= 0) {
      return 'maxLifetimeSeconds must be a positive number when set (#930)';
    }
  }
  return null;
}

/** Directive delivered to a remote body on a Lease heartbeat. */
export interface RemoteLeaseDirective {
  readonly id: string;
  readonly name: string;
  readonly data?: Readonly<Record<string, unknown>>;
}

/** Minimal Presence client surface used by a remote body tether. */
export interface RemotePresenceClient {
  /** Beats the remote body's presence row to refresh its TTL. */
  beat(): Promise<void>;
  /** Optional explicit release/offline marker on graceful exit. */
  leave?(): Promise<void>;
}

/** Minimal Lease client surface used by a remote body tether. */
export interface RemoteLeaseClient {
  /** Renews the lease and returns any pending unacknowledged directives. */
  heartbeat(acknowledge?: readonly string[]): Promise<{ readonly directives?: readonly RemoteLeaseDirective[] }>;
  /** Releases the lease cleanly on graceful exit. */
  release(): Promise<void>;
}

export interface RemoteBodyTetherOptions {
  readonly presence: RemotePresenceClient;
  readonly lease: RemoteLeaseClient;
  /** Interval (ms) between Presence + Lease heartbeats; defaults to 1000ms. */
  readonly heartbeatMs?: number;
  /** Inactivity timeout (seconds) before graceful self-reap; disabled when unset. */
  readonly idleShutdownSeconds?: number;
  /** Optional callback invoked when a non-stop directive arrives on a Lease heartbeat. */
  readonly onDirective?: (directive: RemoteLeaseDirective) => void | Promise<void>;
  /** Optional callback invoked to post a farewell status before releasing Lease & exiting. */
  readonly onFarewell?: (reason: 'stop_directive' | 'idle_shutdown' | 'completed' | 'aborted', detail: string) => void | Promise<void>;
  /** Optional AbortSignal for external termination. */
  readonly signal?: AbortSignal;
}

export interface RemoteBodyTetherContext {
  /** AbortSignal that fires when a `stop` directive or idle shutdown begins. */
  readonly stopSignal: AbortSignal;
  /** Marks activity (resets the internal `idleShutdownSeconds` inactivity timer). */
  touchActivity(): void;
  /** Reports whether graceful stop has been requested. */
  isStopping(): boolean;
  /** Reason graceful stop was requested, if any. */
  stopReason(): 'stop_directive' | 'idle_shutdown' | 'aborted' | null;
}

export interface RemoteBodyTetherResult {
  readonly reason: 'completed' | 'stop_directive' | 'idle_shutdown' | 'aborted';
  readonly detail: string;
  readonly presenceBeats: number;
  readonly leaseHeartbeats: number;
  readonly farewellPosted: boolean;
  readonly leaseReleased: boolean;
  readonly presenceLeft: boolean;
}

/**
 * Runs a zero-backchannel remote agent body over Presence + Lease + internal
 * inactivity timer (#930).
 *
 * - Beats `Presence` and `Lease` on `heartbeatMs`.
 * - Acknowledges directives returned by `Lease.heartbeat`; on a `stop`
 *   directive, signals `ctx.stopSignal` so `work` finishes its current turn,
 *   then posts a farewell status, releases the `Lease`, leaves `Presence`,
 *   and returns cleanly.
 * - Tracks last activity via `ctx.touchActivity()`; if silent for
 *   `idleShutdownSeconds`, triggers the exact same graceful exit.
 */
export async function runRemoteBodyTether(
  options: RemoteBodyTetherOptions,
  work: (ctx: RemoteBodyTetherContext) => Promise<void>
): Promise<RemoteBodyTetherResult> {
  const heartbeatMs = Math.max(10, Math.floor(options.heartbeatMs ?? 1000));
  const idleMs = options.idleShutdownSeconds && options.idleShutdownSeconds > 0
    ? Math.max(10, Math.floor(options.idleShutdownSeconds * 1000))
    : undefined;

  const stopController = new AbortController();
  let stopReason: 'stop_directive' | 'idle_shutdown' | 'aborted' | null = null;
  let stopDetail = '';
  let lastActivityAt = Date.now();
  let presenceBeats = 0;
  let leaseHeartbeats = 0;
  let pendingAck: string[] = [];
  let done = false;

  const requestStop = (reason: 'stop_directive' | 'idle_shutdown' | 'aborted', detail: string): void => {
    if (stopReason !== null) return;
    stopReason = reason;
    stopDetail = detail;
    stopController.abort(new Error(detail));
  };

  const onExternalAbort = (): void => {
    requestStop('aborted', 'remote body aborted');
  };
  if (options.signal) {
    if (options.signal.aborted) onExternalAbort();
    else options.signal.addEventListener('abort', onExternalAbort, { once: true });
  }

  const ctx: RemoteBodyTetherContext = {
    stopSignal: stopController.signal,
    touchActivity() {
      lastActivityAt = Date.now();
    },
    isStopping() {
      return stopReason !== null;
    },
    stopReason() {
      return stopReason;
    },
  };

  const beatOnce = async (): Promise<void> => {
    await options.presence.beat();
    presenceBeats++;
    const ack = pendingAck;
    pendingAck = [];
    const res = await options.lease.heartbeat(ack.length > 0 ? ack : undefined);
    leaseHeartbeats++;
    for (const d of res.directives ?? []) {
      pendingAck.push(d.id);
      if (d.name === 'stop') {
        const detail = typeof d.data?.detail === 'string' && d.data.detail
          ? d.data.detail
          : 'received Lease stop directive';
        requestStop('stop_directive', detail);
      } else {
        lastActivityAt = Date.now();
        await options.onDirective?.(d);
      }
    }
  };

  // Initial beat establishes Presence and drains any immediate directives before work starts.
  await beatOnce();

  let beatTimer: ReturnType<typeof setInterval> | undefined;
  let idleTimer: ReturnType<typeof setInterval> | undefined;
  let beatInFlight = false;

  beatTimer = setInterval(() => {
    if (done || beatInFlight) return;
    beatInFlight = true;
    beatOnce()
      .catch(() => undefined)
      .finally(() => {
        beatInFlight = false;
      });
  }, heartbeatMs);

  if (idleMs !== undefined) {
    const checkMs = Math.min(heartbeatMs, Math.max(10, Math.floor(idleMs / 4)));
    idleTimer = setInterval(() => {
      if (done || stopReason !== null) return;
      if (Date.now() - lastActivityAt >= idleMs) {
        requestStop('idle_shutdown', `remote body idle for ${options.idleShutdownSeconds}s`);
      }
    }, checkMs);
  }

  try {
    await work(ctx);
  } finally {
    done = true;
    if (beatTimer !== undefined) clearInterval(beatTimer);
    if (idleTimer !== undefined) clearInterval(idleTimer);
    options.signal?.removeEventListener('abort', onExternalAbort);
  }

  const finalReason: RemoteBodyTetherResult['reason'] = stopReason ?? 'completed';
  const finalDetail = stopDetail || (finalReason === 'completed' ? 'remote body finished' : finalReason);

  // Acknowledge any pending directives before releasing the lease.
  if (pendingAck.length > 0) {
    await options.lease.heartbeat(pendingAck).catch(() => undefined);
    pendingAck = [];
  }

  let farewellPosted = false;
  if (options.onFarewell) {
    await options.onFarewell(finalReason, finalDetail);
    farewellPosted = true;
  }

  let leaseReleased = false;
  await options.lease.release();
  leaseReleased = true;

  let presenceLeft = false;
  if (options.presence.leave) {
    await options.presence.leave();
    presenceLeft = true;
  }

  return {
    reason: finalReason,
    detail: finalDetail,
    presenceBeats,
    leaseHeartbeats,
    farewellPosted,
    leaseReleased,
    presenceLeft,
  };
}
