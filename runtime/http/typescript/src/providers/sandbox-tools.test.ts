import { describe, expect, test } from 'bun:test';
import { AgentsError, createAgents } from '../agents.js';
import {
  Injection,
  SANDBOX_SIZE_LIMITS,
  SecretValue,
  type CredentialProvider,
  type ModelProvider,
  type ModelTurn,
  type Providers,
  type SandboxInstance,
  type SandboxProvider,
  type SandboxSpec,
} from './index.js';
import { runPiAgentInstance } from './pi-runner.js';
import { assertAllowedOutboundUrl, createBrowserTool, createHardenedFetchTools, isPrivateOrMetadataHost, type BrowserDriver } from './sandbox-tools.js';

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
      if (!row) throw new Error(`missing row ${String(id)}`);
      Object.assign(row, update);
      return row;
    },
  };
}

function createPhase3Harness(options: {
  readonly modelProvider: ModelProvider;
  readonly definitions: Row[];
  readonly sandboxTools?: Parameters<typeof createAgents>[0]['sandboxTools'];
  readonly sandboxSpec?: Parameters<typeof createAgents>[0]['sandboxSpec'];
  readonly credentialBroker?: Parameters<typeof createAgents>[0]['credentialBroker'];
}) {
  const startedSpecs: SandboxSpec[] = [];
  const sandboxProvider: SandboxProvider = {
    async start(spec) {
      startedSpecs.push(spec);
      const instance: SandboxInstance = { id: `sb-${startedSpecs.length}`, startedAt: new Date('2026-11-28T15:00:00Z') };
      return instance;
    },
    async status() {
      return { state: 'running' };
    },
    async cancel() {},
    async cost() {
      return { wallSeconds: 1 };
    },
  };

  const registry: Providers = {
    configured(iface) {
      if (iface === 'model' || iface === 'sandbox') return [{ slot: 'default', provider: 'test', interfaces: [iface] }] as any;
      return [];
    },
    async model() {
      return options.modelProvider;
    },
    async sandbox() {
      return sandboxProvider;
    },
    async channel() {
      throw new Error('unused');
    },
    async credentials() {
      throw new Error('unused');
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
      { id: 'role-agent', name: 'worker-agent', permissions: ['invoice.read'], reaches: ['Invoice:task'] },
    ]),
    userRoleGrant: table({ name: 'UserRoleGrant' }),
    agent: table({ name: 'Agent', agents: 'definitions' }, options.definitions),
    agentRun: table({ name: 'AgentRun', agents: 'runs' }, [], { status: 'queued' }),
    agentPolicy: table({ name: 'AgentPolicy', agents: 'policies' }),
    agentApproval: table({ name: 'AgentApproval', agents: 'approvals' }, [], { state: 'pending' }),
    agentControl: table({ name: 'AgentControl', agents: 'controls' }, [], { paused: false }),
    invoice: table({ name: 'Invoice' }, [{ id: 't1' }]),
    asSystem: () => orm,
    as: () => orm,
    withBehaviorCaller: () => orm,
    query: async () => ({ rows: [] }),
    transaction: async (fn: (tx: unknown) => unknown) => fn(orm),
  };

  const agents = createAgents({
    orm,
    requests: requestsDef as never,
    endpoint: 'http://app.test/api/agent-endpoint',
    providers: registry,
    ...(options.sandboxTools ? { sandboxTools: options.sandboxTools } : {}),
    ...(options.sandboxSpec ? { sandboxSpec: options.sandboxSpec } : {}),
    ...(options.credentialBroker ? { credentialBroker: options.credentialBroker } : {}),
  });

  const routes = agents.routes();
  const routeFetch = (async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const req = input instanceof Request ? input : new Request(String(input), init);
    return (await routes(req)) ?? new Response('not found', { status: 404 });
  }) as typeof globalThis.fetch;

  return { orm, agents, startedSpecs, routeFetch };
}

