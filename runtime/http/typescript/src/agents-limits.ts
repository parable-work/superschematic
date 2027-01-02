import type { AgentsOptions, AgentVfsConfig } from './agents.js';
import {
  DEFAULT_MAX_CONTEXT_RECOVERIES_PER_TURN, DEFAULT_MAX_TOKEN_RECOVERIES_PER_TURN, DEFAULT_MIN_COMPACTION_BUDGET_BYTES,
} from './agents-recovery.js';
import { DEFAULT_MAX_REPLY_REMINDERS, DEFAULT_REPLY_TOOL_NAMES, DEFAULT_STOP_MAX_REJECTIONS } from './agents-lifecycle.js';
import { DEFAULT_CORE_MAX_BYTES, DEFAULT_COLD_MAX_BYTES } from './agents-memory.js';
import { isModelEffort, isAgentPacing } from './providers/model.js';
import {
  CAPABILITY_PROFILES, defaultInternetForProfile, SANDBOX_SIZES, type CapabilityProfile, type SandboxSize,
} from './providers/sandbox.js';

type Values = Record<string, unknown>;
type Definition = Values | null | undefined;

export type AgentToolSurface = 'mcp' | 'vfs' | 'hybrid';
export const AGENT_TOOL_SURFACES: readonly AgentToolSurface[] = ['mcp', 'vfs', 'hybrid'] as const;

// Validation accepts non-negative integers, including a zero compaction budget which is
// clamped to one byte at use. Keep the recovery and lifecycle defaults with their owners.
const integerLimits = {
  maxContextRecoveriesPerTurn: { minimum: 0, fallback: DEFAULT_MAX_CONTEXT_RECOVERIES_PER_TURN },
  maxTokenRecoveriesPerTurn: { minimum: 0, fallback: DEFAULT_MAX_TOKEN_RECOVERIES_PER_TURN },
  minCompactionBudgetBytes: { minimum: 1, fallback: DEFAULT_MIN_COMPACTION_BUDGET_BYTES },
  stopMaxRejections: { minimum: 0, fallback: DEFAULT_STOP_MAX_REJECTIONS },
  maxReplyReminders: { minimum: 0, fallback: DEFAULT_MAX_REPLY_REMINDERS },
  coreMaxBytes: { minimum: 0, fallback: DEFAULT_CORE_MAX_BYTES },
  coldMaxBytes: { minimum: 0, fallback: DEFAULT_COLD_MAX_BYTES },
};

export const validatedIntegerLimits = Object.keys(integerLimits) as (keyof typeof integerLimits)[];

function positiveInt(raw: unknown): number | undefined {
  const n = Number(raw);
  return Number.isFinite(n) && n > 0 ? Math.floor(n) : undefined;
}

function names(raw: unknown): string[] {
  return Array.isArray(raw) ? raw.map(v => String(v).trim()).filter(Boolean) : [];
}

function normalized(raw: unknown): string | undefined {
  return typeof raw === 'string' ? raw.trim().toLowerCase() : undefined;
}

type ColumnLimit = 'plane' | 'capabilityProfile' | 'size' | 'toolSurface' | 'enableInternet' | 'enableNodeScript' | 'vfs'
  | 'effort' | 'pacing' | 'searchSlot' | 'canDelegateTo' | 'maxSubagentDepth' | 'maxSubagentsPerRun';

/** Resolve just the requested settings. A column overrides the legacy JSON member only
 * for settings with a column, and write validation sees the original uncoerced values. */
export class AgentLimits {
  readonly raw: Values;
  constructor(private readonly definition: Definition) {
    this.raw = (definition?.limits as Values | null) ?? {};
  }

  column(key: ColumnLimit): unknown {
    return this.definition?.[key] ?? this.raw[key];
  }

  private integer(key: keyof typeof integerLimits): number {
    const value = this.raw[key];
    const { minimum, fallback } = integerLimits[key];
    return typeof value === 'number' && Number.isFinite(value) ? Math.max(minimum, Math.floor(value)) : fallback;
  }

  get maxContextRecoveriesPerTurn() { return this.integer('maxContextRecoveriesPerTurn'); }
  get maxTokenRecoveriesPerTurn() { return this.integer('maxTokenRecoveriesPerTurn'); }
  get minCompactionBudgetBytes() { return this.integer('minCompactionBudgetBytes'); }
  get stopMaxRejections() { return this.integer('stopMaxRejections'); }
  get maxReplyReminders() { return this.integer('maxReplyReminders'); }

