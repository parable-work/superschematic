import { AsyncLocalStorage } from 'node:async_hooks';
import type { MiddlewareHandler } from 'hono';
import { requestIdOf } from './envelope.js';
import { sha256Hex } from './sha256.js';

/*
Runtime conformance trace emitter and SeamGuard coverage-breach detection for
TypeScript servers and repositories (#928).

Only node:async_hooks is imported from node:, matching ./tenancy and ./caller
so Cloudflare Workers bundles stay clean under nodejs_als. File-backed NDJSON
output activates only when SUPERSCHEMATIC_CONFORMANCE_TRACE is set in the
process environment (never from HTTP input) using process.getBuiltinModule.
When no sink is installed, every seam is a zero-allocation no-op.
*/

export const CONFORMANCE_ENV_VAR = 'SUPERSCHEMATIC_CONFORMANCE_TRACE';
export const CONFORMANCE_SCHEMA_VERSION = 1 as const;
export const CONFORMANCE_RUNTIME_LANG = 'ts' as const;

export type ConformanceVerdict = 'allow' | 'deny';
export type ConformanceAuthVerdict = 'none' | 'allow' | 'deny';
export type ConformanceActorKind =
  | 'anonymous'
  | 'user'
  | 'party'
  | 'agent'
  | 'extension'
  | 'service'
  | 'system';

export interface ConformanceAbstractState {
  readonly resolved_tenant?: string;
  readonly actor_label: string;
  readonly actor_kind: ConformanceActorKind;
  readonly acting_for?: string;
  readonly auth_verdict: ConformanceAuthVerdict;
}

export interface ConformanceRowLabel {
  readonly row_id: string;
  readonly tenant_label?: string;
  readonly effective_audience_ok: boolean;
}

export type ConformanceAction =
  | {
      readonly type: 'AuthCheck';
      readonly route: string;
      readonly operation?: string;
      readonly required_permissions: readonly string[];
      readonly granted_permissions?: readonly string[];
      readonly verdict: ConformanceVerdict;
    }
  | {
      readonly type: 'TenantResolve';
      readonly bound_host_label: string;
      readonly claimed_tenant?: string;
      readonly resolved_tenant: string;
      readonly verdict: ConformanceVerdict;
    }
  | {
      readonly type: 'AudienceRead';
      readonly table: string;
      readonly row_labels: readonly ConformanceRowLabel[];
      readonly count: number;
    }
  | {
      readonly type: 'WriteRow';
      readonly table: string;
      readonly row_id: string;
      readonly tenant_label?: string;
      readonly claimed_tenant?: string;
      readonly created_or_updated: 'created' | 'updated' | 'deleted';
    }
  | {
      readonly type: 'StateMachineTransition';
      readonly table: string;
      readonly row_id: string;
      readonly field: string;
      readonly from_state: string;
      readonly to_state: string;
      readonly accepted: boolean;
    }
  | {
      readonly type: 'FenceAdvance';
      readonly table: string;
      readonly row_id: string;
      readonly field: string;
      readonly prev_value: number;
      readonly next_value: number;
      readonly accepted: boolean;
    }
  | {
      readonly type: 'GrantCheck';
      readonly grant_id: string;
      readonly holder_label: string;
      readonly active_at_check: boolean;
      readonly target_ok: boolean;
      readonly verdict: ConformanceVerdict;
    }
  | {
      readonly type: 'ErrorEmit';
      readonly status: number;
      readonly code: string;
      readonly reason?: string;
      readonly in_sanitized_alphabet: boolean;
    }
  | {
      readonly type: 'ImplBug';
      readonly seam: string;
      readonly detail: string;
    };

export interface ConformanceTraceStep {
  readonly schema_version: 1;
  readonly seq: number;
  readonly request_id: string;
  readonly service: string;
  readonly runtime_lang: 'ts';
  readonly abstract_state: ConformanceAbstractState;
  readonly action: ConformanceAction;
}

export interface ConformanceSink {
  record(step: Omit<ConformanceTraceStep, 'schema_version' | 'seq' | 'runtime_lang'>): void;
  close?(): void;
}

/** In-memory conformance trace collector for unit and integration tests. */
export class MemoryConformanceSink implements ConformanceSink {
  private readonly items: ConformanceTraceStep[] = [];
  private seq = 0;

  record(step: Omit<ConformanceTraceStep, 'schema_version' | 'seq' | 'runtime_lang'>): void {
    this.seq += 1;
    this.items.push({
      schema_version: CONFORMANCE_SCHEMA_VERSION,
      seq: this.seq,
      request_id: step.request_id,
      service: step.service,
      runtime_lang: CONFORMANCE_RUNTIME_LANG,
      abstract_state: step.abstract_state,
      action: step.action,
    });
  }

  steps(): readonly ConformanceTraceStep[] {
    return this.items.slice();
  }

