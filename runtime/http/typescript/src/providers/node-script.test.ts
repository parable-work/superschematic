import { describe, expect, test } from 'bun:test';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { MemoryEphemeralSecretStore } from '../agent-actions.js';
import { AgentsError, createAgents, type AgentToolSurface } from '../agents.js';
import type { McpToolSet } from '../mcp.js';
import { createVfsSession } from '../vfs/index.js';
import {
  Injection,
  SecretValue,
  type ModelProvider,
  type ModelStreamEvent,
  type ModelTurn,
  type Providers,
  type SandboxInstance,
  type SandboxProvider,
  type SandboxSpec,
} from './index.js';
import {
  createNodeIpcCodeExecutor,
  createNodeScriptSandboxTool,
  createNodeScriptVfsCommand,
  isNodeScriptProfileAllowed,
  NODE_SCRIPT_ALLOWED_PROFILES,
  runIsolatedNodeScript,
} from './node-script.js';
import { runPiAgentInstance } from './pi-runner.js';

type Row = Record<string, unknown>;

const time = (value: unknown): unknown => (value instanceof Date ? value.getTime() : value);

function holds(row: Row, filter: Row): boolean {
  return Object.entries(filter).every(([field, condition]) => {
    if (field === 'anyOf') return (condition as Row[]).some(one => holds(row, one));
    const c = condition as Row;
    const value = time(row[field]);
    if ('eq' in c && value !== time(c.eq)) return false;
    if ('in' in c && !(c.in as unknown[]).includes(value)) return false;
    if ('isNull' in c && (value === null || value === undefined) !== c.isNull) return false;
    if ('lt' in c && !((value as number) < (time(c.lt) as number))) return false;
    if ('lte' in c && !((value as number) <= (time(c.lte) as number))) return false;
    if ('gt' in c && !((value as number) > (time(c.gt) as number))) return false;
    if ('gte' in c && !((value as number) >= (time(c.gte) as number))) return false;
    return true;
  });
}

function table(def: Row, rows: Row[] = [], defaults: Row = {}) {
  let next = rows.length;
  return {
    def: { key: 'id', ...def },
    rows,
    async findOne(filter: Row) {
      return rows.find(row => holds(row, filter)) ?? null;
    },
    async findMany(filter: Row) {
      return { rows: rows.filter(row => holds(row, filter)) };
    },
    async createOne(input: Row) {
      const row = { id: `${String(def.name)}-${++next}`, revokedAt: null, ...defaults, ...input };
      rows.push(row);
      return row;
    },
    async updateOne(id: unknown, update: Row) {
      const row = rows.find(r => r.id === id);
      if (!row) throw new Error(`missing row ${String(id)} in ${String(def.name)}`);
      Object.assign(row, update);
      return row;
    },
  };
}

