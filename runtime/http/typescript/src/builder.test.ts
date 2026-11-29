import { describe, expect, test } from 'bun:test';
import { MemoryActionStore } from './agent-actions.js';
import type { Principal } from './auth.js';
import {
  BuilderError,
  PLATFORM_PERMISSIONS,
  PlaneEscalationError,
  analyzeMigrationSql,
  builderRoutes,
  computeDeployPinHash,
  createBuilderControlPlane,
  createBuilderMcpToolSet,
  hasExplicitPlatformPermission,
  isPlatformToolName,
  requirePlane2Caller,
  stripBuilderProdSecrets,
  stripPlatformPermissions,
  type RollbackSnapshot,
} from './builder.js';

const plane1ProductAgent: Principal = {
  subject: 'run_product_1',
  kind: 'agent',
  // Even if mistakenly given wildcard + platform.* permissions, Plane 1 agent MUST NEVER escalate.
  permissions: ['*', 'tasks.read', 'platform.develop', 'platform.deploy', 'platform.rollback'],
  claims: { run: 'run_product_1', agent: 'assistant', plane: 'product' },
};

const unstampedAgent: Principal = {
  subject: 'run_legacy_1',
  kind: 'agent',
  permissions: ['platform.develop'],
  claims: { run: 'run_legacy_1' },
};

const externalParty: Principal = {
  subject: 'party_guest_1',
  kind: 'party',
  permissions: ['platform.develop', 'platform.deploy'],
};

const wildcardHumanUser: Principal = {
  subject: 'user_household_owner',
  kind: 'user',
  // Wildcard `*` MUST NOT satisfy explicit Plane 2 platform.* permissions.
  permissions: ['*', 'tasks.*', 'agents.*'],
};

const plane2BuilderAgent: Principal = {
  subject: 'run_builder_1',
  kind: 'agent',
  permissions: [PLATFORM_PERMISSIONS.develop],
  claims: { run: 'run_builder_1', agent: 'builder', plane: 'platform' },
};

const plane2BuilderAgentWithDeploy: Principal = {
  subject: 'run_builder_escalated',
  kind: 'agent',
  // Even if mistakenly granted platform.deploy/rollback, agents are NEVER allowed to deploy or roll back.
  permissions: [PLATFORM_PERMISSIONS.develop, PLATFORM_PERMISSIONS.deploy, PLATFORM_PERMISSIONS.rollback],
  claims: { run: 'run_builder_escalated', agent: 'builder', plane: 'platform' },
};

const humanPlatformAdmin: Principal = {
  subject: 'user_admin_1',
  kind: 'user',
  permissions: [PLATFORM_PERMISSIONS.develop, PLATFORM_PERMISSIONS.deploy, PLATFORM_PERMISSIONS.rollback],
};

