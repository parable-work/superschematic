/** Matches a tool name against an exact name or `*` wildcard pattern (e.g. `tasks.*`, `calendar.*`, `services.read`). */
export function matchesToolPattern(pattern: string, name: string): boolean {
  const trimmed = pattern.trim();
  if (!trimmed) return false;
  if (trimmed === '*') return true;
  if (!trimmed.includes('*')) return trimmed === name;
  const escaped = trimmed.replace(/[.+?^${}()|[\]\\]/gu, '\\$&').replace(/\*/gu, '.*');
  return new RegExp(`^${escaped}$`, 'u').test(name);
}

/**
 * Evaluates a per-agent tool allowlist supporting exact names, `*` area/prefix wildcards
 * (`tasks.*`, `calendar.*`), and `!` negation exclusions (`['tasks.*', '!tasks.delete']`).
 * When allowlist is null/undefined, all tools are permitted.
 */
export function isToolAllowed(allowlist: readonly string[] | null | undefined, name: string): boolean {
  if (!allowlist) return true;
  const positives: string[] = [];
  const negatives: string[] = [];
  for (const raw of allowlist) {
    const entry = String(raw).trim();
    if (!entry) continue;
    if (entry.startsWith('!')) negatives.push(entry.slice(1));
    else positives.push(entry);
  }
  if (negatives.some(pattern => matchesToolPattern(pattern, name))) return false;
  if (positives.length === 0) return true;
  return positives.some(pattern => matchesToolPattern(pattern, name));
}
