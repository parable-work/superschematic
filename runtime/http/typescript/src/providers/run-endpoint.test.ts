import { describe, expect, test } from 'bun:test';
import { runAgentInstance } from './agent-runner.js';
import { createRunEndpoint } from './run-endpoint.js';

const env = { AGENT_ENDPOINT: 'https://example.test/run', AGENT_RUN_TOKEN: 'run-test' };

function openStream(frames: string, cancel: () => void): Response {
  return new Response(new ReadableStream<Uint8Array>({
    start(controller) {
      // Split CRLF, JSON and multibyte characters across chunks. Leave the
      // transport open to verify the reader stops at the terminal event.
      for (const byte of new TextEncoder().encode(frames)) controller.enqueue(Uint8Array.of(byte));
    },
    cancel,
  }), { headers: { 'content-type': 'text/event-stream; charset=utf-8' } });
}

describe('sandbox run endpoint', () => {
  test('runAgentInstance completes a streamed turn without waiting for the connection to close', async () => {
    const controller = new AbortController();
    let cancelled = false;
    const fetch = (async (url, init) => {
      expect(init?.signal).toBe(controller.signal);
      expect(new Headers(init?.headers).get('authorization')).toBe('Bearer run-test');
      if (String(url).endsWith('/finish')) return Response.json({});
      expect(JSON.parse(String(init?.body)).stream).toBe(true);
      return openStream(
        'event: start\r\ndata: {}\r\n\r\nevent: done\r\ndata: {"content":"caf\u00e9",\r\ndata: "stop":"end","toolCalls":[]}\r\n\r\n',
        () => { cancelled = true; }
      );
    }) as typeof globalThis.fetch;
    const result = await runAgentInstance({ env, fetch, signal: controller.signal });
    expect(result).toEqual({ outcome: 'done', turns: 1, summary: 'caf\u00e9' });
    expect(cancelled).toBe(true);
  });

  test('delivers incremental events, stops on a model error and rejects truncated turns', async () => {
    const { readTurn } = createRunEndpoint({ endpoint: env.AGENT_ENDPOINT, token: env.AGENT_RUN_TOKEN });
    let cancelled = false;
    const stream = openStream(
      'event: text_delta\ndata: {"delta":"hello"}\n\nevent: error\ndata: {"detail":"model stopped"}\n\n',
      () => { cancelled = true; }
    );
    const events: unknown[] = [];
    const result = await readTurn(stream, (event, data) => events.push([event, data]));
    expect(events).toEqual([['text_delta', { delta: 'hello' }]]);
    expect(result.error).toBe('model stopped');
    expect(cancelled).toBe(true);
    await expect(readTurn(new Response('event: start\ndata: {}\n\n', {
      headers: { 'content-type': 'text/event-stream' },
    }))).rejects.toThrow('ended before done');
  });

  test('reads an MCP message without a content type and merges problem details with structured fields', async () => {
    const fetch = (async () => new Response(`event: message\ndata: ${JSON.stringify({
      result: {
        isError: true,
        content: [{ text: '{"status":403,"detail":"approval pending"}' }],
        structuredContent: { status: 428, approval: 'approval-1' },
      },
    })}\n\n`)) as typeof globalThis.fetch;
    const { mcpCall } = createRunEndpoint({ endpoint: env.AGENT_ENDPOINT, token: env.AGENT_RUN_TOKEN, fetch });
    const result = await mcpCall('write', {});
    expect(result.problem).toEqual({ status: 428, detail: 'approval pending', approval: 'approval-1' });
  });

  test('cancels an open stream when the individual tool signal aborts', async () => {
    const run = new AbortController();
    const request = new AbortController();
    const { readTurn } = createRunEndpoint({ endpoint: env.AGENT_ENDPOINT, token: env.AGENT_RUN_TOKEN, signal: run.signal });
    let cancelled = false;
    const stream = openStream('event: start\ndata: {}\n\n', () => { cancelled = true; });
    const result = readTurn(stream, () => request.abort(new Error('stop reading')), request.signal);
    await expect(result).rejects.toThrow('stop reading');
    expect(cancelled).toBe(true);
    expect(run.signal.aborted).toBe(false);
  });

  for (const route of ['gate', 'mcp']) {
    test(`runAgentInstance aborts a pending ${route} approval without retrying or executing the tool`, async () => {
      const controller = new AbortController();
      const seen: string[] = [];
      const fetch = (async (url, init) => {
        expect(init?.signal).toBe(controller.signal);
        const path = String(url).split('/').at(-1)!;
        seen.push(path);
        if (path === 'turn') return Response.json({
          content: '', stop: 'toolUse', toolCalls: [{ id: 'c1', name: 'write', input: {} }],
        });
        setTimeout(() => controller.abort(new Error('cancel approval')), 10);
        const problem = { status: 428, code: 'approval_required' };
        if (path === 'gate') return Response.json(problem, { status: 428 });
        return Response.json({ result: { isError: true, structuredContent: problem } });
      }) as typeof globalThis.fetch;
      const result = runAgentInstance({
        env, fetch, signal: controller.signal, pollMs: 60_000,
        tools: route === 'gate' ? { write: async () => { seen.push('executed'); } } : {},
      });
      await expect(result).rejects.toThrow('cancel approval');
      expect(seen).toEqual(['turn', route]);
    });
  }
});