describe('Strict two-plane separation primitives', () => {
  test('strips platform.* permissions on Plane 1 and identifies platform tools', () => {
    expect(stripPlatformPermissions(['tasks.read', 'platform.develop', 'platform.deploy', 'platform.*', 'platform', 'calendar.write'])).toEqual([
      'tasks.read',
      'calendar.write',
    ]);
    expect(isPlatformToolName('builder.check')).toBe(true);
    expect(isPlatformToolName('platform.deploy')).toBe(true);
    expect(isPlatformToolName('!builder.build_all')).toBe(true);
    expect(isPlatformToolName('tasks.list')).toBe(false);
    expect(hasExplicitPlatformPermission(['*'], PLATFORM_PERMISSIONS.develop)).toBe(false);
    expect(hasExplicitPlatformPermission(['platform.develop'], PLATFORM_PERMISSIONS.develop)).toBe(true);
    expect(hasExplicitPlatformPermission(['platform.*'], PLATFORM_PERMISSIONS.deploy)).toBe(true);
  });

  test('strips Production deploy secrets from Builder sandbox environments', () => {
    const { clean, stripped } = stripBuilderProdSecrets({
      AGENT_RUN_ID: 'run_builder_1',
      PREVIEW_ORIGIN: 'https://preview.example.workers.dev',
      CLOUDFLARE_API_TOKEN: 'cf-prod-secret',
      NEON_API_KEY: 'neon-prod-secret',
      PROD_DATABASE_URL: 'postgres://prod',
      PRODUCTION_JWT_KEY: 'jwt-prod',
      PULUMI_ACCESS_TOKEN: 'pul-secret',
      OP_SERVICE_ACCOUNT_TOKEN: 'op-secret',
      CUSTOM_PROD_SECRET: 'custom-secret',
    }, [/^CUSTOM_PROD_/i]);

    expect(clean).toEqual({
      AGENT_RUN_ID: 'run_builder_1',
      PREVIEW_ORIGIN: 'https://preview.example.workers.dev',
    });
    expect(stripped).toEqual([
      'CLOUDFLARE_API_TOKEN',
      'CUSTOM_PROD_SECRET',
      'NEON_API_KEY',
      'OP_SERVICE_ACCOUNT_TOKEN',
      'PRODUCTION_JWT_KEY',
      'PROD_DATABASE_URL',
      'PULUMI_ACCESS_TOKEN',
    ]);
  });

  test('requirePlane2Caller enforces zero Plane 1 -> Plane 2 escalation and human-only deploy/rollback', () => {
    expect(() => requirePlane2Caller(null, PLATFORM_PERMISSIONS.develop)).toThrow(PlaneEscalationError);
    expect(() => requirePlane2Caller(plane1ProductAgent, PLATFORM_PERMISSIONS.develop)).toThrow(/Plane 1 product/);
    expect(() => requirePlane2Caller(unstampedAgent, PLATFORM_PERMISSIONS.develop)).toThrow(/platform plane claim/);
    expect(() => requirePlane2Caller(externalParty, PLATFORM_PERMISSIONS.develop)).toThrow(/external party/);
    expect(() => requirePlane2Caller(wildcardHumanUser, PLATFORM_PERMISSIONS.develop)).toThrow(/explicit platform\.develop/);

    // Plane 2 Builder agent may develop, but NEVER deploy or roll back.
    expect(requirePlane2Caller(plane2BuilderAgent, PLATFORM_PERMISSIONS.develop).subject).toBe('run_builder_1');
    expect(() => requirePlane2Caller(plane2BuilderAgentWithDeploy, PLATFORM_PERMISSIONS.deploy)).toThrow(/human admin/);
    expect(() => requirePlane2Caller(plane2BuilderAgentWithDeploy, PLATFORM_PERMISSIONS.rollback)).toThrow(/human admin/);

    // Human platform admin satisfies all three.
    expect(requirePlane2Caller(humanPlatformAdmin, PLATFORM_PERMISSIONS.develop).subject).toBe('user_admin_1');
    expect(requirePlane2Caller(humanPlatformAdmin, PLATFORM_PERMISSIONS.deploy).subject).toBe('user_admin_1');
    expect(requirePlane2Caller(humanPlatformAdmin, PLATFORM_PERMISSIONS.rollback).subject).toBe('user_admin_1');
  });
});

describe('SQL migration safety analyzer (TypeScript parity with Go)', () => {
  test('classifies additive DDL as safe with comment-invariant sha256 migrationHash', async () => {
    const r1 = await analyzeMigrationSql(`
      -- Add receipts table
      CREATE TABLE receipts (id TEXT PRIMARY KEY, amount_cents BIGINT NOT NULL);
      ALTER TABLE receipts ADD COLUMN memo TEXT;
      ALTER TABLE receipts ADD COLUMN verified BOOLEAN NOT NULL DEFAULT FALSE;
      CREATE INDEX CONCURRENTLY idx_receipts_verified ON receipts (verified);
    `);
    const r2 = await analyzeMigrationSql(`
      /* Block comment */
      CREATE TABLE receipts (id TEXT PRIMARY KEY, amount_cents BIGINT NOT NULL);
      ALTER TABLE receipts ADD COLUMN memo TEXT;
      ALTER TABLE receipts ADD COLUMN verified BOOLEAN NOT NULL DEFAULT FALSE;
      CREATE INDEX CONCURRENTLY idx_receipts_verified ON receipts (verified)
    `);
    expect(r1.verdict).toBe('safe');
    expect(r1.additiveOnly).toBe(true);
    expect(r1.hasDestructive).toBe(false);
    expect(r1.statementCount).toBe(4);
    expect(r1.migrationHash).toMatch(/^sha256:[0-9a-f]{64}$/);
    expect(r1.migrationHash).toBe(r2.migrationHash);
  });

  test('blocks destructive DDL by default and allows explicit ID or operator override', async () => {
    const sql = `
      ALTER TABLE accounts DROP COLUMN legacy_code;
      DROP TABLE stale_exports;
      TRUNCATE TABLE temp_jobs;
      DELETE FROM orphaned_rows;
    `;
    const blocked = await analyzeMigrationSql(sql);
    expect(blocked.verdict).toBe('blocked');
    expect(blocked.hasDestructive).toBe(true);
    expect(blocked.blocked.length).toBe(4);

    const partial = await analyzeMigrationSql(sql, { allow: blocked.blocked.slice(0, 2) });
    expect(partial.verdict).toBe('blocked');
    expect(partial.blocked.length).toBe(2);

    const allowedById = await analyzeMigrationSql(sql, { allow: blocked.blocked });
    expect(allowedById.verdict).toBe('warn');
    expect(allowedById.hasDestructive).toBe(true);
    expect(allowedById.blocked.length).toBe(0);

    const allowedDestructive = await analyzeMigrationSql(sql, { allowDestructive: true });
    expect(allowedDestructive.verdict).toBe('warn');
    expect(allowedDestructive.hasDestructive).toBe(true);
  });

  test('ignores keywords inside dollar-quoted function bodies and guarded DELETE statements', async () => {
    const sql = `
      CREATE OR REPLACE FUNCTION touch_row() RETURNS trigger AS $$
      BEGIN
        -- DROP TABLE inside dollar body must not trip destructive detector
        NEW.updated_at := now();
        RETURN NEW;
      END;
      $$ LANGUAGE plpgsql;
      DELETE FROM receipts WHERE id = 'abc; DROP TABLE receipts;';
      CREATE INDEX idx_receipts_created ON receipts (created_at);
    `;
    const report = await analyzeMigrationSql(sql);
    expect(report.verdict).toBe('warn');
    expect(report.hasDestructive).toBe(false);
    expect(report.statementCount).toBe(3);
    expect(report.findings.map(f => f.rule)).toEqual(['non_concurrent_index']);
  });
});

