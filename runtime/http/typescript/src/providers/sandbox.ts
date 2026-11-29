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
