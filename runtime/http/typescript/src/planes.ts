// Strict two-plane separation between Plane 1 (Product Instance / Data Plane)
// and Plane 2 (Platform Evolution / Builder Control Plane).
//
// Zero node:* imports — safe for Cloudflare Workers (workerd), Bun, and Node.
import type { Principal } from './auth.js';

/** Execution plane for an agent dispatcher or principal. */
export type AgentPlane = 'product' | 'platform';

/** All supported agent execution planes. */
export const AGENT_PLANES: readonly AgentPlane[] = ['product', 'platform'] as const;

/**
 * Explicit Plane 2 platform-evolution permissions.
 *
 * Unlike Plane 1 product permissions, these are NEVER granted implicitly by a
 * bare wildcard (`*`) and are always stripped from Plane 1 agent principals.
 */
export const PLATFORM_PERMISSIONS = {
  /** Author schemas/code, run verification checks, and request preview deploys on feature branches. */
  develop: 'platform.develop',
  /** Human-only permission required to approve and promote a SHA-pinned deployment to production. */
  deploy: 'platform.deploy',
  /** Human-only permission required to trigger a 1-tap rollback to a recorded snapshot. */
  rollback: 'platform.rollback',
} as const;

export type PlatformPermission = (typeof PLATFORM_PERMISSIONS)[keyof typeof PLATFORM_PERMISSIONS];

/** Tool name prefixes reserved exclusively for Plane 2 Builder Control Plane tools. */
export const PLATFORM_TOOL_PREFIXES: readonly string[] = ['builder.', 'platform.', 'builder_', 'platform_'] as const;

/**
 * Environment variable and secret key patterns carrying Production deployment
 * credentials. These are unconditionally stripped from Plane 2 Builder sandboxes
 * so a prompt-injected Builder run never holds Production deploy authority.
 */
export const BUILDER_BLOCKED_PROD_SECRET_PATTERNS: readonly RegExp[] = [
  /^CLOUDFLARE_API_TOKEN$/i,
  /^CLOUDFLARE_ACCOUNT_API_TOKEN$/i,
  /^CF_API_TOKEN$/i,
  /^NEON_API_KEY$/i,
  /^PROD_DATABASE_URL$/i,
  /^PRODUCTION_/i,
  /^PROD_.*(?:SECRET|TOKEN|KEY|PASSWORD|DSN|URL)/i,
  /^PULUMI_ACCESS_TOKEN$/i,
  /^GITHUB_DEPLOY_/i,
  /^VERCEL_TOKEN$/i,
  /^FLY_API_TOKEN$/i,
  /^AWS_SECRET_ACCESS_KEY$/i,
  /^STRIPE_LIVE_/i,
  /^OP_SERVICE_ACCOUNT_TOKEN$/i,
] as const;

/** Error thrown when a caller attempts to cross or bypass the Plane 1 / Plane 2 boundary. */
export class PlaneEscalationError extends Error {
  readonly status: number;
  readonly code: string;
  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = 'PlaneEscalationError';
    this.status = status;
    this.code = code;
  }
}

/** True when a permission string belongs to the Plane 2 `platform.*` namespace. */
export function isPlatformPermission(permission: string): boolean {
  const trimmed = permission.trim().toLowerCase();
  return trimmed === 'platform' || trimmed === 'platform.*' || trimmed.startsWith('platform.');
}

/** Strips every Plane 2 `platform.*` permission from a Plane 1 permission list. */
export function stripPlatformPermissions(permissions: readonly string[]): string[] {
  return permissions.filter(p => !isPlatformPermission(p));
}

/** True when a tool name belongs to the Plane 2 Builder / Platform namespace. */
export function isPlatformToolName(name: string): boolean {
  const lower = name.trim().toLowerCase().replace(/^!/, '');
  return PLATFORM_TOOL_PREFIXES.some(prefix => lower.startsWith(prefix));
}

