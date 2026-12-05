import type { Revealable } from '../secret.js';

/*
The sandbox provider (D159): where an agent run's instance runs (D158).
The dispatcher starts a fresh instance per run with the run's token, the
MCP URL and the credential references, and cancels it when the run stops;
only what the instance wrote through the API outlives it. A provider for a
container platform, a VM service or a local process implements it.
*/

/** Per-agent capability profile governing local tools, egress defaults, and credential isolation. */
export type CapabilityProfile = 'mcp-only' | 'readonly' | 'coding' | 'browser' | 'credentialed';

export const CAPABILITY_PROFILES: readonly CapabilityProfile[] = ['mcp-only', 'readonly', 'coding', 'browser', 'credentialed'];

/** Container sizing tier for sandbox execution. */
export type SandboxSize = 'lite' | 'standard-1' | 'standard-2';

export const SANDBOX_SIZES: readonly SandboxSize[] = ['lite', 'standard-1', 'standard-2'];

/** Default resource limits per container sizing tier. */
export const SANDBOX_SIZE_LIMITS: Readonly<Record<SandboxSize, { readonly memoryMb: number; readonly cpuSeconds: number }>> = {
  lite: { memoryMb: 512, cpuSeconds: 120 },
  'standard-1': { memoryMb: 2048, cpuSeconds: 600 },
  'standard-2': { memoryMb: 4096, cpuSeconds: 1200 },
};

/** Default outbound internet policy for each capability profile when not explicitly overridden. */
export function defaultInternetForProfile(profile: CapabilityProfile | null | undefined): boolean {
  return profile === 'browser' || profile === 'credentialed';
}

/** What one run's instance gets. */
export interface SandboxSpec {
  /** The run the instance serves, which its records name. */
  readonly runId: string;
  /** What the instance runs: an image for a container platform, a program for a local process. */
  readonly image?: string;
  readonly command?: readonly string[];
  /** Plain settings: the MCP URL, the definition's version. */
  readonly env?: Readonly<Record<string, string>>;
  /** Secrets the instance reads, the run token among them, which the provider passes without logging. */
  readonly secrets?: Readonly<Record<string, Revealable<string>>>;
  /** Capability profile controlling which local tools and isolation boundaries apply. */
  readonly capabilityProfile?: CapabilityProfile;
  /** Whether outbound internet egress (beyond AGENT_ENDPOINT) is allowed for this instance. */
  readonly enableInternet?: boolean;
  /** Container sizing tier (e.g., 'lite' for MCP agents, 'standard-1' for Playwright/builds). */
  readonly size?: SandboxSize;
  /** Limits the provider enforces. */
  readonly limits?: {
    readonly wallSeconds?: number;
    readonly cpuSeconds?: number;
    readonly memoryMb?: number;
  };
}

/** A started instance. */
export interface SandboxInstance {
  readonly id: string;
  readonly startedAt: Date;
}

export type SandboxState = 'starting' | 'running' | 'succeeded' | 'failed' | 'cancelled';

/** Where an instance stands. */
export interface SandboxStatus {
  readonly id: string;
  readonly state: SandboxState;
  readonly exitCode?: number;
  readonly detail?: string;
}

/** What an instance cost so far, for the Budget behaviour (D104). */
export interface SandboxCost {
  readonly id: string;
  readonly wallSeconds: number;
  readonly cpuSeconds: number;
  /** The amount the platform charges, when it says, as a decimal string. */
  readonly amount?: { readonly value: string; readonly currency: string };
}

/** A sandbox provider. */
export interface SandboxProvider {
  start(spec: SandboxSpec): Promise<SandboxInstance>;
  /** Stops the instance; cancelling one that has stopped does nothing. */
  cancel(id: string): Promise<void>;
  status(id: string): Promise<SandboxStatus>;
  cost(id: string): Promise<SandboxCost>;
}

/** Current wire protocol version for RemoteAgentLauncher handoffs (#930). */
export const REMOTE_AGENT_PROTOCOL_VERSION = 1;

/** Digest-pinned container image pattern: `<ref>@sha256:<64 hex chars>` (#930). */
const DIGEST_PINNED_IMAGE = /^[^\s@]+@sha256:[0-9a-f]{64}$/u;

/** Validates that a container image reference is digest-pinned (`@sha256:...`). */
export function isDigestPinnedImage(image: string): boolean {
  return DIGEST_PINNED_IMAGE.test(image);
}

