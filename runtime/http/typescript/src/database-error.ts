/*
What a database says of a statement it refused, on Postgres and on SQLite
alike: the routes answer by it, and the repositories tell a row that breaks a
@check by it.
*/

/** A Postgres error, as the driver throws one: its SQLSTATE, and the words it has for the row, the columns, the constraint, and the message. */
export interface DatabaseError {
  readonly code: string;
  readonly detail?: string;
  readonly column?: string;
  readonly constraint?: string;
  readonly message?: string;
}

/** The SQLSTATEs the handlers answer: a unique key held, a foreign key that names no row, a null a column does not take, a @fenced or @stateMachine check refusal, and an RLS insufficient_privilege refusal. */
export const UNIQUE_VIOLATION = '23505';
export const FOREIGN_KEY_VIOLATION = '23503';
export const NOT_NULL_VIOLATION = '23502';
export const CHECK_VIOLATION = '23514';
export const INSUFFICIENT_PRIVILEGE = '42501';

const SQLSTATE = /^[0-9A-Z]{5}$/u;

/** The SQLite constraint messages mapped onto Postgres's SQLSTATEs so table routes handle both dialects alike. */
const SQLITE_CONSTRAINTS: readonly { readonly words: string; readonly code: string }[] = [
  { words: 'UNIQUE constraint failed: ', code: UNIQUE_VIOLATION },
  { words: 'NOT NULL constraint failed: ', code: NOT_NULL_VIOLATION },
  { words: 'CHECK constraint failed: ', code: CHECK_VIOLATION },
  { words: 'FOREIGN KEY constraint failed: ', code: FOREIGN_KEY_VIOLATION },
  { words: 'FOREIGN KEY constraint failed', code: FOREIGN_KEY_VIOLATION },
];

const SQLITE_STATE_GUARD_SUFFIX = ' cannot make this move: its state machine does not list it';
const SQLITE_DIRECTORY_GUARD = /(\S+) is the directory's: only the directory sync writes the row/u;

/** Parses a SQLite or D1 constraint message into a Postgres-shaped DatabaseError, or undefined for any other message. */
function sqliteDatabaseError(message: string): DatabaseError | undefined {
  // A @fenced trigger aborts with "<table>.<column> is fenced: ..." (D119);
  // map it to Postgres check_violation (23514) with <table>_<column>_fence.
  const fencedAt = message.indexOf(' is fenced:');
  if (fencedAt > 0) {
    let target = message.slice(0, fencedAt);
    const sep = Math.max(target.lastIndexOf(' '), target.lastIndexOf(':'), target.lastIndexOf('\t'), target.lastIndexOf('\n'));
    if (sep >= 0) target = target.slice(sep + 1);
    const dot = target.indexOf('.');
    if (dot > 0 && dot < target.length - 1) {
      const table = target.slice(0, dot);
      const column = target.slice(dot + 1);
      return { code: CHECK_VIOLATION, column, constraint: `${table}_${column}_fence` };
    }
  }
  // A @stateMachine guard aborts with "<table>.<column> cannot make this move: its state machine does not list it" (D118);
  // map it to Postgres check_violation (23514) with <table>_<column>_transition_guard.
  const guardAt = message.indexOf(SQLITE_STATE_GUARD_SUFFIX);
  if (guardAt > 0) {
    let target = message.slice(0, guardAt);
    const sep = Math.max(target.lastIndexOf(' '), target.lastIndexOf(':'), target.lastIndexOf('\t'), target.lastIndexOf('\n'));
    if (sep >= 0) target = target.slice(sep + 1);
    const dot = target.indexOf('.');
    if (dot > 0 && dot < target.length - 1) {
      const table = target.slice(0, dot);
      const column = target.slice(dot + 1);
      return {
        code: CHECK_VIOLATION,
        column,
        constraint: `${table}_${column}_transition_guard`,
        message: `${target}${SQLITE_STATE_GUARD_SUFFIX}`,
      };
    }
  }
  // The guard of a row the issuer's directory keeps aborts with "<table> is
  // the directory's: ..." (#1323); map it to <table>_directory_guard.
  const directory = SQLITE_DIRECTORY_GUARD.exec(message);
  if (directory) return { code: CHECK_VIOLATION, constraint: `${directory[1]}_directory_guard` };
  for (const { words, code } of SQLITE_CONSTRAINTS) {
    const at = message.indexOf(words);
    if (at < 0) continue;
    if (!words.endsWith(': ')) return { code };
    let named = message.slice(at + words.length);
    const d1 = named.indexOf(': SQLITE_CONSTRAINT');
    if (d1 >= 0) named = named.slice(0, d1);
    const paren = named.indexOf(' (');
    if (paren >= 0) named = named.slice(0, paren);
    if (code === CHECK_VIOLATION) return { code, constraint: named.trim() };
    if (named.startsWith('index ')) return { code };
    const columns: string[] = [];
    for (const part of named.split(', ')) {
      const dot = part.lastIndexOf('.');
      if (dot < 0) {
        columns.length = 0;
        break;
      }
      columns.push(part.slice(dot + 1).trim());
    }
    if (code === UNIQUE_VIOLATION) {
      return columns.length > 0 ? { code, detail: `Key (${columns.join(', ')})=(...) already exists.` } : { code };
    }
    if (code === NOT_NULL_VIOLATION) {
      return columns.length === 1 ? { code, column: columns[0] } : { code };
    }
    if (code === FOREIGN_KEY_VIOLATION) {
      return columns.length === 1 ? { code, detail: `Key (${columns[0]})=(...) is not present.`, column: columns[0] } : { code };
    }
    return { code };
  }
  return undefined;
}

/** The Postgres or SQLite constraint error an error is, or is caused by; undefined for any other. */
export function databaseError(error: unknown): DatabaseError | undefined {
  for (let candidate = error, depth = 0; candidate !== null && typeof candidate === 'object' && depth < 4; depth++) {
    const { code, detail, column, constraint, message } = candidate as {
      code?: unknown;
      detail?: unknown;
      column?: unknown;
      constraint?: unknown;
      message?: unknown;
    };
    if (typeof code === 'string' && SQLSTATE.test(code)) {
      return {
        code,
        ...(typeof detail === 'string' ? { detail } : {}),
        ...(typeof column === 'string' ? { column } : {}),
        ...(typeof constraint === 'string' ? { constraint } : {}),
        ...(typeof message === 'string' ? { message } : {}),
      };
    }
    if (typeof message === 'string') {
      const sqlite = sqliteDatabaseError(message);
      if (sqlite !== undefined) return sqlite;
    }
    candidate = (candidate as { cause?: unknown }).cause;
  }
  return undefined;
}
