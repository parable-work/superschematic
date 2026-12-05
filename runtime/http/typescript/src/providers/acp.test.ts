import { describe, expect, test } from 'bun:test';
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { SecretValue } from '../secret.js';
import { ACP_PROTOCOL_VERSION, AcpRunnerError, runAcpSession, type AcpTranscriptEntry } from './acp.js';

/**
 * Fake ACP JSON-RPC 2.0 subprocess script supporting:
 * - normal MCP tool call echoing back to the configured `POST /api/mcp` server
 *   with `@autonomy("ask")` 428 approval pause/retry/resume
 * - protocol mismatch mode
 * - mid-tool-call hang with a grandchild process (to prove process-group kill
 *   and synthetic cancelled toolResult frames)
 * - stderr/stdout flood mode (to prove output cap enforcement)
 */
const FAKE_ACP_AGENT_JS = `
const readline = require('node:readline');
const { spawn } = require('node:child_process');
const fs = require('node:fs');

const mode = process.env.FAKE_ACP_MODE || 'mcp-approval';
const pidFile = process.env.FAKE_ACP_GRANDCHILD_PID_FILE || '';
const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });

let mcpUrl = '';
let authHeader = '';

function send(obj) {
  process.stdout.write(JSON.stringify(obj) + '\\n');
}

async function callMcp(name, args) {
  for (let attempt = 0; attempt < 25; attempt++) {
    const res = await fetch(mcpUrl, {
      method: 'POST',
      headers: { 'content-type': 'application/json', authorization: authHeader },
      body: JSON.stringify({ jsonrpc: '2.0', id: attempt + 1, method: 'tools/call', params: { name, arguments: args } }),
    });
    const body = await res.json();
    if (res.status === 428 || body?.result?.structuredContent?.code === 'approval_required') {
      send({
        jsonrpc: '2.0',
        method: 'session/update',
        params: { update: { kind: 'progress', message: 'paused awaiting @autonomy(ask) approval' } },
      });
      await new Promise(r => setTimeout(r, 40));
      continue;
    }
    return body;
  }
  throw new Error('approval timed out');
}

rl.on('line', async (line) => {
  if (!line.trim()) return;
  const msg = JSON.parse(line);
  if (msg.method === 'initialize') {
    if (mode === 'bad-protocol') {
      send({ jsonrpc: '2.0', id: msg.id, result: { protocolVersion: 99 } });
      return;
    }
    send({ jsonrpc: '2.0', id: msg.id, result: { protocolVersion: msg.params.protocolVersion } });
    return;
  }
  if (msg.method === 'session/new') {
    const srv = (msg.params.mcpServers || [])[0] || {};
    mcpUrl = srv.url || '';
    const hdr = (srv.headers || []).find(h => h.name.toLowerCase() === 'authorization');
    authHeader = hdr ? hdr.value : '';
    send({ jsonrpc: '2.0', id: msg.id, result: { sessionId: 'acp-sess-1' } });
    return;
  }
  if (msg.method === 'session/cancel') {
    process.stderr.write('received session/cancel\\n');
    return;
  }
  if (msg.method === 'session/prompt') {
    if (mode === 'stderr-flood') {
      const chunk = 'X'.repeat(4096);
      for (let i = 0; i < 64; i++) process.stderr.write(chunk);
      await new Promise(r => setTimeout(r, 5000));
      return;
    }
    if (mode === 'hang-with-grandchild') {
      const grand = spawn(process.execPath, ['-e', 'setTimeout(() => {}, 60000)'], { stdio: 'ignore' });
      if (pidFile) fs.writeFileSync(pidFile, String(grand.pid));
      send({
        jsonrpc: '2.0',
        method: 'session/update',
        params: { update: { kind: 'tool_call', toolCallId: 'tc-inflight-1', toolName: 'transfer_funds', input: { amount: 500, token: authHeader } } },
      });
      await new Promise(() => {});
      return;
    }
    // Default: mcp-approval mode. Echo a tool call to POST /api/mcp, log bearer token to test redaction.
    process.stderr.write('debug auth=' + authHeader + '\\n');
    send({
      jsonrpc: '2.0',
      method: 'session/update',
      params: { update: { kind: 'tool_call', toolCallId: 'tc-1', toolName: 'send_invoice', input: { invoiceId: 'inv-42', secretEcho: authHeader } } },
    });
    const mcpRes = await callMcp('send_invoice', { invoiceId: 'inv-42' });
    const text = mcpRes?.result?.content?.[0]?.text ?? JSON.stringify(mcpRes);
    send({
      jsonrpc: '2.0',
      method: 'session/update',
      params: { update: { kind: 'tool_result', toolCallId: 'tc-1', toolName: 'send_invoice', content: text + ' ' + authHeader } },
    });
    send({
      jsonrpc: '2.0',
      method: 'session/update',
      params: { update: { kind: 'agent_message_chunk', text: 'Invoice sent via MCP: ' + text } },
    });
    send({ jsonrpc: '2.0', id: msg.id, result: { stopReason: 'end_turn', text: 'Invoice sent via MCP: ' + text } });
  }
});
`;