/** What a one-way remote agent launch receives (#930). */
export interface RemoteAgentLaunchSpec {
  /** Protocol version negotiated before launch; unknown versions fail closed. */
  readonly protocolVersion: number;
  /** Logical agent identity used for single-instance convergence. */
  readonly agentId: string;
  /** Run record id being launched. */
  readonly runId: string;
  /** Optional caller-supplied attempt identifier; launcher generates one when omitted. */
  readonly attemptId?: string;
  /** Container image (must be digest-pinned for container substrates such as Kubernetes). */
  readonly image?: string;
  /** Command and arguments for process/container execution. */
  readonly command?: readonly string[];
  /** Non-secret bootstrap environment (e.g. AGENT_ENDPOINT, AGENT_RUN_ID). Never holds raw secrets. */
  readonly env?: Readonly<Record<string, string>>;
  /**
   * Bootstrap secrets (e.g. AGENT_RUN_TOKEN). Must be delivered via immutable per-attempt
   * secret mechanisms and never logged or persisted in plaintext config/args/state.
   */
  readonly secrets?: Readonly<Record<string, Revealable<string>>>;
  /** Optional inactivity self-reap timeout in seconds. */
  readonly idleShutdownSeconds?: number;
  /** Mandatory substrate-level hard TTL backstop in seconds (e.g. K8s activeDeadlineSeconds). */
  readonly maxLifetimeSeconds: number;
  /** When true, concurrent launches for the same agentId converge to one live body. */
  readonly singleInstance: boolean;
  /** Optional resource limits. */
  readonly limits?: {
    readonly cpuSeconds?: number;
    readonly memoryMb?: number;
  };
}

/** Result of a one-way remote agent launch handoff (#930). */
export interface RemoteAgentLaunchResult {
  readonly attemptId: string;
  /** True when an existing live body for agentId satisfied the launch (no duplicate spawned). */
  readonly converged: boolean;
}

/**
 * Optional one-way remote substrate provider (zero backchannel after launch, #930).
 * Once launched, status flows via Presence heartbeats and steering/stop via Lease directives.
 */
export interface RemoteAgentLauncher {
  /** Protocol version negotiated before launch; unknown versions fail closed. */
  readonly protocolVersion: number;
  /**
   * One-way idempotent handoff. Must:
   * - Fail closed without launching compute when spec.protocolVersion !== this.protocolVersion.
   * - Converge concurrent launches for the same agentId to a single live body when singleInstance=true.
   * - Deliver secrets via immutable per-attempt secret mechanisms (never plaintext config/args/logs).
   * - Enforce maxLifetimeSeconds as a substrate-level backstop TTL.
   */
  launch(spec: RemoteAgentLaunchSpec): Promise<RemoteAgentLaunchResult>;
}

/** Error raised when a RemoteAgentLaunchSpec fails fail-closed validation (#930). */
export class RemoteAgentLaunchError extends Error {
  readonly code: 'unsupported_protocol' | 'invalid_spec' | 'unpinned_image';
  constructor(code: 'unsupported_protocol' | 'invalid_spec' | 'unpinned_image', message: string) {
    super(message);
    this.name = 'RemoteAgentLaunchError';
    this.code = code;
  }
}

/**
 * Fail-closed validation shared by RemoteAgentLauncher implementations (#930).
 * Always call before creating any secret or launching any compute.
 */
export function validateRemoteAgentLaunchSpec(
  spec: RemoteAgentLaunchSpec,
  supportedProtocolVersion: number = REMOTE_AGENT_PROTOCOL_VERSION,
  options?: { readonly requireDigestPinnedImage?: boolean }
): void {
  if (!Number.isInteger(spec.protocolVersion) || spec.protocolVersion !== supportedProtocolVersion) {
    throw new RemoteAgentLaunchError(
      'unsupported_protocol',
      `unsupported remote agent protocolVersion ${String(spec.protocolVersion)}; launcher supports ${supportedProtocolVersion}`
    );
  }
  if (!spec.agentId || !spec.agentId.trim()) {
    throw new RemoteAgentLaunchError('invalid_spec', 'remote agent launch requires a non-empty agentId');
  }
  if (!spec.runId || !spec.runId.trim()) {
    throw new RemoteAgentLaunchError('invalid_spec', 'remote agent launch requires a non-empty runId');
  }
  if (typeof spec.maxLifetimeSeconds !== 'number' || !Number.isFinite(spec.maxLifetimeSeconds) || spec.maxLifetimeSeconds <= 0) {
    throw new RemoteAgentLaunchError(
      'invalid_spec',
      'remote agent launch requires a positive maxLifetimeSeconds as a mandatory substrate TTL backstop'
    );
  }
  if (spec.idleShutdownSeconds !== undefined && (!Number.isFinite(spec.idleShutdownSeconds) || spec.idleShutdownSeconds <= 0)) {
    throw new RemoteAgentLaunchError('invalid_spec', 'idleShutdownSeconds must be a positive number when set');
  }
  if (options?.requireDigestPinnedImage) {
    if (!spec.image || !isDigestPinnedImage(spec.image)) {
      throw new RemoteAgentLaunchError(
        'unpinned_image',
        `remote container image must be digest-pinned (<repo>@sha256:<64-hex>), got ${JSON.stringify(spec.image ?? '')}`
      );
    }
  }
}