  memory(defaults?: AgentsOptions['memory']) {
    // Preserve explicit byte limits and option-level overrides on older definitions.
    return {
      coreMaxBytes: typeof this.raw.coreMaxBytes === 'number' ? this.raw.coreMaxBytes : defaults?.coreMaxBytes ?? integerLimits.coreMaxBytes.fallback,
      coldMaxBytes: typeof this.raw.coldMaxBytes === 'number' ? this.raw.coldMaxBytes : defaults?.coldMaxBytes ?? integerLimits.coldMaxBytes.fallback,
    };
  }

  get warmHoldSeconds() {
    const value = this.raw.warmHoldSeconds;
    return typeof value === 'number' && Number.isFinite(value) ? Math.max(0, Math.floor(value)) : 0;
  }

  get canDelegateTo() {
    const allow = this.column('canDelegateTo');
    return Array.isArray(allow) ? [...new Set(allow.map(v => String(v ?? '').trim()).filter(Boolean))] : [];
  }
  get maxSubagentDepth() { return positiveInt(this.column('maxSubagentDepth')) ?? 0; }
  get maxSubagentsPerRun() { return positiveInt(this.column('maxSubagentsPerRun')) ?? 0; }
  get effort() {
    const raw = normalized(this.column('effort'));
    return isModelEffort(raw) ? raw : undefined;
  }
  get pacing() {
    const raw = normalized(this.column('pacing'));
    return isAgentPacing(raw) ? raw : undefined;
  }
  get maxTokens() { return positiveInt(this.raw.maxTokens); }

  // Launch defaults, optional signal budgets, and the environment value are distinct.
  get launchSeconds() { return Number(this.raw.maxSeconds ?? 3600); }
  get signalSeconds() { return positiveInt(this.raw.maxSeconds ?? this.raw.wallSeconds); }
  get signalTurns() {
    const value = this.raw.maxTurns;
    const n = Number(value);
    return value != null && Number.isFinite(n) && n >= 0 ? Math.floor(n) : undefined;
  }
  get turnsEnv() { return this.raw.maxTurns === undefined ? undefined : String(this.raw.maxTurns); }
  get maxTurns() { return this.raw.maxTurns === undefined ? undefined : Number(this.raw.maxTurns); }
  get maxSeconds() { return this.raw.maxSeconds === undefined ? undefined : Number(this.raw.maxSeconds); }
  get wallSeconds() { return this.raw.wallSeconds === undefined ? undefined : Number(this.raw.wallSeconds); }
  get cpuSeconds() { return this.raw.cpuSeconds === undefined ? undefined : Number(this.raw.cpuSeconds); }
  get memoryMb() { return this.raw.memoryMb === undefined ? undefined : Number(this.raw.memoryMb); }
  get searchSlot() { return this.column('searchSlot') as string | null | undefined; }
  get handoffTargets() { return names(this.raw.handoffTargets); }
  get replyToolNames() {
    const custom = names(this.raw.replyToolNames);
    return custom.length > 0 ? custom : DEFAULT_REPLY_TOOL_NAMES;
  }
  get allowConfirmedWrites() { return Boolean(this.raw.allowConfirmedWrites); }
  get errorReflectionHint() { return this.raw.errorReflectionHint === true; }
  get resourceSignalPrompt() {
    return typeof this.raw.resourceSignalPrompt === 'boolean' ? this.raw.resourceSignalPrompt : undefined;
  }
  get requireReply() { return this.raw.requireReply === true; }
  get reportHarnessIssues() {
    return typeof this.raw.reportHarnessIssues === 'boolean' ? this.raw.reportHarnessIssues : undefined;
  }
  get timezone() { return typeof this.raw.timezone === 'string' ? this.raw.timezone.trim() || undefined : undefined; }
}

export function agentLimitsOf(definition: Definition): AgentLimits {
  return new AgentLimits(definition);
}

export function toolSurfaceOf(definition: Values | null | undefined, options?: Pick<AgentsOptions, 'toolSurface'>): AgentToolSurface {
  const raw = agentLimitsOf(definition).column('toolSurface') ?? options?.toolSurface ?? 'mcp';
  if (typeof raw !== 'string') return 'mcp';
  const normalized = raw.trim().toLowerCase() as AgentToolSurface;
  return AGENT_TOOL_SURFACES.includes(normalized) ? normalized : 'mcp';
}

