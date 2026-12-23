import { describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import { readFileSync, writeFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { HttpProblem } from '../problem.js';
import { IdentityService, mountScimRoutes, type ExternalCaller, type SqlIdentityStore } from './index';
import { databaseKinds, type DatabaseKind, type TestDatabase } from './fixture.testing';

/*
SCIM 2.0 over the users and teams an issuer's directory keeps (#1323): the
scenarios of runtime/http/testdata/scim_parity.json, whose comment states
the harness, on every database the store tests run on. SCIM_PARITY_WRITE=1
writes their answers from the first of them instead, for a reader to hold to
RFC 7643 and RFC 7644. The Rust runtime's tests/identity_scim.rs reads the
same file.
*/

const CORPUS = fileURLToPath(new URL('../../../testdata/scim_parity.json', import.meta.url));
const directoryFile = (name: string) => readFileSync(new URL(`../../../testdata/identity/directory/${name}`, import.meta.url), 'utf8');

interface Step {
  readonly name: string;
  readonly do: 'scim' | 'signIn' | 'user' | 'disable' | 'enable' | 'tick';
  readonly method?: string;
  readonly path?: string;
  readonly json?: unknown;
  readonly text?: string;
  readonly secret?: 'none' | 'wrong';
  readonly issuer?: string;
  readonly subject?: string;
  readonly email?: string;
  readonly verified?: boolean;
  readonly calls?: string;
  readonly login?: string;
  readonly called?: string;
  readonly user?: string;
  readonly seconds?: number;
  readonly save?: string;
  readonly same?: string;
  answer?: unknown;
}

interface Corpus {
  readonly comment: string;
  readonly issuer: string;
  readonly secret: string;
  readonly base: string;
  readonly scenarios: readonly { readonly name: string; readonly linkByEmail?: boolean; readonly steps: Step[] }[];
}

const corpus = JSON.parse(readFileSync(CORPUS, 'utf8')) as Corpus;

/** Runs a scenario's steps against a database of kind and gives each step's answer. */
async function run(kind: DatabaseKind, scenario: Corpus['scenarios'][number], each: (step: Step, answer: unknown) => void): Promise<void> {
  const db: TestDatabase = await kind.open(directoryFile(kind.name === 'postgres' ? 'create.sql' : 'sqlite/create.sql'));
  try {
    const store: SqlIdentityStore = db.store(directoryFile('people-db.json'));
    let now = Date.parse('2026-01-02T03:04:05.000Z');
    const service = new IdentityService({
      store,
      now: () => new Date(now),
      signIn: {
        linkByEmail: scenario.linkByEmail === true,
        directory: { issuer: corpus.issuer, secret: corpus.secret },
        authenticate: async () => null,
      },
    });
    const app = new Hono();
    mountScimRoutes(app, service);

    const saved = new Map<string, string>();
    const fill = (text: string) => text.replace(/\{\{(\w+)\}\}/gu, (_, name: string) => saved.get(name) ?? `unsaved ${name}`);
    const save = (step: Step, id: string) => {
      if (step.same !== undefined) expect(id).toBe(saved.get(step.same)!);
      saved.set(step.save!, id);
    };
    // The answer with every saved id as its name, the first one's when two
    // names are one id.
    const named = (answer: unknown): unknown => {
      let text = JSON.stringify(answer);
      for (const [name, id] of saved) text = text.replaceAll(id, `{{${name}}}`);
      return JSON.parse(text, (key, value) =>
        key === 'members' && Array.isArray(value) ? value.toSorted((a, b) => (JSON.stringify(a) < JSON.stringify(b) ? -1 : 1)) : value
      );
    };
    for (const step of scenario.steps) {
      switch (step.do) {
        case 'tick':
          now += step.seconds! * 1000;
          continue;
        case 'user': {
          const { id } = await store.createUser({ login: step.login!, name: step.called!, passwordHash: 'x', at: new Date(now) });
          save(step, id);
          continue;
        }
        case 'disable':
        case 'enable':
          await store.setDisabled(fill(step.user!), step.do === 'disable', new Date(now));
          continue;
        case 'signIn': {
          const caller: ExternalCaller = {
            issuer: step.issuer ?? corpus.issuer,
            subject: step.subject!,
            ...(step.email === undefined ? {} : { email: step.email }),
            emailVerified: step.verified === true,
            ...(step.calls === undefined ? {} : { name: step.calls }),
            permissions: [],
            claims: {},
            client: false,
            transport: 'bearer',
          };
          const answer = await service.externalUsers!.resolve(caller).catch((error: unknown) => {
            if (!(error instanceof HttpProblem)) throw error;
            return { status: error.status, detail: error.message };
          });
          each(step, named(answer));
          continue;
        }
        case 'scim': {
          const headers: Record<string, string> = { 'content-type': 'application/scim+json' };
          if (step.secret !== 'none') headers.authorization = `Bearer ${step.secret === 'wrong' ? 'another-secret-of-32-or-more-characters' : corpus.secret}`;
          const body = step.text ?? (step.json === undefined ? undefined : fill(JSON.stringify(step.json)));
          const res = await app.request(`${corpus.base}/scim/v2${fill(step.path!)}`, { method: step.method!, headers, ...(body === undefined ? {} : { body }) });
          const text = await res.text();
          const answered = text === '' ? null : (JSON.parse(text) as { id?: string });
          if (step.save !== undefined && res.status < 300) save(step, answered!.id!);
          expect(res.headers.get('content-type')).toBe(text === '' ? null : 'application/scim+json');
          each(step, named({ status: res.status, ...(res.headers.has('location') ? { location: res.headers.get('location') } : {}), body: answered }));
        }
      }
    }
  } finally {
    await db.close();
  }
}

if (process.env.SCIM_PARITY_WRITE === '1') {
  test('write the answers', async () => {
    for (const scenario of corpus.scenarios) {
      await run(databaseKinds[0]!, scenario, (step, answer) => {
        step.answer = answer;
      });
    }
    // A step to a line, so a changed answer is one line of a diff.
    const { scenarios, ...head } = corpus;
    const lines = scenarios.map(({ steps, ...scenario }) => {
      const members = Object.entries(scenario).map(([key, value]) => `      ${JSON.stringify(key)}: ${JSON.stringify(value)},\n`);
      return `    {\n${members.join('')}      "steps": [\n${steps.map(step => `        ${JSON.stringify(step)}`).join(',\n')}\n      ]\n    }`;
    });
    const members = Object.entries(head).map(([key, value]) => `  ${JSON.stringify(key)}: ${JSON.stringify(value)},\n`);
    writeFileSync(CORPUS, `{\n${members.join('')}  "scenarios": [\n${lines.join(',\n')}\n  ]\n}\n`);
  });
} else {
  for (const kind of databaseKinds) {
    describe(`SCIM on ${kind.name}`, () => {
      for (const scenario of corpus.scenarios) {
        test(scenario.name, async () => {
          await run(kind, scenario, (step, answer) => {
            // The step's name is in the comparison, which says where it broke.
            expect({ step: step.name, answer }).toEqual({ step: step.name, answer: step.answer });
          });
        });
      }
    });
  }
}