function createScriptAgentHarness(options: {
  readonly modelProvider: ModelProvider;
  readonly definitions: Row[];
  readonly mcp?: McpToolSet;
  readonly toolSurface?: AgentToolSurface;
  readonly enableNodeScript?: boolean;
  readonly withCredentialBroker?: boolean;
  readonly ephemeralSecrets?: MemoryEphemeralSecretStore;
}) {
  const startedSpecs: SandboxSpec[] = [];
  const instances = new Map<string, SandboxInstance>();

  const sandboxProvider: SandboxProvider = {
    async start(spec) {
      startedSpecs.push(spec);
      const instance: SandboxInstance = { id: `sb-${startedSpecs.length}`, startedAt: new Date('2026-12-01T12:00:00Z') };
      instances.set(instance.id, instance);
      return instance;
    },
    async status(id) {
      return { state: instances.has(id) ? 'running' : 'succeeded' };
    },
    async cancel() {},
    async cost() {
      return { wallSeconds: 1 };
    },
  };

  const registry: Providers = {
    configured(iface) {
      if (iface === 'model' || iface === 'sandbox' || iface === 'channel') {
        return [{ slot: 'default', provider: 'test', interfaces: [iface] }] as any;
      }
      if (iface === 'credentials' && options.withCredentialBroker) {
        return [{ slot: 'default', provider: 'test', interfaces: ['credentials'] }] as any;
      }
      return [];
    },
    async model() {
      return options.modelProvider;
    },
    async sandbox() {
      return sandboxProvider;
    },
    async search() {
      throw new Error('unused');
    },
    async channel() {
      return {
        name: 'chat',
        async send(input: any) {
          return { deliveryId: 'del-1', providerMessageId: 'pm-1', channel: input.channel ?? 'chat', to: input.to ?? 'user-1' };
        },
      } as any;
    },
    async credentials() {
      return {
        async list() {
          return [];
        },
        async resolve(ref: string, target: any) {
          return Injection.fill(ref, target, new SecretValue('vault-secret-value'));
        },
      } as any;
    },
    async files() {
      throw new Error('unused');
    },
  };

  const requestsDef = {
    name: 'AgentRunRequest',
    table: 'agent_run_requests',
    fields: [
      { name: 'step', column: 'step' },
      { name: 'run', column: 'run' },
    ],
    statements: { insert: 'INSERT INTO agent_run_requests', dueIn: '$1' },
  };

  const orm: any = {
    grant: table({ name: 'Grant', access: 'grants' }),
    role: table({ name: 'UserRole', access: 'roles' }, [
      {
        id: 'role-agent',
        name: 'worker-agent',
        permissions: ['items.read'],
        reaches: ['Invoice:task'],
      },
      {
        id: 'role-admin',
        name: 'admin',
        permissions: ['agents.approve', 'agents.define', 'agents.credentials', 'items.read'],
      },
    ]),
    userRoleGrant: table({ name: 'UserRoleGrant' }, [{ id: 'urg-admin', userId: 'admin-1', roleId: 'role-admin' }]),
    agent: table({ name: 'Agent', agents: 'definitions' }, options.definitions),
    agentRun: table({ name: 'AgentRun', agents: 'runs' }, [], { status: 'queued' }),
    agentPolicy: table({ name: 'AgentPolicy', agents: 'policies' }),
    agentApproval: table({ name: 'AgentApproval', agents: 'approvals' }, [], { state: 'pending' }),
    agentControl: table({ name: 'AgentControl', agents: 'controls' }, [], { paused: false }),
    invoice: table({ name: 'Invoice', display: { title: 'title' } }, [{ id: 'inv-1', title: 'Q4 Invoice' }]),
    asSystem: () => orm,
    as: () => orm,
    withBehaviorCaller: () => orm,
    query: async () => ({ rows: [] }),
    transaction: async (fn: (tx: unknown) => unknown) => fn(orm),
  };

  const agents = createAgents({
    orm,
    requests: requestsDef as any,
    endpoint: 'http://agent.local/agents',
    providers: registry,
    mcp: options.mcp,
    toolSurface: options.toolSurface,
    enableNodeScript: options.enableNodeScript,
    ...(options.withCredentialBroker ? { credentialSlot: 'default' } : {}),
    ...(options.ephemeralSecrets ? { actions: { secrets: options.ephemeralSecrets } } : {}),
    onCoordinatorEvent: async () => {},
    now: () => new Date('2026-12-01T12:00:00Z'),
  });

  const routes = agents.routes({
    authenticate: async () => ({
      subject: 'admin-1',
      kind: 'user',
      permissions: ['agents.approve', 'agents.define', 'agents.credentials'],
      grants: [],
    }),
  });

  const routeFetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const req = input instanceof Request ? input : new Request(String(input), init);
    const res = await routes(req);
    if (!res) return new Response('not found', { status: 404 });
    return res;
  }) as typeof fetch;

  return { orm, agents, startedSpecs, routeFetch };
}

function scriptedModel(turns: readonly ((turn: ModelTurn, idx: number) => ModelStreamEvent[])[]): {
  provider: ModelProvider;
  seenTurns: ModelTurn[];
} {
  const seenTurns: ModelTurn[] = [];
  let idx = 0;
  const provider: ModelProvider = {
    async complete() {
      throw new Error('use stream');
    },
    async *stream(turn) {
      seenTurns.push(turn);
      const fn =
        turns[idx++] ??
        (() => [
          {
            type: 'done',
            completion: {
              content: 'done',
              toolCalls: [],
              stop: 'end',
              model: 'test-model',
              usage: { inputTokens: 10, outputTokens: 5 },
            },
          } as ModelStreamEvent,
        ]);
      for (const ev of fn(turn, idx - 1)) {
        yield ev;
      }
    },
  };
  return { provider, seenTurns };
}

function simpleMcpToolSet(): McpToolSet {
  const items = [
    { id: 'i1', category: 'infra', price: 120 },
    { id: 'i2', category: 'infra', price: 80 },
    { id: 'i3', category: 'saas', price: 50 },
  ];
  return {
    list: () => [
      {
        name: 'list_items',
        description: 'List billing items',
        inputSchema: { type: 'object', properties: {} },
        annotations: { readOnlyHint: true },
      },
    ],
    call: async name => {
      if (name === 'list_items') return { result: { items } };
      return { problem: { type: 'about:blank', title: 'not_found', status: 404, detail: `unknown tool ${name}` } };
    },
  };
}