export function vfsConfigOf(definition: Values | null | undefined): AgentVfsConfig | undefined {
  const raw = agentLimitsOf(definition).column('vfs');
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return undefined;
  const rec = raw as Values;
  const out: Record<string, unknown> = {};
  if (rec.mode === 'thin' || rec.mode === 'full') out.mode = rec.mode;
  if (typeof rec.maxInlineChars === 'number' && Number.isFinite(rec.maxInlineChars) && rec.maxInlineChars >= 1) {
    out.maxInlineChars = Math.floor(rec.maxInlineChars);
  }
  if (typeof rec.maxTmpBytes === 'number' && Number.isFinite(rec.maxTmpBytes) && rec.maxTmpBytes >= 1) {
    out.maxTmpBytes = Math.floor(rec.maxTmpBytes);
  }
  if (typeof rec.maxOutputChars === 'number' && Number.isFinite(rec.maxOutputChars) && rec.maxOutputChars >= 1) {
    out.maxOutputChars = Math.floor(rec.maxOutputChars);
  }
  if (Array.isArray(rec.hybridDirectTools)) {
    out.hybridDirectTools = (rec.hybridDirectTools as unknown[])
      .map(v => (typeof v === 'string' ? v.trim() : ''))
      .filter(Boolean);
  }
  if (typeof rec.checklist === 'boolean') out.checklist = rec.checklist;
  if (typeof rec.enableFetchText === 'boolean') out.enableFetchText = rec.enableFetchText;
  if (typeof rec.codeMode === 'boolean') {
    out.codeMode = rec.codeMode;
  } else if (rec.codeMode && typeof rec.codeMode === 'object' && !Array.isArray(rec.codeMode)) {
    const cm = rec.codeMode as Values;
    const cmOut: Record<string, unknown> = {};
    if (typeof cm.enabled === 'boolean') cmOut.enabled = cm.enabled;
    if (typeof cm.maxApiCalls === 'number' && Number.isFinite(cm.maxApiCalls) && cm.maxApiCalls >= 1) {
      cmOut.maxApiCalls = Math.floor(cm.maxApiCalls);
    }
    if (typeof cm.maxWriteCalls === 'number' && Number.isFinite(cm.maxWriteCalls) && cm.maxWriteCalls >= 0) {
      cmOut.maxWriteCalls = Math.floor(cm.maxWriteCalls);
    }
    if (typeof cm.maxConcurrentApiCalls === 'number' && Number.isFinite(cm.maxConcurrentApiCalls) && cm.maxConcurrentApiCalls >= 1) {
      cmOut.maxConcurrentApiCalls = Math.floor(cm.maxConcurrentApiCalls);
    }
    if (typeof cm.timeoutMs === 'number' && Number.isFinite(cm.timeoutMs) && cm.timeoutMs >= 250) {
      cmOut.timeoutMs = Math.floor(cm.timeoutMs);
    }
    if (typeof cm.memoryLimitMb === 'number' && Number.isFinite(cm.memoryLimitMb) && cm.memoryLimitMb >= 4) {
      cmOut.memoryLimitMb = Math.floor(cm.memoryLimitMb);
    }
    if (typeof cm.enableScripts === 'boolean') cmOut.enableScripts = cm.enableScripts;
    if (Object.keys(cmOut).length > 0) out.codeMode = cmOut;
  }
  return Object.keys(out).length > 0 ? (out as AgentVfsConfig) : undefined;
}

export function profileOf(definition: Values): CapabilityProfile | null {
  const raw = agentLimitsOf(definition).column('capabilityProfile');
  if (typeof raw !== 'string' || !raw.trim()) return null;
  const normalized = raw.trim().toLowerCase() as CapabilityProfile;
  return CAPABILITY_PROFILES.includes(normalized) ? normalized : null;
}

export function sizeOf(definition: Values): SandboxSize | null {
  const raw = agentLimitsOf(definition).column('size');
  if (typeof raw !== 'string' || !raw.trim()) return null;
  const normalized = raw.trim().toLowerCase() as SandboxSize;
  return SANDBOX_SIZES.includes(normalized) ? normalized : null;
}

export function enableInternetOf(definition: Values): boolean {
  const raw = agentLimitsOf(definition).column('enableInternet');
  if (typeof raw === 'boolean') return raw;
  const profile = profileOf(definition);
  // Explicit profile defaults apply; legacy definitions with no profile preserve unrestricted sandbox tool behavior unless opted out.
  return profile ? defaultInternetForProfile(profile) : true;
}

export function enableNodeScriptOf(definition: Values | null | undefined, options?: Pick<AgentsOptions, 'enableNodeScript'>): boolean {
  const raw = agentLimitsOf(definition).column('enableNodeScript') ?? options?.enableNodeScript;
  return raw === true;
}
