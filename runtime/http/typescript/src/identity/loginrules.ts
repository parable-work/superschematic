/*
The login field's own Validate rules (#1035), the descriptor's
user.loginRules: the length of a login in characters and the pattern it
matches. A store holds the scalar's parse of a login to them before it
writes one, as the column's CHECK does in Postgres. A login it only looks
up is not held to them, so a user whose login an earlier schema took still
signs in.

The pattern is RE2 syntax, which this runtime holds no translator for, so
the descriptor carries it as a RegExp too (patternJavaScript), which the
build writes with the translator the generated validators' patterns go
through.
*/

/** The descriptor's user.loginRules. */
export interface LoginRules {
  readonly minLength?: number;
  readonly maxLength?: number;
  /** The schema's pattern, RE2 syntax, which the Go and Rust stores compile. */
  readonly pattern?: string;
  /** pattern as a RegExp that matches what RE2 matches: what this store compiles. */
  readonly patternJavaScript?: { readonly source: string; readonly flags: string };
}

/** Why the rules refuse a login, or null when they take it. */
export type LoginRuleCheck = (login: string) => string | null;

const MEMBERS = ['minLength', 'maxLength', 'pattern', 'patternJavaScript'];

function length(value: unknown, member: string): number | undefined {
  if (value === undefined) return undefined;
  if (typeof value !== 'number' || !Number.isSafeInteger(value) || value < 0) {
    throw new Error(`user.loginRules.${member} must be a whole number, 0 or more`);
  }
  return value;
}

/**
 * Reads the descriptor's user.loginRules, undefined for none, into the
 * check a store runs. It throws for a member it does not know, a length
 * that is no whole number from 0, a minimum above the maximum, a pattern
 * without its JavaScript form or the other way round, and a pattern that
 * does not compile.
 */
export function compileLoginRules(rules: unknown): LoginRuleCheck {
  if (rules === undefined || rules === null) return () => null;
  if (typeof rules !== 'object' || Array.isArray(rules)) throw new Error('user.loginRules must be an object');
  const r = rules as Record<string, unknown>;
  for (const member of Object.keys(r)) {
    if (!MEMBERS.includes(member)) throw new Error(`unknown member user.loginRules.${member}`);
  }
  const min = length(r.minLength, 'minLength');
  const max = length(r.maxLength, 'maxLength');
  if (min !== undefined && max !== undefined && min > max) throw new Error('user.loginRules.minLength is above maxLength');
  if ((r.pattern === undefined) !== (r.patternJavaScript === undefined)) {
    throw new Error('user.loginRules.pattern and patternJavaScript are present together or not at all');
  }
  let pattern: RegExp | undefined;
  if (r.pattern !== undefined) {
    if (typeof r.pattern !== 'string' || r.pattern === '') throw new Error('user.loginRules.pattern must be a string that is not empty');
    const js = r.patternJavaScript;
    if (typeof js !== 'object' || js === null || Array.isArray(js)) throw new Error('user.loginRules.patternJavaScript must be an object');
    const { source, flags, ...rest } = js as Record<string, unknown>;
    if (Object.keys(rest).length > 0) throw new Error(`unknown member user.loginRules.patternJavaScript.${Object.keys(rest)[0]}`);
    if (typeof source !== 'string' || source === '') throw new Error('user.loginRules.patternJavaScript.source must be a string that is not empty');
    if (typeof flags !== 'string') throw new Error('user.loginRules.patternJavaScript.flags must be a string');
    // No g or y: a RegExp with either keeps its place between tests.
    if (!/^[imsuv]*$/.test(flags)) throw new Error(`user.loginRules.patternJavaScript.flags ${JSON.stringify(flags)} are not flags of a test`);
    try {
      pattern = new RegExp(source, flags);
    } catch (error) {
      throw new Error(`user.loginRules.patternJavaScript: ${(error as Error).message}`);
    }
  }
  return login => {
    // Code points, as every validator counts a length.
    const count = min !== undefined || max !== undefined ? [...login].length : 0;
    if (min !== undefined && count < min) return `the login must be at least ${min} characters`;
    if (max !== undefined && count > max) return `the login must be at most ${max} characters`;
    if (pattern !== undefined && !pattern.test(login)) return 'the login does not match the pattern its schema declares';
    return null;
  };
}
