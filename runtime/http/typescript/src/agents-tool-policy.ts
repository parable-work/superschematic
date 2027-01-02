import type { AgentsOptions, AgentSandboxTool, Autonomy, OperationClass } from './agents.js';
import { isEphemeralCredentialRef } from './agent-actions.js';
import { enableInternetOf, enableNodeScriptOf, profileOf, toolSurfaceOf, vfsConfigOf } from './agents-limits.js';
import { isToolAllowed, matchesToolPattern } from './providers/tool-pattern.js';

type Values = Record<string, unknown>;

export const DEFAULT_HYBRID_DIRECT_TOOLS = [
  'propose_approval',
  'request_action',
  'message_user',
  'report_to_coordinator',
  'browser',
  'await_subagents',
] as const;

const NETWORK_LOCAL_TOOLS = new Set(['fetch', 'web_fetch', 'web_search', 'places_search', 'http_fetch', 'http_request', 'browser', 'playwright']);
const CODING_LOCAL_TOOLS = new Set(['read', 'bash', 'edit', 'write', 'grep', 'find', 'ls']);
const BROWSER_PROFILE_TOOLS = new Set(['read', 'ls', 'browser', 'playwright', 'fetch', 'web_fetch', 'web_search', 'places_search', 'http_fetch', 'http_request']);
const CREDENTIALED_PROFILE_TOOLS = new Set(['browser', 'playwright', 'fetch', 'web_fetch', 'web_search', 'places_search', 'http_fetch', 'http_request']);

const VFS_CODE_TOOL_NAMES = new Set([
  'read_file',
  'write_file',
  'edit_file',
  'run_ts',
  'save_script',
  'delete_script',
  'vfs_read_file',
  'vfs_write_file',
  'vfs_edit_file',
  'vfs_run_ts',
  'vfs_save_script',
  'vfs_delete_script',
]);

export const LOCAL_TOOL_POLICY: Readonly<Record<string, { readonly class: OperationClass; readonly untrusted: boolean }>> = {
  read: { class: 'read', untrusted: false },
  read_file: { class: 'read', untrusted: false },
  vfs_read_file: { class: 'read', untrusted: false },
  grep: { class: 'read', untrusted: false },
  find: { class: 'read', untrusted: false },
  ls: { class: 'read', untrusted: false },
  vfs_bash: { class: 'read', untrusted: false },
  run_script: { class: 'read', untrusted: false },
  run_ts: { class: 'read', untrusted: false },
  vfs_run_ts: { class: 'read', untrusted: false },
  vfs_write_file: { class: 'read', untrusted: false },
  vfs_edit_file: { class: 'read', untrusted: false },
  save_script: { class: 'read', untrusted: false },
  delete_script: { class: 'read', untrusted: false },
  vfs_save_script: { class: 'read', untrusted: false },
  vfs_delete_script: { class: 'read', untrusted: false },
  fetch: { class: 'read', untrusted: true },
  web_fetch: { class: 'read', untrusted: true },
  web_search: { class: 'read', untrusted: true },
  places_search: { class: 'read', untrusted: true },
  http_fetch: { class: 'read', untrusted: true },
  http_request: { class: 'internalWrite', untrusted: true },
  browser: { class: 'internalWrite', untrusted: true },
  playwright: { class: 'internalWrite', untrusted: true },
  bash: { class: 'internalWrite', untrusted: false },
  write: { class: 'internalWrite', untrusted: false },
  write_file: { class: 'internalWrite', untrusted: false },
  edit: { class: 'internalWrite', untrusted: false },
  edit_file: { class: 'internalWrite', untrusted: false },
};

function isVfsCodeModeEnabled(definition: Values | null | undefined, options?: Pick<AgentsOptions, 'toolSurface'>): boolean {
  if (toolSurfaceOf(definition, options) === 'mcp') return false;
  const cm = vfsConfigOf(definition)?.codeMode;
  if (cm === true) return true;
  if (cm && typeof cm === 'object') return cm.enabled !== false;
  return false;
}

export function isVfsCodeToolForDefinition(
  definition: Values,
  name: string,
  options?: Pick<AgentsOptions, 'toolSurface'>
): boolean {
  if (!isVfsCodeModeEnabled(definition, options)) return false;
  return VFS_CODE_TOOL_NAMES.has(name);
}

export function hybridDirectToolsOf(definition: Values | null | undefined): readonly string[] {
  const cfg = vfsConfigOf(definition);
  if (cfg && Array.isArray(cfg.hybridDirectTools)) return cfg.hybridDirectTools;
  return DEFAULT_HYBRID_DIRECT_TOOLS;
}

function isToolExplicitlyDenied(allowlist: readonly string[] | null | undefined, name: string): boolean {
  if (!allowlist) return false;
  for (const raw of allowlist) {
    const entry = String(raw).trim();
    if (entry.startsWith('!') && matchesToolPattern(entry.slice(1), name)) return true;
  }
  return false;
}

export function isVfsBashToolForDefinition(
  definition: Values,
  name: string,
  options?: Pick<AgentsOptions, 'toolSurface'>
): boolean {
  if (toolSurfaceOf(definition, options) === 'mcp') return false;
  if (name === 'vfs_bash') return true;
  if (name === 'bash' && !hasBashCapability(definition)) return true;
  return false;
}

