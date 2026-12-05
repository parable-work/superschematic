import { describe, expect, test } from 'bun:test';
import {
  AGENT_PERMISSIONS,
  AgentsError,
  createAgents,
  defaultAutonomy,
  type AgentsIfcOptions,
  type AgentsOptions,
} from './agents.js';
import type { Principal } from './auth.js';
import {
  FlowState,
  IfcResolutionError,
  PolicyRegistry,
  ReaderSets,
  checkSandboxIfcBoundary,
  enforceClassificationMonotonicity,
  publicLabel,
  restrictedLabel,
} from './ifc.js';
import type { SandboxProvider, SandboxSpec } from './providers/index.js';
import type { QueueDefinition } from './queue.js';

type Row = Record<string, unknown>;

function makeTestHarness(opts: {
  readonly ifcMode?: 'enforce' | 'ask-declassify' | 'audit-only';
  readonly ifcMaxClearance?: Record<string, string | number> | null;
  readonly enableInternet?: boolean;
  readonly allowUntrustedInternetWithConfidentialReads?: boolean;
  readonly ifc?: AgentsIfcOptions;
  readonly teamMembers?: Array<{ team: string; member: string }>;
  readonly failTeamLookup?: () => boolean;
  readonly initialStatus?: 'queued' | 'running';
} = {}) {
  let seq = 0;
  const matches = (row: Row, filter?: Record<string, Record<string, unknown>>): boolean => {
    if (!filter) return true;
    for (const [k, cond] of Object.entries(filter)) {
      if (!cond || typeof cond !== 'object') continue;
      if ('eq' in cond && row[k] !== cond.eq) return false;
      if ('isNull' in cond && Boolean(row[k] === null || row[k] === undefined) !== Boolean(cond.isNull)) return false;
      if ('in' in cond && Array.isArray(cond.in) && !cond.in.includes(row[k])) return false;
    }
    return true;
  };
  const makeTable = (def: Row, rows: Row[] = [], onFindMany?: () => void) => ({
    def,
    rows,
    async findOne(filter: Record<string, Record<string, unknown>>) {
      return rows.find(r => matches(r, filter)) ?? null;
    },
    async findMany(filter?: Record<string, Record<string, unknown>>) {
      onFindMany?.();
      return { rows: rows.filter(r => matches(r, filter)) };
    },
    async createOne(values: Row) {
      const row = { id: values.id ?? `id-${++seq}`, ...values };
      rows.push(row);
      return row;
    },
    async updateOne(id: unknown, patch: Row) {
      const row = rows.find(r => r.id === id);
      if (!row) throw new Error(`missing row ${String(id)}`);
      Object.assign(row, patch);
      return row;
    },
  });

  const agentId = 'agent-1';
  const runId = 'run-1';
  const definitionsRows: Row[] = [
    {
      id: agentId,
      name: 'hr-assistant',
      role: 'agent',
      _version: 1,
      ifcMode: opts.ifcMode ?? 'enforce',
      ifcMaxClearance: opts.ifcMaxClearance ?? null,
      allowUntrustedInternetWithConfidentialReads: opts.allowUntrustedInternetWithConfidentialReads ?? false,
      limits: {
        ...(opts.enableInternet !== undefined ? { enableInternet: opts.enableInternet } : {}),
      },
    },
  ];
  const runsRows: Row[] = [
    {
      id: runId,
      agent: agentId,
      agentName: 'hr-assistant',
      definitionVersion: 1,
      trigger: 'principal',
      actingForKind: 'party',
      actingFor: 'party-1',
      actingForTable: 'Party',
      targets: [{ table: 'CandidateNote', key: 'note-1' }],
      status: opts.initialStatus ?? 'running',
      ifcFlowState: null,
      ifcEgressBlocks: 0,
      ifcDeclassifications: 0,
      approvals: 0,
      reads: 0,
      writes: 0,
      messagesSent: 0,
      transcript: [],
    },
  ];
  const policiesRows: Row[] = [];
  const approvalsRows: Row[] = [];
  const controlsRows: Row[] = [{ id: 'ctrl-all', agent: null, paused: false, warnAt: 80 }];
  const accessLogRows: Row[] = [];
  const grantsRows: Row[] = [];
  const rolesRows: Row[] = [{ id: 'role-agent', name: 'agent', permissions: ['*'] }];
  const teamMemberRows: Row[] = (opts.teamMembers ?? []).map((tm, i) => ({ id: `tm-${i + 1}`, ...tm }));
  const notesRows: Row[] = [
    { id: 'note-1', ownerId: 'alice', audience: 'private', effectiveAudience: ['alice'], sensitivity: 'confidential', body: 'Alice private HR note' },
    { id: 'note-public', ownerId: 'alice', audience: 'everyone', effectiveAudience: null, sensitivity: 'none', body: 'Public handbook' },
  ];

  const orm: Record<string, any> = {
    agent: makeTable({ name: 'Agent', agents: 'definitions' }, definitionsRows),
    agentRun: makeTable({ name: 'AgentRun', agents: 'runs' }, runsRows),
    agentPolicy: makeTable({ name: 'AgentPolicy', agents: 'policies' }, policiesRows),
    agentApproval: makeTable({ name: 'AgentApproval', agents: 'approvals', events: [{ kind: 'approval.requested' }] }, approvalsRows),
    agentControl: makeTable({ name: 'AgentControl', agents: 'controls' }, controlsRows),
    accessLog: makeTable({ name: 'AccessEntry', access: 'log' }, accessLogRows),
    grant: makeTable({ name: 'Grant', access: 'grants' }, grantsRows),
    userRole: makeTable({ name: 'UserRole', access: 'roles' }, rolesRows),
    teamMember: makeTable({ name: 'TeamMember', access: 'teamMembers' }, teamMemberRows, () => {
      if (opts.failTeamLookup?.()) throw new Error('database connection lost');
    }),
    candidateNote: makeTable({ name: 'CandidateNote' }, notesRows),
    async query() {
      return { rows: [] };
    },
    asSystem() {
      return orm;
    },
    as() {
      return orm;
    },
    withBehaviorCaller() {
      return orm;
    },
    async transaction(fn: (tx: any) => Promise<any>) {
      return fn(orm);
    },
  };

  const sentMessages: Array<Record<string, unknown>> = [];
  const startedSpecs: SandboxSpec[] = [];
  const raisedEvents: Array<Record<string, unknown>> = [];

  const sandbox: SandboxProvider = {
    async start(spec) {
      startedSpecs.push(spec);
      return { id: `sbx-${startedSpecs.length}`, startedAt: new Date('2026-12-05T12:00:00Z') };
    },
    async cancel() {},
    async status(id) {
      return { id, state: 'running' };
    },
    async cost(id) {
      return { id, wallSeconds: 1, cpuSeconds: 1 };
    },
  };

  const requests = { name: 'AgentRunRequest', table: 'agent_run_request', fields: [], statements: { insert: 'INSERT', dueIn: 'INSERT' } } as unknown as QueueDefinition;

  const basePolicies = [
    { name: 'personnel', levels: ['none', 'internal', 'confidential'] },
  ];
  const baseTables = {
    CandidateNote: { policy: 'personnel', field: 'sensitivity', monotonic: true, overridePermission: 'personnel.declassify' },
  };

  const buildAgents = () =>
    createAgents({
      orm,
      requests,
      endpoint: 'http://localhost/api/agents',
      sandboxSlot: 'default',
      providers: {
        sandbox: async () => sandbox,
        configured: () => [{ slot: 'default' }],
      } as any,
      notifier: {
        async raise(_tx, event) {
          raisedEvents.push(event as unknown as Record<string, unknown>);
        },
      },
      inbound: {
        async send(input) {
          sentMessages.push(input as unknown as Record<string, unknown>);
          return { outcome: 'sent', message: `msg-${sentMessages.length}` };
        },
      },
      ifc: {
        policies: basePolicies,
        tables: baseTables,
        ...opts.ifc,
      },
    } as AgentsOptions);

  const runPrincipal: Principal = {
    subject: runId,
    kind: 'agent',
    permissions: ['*'],
    claims: { run: runId },
  };

  return {
    orm,
    agents: buildAgents(),
    buildAgents,
    runPrincipal,
    runId,
    agentId,
    runsRows,
    approvalsRows,
    accessLogRows,
    teamMemberRows,
    sentMessages,
    startedSpecs,
    raisedEvents,
  };
}

