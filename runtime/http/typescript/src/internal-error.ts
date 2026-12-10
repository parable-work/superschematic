import { createLogger, type LogFields, type Logger } from './logger.js';
import type { RequestContext } from './operation.js';

/*
The log line of an unexpected failure (#1124). A route or a stream whose
failure is no HttpProblem answers 500 internal_error and sends nothing of
the error; the error is written here, once, at error level, as the Go
runtime's SanitizedInternalError writes it through zap. The line holds
the request id, the operation, the error's message, the messages of its
cause chain and, for a database error, its SQLSTATE. The MCP endpoint's
-32603 "Internal error" is logged the same way, with the MCP method and,
for tools/call, the tool (#1170).
*/

/** How deep a cause chain is followed; a chain that loops stops sooner. */
const MAX_CAUSES = 8;

/** A Postgres error's code: five digits or upper-case letters (SQLSTATE). */
const SQLSTATE = /^[0-9A-Z]{5}$/u;

let defaultLogger: Logger | undefined;

/** The logger a router given none writes through: JSON lines on stdout. */
function fallbackLogger(): Logger {
  defaultLogger ??= createLogger();
  return defaultLogger;
}

function describe(value: unknown): string {
  if (value instanceof Error) return value.name && value.name !== 'Error' ? `${value.name}: ${value.message}` : value.message;
  try {
    return typeof value === 'string' ? value : JSON.stringify(value) ?? String(value);
  } catch {
    return String(value);
  }
}

/**
 * The fields that describe error: its message, its type, the messages of
 * its causes, the first SQLSTATE in the chain, and its stack.
 */
export function internalErrorFields(error: unknown): LogFields {
  const fields: Record<string, unknown> = { error: describe(error) };
  if (error instanceof Error) {
    fields.errorType = error.name || error.constructor?.name || 'Error';
    if (error.stack) fields.stack = error.stack;
  }
  const causes: string[] = [];
  const seen = new Set<unknown>([error]);
  let sqlstate: string | undefined;
  let current: unknown = error;
  for (let depth = 0; depth <= MAX_CAUSES && current !== undefined && current !== null; depth++) {
    const code = (current as { code?: unknown }).code;
    if (sqlstate === undefined && typeof code === 'string' && SQLSTATE.test(code)) sqlstate = code;
    if (!(current instanceof Error)) break;
    const next: unknown = current.cause;
    if (next === undefined || next === null || seen.has(next)) break;
    seen.add(next);
    causes.push(describe(next));
    current = next;
  }
  if (causes.length > 0) fields.causes = causes;
  if (sqlstate !== undefined) fields.sqlstate = sqlstate;
  return fields;
}

/** Where a failure happened: the request, and the operation when a route's, or the MCP method and tool when the MCP endpoint's (#1170). */
export interface FailureSite {
  readonly requestId: string;
  readonly operation?: string;
  readonly method?: string;
  readonly path?: string;
  /** The JSON-RPC method of an MCP request: tools/call, events/subscribe. */
  readonly mcpMethod?: string;
  /** The tool a tools/call named. */
  readonly tool?: string;
}

/** The site of a route's request. */
export function failureSiteOf(ctx: RequestContext): FailureSite {
  return { requestId: ctx.requestId, operation: ctx.operation.name, method: ctx.method, path: ctx.path };
}

/**
 * Writes the line of an unexpected failure at site: what the 500 it
 * answers keeps from the client. With no logger, the runtime's default
 * writes it to stdout.
 */
export function logInternalError(logger: Logger | undefined, site: FailureSite, error: unknown, msg = 'internal error'): void {
  const where: Record<string, unknown> = { requestId: site.requestId };
  if (site.operation !== undefined) where.operation = site.operation;
  if (site.method !== undefined) where.method = site.method;
  if (site.path !== undefined) where.path = site.path;
  if (site.mcpMethod !== undefined) where.mcpMethod = site.mcpMethod;
  if (site.tool !== undefined) where.tool = site.tool;
  try {
    (logger ?? fallbackLogger()).error(msg, { ...where, ...internalErrorFields(error) });
  } catch {
    // A logger that throws never changes the answer.
  }
}