describe('Isolated Node.js script execution sandbox', () => {
  test('1. deterministic JS & TS calculations, date math, CSV/JSON transforms, /data read & /tmp write', async () => {
    expect(NODE_SCRIPT_ALLOWED_PROFILES).toEqual(['readonly', 'coding']);
    expect(isNodeScriptProfileAllowed('readonly')).toBe(true);
    expect(isNodeScriptProfileAllowed('coding')).toBe(true);
    expect(isNodeScriptProfileAllowed('credentialed')).toBe(false);
    expect(isNodeScriptProfileAllowed('browser')).toBe(false);
    expect(isNodeScriptProfileAllowed('mcp-only')).toBe(false);
    expect(isNodeScriptProfileAllowed(undefined)).toBe(false);

    // Inline TypeScript with type annotations, date math, and CSV/JSON transformation.
    const tsRes = await runIsolatedNodeScript({
      capabilityProfile: 'readonly',
      code: `
        import fs from 'node:fs';
        import path from 'node:path';

        interface Row { dept: string; amount: number; date: string }
        const csv: string = fs.readFileSync(path.join(process.env.VFS_DATA_DIR!, 'expenses.csv'), 'utf8');
        const rows: Row[] = csv.trim().split('\\n').slice(1).map(line => {
          const [dept, amt, date] = line.split(',');
          return { dept: dept!, amount: Number(amt), date: date! };
        });
        const byDept: Record<string, number> = {};
        let minTime = Infinity;
        let maxTime = -Infinity;
        for (const r of rows) {
          byDept[r.dept] = (byDept[r.dept] ?? 0) + r.amount;
          const t = Date.parse(r.date + 'T00:00:00Z');
          if (t < minTime) minTime = t;
          if (t > maxTime) maxTime = t;
        }
        const spanDays = Math.round((maxTime - minTime) / 86_400_000);
        const summary = { byDept, spanDays, arg0: process.argv[2] ?? null };
        fs.writeFileSync('summary.json', JSON.stringify(summary));
        console.log(JSON.stringify(summary));
      `,
      args: ['q4-report'],
      dataSnapshots: {
        '/data/expenses.csv': 'dept,amount,date\neng,1250,2026-01-01\nsales,400,2026-01-11\neng,750,2026-01-31\n',
      },
    });

    expect(tsRes.exitCode).toBe(0);
    expect(tsRes.timedOut).toBe(false);
    expect(tsRes.outputCapped).toBe(false);
    expect(tsRes.refused).toBeUndefined();
    const parsed = JSON.parse(tsRes.stdout.trim());
    expect(parsed).toEqual({
      byDept: { eng: 2000, sales: 400 },
      spanDays: 30,
      arg0: 'q4-report',
    });
    expect(tsRes.writtenTmpFiles?.['summary.json']).toBe(JSON.stringify(parsed));

    // Script file under /tmp/ with stdin & CLI args.
    const fileRes = await runIsolatedNodeScript({
      capabilityProfile: 'coding',
      scriptPath: '/tmp/calc.mjs',
      args: ['--mult', '3'],
      stdin: '10\n20\n30\n',
      tmpFiles: {
        '/tmp/calc.mjs': `
          import fs from 'node:fs';
          const mult = Number(process.argv[3] ?? '1');
          const nums = fs.readFileSync(0, 'utf8').trim().split('\\n').map(Number);
          console.log(nums.reduce((a, b) => a + b, 0) * mult);
        `,
      },
    });
    expect(fileRes.exitCode).toBe(0);
    expect(fileRes.stdout.trim()).toBe('180');

    // Path traversal is strictly rejected before spawning.
    await expect(
      runIsolatedNodeScript({
        capabilityProfile: 'readonly',
        code: 'console.log(1)',
        tmpFiles: { '../escape.mjs': 'console.log(1)' },
      })
    ).rejects.toThrow(/traversal/iu);
    await expect(
      runIsolatedNodeScript({
        capabilityProfile: 'readonly',
        scriptPath: '../escape.mjs',
        tmpFiles: { 'calc.mjs': 'console.log(1)' },
      })
    ).rejects.toThrow(/traversal/iu);
  });

  test('2. host filesystem isolation enforced by real node --permission', async () => {
    const hostPackageJson = resolve(import.meta.dir, '../../package.json');

    // Attempt to read /etc/hosts fails with ERR_ACCESS_DENIED.
    const etcRes = await runIsolatedNodeScript({
      capabilityProfile: 'readonly',
      code: `
        import fs from 'node:fs';
        try {
          fs.readFileSync('/etc/hosts', 'utf8');
          console.log('UNEXPECTED_READ');
        } catch (err) {
          console.error('ERR_CODE:' + err.code);
          process.exit(2);
        }
      `,
    });
    expect(etcRes.exitCode).toBe(2);
    expect(etcRes.stdout).not.toContain('UNEXPECTED_READ');
    expect(etcRes.stderr).toContain('ERR_CODE:ERR_ACCESS_DENIED');

    // Attempt to read host workspace package.json (via relative traversal and absolute path) fails with ERR_ACCESS_DENIED.
    const hostPkgRes = await runIsolatedNodeScript({
      capabilityProfile: 'readonly',
      args: [hostPackageJson],
      code: `
        import fs from 'node:fs';
        import path from 'node:path';
        const checks = [path.resolve(process.cwd(), '../../package.json'), process.argv[2]];
        for (const p of checks) {
          try {
            fs.readFileSync(p, 'utf8');
            console.log('LEAKED:' + p);
          } catch (err) {
            console.log('DENIED:' + err.code);
          }
        }
      `,
    });
    expect(hostPkgRes.exitCode).toBe(0);
    expect(hostPkgRes.stdout).not.toContain('LEAKED');
    expect(hostPkgRes.stdout.trim().split('\n')).toEqual(['DENIED:ERR_ACCESS_DENIED', 'DENIED:ERR_ACCESS_DENIED']);

    // Attempt to write inside read-only /data/ snapshot directory fails with ERR_ACCESS_DENIED.
    const dataWriteRes = await runIsolatedNodeScript({
      capabilityProfile: 'coding',
      dataSnapshots: { '/data/items.json': '[1,2,3]' },
      code: `
        import fs from 'node:fs';
        import path from 'node:path';
        try {
          fs.writeFileSync(path.join(process.env.VFS_DATA_DIR, 'x.txt'), 'y');
          console.log('UNEXPECTED_WRITE');
        } catch (err) {
          console.log('WRITE_DENIED:' + err.code);
        }
      `,
    });
    expect(dataWriteRes.exitCode).toBe(0);
    expect(dataWriteRes.stdout.trim()).toBe('WRITE_DENIED:ERR_ACCESS_DENIED');

    // allowTmpWrite: false prevents writing even to tmpDir.
    const roTmpRes = await runIsolatedNodeScript({
      capabilityProfile: 'readonly',
      allowTmpWrite: false,
      code: `
        import fs from 'node:fs';
        try {
          fs.writeFileSync('nope.txt', 'data');
          console.log('UNEXPECTED_TMP_WRITE');
        } catch (err) {
          console.log('TMP_WRITE_DENIED:' + err.code);
        }
      `,
    });
    expect(roTmpRes.exitCode).toBe(0);
    expect(roTmpRes.stdout.trim()).toBe('TMP_WRITE_DENIED:ERR_ACCESS_DENIED');
  });

  test('3. child_process, worker_threads, and outbound network egress are blocked', async () => {
    const res = await runIsolatedNodeScript({
      capabilityProfile: 'coding',
      code: `
        import childProcess from 'node:child_process';
        import { Worker } from 'node:worker_threads';
        import net from 'node:net';
        import http from 'node:http';
        import dns from 'node:dns';

        const results = {};

        try {
          childProcess.execSync('id');
          results.child = 'ALLOWED';
        } catch (err) {
          results.child = err.code;
        }

        try {
          new Worker('console.log(1)', { eval: true });
          results.worker = 'ALLOWED';
        } catch (err) {
          results.worker = err.code;
        }

        try {
          await fetch('https://example.com');
          results.fetch = 'ALLOWED';
        } catch (err) {
          results.fetch = err.code + ':' + err.message;
        }

        try {
          net.connect(80, '1.1.1.1');
          results.net = 'ALLOWED';
        } catch (err) {
          results.net = err.code + ':' + err.message;
        }

        try {
          http.get('http://example.com');
          results.http = 'ALLOWED';
        } catch (err) {
          results.http = err.code + ':' + err.message;
        }

        try {
          dns.lookup('example.com', () => {});
          results.dns = 'ALLOWED';
        } catch (err) {
          results.dns = err.code + ':' + err.message;
        }

        console.log(JSON.stringify(results));
      `,
    });

    expect(res.exitCode).toBe(0);
    const out = JSON.parse(res.stdout.trim()) as Record<string, string>;
    expect(out.child).toBe('ERR_ACCESS_DENIED');
    expect(out.worker).toBe('ERR_ACCESS_DENIED');
    expect(out.fetch).toContain('network egress is disabled');
    expect(out.net).toContain('network egress is disabled');
    expect(out.http).toContain('network egress is disabled');
    expect(out.dns).toContain('network egress is disabled');
  });

  test('4. environment scrubbing hides all inherited host secrets', async () => {
    const prevCanary = process.env.TEST_SECRET_CANARY;
    const prevApiKey = process.env.OPENAI_API_KEY;
    process.env.TEST_SECRET_CANARY = 'supersecret-canary-value-999';
    process.env.OPENAI_API_KEY = 'sk-canary-never-leak';
    try {
      const res = await runIsolatedNodeScript({
        capabilityProfile: 'readonly',
        code: `
          console.log(JSON.stringify({
            keys: Object.keys(process.env).sort(),
            canary: process.env.TEST_SECRET_CANARY ?? null,
            apiKey: process.env.OPENAI_API_KEY ?? null,
            path: process.env.PATH,
            nodeEnv: process.env.NODE_ENV,
            noColor: process.env.NO_COLOR,
          }));
        `,
      });
      expect(res.exitCode).toBe(0);
      const out = JSON.parse(res.stdout.trim()) as {
        keys: string[];
        canary: string | null;
        apiKey: string | null;
        path: string;
        nodeEnv: string;
        noColor: string;
      };
      expect(out.canary).toBeNull();
      expect(out.apiKey).toBeNull();
      expect(out.path).toBe('');
      expect(out.nodeEnv).toBe('production');
      expect(out.noColor).toBe('1');
      // Filter macOS CoreFoundation's OS-injected __CF_USER_TEXT_ENCODING key when running on Darwin.
      const nonOsKeys = out.keys.filter(k => !k.startsWith('__CF_'));
      expect(nonOsKeys).toEqual(['HOME', 'NODE_ENV', 'NO_COLOR', 'PATH', 'TMPDIR', 'VFS_TMP_DIR']);
    } finally {
      if (prevCanary === undefined) delete process.env.TEST_SECRET_CANARY;
      else process.env.TEST_SECRET_CANARY = prevCanary;
      if (prevApiKey === undefined) delete process.env.OPENAI_API_KEY;
      else process.env.OPENAI_API_KEY = prevApiKey;
    }
  });

  test('5. wall-clock timeout and process-group SIGKILL containment', async () => {
    const res = await runIsolatedNodeScript({
      capabilityProfile: 'readonly',
      timeoutMs: 400,
      code: 'while (true) {}',
    });
    expect(res.timedOut).toBe(true);
    expect(res.exitCode).toBe(124);
    expect(res.durationMs).toBeGreaterThanOrEqual(350);
    expect(res.durationMs).toBeLessThan(4_000);
    expect(res.stderr).toContain('timed out');
  });

  test('6. bounded stdout/stderr via readCapped and clean VFS /tmp/ spill integration', async () => {
    // 1 MiB output capped at 4096 bytes without OOM or hang.
    const bigRes = await runIsolatedNodeScript({
      capabilityProfile: 'readonly',
      maxOutputBytes: 4096,
      code: `process.stdout.write('x'.repeat(1024 * 1024));`,
    });
    expect(bigRes.exitCode).toBe(0);
    expect(bigRes.outputCapped).toBe(true);
    expect(bigRes.stdout.length).toBe(4096);

    // Inside VfsSession with maxInlineChars, large JSON output from `node` spills cleanly to `/tmp/out-1.json`.
    const session = await createVfsSession({
      toolSet: simpleMcpToolSet(),
      maxInlineChars: 600,
      commands: [createNodeScriptVfsCommand({ capabilityProfile: 'readonly' })],
    });

    const gen = await session.exec(
      `node -e "console.log(JSON.stringify(Array.from({ length: 120 }, (_, i) => ({ id: i, label: 'row-' + i }))))"`
    );
    expect(gen.exitCode).toBe(0);
    expect(gen.truncated).toBe(true);
    expect(gen.stdout).toContain('/tmp/out-1.json');
    expect(gen.stdout).toContain('Format: JSON array (120 items)');

    const count = await session.exec(`jq 'length' /tmp/out-1.json`);
    expect(count.exitCode).toBe(0);
    expect(count.stdout.trim()).toBe('120');

    // Also verify stdin piping, script file execution, and syncing written /tmp/ files back into VfsSession.
    const pipeRes = await session.exec(`echo "console.log(6 * 7)" | node`);
    expect(pipeRes.exitCode).toBe(0);
    expect(pipeRes.stdout.trim()).toBe('42');

    const writeAndRun = await session.exec(
      `cat << 'EOF' > /tmp/analyze.mjs
import fs from 'node:fs';
const items = JSON.parse(fs.readFileSync('out-1.json', 'utf8'));
const total = items.reduce((s, r) => s + r.id, 0);
fs.writeFileSync('sum.txt', String(total));
console.log('TOTAL=' + total);
EOF
node /tmp/analyze.mjs && cat /tmp/sum.txt`
    );
    expect(writeAndRun.exitCode).toBe(0);
    expect(writeAndRun.stdout).toContain('TOTAL=7140');
    expect(writeAndRun.stdout).toContain('7140');
  });

  test('7a. strict bash_secret_wall enforcement in runIsolatedNodeScript, define(), /credential-fill, and /gate', async () => {
    // Direct unit refusals.
    for (const blocked of ['credentialed', 'browser'] as const) {
      const res = await runIsolatedNodeScript({
        capabilityProfile: blocked,
        code: 'console.log("should never run")',
      });
      expect(res.exitCode).toBe(1);
      expect(res.stdout).toBe('');
      expect(res.refused?.code).toBe('bash_secret_wall');
    }

    const mcpOnlyRes = await runIsolatedNodeScript({
      capabilityProfile: 'mcp-only',
      code: 'console.log("nope")',
    });
    expect(mcpOnlyRes.exitCode).toBe(1);
    expect(mcpOnlyRes.refused?.code).toBe('profile_not_allowed');

    const rawCredRes = await runIsolatedNodeScript({
      capabilityProfile: 'readonly',
      hasRawCredentials: true,
      code: 'console.log("nope")',
    });
    expect(rawCredRes.exitCode).toBe(1);
    expect(rawCredRes.refused?.code).toBe('bash_secret_wall');

    // agents.define() refusals.
    const { provider } = scriptedModel([]);
    const secretsStore = new MemoryEphemeralSecretStore();
    const harness = createScriptAgentHarness({
      modelProvider: provider,
      definitions: [],
      mcp: simpleMcpToolSet(),
      withCredentialBroker: false,
      ephemeralSecrets: secretsStore,
    });
    const adminPrincipal = {
      subject: 'admin-1',
      kind: 'user' as const,
      permissions: ['agents.define', 'agents.credentials', 'agents.approve'],
      grants: [],
    };

    for (const forbiddenProfile of ['credentialed', 'browser'] as const) {
      let caught: unknown;
      try {
        await harness.agents.define(adminPrincipal, {
          name: `bad-${forbiddenProfile}`,
          role: 'worker-agent',
          instructions: 'test',
          capabilityProfile: forbiddenProfile,
          enableNodeScript: true,
        });
      } catch (err) {
        caught = err;
      }
      expect(caught).toBeInstanceOf(AgentsError);
      expect((caught as AgentsError).code).toBe('bash_secret_wall');
    }

    // Static raw credentials without out-of-process broker also refused.
    let rawCredErr: unknown;
    try {
      await harness.agents.define(adminPrincipal, {
        name: 'bad-creds-script',
        role: 'worker-agent',
        instructions: 'test',
        capabilityProfile: 'readonly',
        enableNodeScript: true,
        credentials: ['vault/stripe-key'],
      });
    } catch (err) {
      rawCredErr = err;
    }
    expect(rawCredErr).toBeInstanceOf(AgentsError);
    expect((rawCredErr as AgentsError).code).toBe('bash_secret_wall');

    // Valid readonly definition with enableNodeScript: true succeeds.
    const def = await harness.agents.define(adminPrincipal, {
      name: 'readonly-analyst',
      role: 'worker-agent',
      instructions: 'Analyze billing items.',
      capabilityProfile: 'readonly',
      enableNodeScript: true,
      tools: ['list_items'],
    });

    const runRow = await harness.orm.agentRun.createOne({
      agent: def.id,
      agentName: 'readonly-analyst',
      definitionVersion: 1,
      trigger: 'principal',
      triggerTable: 'Invoice',
      triggerKey: 'inv-1',
      targets: [{ table: 'Invoice', key: 'inv-1' }],
      input: { task: 'Check items' },
    });
    const runId = String(runRow.id);
    await harness.agents.handle({ step: 'start', run: runId });
    expect(harness.startedSpecs).toHaveLength(1);
    const runToken = harness.startedSpecs[0]!.secrets.AGENT_RUN_TOKEN!.reveal();
    expect(harness.startedSpecs[0]!.env.AGENT_ENABLE_NODE_SCRIPT).toBe('1');

    // GET /task exposes enableNodeScript: true.
    const taskRes = await harness.routeFetch('http://agent.local/agents/task', {
      method: 'GET',
      headers: { authorization: `Bearer ${runToken}` },
    });
    expect(taskRes.status).toBe(200);
    const taskBody = (await taskRes.json()) as { enableNodeScript?: boolean };
    expect(taskBody.enableNodeScript).toBe(true);

    // POST /credential-fill is unconditionally refused with 403 bash_secret_wall.
    const fillRes = await harness.routeFetch('http://agent.local/agents/credential-fill', {
      method: 'POST',
      headers: { authorization: `Bearer ${runToken}`, 'content-type': 'application/json' },
      body: JSON.stringify({ ref: 'vault/secret', site: 'https://example.com', selector: '#pw' }),
    });
    expect(fillRes.status).toBe(403);
    const fillBody = (await fillRes.json()) as { code?: string };
    expect(fillBody.code).toBe('bash_secret_wall');

    // POST /gate allows run_script normally, then locks it with 403 bash_locked_during_credential_step when an ephemeral secret is active.
    const allowedGate = await harness.routeFetch('http://agent.local/agents/gate', {
      method: 'POST',
      headers: { authorization: `Bearer ${runToken}`, 'content-type': 'application/json' },
      body: JSON.stringify({ tool: 'run_script', input: { code: 'console.log(1)' }, phase: 'pre', toolCallId: 'tc-1' }),
    });
    expect(allowedGate.status).toBe(200);

    await secretsStore.seal({
      runId,
      actionId: 'act-1',
      blockId: 'otp',
      kind: 'otp',
      value: '123456',
      expiresAt: new Date('2026-12-01T13:00:00Z'),
    });

    const lockedGate = await harness.routeFetch('http://agent.local/agents/gate', {
      method: 'POST',
      headers: { authorization: `Bearer ${runToken}`, 'content-type': 'application/json' },
      body: JSON.stringify({ tool: 'run_script', input: { code: 'console.log(1)' }, phase: 'pre', toolCallId: 'tc-2' }),
    });
    expect(lockedGate.status).toBe(403);
    const lockedBody = (await lockedGate.json()) as { code?: string };
    expect(lockedBody.code).toBe('bash_locked_during_credential_step');
  });

  test('7b. pi-runner integration: readonly VFS executes node /tmp/analyze.mjs & run_script; browser profile blocks both even with option override', async () => {
    const workdir = mkdtempSync(join(tmpdir(), 'pi-node-script-test-'));
    try {
      // Case 1: readonly VFS + enableNodeScript: true -> runs both VFS `node /tmp/analyze.mjs` and direct `run_script`!
      const { provider, seenTurns } = scriptedModel([
        () => [
          {
            type: 'done',
            completion: {
              content: '',
              stop: 'toolUse',
              model: 'test-model',
              usage: { inputTokens: 100, outputTokens: 20 },
              toolCalls: [
                {
                  id: 'call-vfs-node',
                  name: 'bash',
                  input: {
                    command: [
                      `api list_items > /tmp/items.json`,
                      `cat << 'EOF' > /tmp/analyze.mjs`,
                      `import fs from 'node:fs';`,
                      `const data = JSON.parse(fs.readFileSync('items.json', 'utf8'));`,
                      `const sum = data.items.reduce((a, b) => a + b.price, 0);`,
                      `console.log(JSON.stringify({ totalPrice: sum, count: data.items.length }));`,
                      `EOF`,
                      `node /tmp/analyze.mjs`,
                    ].join('\n'),
                  },
                },
              ],
            },
          },
        ],
        () => [
          {
            type: 'done',
            completion: {
              content: '',
              stop: 'toolUse',
              model: 'test-model',
              usage: { inputTokens: 120, outputTokens: 20 },
              toolCalls: [
                {
                  id: 'call-run-script',
                  name: 'run_script',
                  input: {
                    code: `const avg: number = 250 / 3; console.log(avg.toFixed(2));`,
                  },
                },
              ],
            },
          },
        ],
        () => [
          {
            type: 'done',
            completion: {
              content: 'Total is 250 across 3 items (avg 83.33).',
              stop: 'end',
              model: 'test-model',
              usage: { inputTokens: 150, outputTokens: 15 },
              toolCalls: [],
            },
          },
        ],
      ]);

      const harness = createScriptAgentHarness({
        modelProvider: provider,
        toolSurface: 'vfs',
        definitions: [
          {
            id: 'agent-analyst',
            name: 'analyst',
            _version: 1,
            role: 'worker-agent',
            instructions: 'Compute exact billing totals.',
            capabilityProfile: 'readonly',
            toolSurface: 'vfs',
            enableNodeScript: true,
            tools: ['list_items'],
            maxLifetimeSeconds: 300,
          },
        ],
        mcp: simpleMcpToolSet(),
      });

      const runRow = await harness.orm.agentRun.createOne({
        agent: 'agent-analyst',
        agentName: 'analyst',
        definitionVersion: 1,
        trigger: 'principal',
        triggerTable: 'Invoice',
        triggerKey: 'inv-1',
        targets: [{ table: 'Invoice', key: 'inv-1' }],
        input: { task: 'Sum all item prices' },
      });
      await harness.agents.handle({ step: 'start', run: String(runRow.id) });
      const spec = harness.startedSpecs[0]!;

      const res = await runPiAgentInstance({
        env: { ...spec.env, AGENT_RUN_TOKEN: spec.secrets.AGENT_RUN_TOKEN!.reveal() },
        fetch: harness.routeFetch,
        cwd: workdir,
        agentDir: join(workdir, 'agent-readonly'),
        steerPollMs: 0,
      });

      expect(res.outcome).toBe('done');
      expect(res.summary).toContain('250');
      expect(res.vfsMetrics?.commandCalls.some(c => c.command === 'node' && c.ok)).toBe(true);

      // Verify model saw `run_script` in offered tools and received real Node subprocess outputs.
      expect(seenTurns[0]!.tools.some(t => t.name === 'run_script')).toBe(true);
      const toolMsgs = seenTurns[2]!.messages.filter(m => m.role === 'tool');
      expect(toolMsgs.some(m => typeof m.content === 'string' && m.content.includes('"totalPrice":250'))).toBe(true);
      expect(toolMsgs.some(m => typeof m.content === 'string' && m.content.includes('83.33'))).toBe(true);

      // Case 2: browser profile NEVER registers `run_script` or VFS `node`, even if caller forces `options.enableNodeScript: true`.
      const browserModel = scriptedModel([
        () => [
          {
            type: 'done',
            completion: {
              content: 'Checked browser tools.',
              stop: 'end',
              model: 'test-model',
              usage: { inputTokens: 80, outputTokens: 10 },
              toolCalls: [],
            },
          },
        ],
      ]);
      const browserHarness = createScriptAgentHarness({
        modelProvider: browserModel.provider,
        toolSurface: 'vfs',
        definitions: [
          {
            id: 'agent-browser',
            name: 'browser-bot',
            _version: 1,
            role: 'worker-agent',
            instructions: 'Browse web pages.',
            capabilityProfile: 'browser',
            toolSurface: 'vfs',
            tools: ['list_items'],
            maxLifetimeSeconds: 300,
          },
        ],
        mcp: simpleMcpToolSet(),
      });
      const bRun = await browserHarness.orm.agentRun.createOne({
        agent: 'agent-browser',
        agentName: 'browser-bot',
        definitionVersion: 1,
        trigger: 'principal',
        triggerTable: 'Invoice',
        triggerKey: 'inv-1',
        targets: [{ table: 'Invoice', key: 'inv-1' }],
        input: { task: 'Browse' },
      });
      await browserHarness.agents.handle({ step: 'start', run: String(bRun.id) });
      const bSpec = browserHarness.startedSpecs[0]!;

      const bRes = await runPiAgentInstance({
        env: { ...bSpec.env, AGENT_RUN_TOKEN: bSpec.secrets.AGENT_RUN_TOKEN!.reveal() },
        fetch: browserHarness.routeFetch,
        cwd: workdir,
        agentDir: join(workdir, 'agent-browser'),
        steerPollMs: 0,
        enableNodeScript: true, // Caller attempts override — MUST be ignored on browser profile!
      });
      expect(bRes.outcome).toBe('done');
      expect(browserModel.seenTurns[0]!.tools.some(t => t.name === 'run_script')).toBe(false);

      // SandboxToolPack direct sanity check on coding profile.
      const pack = createNodeScriptSandboxTool({ capabilityProfile: 'coding' });
      const packOut = (await pack.handlers.run_script!(
        { code: 'console.log(2 + 2)' },
        { credentials: [], enableInternet: false, useCredential: async () => { throw new Error('unused'); } }
      )) as { exitCode: number; stdout: string };
      expect(packOut.exitCode).toBe(0);
      expect(packOut.stdout.trim()).toBe('4');
    } finally {
      rmSync(workdir, { recursive: true, force: true });
    }
  });

  test('createNodeIpcCodeExecutor executes TS Code Mode scripts over node --permission IPC and enforces bash_secret_wall', async () => {
    const toolSet: McpToolSet = {
      list: () => [
        {
          name: 'list_orders',
          description: 'Lists orders',
          annotations: { readOnlyHint: true },
          inputSchema: { type: 'object', properties: {} },
        },
      ],
      call: async name => {
        if (name === 'list_orders') return { result: { items: [{ id: 'a', cents: 400 }, { id: 'b', cents: 600 }] } };
        return { problem: { type: 'about:blank', title: 'Not Found', status: 404 } };
      },
    };

    // Allowed on readonly profile
    const session = await createVfsSession({
      toolSet,
      codeMode: { executor: createNodeIpcCodeExecutor({ capabilityProfile: 'readonly' }) },
    });
    try {
      const res = await session.callTool('run_ts', {
        code: [
          'const data = await api.list_orders({}) as { items: Array<{ cents: number }> };',
          'const sum = data.items.reduce((a: number, r: { cents: number }) => a + r.cents, 0);',
          'await sleep(10);',
          'await vfs.writeText("/tmp/ipc-sum.txt", String(sum));',
          'console.log("sum=" + await vfs.readText("/tmp/ipc-sum.txt"));',
          'return sum;',
        ].join('\n'),
      });
      expect(res.ok).toBe(true);
      expect(res.text).toContain('sum=1000');
      const saved = await session.exec('cat /tmp/ipc-sum.txt');
      expect(saved.stdout.trim()).toBe('1000');

      const sleeping = await session.runCode!({ code: 'await sleep(15000);', timeoutMs: 300 });
      expect(sleeping.exitCode).toBe(124);
      expect(sleeping.writeCallCount).toBe(0);
    } finally {
      await session.close();
    }

    // Refused on credentialed profile (bash_secret_wall)
    const blockedSession = await createVfsSession({
      toolSet,
      codeMode: { executor: createNodeIpcCodeExecutor({ capabilityProfile: 'credentialed' }) },
    });
    try {
      const blocked = await blockedSession.callTool('run_ts', { code: 'return 1;' });
      expect(blocked.ok).toBe(false);
      expect(blocked.text).toContain('bash_secret_wall');
    } finally {
      await blockedSession.close();
    }
  });
});