  ndjson(): string {
    return this.items.map(s => JSON.stringify(s)).join('\n') + (this.items.length > 0 ? '\n' : '');
  }

  reset(): void {
    this.items.length = 0;
    this.seq = 0;
  }
}

interface NodeFsLike {
  appendFileSync(path: string, data: string, options?: { mode?: number }): void;
}

function loadNodeFs(): NodeFsLike | undefined {
  const proc = (globalThis as { process?: { getBuiltinModule?: (name: string) => unknown } }).process;
  if (!proc || typeof proc.getBuiltinModule !== 'function') return undefined;
  const mod = proc.getBuiltinModule('node:fs') as NodeFsLike | undefined;
  if (!mod || typeof mod.appendFileSync !== 'function') return undefined;
  return mod;
}

/** File-backed NDJSON conformance sink activated only via SUPERSCHEMATIC_CONFORMANCE_TRACE. */
export class FileConformanceSink implements ConformanceSink {
  private readonly fs: NodeFsLike;
  private readonly filePath: string;
  private seq = 0;

  constructor(filePath: string) {
    const fsMod = loadNodeFs();
    if (!fsMod) {
      throw new Error('FileConformanceSink requires a filesystem runtime with node:fs');
    }
    this.fs = fsMod;
    this.filePath = filePath;
  }

  record(step: Omit<ConformanceTraceStep, 'schema_version' | 'seq' | 'runtime_lang'>): void {
    this.seq += 1;
    const full: ConformanceTraceStep = {
      schema_version: CONFORMANCE_SCHEMA_VERSION,
      seq: this.seq,
      request_id: step.request_id,
      service: step.service,
      runtime_lang: CONFORMANCE_RUNTIME_LANG,
      abstract_state: step.abstract_state,
      action: step.action,
    };
    this.fs.appendFileSync(this.filePath, JSON.stringify(full) + '\n', { mode: 0o600 });
  }
}

/**
 * Returns a FileConformanceSink when SUPERSCHEMATIC_CONFORMANCE_TRACE is set
 * in the process environment, or undefined otherwise (zero alloc, zero I/O).
 * Never reads from HTTP headers, query parameters, or request bodies.
 */
export function conformanceSinkFromEnv(): ConformanceSink | undefined {
  const proc = (globalThis as { process?: { env?: Record<string, string | undefined> } }).process;
  const raw = proc?.env?.[CONFORMANCE_ENV_VAR];
  const trimmed = typeof raw === 'string' ? raw.trim() : '';
  if (trimmed === '') return undefined;
  return new FileConformanceSink(trimmed);
}

/** Deterministic, secret-free opaque SHA-256 label ("sha256:<32-hex>"). */
export function hashConformanceLabel(raw: string): string {
  if (raw === '') return '';
  return 'sha256:' + sha256Hex(raw).slice(0, 32);
}

export interface ConformanceRequestState {
  readonly sink: ConformanceSink;
  readonly requestId: string;
  readonly service: string;
  route?: string;
  operation?: string;
  resolvedTenant?: string;
  actorLabel: string;
  actorKind: ConformanceActorKind;
  actingFor?: string;
  authVerdict: ConformanceAuthVerdict;
}

const conformanceStore = new AsyncLocalStorage<ConformanceRequestState | undefined>();

export function currentConformance(): ConformanceRequestState | undefined {
  return conformanceStore.getStore();
}

export function withConformanceContext<T>(
  sink: ConformanceSink | undefined,
  service: string,
  requestId: string,
  fn: () => T,
): T {
  if (!sink) return fn();
  const state: ConformanceRequestState = {
    sink,
    requestId: requestId || 'req_' + Math.random().toString(36).slice(2),
    service: service || 'service',
    actorLabel: 'anonymous',
    actorKind: 'anonymous',
    authVerdict: 'none',
  };
  return conformanceStore.run(state, fn);
}

/** Hono middleware installing conformance context when sink is defined. Zero overhead when undefined. */
export function conformanceMiddleware(service: string, sink?: ConformanceSink): MiddlewareHandler {
  if (!sink) {
    return async (_c, next) => next();
  }
  return async (c, next) => {
    const reqId = requestIdOf(c.req.raw);
    return withConformanceContext(sink, service, reqId, () => next());
  };
}

export function setConformanceRoute(route: string, operation?: string): void {
  const st = conformanceStore.getStore();
  if (!st) return;
  st.route = route;
  if (operation !== undefined) st.operation = operation;
}

export function setConformanceTenant(tenantId: string): void {
  const st = conformanceStore.getStore();
  if (!st) return;
  st.resolvedTenant = tenantId;
}

