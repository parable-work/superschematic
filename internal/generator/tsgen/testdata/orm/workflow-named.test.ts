// fixture-workflow-named-db's tables end to end (#817): an issue whose
// status is a Workflow bound to its team's named states, each a TeamState
// whose category is one of the Workflow's states. TestWorkflowNamedEndToEnd
// generates the package, type-checks it, applies the generated SQLite DDL
// and runs these cases on bun:sqlite, through the HTTP runtime's adapter
// over the layout orm.ts embeds (fixtureWorkflowNamedDbRules), the path a
// server's routes take. So the generator's layout, its DDL and the adapter
// are held to the core's named states: a transition to a named state moves
// the status to its category and sets the relation in one command; a move
// between two of one category sets the relation alone; to alone takes the
// category's first by position, or none; another team's named state, and
// an update of the relation, are refused; a create may name a named state
// of the initial state's category, and one of another category is refused.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { initSync } from '@superschematic/rules';
import { execute, readRow, runCreate, runUpdate, sqliteRulesStore, type CoreCaller, type RulesHost } from '@superschematic/http-runtime/d1';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { fixtureWorkflowNamedDbRules as layout } from './orm';
import { alice } from './harness';

/** A refusal's code and veto, as the adapter throws it. */
interface Refused {
  readonly code?: string;
  readonly vetoCode?: string;
  readonly text: string;
}

async function refusalOf(run: Promise<unknown>): Promise<Refused> {
  try {
    await run;
  } catch (error) {
    type Details = { vetoCode?: string };
    const e = error as { code?: string; message?: string; details?: Details; refusal?: { code?: string; message?: string; details?: Details } };
    const refusal = e.refusal ?? e;
    return { code: refusal.code, vetoCode: refusal.details?.vetoCode, text: `${e.message ?? ''} ${refusal.message ?? ''}` };
  }
  throw new Error('not refused');
}

const starter: CoreCaller = { subject: alice, permissions: ['issues.start'] };
const reader: CoreCaller = { subject: alice, permissions: [] };

let dir = '';
let db: SqliteDatabase;
let host: RulesHost;
const keys: Record<string, string> = {};

/** An issue's status, when it entered it, and its named state's key. */
async function issueState(key: string): Promise<{ status: unknown; enteredAt: unknown; state: unknown }> {
  const row = await readRow(host, 'Issue', key);
  return { status: row?.owned?.status?.status ?? null, enteredAt: row?.owned?.status?.enteredAt ?? null, state: row?.own?.stateId ?? null };
}

function transition(key: string, params: Record<string, unknown>, caller: CoreCaller = starter): Promise<unknown> {
  return execute(host, 'Issue', { caller, now: Date.now(), action: { kind: 'operation', key, useId: 'status', operation: 'transition', params } }).then(out => out.result);
}

beforeAll(async () => {
  dir = mkdtempSync(join(tmpdir(), 'workflow-named-'));
  const file = join(dir, 'named.db');
  const ddl = new Database(file, { create: true });
  ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
  ddl.close();
  db = openSqlite(file);
  host = { core: initSync(), layout, store: sqliteRulesStore(db) };
  // A team composes no behavior, so the core keeps no layout of it: the
  // rows are written past it.
  for (const [team, name] of [['t1', 'Core'], ['t2', 'Ops']] as const) {
    keys[team] = crypto.randomUUID();
    await db.prepare('INSERT INTO team (id, name) VALUES (?1, ?2)').bind(keys[team], name).run();
  }
  for (const [name, team, category, position] of [
    ['triage', 't1', 'backlog', 1],
    ['todoLater', 't1', 'todo', 2],
    ['todoFirst', 't1', 'todo', 1],
    ['doing', 't1', 'in_progress', 1],
    ['review', 't1', 'in_progress', 2],
    ['opsDoing', 't2', 'in_progress', 1],
  ] as const) {
    keys[name] = await runCreate(host, 'TeamState', { name, category, position, teamId: keys[team] }, reader);
  }
});