describe('TypeScript @agents IFC runtime integration (#924)', () => {
  test('externalEgress autonomy defaults to ask', () => {
    expect(defaultAutonomy('externalEgress')).toBe('ask');
  });

  test('enforce mode: reading Alice private row blocks everyone write and message_party (403) while allowing Alice private write', async () => {
    const h = makeTestHarness({ ifcMode: 'enforce' });

    // Observe Alice's private confidential row
    const snap = await h.agents.observeRow(h.runPrincipal, 'CandidateNote', {
      id: 'note-1',
      ownerId: 'alice',
      effectiveAudience: ['alice'],
      sensitivity: 'confidential',
    });
    expect(snap.readers).toEqual({ kind: 'only', principals: ['alice'] });
    expect(snap.clearances).toEqual({ personnel: 2 });

    // Writing to another Alice private confidential row succeeds without friction
    const okWrite = await h.agents.checkEgress(h.runPrincipal, {
      operation: 'CandidateNote.createOne',
      operationClass: 'internalWrite',
      params: { body: 'Summary for Alice' },
      destinationRow: {
        table: 'CandidateNote',
        row: { ownerId: 'alice', effectiveAudience: ['alice'], sensitivity: 'confidential' },
      },
    });
    expect(okWrite.allowed).toBe(true);

    // Writing to an everyone row is blocked with 403 egress_widens_readers
    const blockedPublic = await h.agents.checkEgress(h.runPrincipal, {
      operation: 'CandidateNote.updateOne',
      operationClass: 'internalWrite',
      params: { id: 'note-public', body: 'leaked' },
      destinationRow: {
        table: 'CandidateNote',
        row: { ownerId: 'alice', effectiveAudience: null, sensitivity: 'none' },
      },
    });
    expect(blockedPublic.allowed).toBe(false);
    if (!blockedPublic.allowed) {
      expect(blockedPublic.status).toBe(403);
      expect(blockedPublic.code).toBe('egress_widens_readers');
    }

    // Calling message_party MCP tool is also blocked with 403
    const tools = await h.agents.mcpTools(h.runPrincipal);
    const mpOutcome = await tools.call('message_party', { channel: 'email', body: 'Here is Alice secret' });
    expect('problem' in mpOutcome).toBe(true);
    if ('problem' in mpOutcome) {
      expect(mpOutcome.problem.status).toBe(403);
      expect(mpOutcome.problem.code).toBe('egress_widens_readers');
    }
    expect(h.sentMessages.length).toBe(0);

    // Run counter and @accessLog recorded both blocks
    expect(h.runsRows[0]!.ifcEgressBlocks).toBe(2);
    expect(h.accessLogRows.filter(e => e.kind === 'ifcEgressBlock').length).toBe(2);
  });

  test('ask-declassify mode: routes strictly to Alice, blocks Bob approval, approves exact payload, invalidates on 1-char edit', async () => {
    const h = makeTestHarness({
      ifcMode: 'ask-declassify',
      ifc: {
        approverCandidates: () => [
          { principal: 'alice', clearances: { personnel: 2 } },
          { principal: 'bob', clearances: { personnel: 2 } },
          { principal: 'carol', clearances: { personnel: 1 } },
        ],
        principalClearances: p => (p.subject === 'carol' ? { personnel: 1 } : { personnel: 2 }),
      },
    });

    await h.agents.observeRow(h.runPrincipal, 'CandidateNote', {
      id: 'note-1',
      ownerId: 'alice',
      effectiveAudience: ['alice'],
      sensitivity: 'confidential',
    });

    // Attempt message_party -> 428 approval_required routed strictly to Alice
    const tools = await h.agents.mcpTools(h.runPrincipal);
    const payload = { channel: 'email', body: 'Approved summary for vendor' };
    const first = await tools.call('message_party', payload);
    expect('problem' in first).toBe(true);
    if ('problem' in first) {
      expect(first.problem.status).toBe(428);
      expect(first.problem.code).toBe('approval_required');
    }
    expect(h.approvalsRows.length).toBe(1);
    const approvalId = String(h.approvalsRows[0]!.id);
    const meta = h.approvalsRows[0]!.ifcDeclassification as { eligibleApprovers: string[] };
    expect(meta.eligibleApprovers).toEqual(['alice']);
    // Notifier event only lists Alice as eligible approver
    expect(h.raisedEvents.length).toBe(1);
    expect((h.raisedEvents[0]!.payload as Record<string, unknown>).eligibleApprovers).toEqual(['alice']);

    // Bob (even with agents.approve permission!) cannot approve Alice's declassification
    const bob: Principal = { subject: 'bob', kind: 'user', permissions: [AGENT_PERMISSIONS.approve] };
    await expect(h.agents.approve(bob, approvalId)).rejects.toThrow(AgentsError);

    // Alice approves the declassification
    const alice: Principal = { subject: 'alice', kind: 'user', permissions: [AGENT_PERMISSIONS.approve] };
    await h.agents.approve(alice, approvalId);

    // Changing a single character of the payload invalidates/supersedes the approval hash -> 428 again!
    const mutated = await tools.call('message_party', { channel: 'email', body: 'Approved summary for vendor!' });
    expect('problem' in mutated).toBe(true);
    if ('problem' in mutated) {
      expect(mutated.problem.status).toBe(428);
      expect(mutated.problem.code).toBe('approval_required');
    }
    expect(h.approvalsRows[0]!.state).toBe('superseded');
    expect(h.sentMessages.length).toBe(0);

    // Approve the new exact payload and replay it verbatim -> succeeds and increments ifcDeclassifications!
    const approval2Id = String(h.approvalsRows[1]!.id);
    await h.agents.approve(alice, approval2Id);
    const replayed = await tools.call('message_party', { channel: 'email', body: 'Approved summary for vendor!' });
    expect('result' in replayed).toBe(true);
    expect(h.sentMessages.length).toBe(1);
    expect(h.runsRows[0]!.ifcDeclassifications).toBe(1);
    expect(h.approvalsRows[1]!.state).toBe('used');
  });

  test('narrowing {alice, bob} -> {alice} succeeds; widening -> {alice, bob, carol} is blocked', async () => {
    const h = makeTestHarness({ ifcMode: 'enforce' });
    await h.agents.observeRead(h.runPrincipal, restrictedLabel('default', ['alice', 'bob']), {
      table: 'Doc',
      key: 'd-1',
    });

    const narrow = await h.agents.checkEgress(h.runPrincipal, {
      operation: 'Doc.createOne',
      params: { to: ['alice'] },
      destination: restrictedLabel('default', ['alice']),
    });
    expect(narrow.allowed).toBe(true);

    const widen = await h.agents.checkEgress(h.runPrincipal, {
      operation: 'Doc.createOne',
      params: { to: ['alice', 'bob', 'carol'] },
      destination: restrictedLabel('default', ['alice', 'bob', 'carol']),
    });
    expect(widen.allowed).toBe(false);
    if (!widen.allowed) {
      expect(widen.status).toBe(403);
      expect(widen.code).toBe('egress_widens_readers');
      expect(widen.error).toEqual({
        code: 'egress_widens_readers',
        addedReaders: ['carol'],
        destinationIsEveryone: false,
        emptyReaderSet: false,
      });
    }
  });

  test('empty intersection {alice} join {bob} blocks shared writes, suppresses normal notifications, requires ifcAdmin', async () => {
    const h = makeTestHarness({ ifcMode: 'ask-declassify' });
    await h.agents.observeRead(h.runPrincipal, restrictedLabel('default', ['alice']), { table: 'Doc', key: 'a' });
    await h.agents.observeRead(h.runPrincipal, restrictedLabel('default', ['bob']), { table: 'Doc', key: 'b' });

    const snap = await h.agents.flowStateOf(h.runId);
    expect(snap.readers).toEqual({ kind: 'only', principals: [] });

    const blocked = await h.agents.checkEgress(h.runPrincipal, {
      operation: 'Doc.createOne',
      params: { body: 'combined' },
      destination: restrictedLabel('default', ['alice']),
    });
    expect(blocked.allowed).toBe(false);
    if (!blocked.allowed) {
      expect(blocked.status).toBe(428);
      expect(blocked.declassification?.eligibleApprovers).toEqual([]);
    }
    // No normal user notification emitted when eligibleApprovers is empty
    expect(h.raisedEvents.length).toBe(0);

    const approvalId = String(h.approvalsRows[0]!.id);
    const alice: Principal = { subject: 'alice', kind: 'user', permissions: [AGENT_PERMISSIONS.approve] };
    await expect(h.agents.approve(alice, approvalId)).rejects.toThrow(AgentsError);

    const admin: Principal = { subject: 'sec-admin', kind: 'user', permissions: [AGENT_PERMISSIONS.approve, AGENT_PERMISSIONS.ifcAdmin] };
    await h.agents.approve(admin, approvalId);
    expect(h.approvalsRows[0]!.state).toBe('approved');
  });

  test('multi-turn persistence survives across turns and fresh createAgents (sandbox/replica restart) and stays monotonic', async () => {
    const h = makeTestHarness({ ifcMode: 'enforce' });

    // Turn 1: read Alice private row
    await h.agents.observeRead(h.runPrincipal, restrictedLabel('default', ['alice'], { personnel: 2 }), {
      table: 'CandidateNote',
      key: 'note-1',
    });

    // Simulate replica / sandbox restart with brand-new createAgents instance reading same DB
    const restartedAgents = h.buildAgents();

    // Turn 2: read public row -- FlowState must NOT loosen!
    const snapAfterPublic = await restartedAgents.observeRead(h.runPrincipal, publicLabel('default'), {
      table: 'PublicDoc',
      key: 'doc-1',
    });
    expect(snapAfterPublic.readers).toEqual({ kind: 'only', principals: ['alice'] });
    expect(snapAfterPublic.clearances).toEqual({ personnel: 2 });

    // Turn 2 egress to everyone is still blocked
    const egress = await restartedAgents.checkEgress(h.runPrincipal, {
      operation: 'PublicDoc.createOne',
      params: { body: 'summary' },
      destination: publicLabel('default'),
    });
    expect(egress.allowed).toBe(false);
    if (!egress.allowed) expect(egress.status).toBe(403);
  });

  test('fresh @teamMembers expansion detects mid-run team additions and fails closed on expansion error', async () => {
    let shouldFail = false;
    const h = makeTestHarness({
      ifcMode: 'enforce',
      teamMembers: [
        { team: 'team-hr', member: 'alice' },
        { team: 'team-hr', member: 'bob' },
      ],
      failTeamLookup: () => shouldFail,
    });

    // Read row scoped to team-hr -> expands freshly to {alice, bob}
    const snap = await h.agents.observeRow(h.runPrincipal, 'CandidateNote', {
      id: 'note-team',
      effectiveAudience: ['team-hr'],
      sensitivity: 'internal',
    });
    expect(snap.readers).toEqual({ kind: 'only', principals: ['alice', 'bob'] });

    // Mid-run: Carol is added to team-hr!
    h.teamMemberRows.push({ id: 'tm-3', team: 'team-hr', member: 'carol' });

    // Egress to team-hr expands FRESHLY to {alice, bob, carol} -> blocked because Carol was added!
    const egress = await h.agents.checkEgress(h.runPrincipal, {
      operation: 'CandidateNote.updateOne',
      params: { id: 'note-team', body: 'updated' },
      destinationRow: {
        table: 'CandidateNote',
        row: { id: 'note-team', effectiveAudience: ['team-hr'], sensitivity: 'internal' },
      },
    });
    expect(egress.allowed).toBe(false);
    if (!egress.allowed) {
      expect(egress.status).toBe(403);
      expect(egress.error).toEqual({
        code: 'egress_widens_readers',
        addedReaders: ['carol'],
        destinationIsEveryone: false,
        emptyReaderSet: false,
      });
    }

    // Fail-closed when @teamMembers query errors
    shouldFail = true;
    await expect(
      h.agents.observeRow(h.runPrincipal, 'CandidateNote', {
        id: 'note-team',
        effectiveAudience: ['team-hr'],
        sensitivity: 'internal',
      }),
    ).rejects.toThrow(AgentsError);
  });

  test('tainted run creating a new @audience + @classification row auto-narrows audience and level', async () => {
    const h = makeTestHarness({ ifcMode: 'enforce' });
    await h.agents.observeRead(h.runPrincipal, restrictedLabel('default', ['alice'], { personnel: 2 }), {
      table: 'CandidateNote',
      key: 'note-1',
    });

    const prepared = await h.agents.prepareNewRow(
      h.runPrincipal,
      'CandidateNote',
      { ownerId: 'alice', body: 'Derived summary' },
      { hasAudience: true, ownerField: 'ownerId' },
    );
    expect(prepared.egress.allowed).toBe(true);
    expect(prepared.values.audience).toBe('private');
    expect(prepared.values.sensitivity).toBe('confidential');
  });

  test('SandboxSpec refuses enableInternet: true with maxClearance > none unless explicitly opted in (and audited)', async () => {
    const refused = makeTestHarness({
      initialStatus: 'queued',
      ifcMaxClearance: { personnel: 'confidential' },
      enableInternet: true,
      allowUntrustedInternetWithConfidentialReads: false,
    });
    await refused.agents.handle({ step: 'start', run: refused.runId });
    expect(refused.startedSpecs.length).toBe(0);
    expect(refused.runsRows[0]!.outcome).toBe('refused');
    expect(String(refused.runsRows[0]!.detail)).toContain('allowUntrustedInternetWithConfidentialReads');

    const optedIn = makeTestHarness({
      initialStatus: 'queued',
      ifcMaxClearance: { personnel: 'confidential' },
      enableInternet: true,
      allowUntrustedInternetWithConfidentialReads: true,
    });
    await optedIn.agents.handle({ step: 'start', run: optedIn.runId });
    expect(optedIn.startedSpecs.length).toBe(1);
    expect(optedIn.startedSpecs[0]!.enableInternet).toBe(true);
    expect(optedIn.accessLogRows.some(e => e.kind === 'ifcAudit' && e.operation === 'sandbox.enableInternet')).toBe(true);

    // Pure helper check too
    const reg = new PolicyRegistry([{ name: 'personnel', levels: ['none', 'internal', 'confidential'] }]);
    expect(checkSandboxIfcBoundary({ ifcMaxClearance: { personnel: 'none' } }, true, { policies: reg }).allowed).toBe(true);
    expect(checkSandboxIfcBoundary({ ifcMaxClearance: { personnel: 'internal' } }, true, { policies: reg }).allowed).toBe(false);
  });

  test('audit-only mode records violation without blocking, and monotonic classification refuses downgrade without overridePermission', async () => {
    const h = makeTestHarness({ ifcMode: 'audit-only' });
    await h.agents.observeRow(
      h.runPrincipal,
      'CandidateNote',
      { id: 'note-1', ownerId: 'alice', effectiveAudience: ['alice'], sensitivity: 'confidential' },
      { field: 'ssn', revealAuthorizedPrincipals: ['alice'] },
    );

    const audited = await h.agents.checkEgress(h.runPrincipal, {
      operation: 'PublicReport.createOne',
      params: { body: 'summary' },
      destination: publicLabel('default'),
    });
    expect(audited.allowed).toBe(true);
    if (audited.allowed) {
      expect(audited.mode).toBe('audit-only');
      expect(audited.auditedError?.code).toBe('egress_widens_readers');
    }
    expect(h.accessLogRows.some(e => e.kind === 'ifcAudit')).toBe(true);

    // Monotonicity helper
    const reg = new PolicyRegistry([{ name: 'personnel', levels: ['none', 'internal', 'confidential'] }]);
    const tableCls = { policy: 'personnel', field: 'sensitivity', monotonic: true, overridePermission: 'personnel.declassify' };
    expect(() => enforceClassificationMonotonicity(tableCls, reg, 'confidential', 'internal', ['notes.write'])).toThrow(IfcResolutionError);
    expect(() => enforceClassificationMonotonicity(tableCls, reg, 'confidential', 'internal', ['personnel.declassify'])).not.toThrow();
    expect(() => enforceClassificationMonotonicity(tableCls, reg, 'internal', 'confidential', ['notes.write'])).not.toThrow();
    expect(FlowState.fromSnapshot(null).readers).toEqual(ReaderSets.everyone());
  });
});