export function setConformanceActor(
  subject: string | undefined,
  kind: ConformanceActorKind = 'user',
  actingFor?: string,
): void {
  const st = conformanceStore.getStore();
  if (!st) return;
  if (!subject) {
    st.actorLabel = 'anonymous';
    st.actorKind = 'anonymous';
  } else {
    st.actorLabel = hashConformanceLabel(subject);
    st.actorKind = kind;
  }
  if (actingFor) {
    st.actingFor = hashConformanceLabel(actingFor);
  }
}

export function setConformanceAuthVerdict(verdict: ConformanceAuthVerdict): void {
  const st = conformanceStore.getStore();
  if (!st) return;
  st.authVerdict = verdict;
}

function snapshotState(st: ConformanceRequestState): ConformanceAbstractState {
  return {
    ...(st.resolvedTenant ? { resolved_tenant: st.resolvedTenant } : {}),
    actor_label: st.actorLabel || 'anonymous',
    actor_kind: st.actorKind || 'anonymous',
    ...(st.actingFor ? { acting_for: st.actingFor } : {}),
    auth_verdict: st.authVerdict || 'none',
  };
}

export function recordConformanceAction(action: ConformanceAction): void {
  const st = conformanceStore.getStore();
  if (!st) return;
  st.sink.record({
    request_id: st.requestId,
    service: st.service,
    abstract_state: snapshotState(st),
    action,
  });
}

export interface SeamGuard {
  record(action: ConformanceAction): void;
  close(): void;
}

const NOOP_SEAM_GUARD: SeamGuard = Object.freeze({
  record(): void {},
  close(): void {},
});

class ArmedSeamGuard implements SeamGuard {
  private recorded = false;
  constructor(
    private readonly state: ConformanceRequestState,
    private readonly seam: string,
  ) {}

  record(action: ConformanceAction): void {
    this.recorded = true;
    this.state.sink.record({
      request_id: this.state.requestId,
      service: this.state.service,
      abstract_state: snapshotState(this.state),
      action,
    });
  }

  close(): void {
    if (this.recorded) return;
    this.recorded = true;
    this.state.sink.record({
      request_id: this.state.requestId,
      service: this.state.service,
      abstract_state: snapshotState(this.state),
      action: {
        type: 'ImplBug',
        seam: this.seam,
        detail: 'seam exited without recording action',
      },
    });
  }
}

/**
 * Arms a critical security or state-transition seam. Always call guard.close()
 * in a finally block. Returns a frozen singleton no-op with zero allocation
 * when conformance tracing is disabled.
 */
export function armSeam(seam: string): SeamGuard {
  const st = conformanceStore.getStore();
  if (!st) return NOOP_SEAM_GUARD;
  return new ArmedSeamGuard(st, seam);
}

const KNOWN_SANITIZED_CODES = new Set<string>([
  'bad_request',
  'invalid_input',
  'unauthorized',
  'forbidden',
  'service_unauthorized',
  'service_forbidden',
  'not_found',
  'method_not_allowed',
  'conflict',
  'gone',
  'precondition_failed',
  'payload_too_large',
  'unsupported_media_type',
  'unprocessable_entity',
  'too_many_requests',
  'internal',
  'internal_error',
  'not_implemented',
  'service_unavailable',
  'gateway_timeout',
  'invalid_signature',
  'client_too_old',
  'idempotency_conflict',
  'idempotency_in_progress',
  'invalid_state_transition',
  'fence_conflict',
  'version_conflict',
  'permission_denied',
  'authentication_required',
  'rate_limited',
  'validation_failed',
  'cross_origin',
  'invalid_credentials',
  'pending_approval',
  'invalid_permission',
  'not_pending',
]);

export function defaultCodeForStatus(status: number): string {
  switch (status) {
    case 400: return 'bad_request';
    case 401: return 'unauthorized';
    case 403: return 'forbidden';
    case 404: return 'not_found';
    case 405: return 'method_not_allowed';
    case 409: return 'conflict';
    case 410: return 'gone';
    case 412: return 'precondition_failed';
    case 413: return 'payload_too_large';
    case 415: return 'unsupported_media_type';
    case 422: return 'unprocessable_entity';
    case 429: return 'too_many_requests';
    case 501: return 'not_implemented';
    case 503: return 'service_unavailable';
    case 504: return 'gateway_timeout';
    default: return status >= 500 ? 'internal_error' : 'bad_request';
  }
}

export function isSanitizedErrorCode(code: string): boolean {
  return KNOWN_SANITIZED_CODES.has(code);
}

export function recordConformanceError(status: number, code?: string): void {
  const st = conformanceStore.getStore();
  if (!st || status < 400) return;
  const resolvedCode = code && code !== '' ? code : defaultCodeForStatus(status);
  st.sink.record({
    request_id: st.requestId,
    service: st.service,
    abstract_state: snapshotState(st),
    action: {
      type: 'ErrorEmit',
      status,
      code: resolvedCode,
      in_sanitized_alphabet: isSanitizedErrorCode(resolvedCode),
    },
  });
}