describe('Plane 2 Builder Control Plane end-to-end flow', () => {
  test('enforces feature branches, migration safety, SHA-pinned /a/<id> approval, tamper detection, human-only promote, and 1-tap rollback', async () => {
    const actionStore = new MemoryActionStore();
    const promoteCalls: { commitSha: string; migrationHash: string; actor: string }[] = [];
    const rollbackCalls: { snapshot: RollbackSnapshot; actor: string; reason?: string }[] = [];

    const controlPlane = createBuilderControlPlane({
      actionStore,
      actionBaseUrl: 'https://app.example.com',
      onCheck: async ({ branch }) => ({ ok: true, summary: `superschematic check passed on ${branch}` }),
      onBuildAll: async ({ branch }) => ({ ok: true, summary: `build-all generated dist on ${branch}` }),
      onTest: async ({ branch }) => ({ ok: true, summary: `unit + smoke tests passed on ${branch}` }),
      onPreviewDeploy: async ({ branch, commitSha }) => ({
        previewUrl: `https://preview-${commitSha.slice(0, 8)}.example.workers.dev`,
        smokeChecks: [{ name: 'preview smoke', status: 'passed', detail: `${branch} healthy` }],
      }),
      onPromote: async ({ deployment, principal }) => {
        promoteCalls.push({
          commitSha: deployment.commitSha,
          migrationHash: deployment.migrationHash,
          actor: principal.subject,
        });
        return {
          previousCommitSha: '0000111122223333444455556666777788889999',
          previousWorkerVersions: { api: 'v-prev-42', web: 'v-prev-17' },
          dbSnapshotId: 'neon-snap-2026-11-28',
          releaseUrl: 'https://app.example.com',
        };
      },
      onRollback: async ({ snapshot, principal, reason }) => {
        rollbackCalls.push({ snapshot, actor: principal.subject, ...(reason ? { reason } : {}) });
        return {
          restoredCommitSha: snapshot.previousCommitSha,
          ...(snapshot.previousWorkerVersions ? { restoredWorkerVersions: snapshot.previousWorkerVersions } : {}),
          detail: 'Restored previous Worker versions and database snapshot',
        };
      },
    });

    // 1. Plane 1 agent and wildcard user are completely locked out of Builder Control Plane.
    await expect(controlPlane.check(plane1ProductAgent, { branch: 'builder/receipts' })).rejects.toThrow(PlaneEscalationError);
    await expect(controlPlane.check(wildcardHumanUser, { branch: 'builder/receipts' })).rejects.toThrow(PlaneEscalationError);

    // 2. Protected branch main/master is refused even for authorized Builder agent.
    await expect(controlPlane.previewDeploy(plane2BuilderAgent, { branch: 'main', commitSha: 'abc1234' })).rejects.toThrow(BuilderError);
    await expect(
      controlPlane.requestDeployApproval(plane2BuilderAgent, {
        branch: 'master',
        commitSha: 'abc1234',
        checks: [{ name: 'check', status: 'passed' }],
      }),
    ).rejects.toThrow(/protected/);

    // 3. Blocked destructive migration or failing check is refused on deploy approval request.
    await expect(
      controlPlane.requestDeployApproval(plane2BuilderAgent, {
        branch: 'builder/drop-old',
        commitSha: 'aaaa1111bbbb2222',
        migrationSql: 'DROP TABLE accounts;',
        checks: [{ name: 'check', status: 'passed' }],
      }),
    ).rejects.toThrow(/destructive/);

    await expect(
      controlPlane.requestDeployApproval(plane2BuilderAgent, {
        branch: 'builder/failing',
        commitSha: 'aaaa1111bbbb2222',
        migrationSql: 'CREATE TABLE ok_table (id TEXT PRIMARY KEY);',
        checks: [{ name: 'tests', status: 'failed', detail: '1 assertion failed' }],
      }),
    ).rejects.toThrow(/failed/);

    // 4. Plane 2 Builder agent verifies, deploys preview, and requests SHA-pinned /a/<id> deploy approval.
    const branch = 'builder/add-receipts';
    const commitSha = 'feedface1234567890abcdef1234567890abcdef';
    const migrationSql = 'CREATE TABLE receipts (id TEXT PRIMARY KEY, memo TEXT);\nCREATE INDEX CONCURRENTLY idx_receipts_id ON receipts (id);';

    const checkRes = await controlPlane.check(plane2BuilderAgent, { branch });
    expect(checkRes.ok).toBe(true);
    const safety = await controlPlane.analyzeMigrations(plane2BuilderAgent, { sql: migrationSql });
    expect(safety.verdict).toBe('safe');
    const preview = await controlPlane.previewDeploy(plane2BuilderAgent, {
      branch,
      commitSha,
      migrationHash: safety.migrationHash,
    });
    expect(preview.previewUrl).toContain('feedface');

    const reqApproval = await controlPlane.requestDeployApproval(plane2BuilderAgent, {
      branch,
      commitSha,
      previewUrl: preview.previewUrl,
      diff: '+CREATE TABLE receipts (id TEXT PRIMARY KEY, memo TEXT);',
      migrationSql,
      checks: [
        { name: 'superschematic check', status: 'passed' },
        { name: 'build-all', status: 'passed' },
        ...preview.smokeChecks,
      ],
    });

    const expectedPin = await computeDeployPinHash({
      branch,
      commitSha,
      migrationHash: safety.migrationHash,
      targetEnvironment: 'production',
    });
    expect(reqApproval.pinHash).toBe(expectedPin);
    expect(reqApproval.actionUrl).toMatch(/^https:\/\/app\.example\.com\/a\/act_/);
    expect(reqApproval.actionSpec.blocks.map(b => b.type)).toEqual(['diff_preview', 'approval', 'text']);
    const approvalBlock = reqApproval.actionSpec.blocks[1]!;
    expect(approvalBlock.permission).toBe(PLATFORM_PERMISSIONS.deploy);

    // Ephemeral /a/<id> action is stored and open.
    const storedAction = await actionStore.get(reqApproval.actionId!);
    expect(storedAction?.state).toBe('open');

    // 5. Plane 2 Builder agent CANNOT self-promote even if granted platform.deploy!
    await expect(
      controlPlane.promoteDeployment(plane2BuilderAgentWithDeploy, {
        deploymentId: reqApproval.deployment.id,
        commitSha,
        migrationHash: safety.migrationHash,
        pinHash: expectedPin,
      }),
    ).rejects.toThrow(/human admin/);
    expect(promoteCalls.length).toBe(0);

    // 6. Tampered commitSha or migrationHash fails with 409 deploy_pin_mismatch!
    await expect(
      controlPlane.promoteDeployment(humanPlatformAdmin, {
        deploymentId: reqApproval.deployment.id,
        commitSha: 'deadbeef00000000000000000000000000000000',
        migrationHash: safety.migrationHash,
      }),
    ).rejects.toThrow(/commitSha mismatch/);

    await expect(
      controlPlane.promoteDeployment(humanPlatformAdmin, {
        deploymentId: reqApproval.deployment.id,
        commitSha,
        migrationHash: 'sha256:tampered',
      }),
    ).rejects.toThrow(/migrationHash mismatch/);
    expect(promoteCalls.length).toBe(0);

    // 7. Human admin with explicit platform.deploy promotes via separate HTTP route /api/builder/deployments/:id/promote.
    const routeHandler = builderRoutes(controlPlane, {
      authenticate: req => {
        const who = req.headers.get('x-test-caller');
        if (who === 'product-agent') return plane1ProductAgent;
        if (who === 'builder-agent') return plane2BuilderAgent;
        if (who === 'admin') return humanPlatformAdmin;
        return null;
      },
    });

    // Plane 1 agent calling /api/builder/mcp gets 403 plane_escalation_forbidden.
    const escalatedMcp = await routeHandler(
      new Request('https://app.example.com/api/builder/mcp', {
        method: 'POST',
        headers: {
          'content-type': 'application/json',
          accept: 'application/json, text/event-stream',
          'x-test-caller': 'product-agent',
        },
        body: JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'tools/list' }),
      }),
    );
    expect(escalatedMcp?.status).toBe(403);
    expect(((await escalatedMcp!.json()) as { code: string }).code).toBe('plane_escalation_forbidden');

    // Plane 2 Builder agent calling /api/builder/mcp sees ONLY develop tools (zero promote/rollback tools!).
    const builderMcpResp = await routeHandler(
      new Request('https://app.example.com/api/builder/mcp', {
        method: 'POST',
        headers: {
          'content-type': 'application/json',
          accept: 'application/json, text/event-stream',
          'x-test-caller': 'builder-agent',
        },
        body: JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'tools/list' }),
      }),
    );
    expect(builderMcpResp?.status).toBe(200);
    const rawMcpText = await builderMcpResp!.text();
    const mcpJsonLine = rawMcpText.includes('data: ')
      ? rawMcpText.split('\n').find(l => l.startsWith('data: '))!.slice('data: '.length)
      : rawMcpText;
    const mcpBody = JSON.parse(mcpJsonLine) as { result: { tools: { name: string }[] } };
    const toolNames = mcpBody.result.tools.map(t => t.name);
    expect(toolNames).toContain('builder.check');
    expect(toolNames).toContain('builder.analyze_migrations');
    expect(toolNames).toContain('builder.request_deploy_approval');
    expect(toolNames.some(n => n.includes('promote') || n.includes('rollback'))).toBe(false);

    // Direct toolset construction also refuses Plane 1 agent.
    expect(() => createBuilderMcpToolSet(controlPlane, plane1ProductAgent)).toThrow(PlaneEscalationError);

    // Human admin promotes via POST /api/builder/deployments/:id/promote.
    const promoteResp = await routeHandler(
      new Request(`https://app.example.com/api/builder/deployments/${reqApproval.deployment.id}/promote`, {
        method: 'POST',
        headers: { 'content-type': 'application/json', 'x-test-caller': 'admin' },
        body: JSON.stringify({ commitSha, migrationHash: safety.migrationHash, pinHash: expectedPin }),
      }),
    );
    expect(promoteResp?.status).toBe(200);
    const promotedBody = (await promoteResp!.json()) as { deployment: { state: string; rollbackSnapshot?: RollbackSnapshot } };
    expect(promotedBody.deployment.state).toBe('promoted');
    expect(promotedBody.deployment.rollbackSnapshot?.previousCommitSha).toBe('0000111122223333444455556666777788889999');
    expect(promotedBody.deployment.rollbackSnapshot?.dbSnapshotId).toBe('neon-snap-2026-11-28');
    expect(promoteCalls.length).toBe(1);

    // 8. 1-tap rollback: builder agent rejected (403), human admin restores recorded snapshot (200).
    const agentRollbackResp = await routeHandler(
      new Request(`https://app.example.com/api/builder/deployments/${reqApproval.deployment.id}/rollback`, {
        method: 'POST',
        headers: { 'content-type': 'application/json', 'x-test-caller': 'builder-agent' },
        body: JSON.stringify({ reason: 'unauthorized attempt' }),
      }),
    );
    expect(agentRollbackResp?.status).toBe(403);

    const adminRollbackResp = await routeHandler(
      new Request(`https://app.example.com/api/builder/deployments/${reqApproval.deployment.id}/rollback`, {
        method: 'POST',
        headers: { 'content-type': 'application/json', 'x-test-caller': 'admin' },
        body: JSON.stringify({ reason: 'elevated error rate on preview' }),
      }),
    );
    expect(adminRollbackResp?.status).toBe(200);
    const rollbackBody = (await adminRollbackResp!.json()) as {
      deployment: { state: string; rolledBackBy: string };
      restoredCommitSha: string;
      restoredWorkerVersions?: Record<string, string>;
    };
    expect(rollbackBody.deployment.state).toBe('rolled_back');
    expect(rollbackBody.deployment.rolledBackBy).toBe('user_admin_1');
    expect(rollbackBody.restoredCommitSha).toBe('0000111122223333444455556666777788889999');
    expect(rollbackBody.restoredWorkerVersions).toEqual({ api: 'v-prev-42', web: 'v-prev-17' });
    expect(rollbackCalls.length).toBe(1);
    expect(rollbackCalls[0]!.snapshot.dbSnapshotId).toBe('neon-snap-2026-11-28');
  });
});