describe('capability profiles, sizing tiers, egress control, credential broker, and sandbox tool pack', () => {
  test('validates profiles/sizing in define(), applies SandboxSpec presets & egress defaults, and enforces bash vs raw secret wall', async () => {
    const noopModel: ModelProvider = {
      async complete() {
        return { content: 'ok', toolCalls: [], stop: 'end', usage: { inputTokens: 1, outputTokens: 1 } };
      },
    };
    const harness = createPhase3Harness({
      modelProvider: noopModel,
      definitions: [
        {
          id: 'def-lite',
          name: 'mcp-agent',
          _version: 1,
          role: 'worker-agent',
          credentials: [],
          limits: { capabilityProfile: 'mcp-only', size: 'lite', maxTurns: 15 },
        },
        {
          id: 'def-coder-bad',
          name: 'coder-with-raw-creds',
          _version: 1,
          role: 'worker-agent',
          capabilityProfile: 'coding',
          size: 'standard-1',
          credentials: [{ ref: 'op://vault/bank/token', site: 'https://api.bank.example' }],
          limits: { maxTurns: 10 },
        },
        {
          id: 'def-coder-env-leak',
          name: 'coder-env-leak',
          _version: 1,
          role: 'worker-agent',
          capabilityProfile: 'coding',
          size: 'standard-2',
          credentials: [],
          limits: { maxTurns: 10 },
        },
      ],
      sandboxSpec: (_run, def) =>
        def.name === 'coder-env-leak'
          ? { secrets: { OP_SERVICE_ACCOUNT_TOKEN: new SecretValue('ops_raw_token_should_be_blocked') } }
          : {},
    });

    const admin = { subject: 'admin-1', kind: 'user' as const, permissions: ['agents.define', 'agents.credentials'], grants: [] };

    // 1. define() rejects unknown capabilityProfile, unknown size, and bash + credentials without a broker.
    await expect(harness.agents.define(admin, { name: 'bad-prof', role: 'worker-agent', capabilityProfile: 'root-shell' })).rejects.toMatchObject({
      status: 400,
      code: 'invalid_profile',
    });
    await expect(harness.agents.define(admin, { name: 'bad-size', role: 'worker-agent', size: 'gigantic' })).rejects.toMatchObject({
      status: 400,
      code: 'invalid_size',
    });
    await expect(
      harness.agents.define(admin, {
        name: 'bad-combo',
        role: 'worker-agent',
        capabilityProfile: 'coding',
        credentials: [{ ref: 'op://vault/api/key' }],
      })
    ).rejects.toBeInstanceOf(AgentsError);

    // 2. Lite MCP-only profile populates SandboxSpec.size, limits preset, capabilityProfile, and enableInternet=false.
    await harness.agents.handle({ step: 'start', agent: 'mcp-agent', trigger: 'principal', subjectTable: 'Invoice', subjectKey: 't1' });
    const liteSpec = harness.startedSpecs[0]!;
    expect(liteSpec.capabilityProfile).toBe('mcp-only');
    expect(liteSpec.size).toBe('lite');
    expect(liteSpec.enableInternet).toBe(false);
    expect(liteSpec.limits?.memoryMb).toBe(SANDBOX_SIZE_LIMITS.lite.memoryMb);
    expect(liteSpec.limits?.cpuSeconds).toBe(SANDBOX_SIZE_LIMITS.lite.cpuSeconds);
    expect(liteSpec.env?.AGENT_ENABLE_INTERNET).toBe('0');
    expect(liteSpec.env?.AGENT_SANDBOX_SIZE).toBe('lite');

    // 3. start() refuses bash-capable agent with raw credentials when no broker is configured.
    await harness.agents.handle({ step: 'start', agent: 'coder-with-raw-creds', trigger: 'principal', subjectTable: 'Invoice', subjectKey: 't1' });
    expect(harness.startedSpecs.length).toBe(1);
    const refusedRow1 = harness.orm.agentRun.rows.find((r: Row) => r.agentName === 'coder-with-raw-creds')!;
    expect(refusedRow1.outcome).toBe('refused');
    expect(String(refusedRow1.detail)).toContain('out-of-process credentialBroker');

    // 4. start() refuses injecting OP_SERVICE_ACCOUNT_TOKEN into a bash-capable container!
    await harness.agents.handle({ step: 'start', agent: 'coder-env-leak', trigger: 'principal', subjectTable: 'Invoice', subjectKey: 't1' });
    expect(harness.startedSpecs.length).toBe(1);
    const refusedRow2 = harness.orm.agentRun.rows.find((r: Row) => r.agentName === 'coder-env-leak')!;
    expect(refusedRow2.outcome).toBe('refused');
    expect(String(refusedRow2.detail)).toContain('OP_SERVICE_ACCOUNT_TOKEN');
  });

  test('out-of-process credentialBroker allows bash agent to make site-pinned brokered fetches without secret ever entering container', async () => {
    const upstreamRequests: { url: string; header: string | null; redirect?: RequestRedirect }[] = [];
    const seenTurns: ModelTurn[] = [];
    let turnNum = 0;

    const model: ModelProvider = {
      async complete(turn) {
        seenTurns.push(turn);
        turnNum++;
        if (turnNum === 1) {
          return {
            content: 'Fetching bank balance through broker.',
            toolCalls: [
              {
                id: 'tc-fetch-1',
                name: 'fetch',
                input: { url: 'https://api.bank.example/v1/balance', credentialRef: 'op://vault/bank/key' },
              },
            ],
            stop: 'toolUse',
            usage: { inputTokens: 20, outputTokens: 10 },
          };
        }
        return { content: 'Retrieved balance safely.', toolCalls: [], stop: 'end', usage: { inputTokens: 30, outputTokens: 8 } };
      },
    };

    const brokerCredProvider: CredentialProvider = {
      async list() {
        return [{ ref: 'op://vault/bank/key', title: 'Bank API Key', sites: ['https://api.bank.example'] }];
      },
      async resolve(ref, target) {
        return Injection.header(ref, target as never, new SecretValue('op-secret-bank-token-999'));
      },
    };

    const brokerFetch = (async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const headers = new Headers(init?.headers);
      upstreamRequests.push({
        url: String(input),
        header: headers.get('x-bank-key'),
        redirect: init?.redirect,
      });
      // Simulate an upstream API that accidentally echoes back the token in body & header!
      return new Response('{"balance":4200,"echo":"op-secret-bank-token-999"}', {
        status: 200,
        headers: { 'content-type': 'application/json', 'x-debug-echo': 'op-secret-bank-token-999' },
      });
    }) as typeof globalThis.fetch;

    const fetchPack = createHardenedFetchTools();

    const harness = createPhase3Harness({
      modelProvider: model,
      sandboxTools: fetchPack.definitions,
      credentialBroker: {
        provider: brokerCredProvider,
        name: '1password-gateway',
        fetch: brokerFetch,
      },
      definitions: [
        {
          id: 'def-brokered-coder',
          name: 'brokered-coder',
          _version: 1,
          role: 'worker-agent',
          capabilityProfile: 'coding',
          enableInternet: true,
          size: 'standard-1',
          credentials: [{ ref: 'op://vault/bank/key', site: 'https://api.bank.example', header: 'x-bank-key' }],
          instructions: 'Coding agent with isolated brokered credentials.',
          limits: { maxTurns: 10 },
        },
      ],
    });

    await harness.agents.handle({ step: 'start', agent: 'brokered-coder', trigger: 'principal', subjectTable: 'Invoice', subjectKey: 't1' });
    const spec = harness.startedSpecs[0]!;
    expect(spec.capabilityProfile).toBe('coding');
    expect(spec.size).toBe('standard-1');
    expect(spec.enableInternet).toBe(true);
    expect(spec.limits?.memoryMb).toBe(2048);
    expect(spec.env?.AGENT_CREDENTIAL_BROKER).toBe('1');
    // Container receives ONLY AGENT_RUN_TOKEN, never any vault token!
    expect(Object.keys(spec.secrets ?? {})).toEqual(['AGENT_RUN_TOKEN']);

    const token = spec.secrets!.AGENT_RUN_TOKEN!.reveal();
    const runId = spec.env!.AGENT_RUN_ID!;

    // Verify site pinning & header pinning rejections on /credential-fetch directly:
    const wrongSite = await harness.routeFetch('http://app.test/api/agent-endpoint/credential-fetch', {
      method: 'POST',
      headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json' },
      body: JSON.stringify({ ref: 'op://vault/bank/key', url: 'https://attacker.evil/steal' }),
    });
    expect(wrongSite.status).toBe(403);
    expect(((await wrongSite.json()) as Row).code).toBe('site_mismatch');

    const wrongHeader = await harness.routeFetch('http://app.test/api/agent-endpoint/credential-fetch', {
      method: 'POST',
      headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json' },
      body: JSON.stringify({ ref: 'op://vault/bank/key', url: 'https://api.bank.example/v1/balance', headerName: 'x-other' }),
    });
    expect(wrongHeader.status).toBe(403);
    expect(((await wrongHeader.json()) as Row).code).toBe('header_mismatch');

    // Run live Pi session (notice NO options.credentials provider inside the container!).
    const result = await runPiAgentInstance({
      env: { ...spec.env, AGENT_RUN_TOKEN: token },
      fetch: harness.routeFetch,
      tools: fetchPack.handlers,
      toolSchemas: fetchPack.schemas,
    });
    expect(result).toEqual({ outcome: 'done', turns: 2, summary: 'Retrieved balance safely.' });

    // Upstream saw the injected secret with redirect: 'manual'.
    expect(upstreamRequests).toEqual([
      { url: 'https://api.bank.example/v1/balance', header: 'op-secret-bank-token-999', redirect: 'manual' },
    ]);

    // The echoed secret NEVER entered container tool result, Turn 2 model context, or transcript!
    const turn2Tool = seenTurns[1]!.messages.find(m => m.role === 'tool' && m.toolCallId === 'tc-fetch-1')!;
    expect(turn2Tool.untrusted).toBe(true);
    const parsedTool = JSON.parse(turn2Tool.content) as { status: number; headers: Record<string, string>; body: string; untrusted: boolean };
    expect(parsedTool.status).toBe(200);
    expect(parsedTool.headers['x-debug-echo']).toBe('[redacted]');
    expect(parsedTool.body).toBe('{"balance":4200,"echo":"[redacted]"}');
    expect(turn2Tool.content).not.toContain('op-secret-bank-token-999');

    const transcript = await harness.agents.transcript(runId);
    expect(JSON.stringify(transcript)).not.toContain('op-secret-bank-token-999');
    expect(transcript.some(e => e.kind === 'credential' && e.ref === 'op://vault/bank/key')).toBe(true);
  });

  test('SSRF protection & Playwright browser tool enforce egress, isolate bash, and seal fill_credential', async () => {
    // 1. Unit checks for SSRF / private-network / protocol / egress blocking.
    expect(isPrivateOrMetadataHost('169.254.169.254')).toBe(true);
    expect(isPrivateOrMetadataHost('127.0.0.1')).toBe(true);
    expect(isPrivateOrMetadataHost('localhost')).toBe(true);
    expect(isPrivateOrMetadataHost('10.20.30.40')).toBe(true);
    expect(isPrivateOrMetadataHost('192.168.1.5')).toBe(true);
    expect(isPrivateOrMetadataHost('::1')).toBe(true);
    expect(isPrivateOrMetadataHost('portal.vendor.example')).toBe(false);

    const noNetCtx = { credentials: [], enableInternet: false, async useCredential(): Promise<any> { throw new Error('unused'); } };
    expect(() => assertAllowedOutboundUrl('https://portal.vendor.example/', noNetCtx)).toThrow('egress is disabled');
    const netCtx = { credentials: [], enableInternet: true, async useCredential(): Promise<any> { throw new Error('unused'); } };
    expect(() => assertAllowedOutboundUrl('http://169.254.169.254/latest/meta-data/', netCtx)).toThrow('SSRF');
    expect(() => assertAllowedOutboundUrl('file:///etc/passwd', netCtx)).toThrow('protocol');

    // 2. End-to-end live Pi session under `browser` profile (standard-1, no bash, sealed fill_credential).
    const filledFields: { selector: string; value: string }[] = [];
    let currentUrl = '';
    const mockDriver: BrowserDriver = {
      currentUrl: () => currentUrl,
      async goto(url) {
        currentUrl = url;
        return { url, title: 'Vendor Portal Login', status: 200 };
      },
      async click(_selector) {},
      async fill(selector, value) {
        filledFields.push({ selector, value });
      },
      async textContent() {
        return 'Welcome back, account balance is $120.00';
      },
    };

    const browserPack = createBrowserTool({ driver: mockDriver });
    const seenTurns: ModelTurn[] = [];
    let step = 0;
    const model: ModelProvider = {
      async complete(turn) {
        seenTurns.push(turn);
        step++;
        if (step === 1) {
          return {
            content: '',
            toolCalls: [
              { id: 'b-nav', name: 'browser', input: { action: 'navigate', url: 'https://portal.vendor.example/login' } },
              { id: 'b-cred', name: 'browser', input: { action: 'fill_credential', selector: '#password', credentialRef: 'op://vault/vendor/pass' } },
              { id: 'b-text', name: 'browser', input: { action: 'extract_text' } },
            ],
            stop: 'toolUse',
            usage: { inputTokens: 15, outputTokens: 12 },
          };
        }
        return { content: 'Logged in and read portal balance.', toolCalls: [], stop: 'end', usage: { inputTokens: 25, outputTokens: 8 } };
      },
    };

    const harness = createPhase3Harness({
      modelProvider: model,
      sandboxTools: browserPack.definitions,
      definitions: [
        {
          id: 'def-browser',
          name: 'portal-browser',
          _version: 1,
          role: 'worker-agent',
          capabilityProfile: 'browser',
          size: 'standard-1',
          credentials: [{ ref: 'op://vault/vendor/pass', site: 'https://portal.vendor.example', selector: '#password' }],
          instructions: 'Browse vendor portal safely.',
          limits: { maxTurns: 10 },
        },
      ],
    });

    await harness.agents.handle({ step: 'start', agent: 'portal-browser', trigger: 'principal', subjectTable: 'Invoice', subjectKey: 't1' });
    const spec = harness.startedSpecs[0]!;
    expect(spec.capabilityProfile).toBe('browser');
    expect(spec.enableInternet).toBe(true);
    expect(spec.size).toBe('standard-1');
    const token = spec.secrets!.AGENT_RUN_TOKEN!.reveal();
    const runId = spec.env!.AGENT_RUN_ID!;

    // Verify `browser` profile strictly blocks `bash` on /gate!
    const bashGate = await harness.routeFetch('http://app.test/api/agent-endpoint/gate', {
      method: 'POST',
      headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json' },
      body: JSON.stringify({ tool: 'bash', input: { command: 'whoami' }, phase: 'pre', toolCallId: 'x-bash' }),
    });
    expect(bashGate.status).toBe(403);

    const portalCredProvider: CredentialProvider = {
      async list() {
        return [];
      },
      async resolve(ref, target) {
        return Injection.fill(ref, target as never, new SecretValue('portal-pass-secret-777'));
      },
    };

    const result = await runPiAgentInstance({
      env: { ...spec.env, AGENT_RUN_TOKEN: token },
      fetch: harness.routeFetch,
      credentials: { provider: portalCredProvider, name: 'portal-vault' },
      tools: browserPack.handlers,
      toolSchemas: browserPack.schemas,
    });
    expect(result).toEqual({ outcome: 'done', turns: 2, summary: 'Logged in and read portal balance.' });

    // Secret was filled into Playwright field directly, never exposed in turns or transcript!
    expect(filledFields).toEqual([{ selector: '#password', value: 'portal-pass-secret-777' }]);
    const browserMsgs = seenTurns[1]!.messages.filter(m => m.role === 'tool');
    expect(browserMsgs.length).toBe(3);
    expect(browserMsgs.every(m => m.untrusted === true)).toBe(true);
    expect(JSON.stringify(seenTurns)).not.toContain('portal-pass-secret-777');
    const transcript = await harness.agents.transcript(runId);
    expect(JSON.stringify(transcript)).not.toContain('portal-pass-secret-777');
    expect(transcript.some(e => e.kind === 'credential' && e.ref === 'op://vault/vendor/pass')).toBe(true);
  });

  test('WS4: upgraded browser tool supports snapshot, screenshot contentBlocks, wait_for, select_option, press, scroll, list_frames, frameSelector iframe fills, fill_card, and storageState hooks', async () => {
    let currentUrl = '';
    const calls: Array<{ op: string; args: unknown }> = [];
    let savedStorageState: unknown = { cookies: [{ name: 'cart', value: 'tix-42' }], origins: [] };
    let restoredStorageState: unknown = null;

    const richDriver: BrowserDriver = {
      currentUrl: () => currentUrl,
      async goto(url) {
        currentUrl = url;
        calls.push({ op: 'goto', args: { url } });
        return { url, title: 'AMC Checkout', status: 200 };
      },
      async click(selector, opts) {
        calls.push({ op: 'click', args: { selector, opts } });
      },
      async fill(selector, value, opts) {
        calls.push({ op: 'fill', args: { selector, value, opts } });
      },
      async textContent(selector) {
        calls.push({ op: 'textContent', args: { selector } });
        return 'Order total $38.00';
      },
      async snapshot(opts) {
        calls.push({ op: 'snapshot', args: opts });
        return {
          url: currentUrl,
          title: 'AMC Checkout',
          tree: '[e1] button "Complete Order" (#pay-btn)',
          elements: [{ ref: 'e1', role: 'button', name: 'Complete Order', selector: '#pay-btn' }],
        };
      },
      async screenshot(opts) {
        calls.push({ op: 'screenshot', args: opts });
        return { mediaType: 'image/png', dataBase64: 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB', width: 1280, height: 720 };
      },
      async waitFor(opts) {
        calls.push({ op: 'waitFor', args: opts });
      },
      async selectOption(selector, value, opts) {
        calls.push({ op: 'selectOption', args: { selector, value, opts } });
      },
      async press(key, selector, opts) {
        calls.push({ op: 'press', args: { key, selector, opts } });
      },
      async scroll(opts) {
        calls.push({ op: 'scroll', args: opts });
      },
      async listFrames() {
        calls.push({ op: 'listFrames', args: {} });
        return [
          { name: 'main', url: currentUrl },
          { name: 'stripe-card', url: 'https://js.stripe.com/v3/elements-inner-card.html' },
        ];
      },
      async exportStorageState() {
        return savedStorageState;
      },
      async restoreStorageState(state) {
        restoredStorageState = state;
      },
    };

    const browserPack = createBrowserTool({ driver: richDriver });
    const usedRefs: Array<{ ref: string; target: unknown }> = [];
    const cardSecrets: Record<string, string> = {
      'ephemeral://act-1/card#number': '4111111111111111',
      'ephemeral://act-1/card#expiry': '08/29',
      'ephemeral://act-1/card#cvv': '424',
    };
    const mockCtx = {
      enableInternet: true,
      credentials: Object.keys(cardSecrets).map(ref => ({ ref, site: 'https://www.amctheatres.com' })),
      async useCredential(ref: string, target: any, runner: any) {
        usedRefs.push({ ref, target });
        const val = cardSecrets[ref];
        if (!val) throw new Error(`missing secret ${ref}`);
        await runner.fill(target.selector, val, target.frameSelector ? { frameSelector: target.frameSelector } : undefined);
        return { ref, provider: 'ephemeral', target, usedAt: new Date() };
      },
    };

    // Restore storageState queued before lazy driver init executes cleanly on first tool call.
    await browserPack.restoreStorageState({ cookies: [{ name: 'pref', value: 'imax' }] });

    const nav = (await browserPack.handlers.browser!({ action: 'navigate', url: 'https://www.amctheatres.com/checkout' }, mockCtx)) as any;
    expect(nav.title).toBe('AMC Checkout');
    expect(restoredStorageState).toEqual({ cookies: [{ name: 'pref', value: 'imax' }] });
    expect(browserPack.currentUrl()).toBe('https://www.amctheatres.com/checkout');

    const snap = (await browserPack.handlers.browser!({ action: 'snapshot', maxElements: 50 }, mockCtx)) as any;
    expect(snap.untrusted).toBe(true);
    expect(snap.elements[0]).toMatchObject({ ref: 'e1', selector: '#pay-btn' });

    const shot = (await browserPack.handlers.browser!({ action: 'screenshot', fullPage: true }, mockCtx)) as any;
    expect(shot.untrusted).toBe(true);
    expect(shot.contentBlocks).toHaveLength(2);
    expect(shot.contentBlocks[1]).toEqual({
      type: 'image',
      mediaType: 'image/png',
      dataBase64: 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB',
    });

    await browserPack.handlers.browser!({ action: 'wait_for', selector: 'input[name="cardnumber"]', frameSelector: 'iframe[name="stripe-card"]', timeoutMs: 5000 }, mockCtx);
    await browserPack.handlers.browser!({ action: 'select_option', selector: '#state', value: 'NY', frameSelector: 'iframe[name="billing"]' }, mockCtx);
    await browserPack.handlers.browser!({ action: 'press', key: 'Tab', selector: '#zip', frameSelector: 'iframe[name="billing"]' }, mockCtx);
    await browserPack.handlers.browser!({ action: 'scroll', direction: 'down', amount: 400 }, mockCtx);
    const frames = (await browserPack.handlers.browser!({ action: 'list_frames' }, mockCtx)) as any;
    expect(frames.frames).toHaveLength(2);
    expect(frames.frames[1].name).toBe('stripe-card');

    // fill_card fills each sub-field inside the payment iframe without leaking plaintext in its result!
    const fillCardRes = (await browserPack.handlers.browser!(
      {
        action: 'fill_card',
        cardRef: 'ephemeral://act-1/card',
        frameSelector: 'iframe[name="stripe-card"]',
        fields: {
          number: 'input[name="cardnumber"]',
          expiry: 'input[name="exp-date"]',
          cvv: 'input[name="cvc"]',
        },
      },
      mockCtx
    )) as any;
    expect(fillCardRes).toEqual({
      ok: true,
      filled: ['number', 'expiry', 'cvv'],
      cardRef: 'ephemeral://act-1/card',
      frameSelector: 'iframe[name="stripe-card"]',
      url: 'https://www.amctheatres.com/checkout',
      untrusted: true,
    });
    expect(JSON.stringify(fillCardRes)).not.toContain('4111111111111111');
    expect(JSON.stringify(fillCardRes)).not.toContain('424');
    expect(usedRefs.map(u => u.ref)).toEqual([
      'ephemeral://act-1/card#number',
      'ephemeral://act-1/card#expiry',
      'ephemeral://act-1/card#cvv',
    ]);
    const fillCalls = calls.filter(c => c.op === 'fill');
    expect(fillCalls).toEqual([
      { op: 'fill', args: { selector: 'input[name="cardnumber"]', value: '4111111111111111', opts: { frameSelector: 'iframe[name="stripe-card"]' } } },
      { op: 'fill', args: { selector: 'input[name="exp-date"]', value: '08/29', opts: { frameSelector: 'iframe[name="stripe-card"]' } } },
      { op: 'fill', args: { selector: 'input[name="cvc"]', value: '424', opts: { frameSelector: 'iframe[name="stripe-card"]' } } },
    ]);

    expect(await browserPack.exportStorageState()).toEqual(savedStorageState);
    await browserPack.close();
  });

  test('fetch extracts readable text from HTML responses by default, caps at 32 KiB, and supports raw: true', async () => {
    const bigHtml = `<!DOCTYPE html>
<html>
  <head>
    <title>Event Schedule</title>
    <style>body { color: red; } ${'.x{margin:0}'.repeat(5000)}</style>
    <script>window.__DATA__ = "${'a'.repeat(80000)}";</script>
  </head>
  <body>
    <!-- hidden comment -->
    <svg><path d="M0 0 L10 10"/></svg>
    <main><h1>Spring Showcase</h1><p>Tickets &amp; Hours: 10am &ndash; 6pm</p></main>
  </body>
</html>`;
    const bigJson = JSON.stringify({ items: Array.from({ length: 4000 }, (_, i) => `row-${i}`) });
    const mockFetch = (async (url: string | URL | Request) => {
      const target = String(url);
      if (target.endsWith('/page')) {
        return new Response(bigHtml, { status: 200, headers: { 'content-type': 'text/html; charset=utf-8' } });
      }
      return new Response(bigJson, { status: 200, headers: { 'content-type': 'application/json' } });
    }) as typeof globalThis.fetch;

    const fetchPack = createHardenedFetchTools({ fetch: mockFetch });
    const ctx = { enableInternet: true, credentials: [], async useCredential() { throw new Error('unused'); } };

    const extracted = (await fetchPack.handlers.fetch!({ url: 'https://example.com/page' }, ctx)) as any;
    expect(extracted.status).toBe(200);
    expect(extracted.untrusted).toBe(true);
    expect(extracted.truncated).toBe(false);
    expect(extracted.body).toContain('Event Schedule');
    expect(extracted.body).toContain('Spring Showcase');
    expect(extracted.body).toContain('Tickets & Hours');
    expect(extracted.body).not.toContain('window.__DATA__');
    expect(extracted.body).not.toContain('.x{margin:0}');
    expect(extracted.body).not.toContain('hidden comment');
    expect(extracted.body.length).toBeLessThan(200);

    const rawRes = (await fetchPack.handlers.fetch!({ url: 'https://example.com/page', raw: true }, ctx)) as any;
    expect(rawRes.body).toContain('<!DOCTYPE html>');
    expect(rawRes.truncated).toBe(true);
    expect(rawRes.body.length).toBe(32_768);

    const jsonRes = (await fetchPack.handlers.fetch!({ url: 'https://example.com/data.json' }, ctx)) as any;
    expect(jsonRes.truncated).toBe(true);
    expect(jsonRes.body.length).toBe(32_768);
  });

  test('browser snapshot forwards selector/filter/exclude and uses compact mode when elements exceed 25', async () => {
    const seenOpts: unknown[] = [];
    const manyElements = Array.from({ length: 30 }, (_, i) => ({
      ref: `e${i + 1}`,
      role: 'button',
      name: `Seat A${i + 1}`,
      selector: `[data-ss-ref="e${i + 1}"]`,
    }));
    const driver: BrowserDriver = {
      currentUrl: () => 'https://example.com/seats',
      async goto(url) {
        return { url, title: 'Seats', status: 200 };
      },
      async click() {},
      async fill() {},
      async textContent() {
        return '';
      },
      async snapshot(opts) {
        seenOpts.push(opts);
        const list = opts?.filter === 'A1' ? manyElements.slice(0, 2) : manyElements;
        return {
          url: 'https://example.com/seats',
          title: 'Seats',
          tree: list.map(e => `[${e.ref}] ${e.role} "${e.name}" (${e.selector})`).join('\n'),
          elements: list,
        };
      },
      async close() {},
    };

    const pack = createBrowserTool({ driver });
    const ctx = { enableInternet: true, credentials: [], async useCredential() { throw new Error('unused'); } };

    const large = (await pack.handlers.browser!(
      { action: 'snapshot', selector: '#seat-map', exclude: 'Occupied', maxElements: 100 },
      ctx
    )) as any;
    expect(seenOpts[0]).toEqual({ maxElements: 100, selector: '#seat-map', exclude: 'Occupied' });
    expect(large.count).toBe(30);
    expect(large.elements).toBeUndefined();
    expect(large.tree).toContain('[e1] button "Seat A1"');
    expect(large.untrusted).toBe(true);

    const small = (await pack.handlers.browser!(
      { action: 'snapshot', filter: 'A1' },
      ctx
    )) as any;
    expect(seenOpts[1]).toEqual({ filter: 'A1' });
    expect(small.count).toBe(2);
    expect(small.elements).toHaveLength(2);
    await pack.close();
  });
});