function processAlive(pid: number): boolean {
  try {
    process.kill(pid, 0);
  } catch {
    return false;
  }
  // A zombie awaiting its reaper answers signal 0 yet runs nothing.
  try {
    const stat = readFileSync(`/proc/${pid}/stat`, 'utf8');
    return stat[stat.lastIndexOf(')') + 2] !== 'Z';
  } catch {
    return true;
  }
}

// waitProcessGone reports whether pid is gone within timeoutMs: a
// process-group kill takes effect asynchronously.
async function waitProcessGone(pid: number, timeoutMs = 3000): Promise<boolean> {
  const deadline = Date.now() + timeoutMs;
  while (processAlive(pid)) {
    if (Date.now() > deadline) return false;
    await new Promise(r => setTimeout(r, 25));
  }
  return true;
}

describe('ACP stdio bridge runner (#930)', () => {
  test('drives fake ACP subprocess against POST /api/mcp with @autonomy("ask") pause/resume and redacts run token', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'acp-test-'));
    const scriptPath = join(dir, 'fake-acp.cjs');
    writeFileSync(scriptPath, FAKE_ACP_AGENT_JS, 'utf8');

    const runToken = 'grant_acp_secret_token_9876543210';
    let approved = false;
    let mcpCalls = 0;

    const server = createServer((req, res) => {
      let body = '';
      req.on('data', chunk => {
        body += chunk.toString('utf8');
      });
      req.on('end', () => {
        expect(req.url).toBe('/api/mcp');
        expect(req.headers.authorization).toBe(`Bearer ${runToken}`);
        const rpc = JSON.parse(body) as { id: number; params?: { name?: string; arguments?: Record<string, unknown> } };
        mcpCalls++;
        if (!approved) {
          // Simulate @autonomy("ask") pausing on first call, then approving asynchronously.
          setTimeout(() => {
            approved = true;
          }, 80);
          res.writeHead(428, { 'content-type': 'application/json' });
          res.end(
            JSON.stringify({
              jsonrpc: '2.0',
              id: rpc.id,
              result: {
                isError: true,
                structuredContent: { code: 'approval_required', approval: 'appr-1' },
                content: [{ type: 'text', text: 'Approval required for send_invoice' }],
              },
            })
          );
          return;
        }
        res.writeHead(200, { 'content-type': 'application/json' });
        res.end(
          JSON.stringify({
            jsonrpc: '2.0',
            id: rpc.id,
            result: {
              content: [{ type: 'text', text: `sent:${String(rpc.params?.arguments?.invoiceId ?? '')}` }],
            },
          })
        );
      });
    });

    await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve));
    const addr = server.address() as { port: number };
    const streamed: AcpTranscriptEntry[] = [];

    try {
      const result = await runAcpSession(
        {
          command: [process.execPath, scriptPath],
          mcpEndpointUrl: `http://127.0.0.1:${addr.port}/api/mcp`,
          bearerToken: new SecretValue(runToken),
          maxOutputBytes: 64 * 1024,
          env: { FAKE_ACP_MODE: 'mcp-approval' },
          onTranscriptEntry: entry => {
            streamed.push(entry);
          },
        },
        'Send invoice inv-42'
      );

      expect(result.outcome).toBe('done');
      expect(result.sessionId).toBe('acp-sess-1');
      expect(result.finalText).toContain('sent:inv-42');
      expect(mcpCalls).toBeGreaterThanOrEqual(2);
      expect(streamed.some(e => e.kind === 'progress' && e.content?.includes('@autonomy(ask)'))).toBe(true);
      expect(streamed.some(e => e.kind === 'toolCall' && e.toolName === 'send_invoice')).toBe(true);
      expect(streamed.some(e => e.kind === 'toolResult' && e.content?.includes('sent:inv-42'))).toBe(true);

      // Token must NEVER leak into transcript entries or stderr.
      const serialized = JSON.stringify(result);
      expect(serialized).not.toContain(runToken);
      expect(result.stderr).toContain('[redacted]');
    } finally {
      server.close();
      rmSync(dir, { recursive: true, force: true });
    }
  });

  test('fails closed on ACP protocolVersion mismatch', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'acp-proto-'));
    const scriptPath = join(dir, 'fake-acp.cjs');
    writeFileSync(scriptPath, FAKE_ACP_AGENT_JS, 'utf8');
    try {
      let caught: unknown;
      try {
        await runAcpSession(
          {
            command: [process.execPath, scriptPath],
            mcpEndpointUrl: 'http://127.0.0.1:9/api/mcp',
            bearerToken: new SecretValue('grant_test_proto_123456'),
            maxOutputBytes: 64 * 1024,
            protocolVersion: ACP_PROTOCOL_VERSION,
            env: { FAKE_ACP_MODE: 'bad-protocol' },
          },
          'hello'
        );
      } catch (err) {
        caught = err;
      }
      expect(caught).toBeInstanceOf(AcpRunnerError);
      expect((caught as AcpRunnerError).code).toBe('protocol_mismatch');
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  test('cancelling mid-tool-call emits synthetic cancelled toolResult and kills the entire process group including grandchildren', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'acp-cancel-'));
    const scriptPath = join(dir, 'fake-acp.cjs');
    const pidFile = join(dir, 'grandchild.pid');
    writeFileSync(scriptPath, FAKE_ACP_AGENT_JS, 'utf8');

    const controller = new AbortController();
    let seenToolCall = false;

    try {
      const result = await runAcpSession(
        {
          command: [process.execPath, scriptPath],
          mcpEndpointUrl: 'http://127.0.0.1:9/api/mcp',
          bearerToken: new SecretValue('grant_cancel_secret_999999'),
          maxOutputBytes: 64 * 1024,
          cancelGraceMs: 150,
          env: { FAKE_ACP_MODE: 'hang-with-grandchild', FAKE_ACP_GRANDCHILD_PID_FILE: pidFile },
          onTranscriptEntry: entry => {
            if (entry.kind === 'toolCall' && entry.toolCallId === 'tc-inflight-1') {
              seenToolCall = true;
              setTimeout(() => controller.abort(), 50);
            }
          },
        },
        'run long tool',
        { signal: controller.signal }
      );

      expect(seenToolCall).toBe(true);
      expect(result.outcome).toBe('cancelled');
      // Synthetic cancelled toolResult frame preserves valid session history!
      const synthetic = result.transcript.find(
        e => e.kind === 'toolResult' && e.toolCallId === 'tc-inflight-1' && e.cancelled === true && e.synthetic === true
      );
      expect(synthetic).toBeDefined();
      expect(JSON.stringify(result)).not.toContain('grant_cancel_secret_999999');

      // Grandchild process MUST be dead (process-group kill worked).
      expect(existsSync(pidFile)).toBe(true);
      const grandchildPid = Number(readFileSync(pidFile, 'utf8').trim());
      expect(grandchildPid).toBeGreaterThan(0);
      expect(await waitProcessGone(grandchildPid)).toBe(true);
    } finally {
      if (existsSync(pidFile)) {
        const pid = Number(readFileSync(pidFile, 'utf8').trim());
        if (pid > 0) {
          try {
            process.kill(pid, 'SIGKILL');
          } catch {
            // already dead
          }
        }
      }
      rmSync(dir, { recursive: true, force: true });
    }
  });

  test('enforces strict maxOutputBytes cap on unbounded stderr via readCapped', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'acp-cap-'));
    const scriptPath = join(dir, 'fake-acp.cjs');
    writeFileSync(scriptPath, FAKE_ACP_AGENT_JS, 'utf8');
    try {
      const result = await runAcpSession(
        {
          command: [process.execPath, scriptPath],
          mcpEndpointUrl: 'http://127.0.0.1:9/api/mcp',
          bearerToken: new SecretValue('grant_cap_secret_123456'),
          maxOutputBytes: 4096,
          env: { FAKE_ACP_MODE: 'stderr-flood' },
        },
        'flood'
      );
      expect(result.outcome).toBe('output_capped');
      expect(result.truncated).toBe(true);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });
});