/** True when an env/secret key matches a Production deploy secret blocked from Builder sandboxes. */
export function isBlockedBuilderSecretName(key: string, extra?: readonly RegExp[]): boolean {
  if (BUILDER_BLOCKED_PROD_SECRET_PATTERNS.some(re => re.test(key))) return true;
  if (extra && extra.some(re => re.test(key))) return true;
  return false;
}

/**
 * Copies a record while removing any Production deploy secret keys.
 * Returns both the sanitized map and the sorted list of stripped key names.
 */
export function stripBuilderProdSecrets<T>(
  record: Readonly<Record<string, T>> | undefined,
  extra?: readonly RegExp[],
): { readonly clean: Record<string, T>; readonly stripped: string[] } {
  const clean: Record<string, T> = {};
  const stripped: string[] = [];
  if (!record) return { clean, stripped };
  for (const [key, value] of Object.entries(record)) {
    if (isBlockedBuilderSecretName(key, extra)) {
      stripped.push(key);
    } else {
      clean[key] = value;
    }
  }
  stripped.sort();
  return { clean, stripped };
}

/**
 * Checks whether a permission list explicitly grants a Plane 2 `platform.*`
 * permission. Deliberately ignores bare wildcard `*` so Plane 1 wildcard roles
 * can never escalate into Plane 2 platform evolution or deployment.
 */
export function hasExplicitPlatformPermission(permissions: readonly string[], required: PlatformPermission): boolean {
  const target = required.toLowerCase();
  for (const raw of permissions) {
    const p = raw.trim().toLowerCase();
    if (p === target || p === 'platform.*') return true;
  }
  return false;
}

/**
 * Enforces the Plane 1 -> Plane 2 security wall on a caller principal:
 * - Rejects unauthenticated callers (`401`).
 * - Rejects external `party` principals and any principal stamped `claims.plane === 'product'` (`403 plane_escalation_forbidden`).
 * - Rejects all `agent` principals lacking `claims.plane === 'platform'` (`403 plane_escalation_forbidden`).
 * - Enforces human-admin-only execution (`kind === 'user'`) for `platform.deploy` and `platform.rollback` (`403 human_admin_required`).
 * - Requires an explicit `platform.*` permission grant (never satisfied by bare `*`).
 */
export function requirePlane2Caller(
  principal: Principal | null | undefined,
  required: PlatformPermission,
  options?: { readonly allowPlatformAgent?: boolean },
): Principal {
  if (!principal) {
    throw new PlaneEscalationError(401, 'unauthenticated', 'Plane 2 operation requires an authenticated principal');
  }
  if (principal.kind === 'party') {
    throw new PlaneEscalationError(403, 'plane_escalation_forbidden', 'external party principals cannot access Plane 2');
  }
  const claimedPlane = typeof principal.claims?.plane === 'string' ? principal.claims.plane : undefined;
  if (claimedPlane === 'product') {
    throw new PlaneEscalationError(403, 'plane_escalation_forbidden', 'Plane 1 product principals cannot escalate to Plane 2');
  }
  const humanOnly = required === PLATFORM_PERMISSIONS.deploy || required === PLATFORM_PERMISSIONS.rollback;
  if (principal.kind === 'agent') {
    if (humanOnly || options?.allowPlatformAgent === false) {
      throw new PlaneEscalationError(
        403,
        'human_admin_required',
        `${required} requires an explicit human admin principal; agents cannot deploy or roll back`,
      );
    }
    if (claimedPlane !== 'platform') {
      throw new PlaneEscalationError(
        403,
        'plane_escalation_forbidden',
        'agent principal without Plane 2 platform plane claim cannot access Plane 2',
      );
    }
  }
  if (!hasExplicitPlatformPermission(principal.permissions, required)) {
    throw new PlaneEscalationError(403, 'forbidden', `Plane 2 operation requires explicit ${required} permission`);
  }
  return principal;
}