afterAll(() => {
  db?.close();
  if (dir) rmSync(dir, { recursive: true, force: true });
});

describe('named states, on bun:sqlite', () => {
  test('a transition to a named state moves the status to its category and sets the relation in one command', async () => {
    const issue = await runCreate(host, 'Issue', { title: 'Fix it', teamId: keys.t1 }, reader);
    expect(await issueState(issue)).toMatchObject({ status: 'backlog', state: null });
    expect(await transition(issue, { state: keys.todoLater })).toEqual({ from: 'backlog', to: 'todo', state: keys.todoLater });
    expect(await issueState(issue)).toMatchObject({ status: 'todo', state: keys.todoLater });
    // The move meets the transition's permission.
    expect((await refusalOf(transition(issue, { state: keys.doing }, reader))).code).toBe('forbidden');
    expect(await transition(issue, { state: keys.doing })).toEqual({ from: 'todo', to: 'in_progress', state: keys.doing });
  });

  test('a move between two named states of one category sets the relation alone', async () => {
    const issue = await runCreate(host, 'Issue', { title: 'Ship it', teamId: keys.t1 }, reader);
    await transition(issue, { to: 'todo' });
    await transition(issue, { state: keys.doing });
    const before = await issueState(issue);
    // No transition, so no permission: reader moves it.
    expect(await transition(issue, { state: keys.review }, reader)).toEqual({ from: 'in_progress', to: 'in_progress', state: keys.review });
    expect(await issueState(issue)).toEqual({ status: 'in_progress', enteredAt: before.enteredAt, state: keys.review });
    expect((await refusalOf(transition(issue, { state: keys.review }))).vetoCode).toBe('already_in_state');
  });

  test("to alone takes the category's first named state by position, or none", async () => {
    const issue = await runCreate(host, 'Issue', { title: 'Plan it', teamId: keys.t1 }, reader);
    expect(await transition(issue, { to: 'todo' })).toEqual({ from: 'backlog', to: 'todo', state: keys.todoFirst });
    expect(await transition(issue, { to: 'canceled' })).toEqual({ from: 'todo', to: 'canceled', state: null });
    expect(await issueState(issue)).toMatchObject({ status: 'canceled', state: null });
  });

  test("another team's named state and an update of the relation are refused", async () => {
    const issue = await runCreate(host, 'Issue', { title: 'Guard it', teamId: keys.t1 }, reader);
    await transition(issue, { to: 'todo' });
    expect((await refusalOf(transition(issue, { state: keys.opsDoing }))).vetoCode).toBe('named_state_foreign');
    expect((await refusalOf(runUpdate(host, 'Issue', issue, { stateId: keys.todoLater }, reader))).vetoCode).toBe('named_state_owned');
    await runUpdate(host, 'Issue', issue, { title: 'Guard it well' }, reader);
    expect(await issueState(issue)).toMatchObject({ status: 'todo', state: keys.todoFirst });
  });

  test("a create starts in a named state of the initial category alone, and one that names no state starts in the initial state", async () => {
    const plain = await runCreate(host, 'Issue', { title: 'Plain', teamId: keys.t1 }, reader);
    expect(await issueState(plain)).toMatchObject({ status: 'backlog', state: null });
    const triaged = await runCreate(host, 'Issue', { title: 'Sort it', teamId: keys.t1, stateId: keys.triage }, reader);
    expect(await issueState(triaged)).toMatchObject({ status: 'backlog', state: keys.triage });
    // Another category is refused, whether or not a transition from the
    // initial state leads to it, and whatever the caller holds.
    for (const state of [keys.todoLater, keys.review]) {
      expect((await refusalOf(runCreate(host, 'Issue', { title: 'Rush it', teamId: keys.t1, stateId: state }, starter))).vetoCode).toBe('named_state_not_initial');
    }
  });
});