export function hasBashCapability(definition: Values): boolean {
  const toolsList = Array.isArray(definition.tools) ? (definition.tools as unknown[]).map(String) : null;
  if (profileOf(definition) === 'coding') return isToolAllowed(toolsList, 'bash');
  // Never let a broad wildcard like `*` implicitly enable bash outside the `coding` profile.
  return Boolean(toolsList && toolsList.includes('bash') && isToolAllowed(toolsList, 'bash'));
}

export function hasScriptCapability(definition: Values, options?: Pick<AgentsOptions, 'enableNodeScript'>): boolean {
  if (enableNodeScriptOf(definition, options)) return true;
  const toolsList = Array.isArray(definition.tools) ? (definition.tools as unknown[]).map(String) : null;
  // Never let a broad wildcard like `*` implicitly enable isolated script execution.
  return Boolean(toolsList && toolsList.includes('run_script') && isToolAllowed(toolsList, 'run_script'));
}

export function urlMatchesSite(url: URL, site: string): boolean {
  const trimmed = site.trim();
  if (!trimmed) return false;
  if (/^https?:\/\//iu.test(trimmed)) {
    try {
      return url.origin === new URL(trimmed).origin;
    } catch {
      return false;
    }
  }
  return url.hostname.toLowerCase() === trimmed.toLowerCase();
}

export function localToolAllowed(
  definition: Values,
  name: string,
  options?: Pick<AgentsOptions, 'toolSurface' | 'enableNodeScript'>
): boolean {
  const list = definition.tools as string[] | null | undefined;
  const surface = toolSurfaceOf(definition, options);
  if (name === 'run_script') {
    if (isToolExplicitlyDenied(list, 'run_script')) return false;
    const profile = profileOf(definition);
    return Boolean((profile === 'readonly' || profile === 'coding') && enableNodeScriptOf(definition, options));
  }
  if (name === 'vfs_bash') {
    return surface !== 'mcp' && !isToolExplicitlyDenied(list, 'vfs_bash');
  }
  if (name === 'bash' && surface !== 'mcp' && !hasBashCapability(definition)) {
    return !isToolExplicitlyDenied(list, 'bash');
  }
  if (isVfsCodeToolForDefinition(definition, name, options)) {
    return !isToolExplicitlyDenied(list, name);
  }
  if (!isToolAllowed(list, name)) return false;
  if (NETWORK_LOCAL_TOOLS.has(name) && !enableInternetOf(definition)) return false;
  const profile = profileOf(definition);
  if (profile === 'mcp-only') return false;
  if (profile === 'readonly') {
    const known = LOCAL_TOOL_POLICY[name];
    return Boolean(known && known.class === 'read' && !known.untrusted);
  }
  if (profile === 'coding') {
    if (CODING_LOCAL_TOOLS.has(name)) return true;
    return NETWORK_LOCAL_TOOLS.has(name) && enableInternetOf(definition);
  }
  if (profile === 'browser') return BROWSER_PROFILE_TOOLS.has(name);
  if (profile === 'credentialed') return CREDENTIALED_PROFILE_TOOLS.has(name);
  return true;
}

export function resolveLocalToolPolicy(
  name: string,
  args: Readonly<Record<string, unknown>>,
  sandboxTool?: AgentSandboxTool,
  clientUntrusted?: boolean
): { readonly class: OperationClass; readonly mode?: Autonomy; readonly untrusted: boolean } {
  const lower = name.trim().toLowerCase();
  const known = LOCAL_TOOL_POLICY[lower];
  let cls: OperationClass = sandboxTool?.class ?? known?.class ?? 'internalWrite';
  let untrusted = Boolean(sandboxTool?.untrusted || known?.untrusted || clientUntrusted);
  const rawRef = String(args.ref ?? args.credentialRef ?? args.credential ?? '').trim();
  const usesEphemeral = isEphemeralCredentialRef(rawRef);

  // HTTP fetches with non-idempotent methods remain writes; ephemeral secret requests classify as moneyMovement.
  if (lower === 'fetch' || lower === 'web_fetch' || lower === 'http_fetch' || lower === 'http_request' || lower === 'credential_fetch') {
    untrusted = true;
    if (usesEphemeral) {
      cls = 'moneyMovement';
    } else if (typeof args.method === 'string') {
      const method = args.method.trim().toUpperCase();
      if (method && method !== 'GET' && method !== 'HEAD' && method !== 'OPTIONS') cls = 'internalWrite';
    }
  } else if (lower === 'browser' || lower === 'playwright' || lower.startsWith('browser_') || lower.startsWith('playwright_')) {
    untrusted = true;
    const action = (
      typeof args.action === 'string' && args.action.trim()
        ? args.action.trim().toLowerCase()
        : lower.includes('_')
          ? lower.slice(lower.indexOf('_') + 1)
          : ''
    );
    if (action === 'submit' || action === 'checkout' || action === 'fill_card') {
      cls = 'moneyMovement';
    } else if (
      action === 'navigate' ||
      action === 'extract_text' ||
      action === 'read' ||
      action === 'snapshot' ||
      action === 'screenshot' ||
      action === 'get_text' ||
      action === 'wait_for' ||
      action === 'scroll' ||
      action === 'get_url' ||
      action === 'list_frames'
    ) {
      cls = 'read';
    } else {
      cls = 'internalWrite';
    }
  }
  return {
    class: cls,
    ...(sandboxTool?.mode ? { mode: sandboxTool.mode } : {}),
    untrusted,
  };
}
