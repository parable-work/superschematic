import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { McpEventError, validateWebhookCallbackUrl } from './mcp-events.js';
import {
  checkWebhookAddress,
  checkWebhookUrl,
  loadWebhookPolicy,
  parseWebhookPolicy,
  postWebhook,
  WEBHOOK_REFUSAL_REASONS,
  WebhookRefusal,
  type McpWebhookPolicy,
} from './mcp-webhook-policy.js';
import { StackConfigError } from './stackconfig.js';

interface Corpus {
  readonly reasons: readonly string[];
  readonly policies: Readonly<Record<string, McpWebhookPolicy>>;
  readonly urls: readonly { policy: string; url: string; want: string | null }[];
  readonly addresses: readonly { policy: string; host: string; address: string; want: string | null }[];
  readonly env: readonly {
    name: string;
    env: Record<string, string>;
    error?: string;
    want: { allowHosts: string[]; allowCidrs: number; allowHttp: boolean } | null;
  }[];
}

const corpus = JSON.parse(readFileSync(join(import.meta.dir, '..', '..', 'testdata', 'mcp_webhook_policy_parity.json'), 'utf8')) as Corpus;

function reasonOf(run: () => unknown): string | null {
  try {
    run();
    return null;
  } catch (error) {
    if (error instanceof WebhookRefusal) return error.reason;
    throw error;
  }
}

describe('webhook policy parity (mcp_webhook_policy_parity.json)', () => {
  test('names every reason', () => {
    expect([...WEBHOOK_REFUSAL_REASONS].sort()).toEqual([...corpus.reasons].sort());
  });

  test('decides callback URLs', () => {
    for (const tc of corpus.urls) {
      expect(reasonOf(() => checkWebhookUrl(tc.url, corpus.policies[tc.policy])), `${tc.url} under ${tc.policy}`).toBe(tc.want);
    }
  });

  test('decides resolved addresses', () => {
    for (const tc of corpus.addresses) {
      expect(reasonOf(() => checkWebhookAddress(tc.host, tc.address, corpus.policies[tc.policy])), `${tc.host} at ${tc.address} under ${tc.policy}`).toBe(
        tc.want
      );
    }
  });

  test('reads the environment', () => {
    for (const tc of corpus.env) {
      if (tc.want === null) {
        expect(() => parseWebhookPolicy(tc.env), tc.name).toThrow(tc.error);
        expect(() => loadWebhookPolicy(tc.env), tc.name).toThrow(StackConfigError);
        continue;
      }
      const policy = parseWebhookPolicy(tc.env);
      expect({ allowHosts: policy.allowHosts, allowCidrs: policy.allowCidrs?.length, allowHttp: policy.allowHttp }, tc.name).toEqual(tc.want);
    }
  });
});

describe('validateWebhookCallbackUrl', () => {
  test('keeps allowInsecureLocalhost', () => {
    for (const url of ['http://localhost:8080/hook', 'http://127.0.0.1/x', 'https://[::1]/x']) {
      expect(() => validateWebhookCallbackUrl(url, { allowInsecureLocalhost: true }), url).not.toThrow();
      expect(() => validateWebhookCallbackUrl(url), url).toThrow(McpEventError);
    }
  });

  test('refuses as invalid params with the reason', () => {
    try {
      validateWebhookCallbackUrl('https://169.254.169.254/latest/meta-data/', { policy: { allowCidrs: ['0.0.0.0/0'] } });
      throw new Error('allowed');
    } catch (error) {
      expect(error).toBeInstanceOf(McpEventError);
      expect((error as McpEventError).code).toBe(-32602);
      expect((error as McpEventError).data).toEqual({ reason: 'metadata' });
    }
  });
});

describe('postWebhook', () => {
  function serve() {
    const seen: string[] = [];
    const server = Bun.serve({
      hostname: '127.0.0.1',
      port: 0,
      async fetch(request) {
        seen.push(await request.text());
        return new Response('ok', { status: 202 });
      },
    });
    return { server, seen };
  }

  test('refuses a name that rebinds to a refused address, sending nothing', async () => {
    const { server, seen } = serve();
    try {
      // Allowlisted by name, the loopback address passes: the control.
      const allowed = await postWebhook(
        `http://rebind.example.com:${server.port}/hook`,
        { body: '{}' },
        { allowHosts: ['rebind.example.com'], allowHttp: true },
        { resolve: async () => ['127.0.0.1'] }
      );
      expect(allowed.status).toBe(202);
      // Under the default policy the name passes the URL check, then
      // resolves to a loopback address: refused before it connects.
      expect(() => checkWebhookUrl(`https://rebind.example.com:${server.port}/hook`)).not.toThrow();
      const refused = postWebhook(`https://rebind.example.com:${server.port}/hook`, { body: '{}' }, {}, { resolve: async () => ['127.0.0.1'] });
      await expect(refused).rejects.toMatchObject({ reason: 'loopback' });
      const metadata = postWebhook('https://rebind.example.com/hook', { body: '{}' }, { allowCidrs: ['0.0.0.0/0'] }, {
        resolve: async () => ['93.184.216.34', '169.254.169.254'],
      });
      await expect(metadata).rejects.toMatchObject({ reason: 'metadata' });
      expect(seen).toEqual(['{}']);
    } finally {
      server.stop(true);
    }
  });

  test('connects to the address it checked, not to one the system resolves', async () => {
    const { server, seen } = serve();
    try {
      // hook.test resolves nowhere on the system; the lookup answers the
      // checked loopback address, and the POST reaches it.
      const response = await postWebhook(
        `http://hook.test:${server.port}/deliveries`,
        { headers: { 'content-type': 'application/json' }, body: '{"n":1}' },
        { allowHosts: ['hook.test'], allowHttp: true },
        { resolve: async () => ['127.0.0.1'] }
      );
      expect(response.status).toBe(202);
      expect(response.body).toBe('ok');
      expect(seen).toEqual(['{"n":1}']);
    } finally {
      server.stop(true);
    }
  });

  test('refuses a name that does not resolve', async () => {
    await expect(postWebhook('https://nowhere.example.com/', { body: '' }, {}, { resolve: async () => [] })).rejects.toMatchObject({ reason: 'unresolved' });
  });
});
