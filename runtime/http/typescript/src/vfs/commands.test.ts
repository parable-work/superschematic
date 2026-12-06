import { describe, expect, it } from 'bun:test';
import { readdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import type { McpTool, McpToolSet } from '../mcp.js';
import type { SearchProvider, SearchQuery, SearchResult } from '../providers/search.js';
import {
  createFetchTextCommand,
  createVfsSession,
  createWebSearchCommand,
  validateVfsCommandName,
  wrapVfsVirtualCommand,
  type VfsVirtualCommand,
} from './index.js';

function makeMockToolSet(tools: readonly McpTool[] = []): McpToolSet {
  return {
    list: () => tools,
    call: async name => ({
      problem: { type: 'about:blank', title: 'Not Found', status: 404, detail: `no tool ${name}` },
    }),
  };
}

const SAMPLE_TOOLS: readonly McpTool[] = [
  {
    name: 'get_status',
    title: 'Get status',
    description: 'Returns internal service status.',
    inputSchema: { type: 'object', properties: {} },
    annotations: { readOnlyHint: true },
  },
];

describe('Composable Virtual CLI Commands (wrapVfsVirtualCommand + createVfsSession.commands)', () => {
  it('registers custom commands, decodes UTF-8 stdin, exposes cwd/env, and updates README, bashTool, and systemPrompt', async () => {
    const echoUpper: VfsVirtualCommand = {
      name: 'shout-upper',
      description: 'Uppercases args or UTF-8 stdin and includes GREETING env var.',
      usage: '[text...]',
      execute: (args, ctx) => {
        const input = args.length > 0 ? args.join(' ') : ctx.stdin.trim();
        return {
          stdout: `${ctx.env.GREETING ?? ''}:${ctx.cwd}:${input.toUpperCase()}\n`,
          exitCode: 0,
        };
      },
    };

    const session = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      env: { GREETING: 'hi' },
      commands: [echoUpper],
    });

    const direct = await session.exec('shout-upper hello world');
    expect(direct.exitCode).toBe(0);
    expect(direct.stdout).toBe('hi:/:HELLO WORLD\n');
    expect(direct.untrusted).toBe(false);

    const piped = await session.exec('printf "café résumé" | shout-upper');
    expect(piped.exitCode).toBe(0);
    expect(piped.stdout).toBe('hi:/:CAFÉ RÉSUMÉ\n');
    expect(piped.untrusted).toBe(false);

    // Documentation surfaces list custom command name, usage, and description
    expect(session.bashTool.description).toContain('shout-upper');
    expect(session.bashTool.description).toContain('Uppercases args or UTF-8 stdin');
    const prompt = session.systemPrompt();
    expect(prompt).toContain('shout-upper [text...]');
    expect(prompt).toContain('Uppercases args or UTF-8 stdin');
    const readme = await session.exec('cat /README.md');
    expect(readme.stdout).toContain('## Additional Commands');
    expect(readme.stdout).toContain('`shout-upper [text...]`');

    // Metrics record commandCalls accurately
    const calls = session.metrics().commandCalls;
    expect(calls).toHaveLength(2);
    expect(calls[0]!.command).toBe('shout-upper');
    expect(calls[0]!.args).toEqual(['hello', 'world']);
    expect(calls[0]!.ok).toBe(true);
    expect(calls[0]!.exitCode).toBe(0);
    expect(calls[0]!.untrusted).toBe(false);
    expect(calls[0]!.stdoutBytes).toBeGreaterThan(0);
    expect(calls[1]!.args).toEqual([]);
  });

  it('propagates static untrusted: true (even on throw), dynamic ctx.markUntrusted(), and dynamic result.untrusted: true', async () => {
    const staticUntrusted: VfsVirtualCommand = {
      name: 'ext-static',
      untrusted: true,
      execute: args => {
        if (args[0] === '--boom') {
          throw new Error('upstream exploded');
        }
        return { stdout: 'static payload\n' };
      },
    };

    const dynamicCtxUntrusted: VfsVirtualCommand = {
      name: 'ext-ctx',
      execute: (args, ctx) => {
        if (args[0] === '--taint') {
          ctx.markUntrusted();
        }
        return { stdout: 'ctx payload\n' };
      },
    };

    const dynamicResultUntrusted: VfsVirtualCommand = {
      name: 'ext-res',
      execute: args => ({
        stdout: 'res payload\n',
        untrusted: args[0] === '--taint',
      }),
    };

    const session = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      commands: [staticUntrusted, dynamicCtxUntrusted, dynamicResultUntrusted],
    });

    const r1 = await session.exec('ext-static');
    expect(r1.exitCode).toBe(0);
    expect(r1.untrusted).toBe(true);

    // Even if an untrusted command throws, the exec stays untrusted and error is caught cleanly.
    const r2 = await session.exec('ext-static --boom');
    expect(r2.exitCode).toBe(1);
    expect(r2.stderr).toContain('ext-static: upstream exploded');
    expect(r2.untrusted).toBe(true);

    // Dynamic ctx.markUntrusted()
    const r3clean = await session.exec('ext-ctx');
    expect(r3clean.untrusted).toBe(false);
    const r3tainted = await session.exec('ext-ctx --taint');
    expect(r3tainted.untrusted).toBe(true);

    // Dynamic result.untrusted: true
    const r4clean = await session.exec('ext-res');
    expect(r4clean.untrusted).toBe(false);
    const r4tainted = await session.exec('ext-res --taint');
    expect(r4tainted.untrusted).toBe(true);

    // Subsequent clean exec is NOT contaminated by prior untrusted execs
    const r5clean = await session.exec('echo clean');
    expect(r5clean.untrusted).toBe(false);

    const calls = session.metrics().commandCalls;
    expect(calls).toHaveLength(6);
    expect(calls[1]!.ok).toBe(false);
    expect(calls[1]!.error).toBe('upstream exploded');
    expect(calls[1]!.untrusted).toBe(true);
    expect(calls[2]!.untrusted).toBe(false);
    expect(calls[3]!.untrusted).toBe(true);
    expect(calls[4]!.untrusted).toBe(false);
    expect(calls[5]!.untrusted).toBe(true);
  });

  it('rejects invalid command names and collisions with built-ins or duplicate custom commands', async () => {
    for (const bad of ['', '-dash', '_under', 'has space', 'a/b', 'a.b', '$bad']) {
      expect(() => validateVfsCommandName(bad)).toThrow(/Invalid VFS command name/u);
    }

    const noop = (name: string): VfsVirtualCommand => ({
      name,
      execute: () => ({ stdout: '' }),
    });

    // Collision with default `api`
    await expect(
      createVfsSession({ toolSet: makeMockToolSet(SAMPLE_TOOLS), mode: 'thin', commands: [noop('api')] })
    ).rejects.toThrow(/collides/u);

    // Collision with custom commandName
    await expect(
      createVfsSession({
        toolSet: makeMockToolSet(SAMPLE_TOOLS),
        mode: 'thin',
        commandName: 'opsctl',
        commands: [noop('opsctl')],
      })
    ).rejects.toThrow(/collides/u);

    // Collision with `todo` when checklist is enabled
    await expect(
      createVfsSession({
        toolSet: makeMockToolSet(SAMPLE_TOOLS),
        mode: 'thin',
        checklist: true,
        commands: [noop('todo')],
      })
    ).rejects.toThrow(/collides/u);

    // `todo` is allowed when checklist is NOT enabled
    const todoOk = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      checklist: false,
      commands: [noop('todo')],
    });
    expect((await todoOk.exec('todo')).exitCode).toBe(0);

    // Duplicate custom command names rejected
    await expect(
      createVfsSession({
        toolSet: makeMockToolSet(SAMPLE_TOOLS),
        mode: 'thin',
        commands: [noop('dup-cmd'), noop('dup-cmd')],
      })
    ).rejects.toThrow(/collides/u);

    // Direct wrapVfsVirtualCommand reservedNames check
    expect(() => wrapVfsVirtualCommand(noop('api'), { reservedNames: ['api'] })).toThrow(/collides/u);
  });

  it('spills oversized untrusted custom command output to /tmp/ and excludes it from checkpoint snapshots', async () => {
    const bigUntrusted: VfsVirtualCommand = {
      name: 'big-ext',
      untrusted: true,
      execute: () => ({
        stdout: JSON.stringify(
          Array.from({ length: 80 }, (_, idx) => ({ id: idx + 1, note: `external record ${idx + 1} `.repeat(3) }))
        ) + '\n',
      }),
    };

    const manualSpill: VfsVirtualCommand = {
      name: 'manual-spill',
      execute: async (_args, ctx) => {
        const spilled = await ctx.spillOutput('secret external payload\n'.repeat(50));
        return {
          stdout: spilled.preview,
          untrusted: true,
        };
      },
    };

    const session = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      maxInlineChars: 600,
      commands: [bigUntrusted, manualSpill],
    });

    // Write a clean file in /tmp/ that SHOULD be exported
    await session.exec('printf "clean note" > /tmp/notes.txt');

    // Oversized output from untrusted command spills at exec() boundary
    const res = await session.exec('big-ext');
    expect(res.exitCode).toBe(0);
    expect(res.truncated).toBe(true);
    expect(res.untrusted).toBe(true);
    expect(res.stdout).toContain('[Output spilled to /tmp/out-1.json');

    // Manual ctx.spillOutput from a command that returns untrusted: true
    const manualRes = await session.exec('manual-spill');
    expect(manualRes.exitCode).toBe(0);
    expect(manualRes.untrusted).toBe(true);
    expect(manualRes.stdout).toContain('[Output spilled to /tmp/out-2.txt');

    // Even with includeSpills: true, BOTH untrusted spill files must be excluded from checkpoint export!
    const snapshot = await session.exportTmpSnapshot({ includeSpills: true });
    const exportedPaths = snapshot.map(f => f.path);
    expect(exportedPaths).toContain('/tmp/notes.txt');
    expect(exportedPaths).not.toContain('/tmp/out-1.json');
    expect(exportedPaths).not.toContain('/tmp/out-2.txt');
  });
});

describe('createWebSearchCommand', () => {
  function makeMockSearchProvider(results: readonly SearchResult[]): {
    provider: Pick<SearchProvider, 'search'>;
    queries: SearchQuery[];
  } {
    const queries: SearchQuery[] = [];
    return {
      queries,
      provider: {
        search: async q => {
          queries.push(q);
          return results.slice(0, q.limit ?? results.length);
        },
      },
    };
  }

  const MOCK_RESULTS: readonly SearchResult[] = [
    { title: 'Acme Pricing', url: 'https://acme.example/pricing', snippet: 'Starter $10, Pro $49' },
    { title: 'Acme Docs', url: 'https://docs.acme.example/start', snippet: 'Getting started guide' },
    { title: 'Other Result', url: 'https://other.example/info', snippet: 'Unrelated info' },
  ];

  it('handles positional query, stdin query, --limit/-n, --domains, --recency, --compact, and tainting', async () => {
    const { provider, queries } = makeMockSearchProvider(MOCK_RESULTS);
    const session = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      commands: [createWebSearchCommand({ provider, defaultLimit: 5, maxLimit: 10 })],
    });

    // Positional query + default limit
    const r1 = await session.exec('web-search acme pricing');
    expect(r1.exitCode).toBe(0);
    expect(r1.untrusted).toBe(true);
    expect(JSON.parse(r1.stdout)).toHaveLength(3);
    expect(queries[0]).toEqual({ query: 'acme pricing', limit: 5 });

    // Stdin query + -n + --domains + --recency + --compact (JSONL)
    const r2 = await session.exec(
      'printf "acme docs" | web-search -n 2 --domains acme.example,docs.acme.example --recency week --compact'
    );
    expect(r2.exitCode).toBe(0);
    expect(r2.untrusted).toBe(true);
    const lines = r2.stdout.trim().split('\n');
    expect(lines).toHaveLength(2);
    expect(JSON.parse(lines[0]!).url).toBe('https://acme.example/pricing');
    expect(queries[1]).toEqual({
      query: 'acme docs',
      limit: 2,
      recencyDays: 7,
      includeDomains: ['acme.example', 'docs.acme.example'],
    });

    // Limit clamps to maxLimit
    await session.exec('web-search --limit 999 --recency day test');
    expect(queries[2]).toEqual({ query: 'test', limit: 10, recencyDays: 1 });

    // Month & year recency
    await session.exec('web-search --recency month foo');
    expect(queries[3]!.recencyDays).toBe(30);
    await session.exec('web-search --recency year bar');
    expect(queries[4]!.recencyDays).toBe(365);

    // Invalid recency fails cleanly
    const badRecency = await session.exec('web-search --recency century foo');
    expect(badRecency.exitCode).toBe(1);
    expect(badRecency.stderr).toContain('invalid recency');

    // Help prints usage
    const help = await session.exec('web-search --help');
    expect(help.exitCode).toBe(0);
    expect(help.stdout).toContain('Usage: web-search');
  });

  it('enforces allowedDomains, enableInternet: false, and beforeSearch gating', async () => {
    const { provider, queries } = makeMockSearchProvider(MOCK_RESULTS);

    // allowedDomains enforcement
    const allowSession = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      commands: [createWebSearchCommand({ provider, allowedDomains: ['acme.example'] })],
    });

    const implicitAllow = await allowSession.exec('web-search pricing');
    expect(implicitAllow.exitCode).toBe(0);
    expect(queries[0]!.includeDomains).toEqual(['acme.example']);

    const subdomainAllow = await allowSession.exec('web-search --domains docs.acme.example pricing');
    expect(subdomainAllow.exitCode).toBe(0);
    expect(queries[1]!.includeDomains).toEqual(['docs.acme.example']);

    const disallowed = await allowSession.exec('web-search --domains evil.example pricing');
    expect(disallowed.exitCode).toBe(1);
    expect(disallowed.stderr).toContain('not permitted by allowedDomains');
    expect(disallowed.untrusted).toBe(true);

    // enableInternet: false
    const noNetSession = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      commands: [createWebSearchCommand({ provider, enableInternet: false })],
    });
    const noNet = await noNetSession.exec('web-search acme');
    expect(noNet.exitCode).toBe(1);
    expect(noNet.stderr).toContain('egress is disabled');
    expect(noNet.untrusted).toBe(true);

    // beforeSearch gate rejection
    const gatedSession = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      commands: [
        createWebSearchCommand({
          provider,
          beforeSearch: q => {
            if (q.query.includes('forbidden')) {
              throw new Error('search quota exceeded');
            }
          },
        }),
      ],
    });
    const gated = await gatedSession.exec('web-search forbidden topic');
    expect(gated.exitCode).toBe(1);
    expect(gated.stderr).toContain('search quota exceeded');
    expect(gated.untrusted).toBe(true);
  });
});

describe('createFetchTextCommand', () => {
  function makeMockFetch(
    handler: (url: string, init?: RequestInit) => Response | Promise<Response>
  ): typeof fetch {
    return (async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      return handler(url, init);
    }) as typeof fetch;
  }

  it('extracts readable HTML text, passes through JSON/plain text, supports --raw, --json, stdin URLs, and --max-bytes', async () => {
    const htmlDoc = `<!doctype html><html><head><title>Acme Pricing</title><style>.x{color:red}</style><script>alert(1)</script></head><body><h1>Plans</h1><p>Pro plan is $49/mo &amp; includes SSO.</p></body></html>`;
    const jsonDoc = JSON.stringify({ plan: 'pro', price: 49 });
    const plainDoc = 'Line one\nLine two\n';
    const largeDoc = 'A'.repeat(500);

    const fetchImpl = makeMockFetch(url => {
      if (url === 'https://acme.example/pricing') {
        return new Response(htmlDoc, { status: 200, headers: { 'content-type': 'text/html; charset=utf-8' } });
      }
      if (url === 'https://acme.example/api.json') {
        return new Response(jsonDoc, { status: 200, headers: { 'content-type': 'application/json' } });
      }
      if (url === 'https://acme.example/notes.txt') {
        return new Response(plainDoc, { status: 200, headers: { 'content-type': 'text/plain' } });
      }
      if (url === 'https://acme.example/big.txt') {
        return new Response(largeDoc, { status: 200, headers: { 'content-type': 'text/plain' } });
      }
      return new Response('not found', { status: 404 });
    });

    const session = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      commands: [createFetchTextCommand({ fetchImpl, maxBytes: 400 })],
    });

    // HTML extraction
    const htmlRes = await session.exec('fetch-text https://acme.example/pricing');
    expect(htmlRes.exitCode).toBe(0);
    expect(htmlRes.untrusted).toBe(true);
    expect(htmlRes.stdout).toContain('Acme Pricing');
    expect(htmlRes.stdout).toContain('Pro plan is $49/mo & includes SSO.');
    expect(htmlRes.stdout).not.toContain('alert(1)');
    expect(htmlRes.stdout).not.toContain('color:red');

    // --raw preserves raw HTML
    const rawRes = await session.exec('fetch-text --raw https://acme.example/pricing');
    expect(rawRes.exitCode).toBe(0);
    expect(rawRes.stdout).toContain('<script>alert(1)</script>');

    // --json returns structured provenance object
    const jsonFlagRes = await session.exec('fetch-text --json https://acme.example/pricing');
    expect(jsonFlagRes.exitCode).toBe(0);
    const parsedJsonFlag = JSON.parse(jsonFlagRes.stdout);
    expect(parsedJsonFlag.url).toBe('https://acme.example/pricing');
    expect(parsedJsonFlag.status).toBe(200);
    expect(parsedJsonFlag.contentType).toContain('text/html');
    expect(parsedJsonFlag.text).toContain('Pro plan is $49/mo');
    expect(parsedJsonFlag.untrusted).toBe(true);

    // JSON passthrough
    const apiRes = await session.exec('fetch-text https://acme.example/api.json | jq -r .plan');
    expect(apiRes.exitCode).toBe(0);
    expect(apiRes.stdout.trim()).toBe('pro');
    expect(apiRes.untrusted).toBe(true);

    // Stdin newline-separated URLs
    const stdinRes = await session.exec(
      'printf "https://acme.example/notes.txt\\nhttps://acme.example/api.json\\n" | fetch-text'
    );
    expect(stdinRes.exitCode).toBe(0);
    expect(stdinRes.stdout).toContain('Line one');
    expect(stdinRes.stdout).toContain('"plan":"pro"');

    // --max-bytes capping (both CLI flag and configured maxBytes cap)
    const capCli = await session.exec('fetch-text --max-bytes 10 https://acme.example/notes.txt');
    expect(capCli.exitCode).toBe(1);
    expect(capCli.stderr).toContain('max-bytes');

    // Cannot bypass configured maxBytes (400) via larger --max-bytes 10000
    const capConfig = await session.exec('fetch-text --max-bytes 10000 https://acme.example/big.txt');
    expect(capConfig.exitCode).toBe(1);
    expect(capConfig.stderr).toContain('400 bytes');
  });

  it('blocks SSRF targets on initial URL and redirect hops, enforces allowedHosts/blockedHosts, enableInternet: false, and rejects binary media types', async () => {
    let fetchCalls = 0;
    const seenUrls: string[] = [];
    const fetchImpl = makeMockFetch(url => {
      fetchCalls++;
      seenUrls.push(url);
      if (url === 'https://public.example/redirect-ssrf') {
        return new Response('', {
          status: 302,
          headers: { location: 'http://169.254.169.254/latest/meta-data/' },
        });
      }
      if (url === 'https://public.example/redirect-ok') {
        return new Response('', {
          status: 302,
          headers: { location: '/final' },
        });
      }
      if (url === 'https://public.example/final') {
        return new Response('Reached final target', {
          status: 200,
          headers: { 'content-type': 'text/plain' },
        });
      }
      if (url === 'https://public.example/doc.pdf') {
        return new Response(new Uint8Array([0x25, 0x50, 0x44, 0x46]), {
          status: 200,
          headers: { 'content-type': 'application/pdf' },
        });
      }
      if (url === 'https://public.example/pic.png') {
        return new Response(new Uint8Array([0x89, 0x50, 0x4e, 0x47]), {
          status: 200,
          headers: { 'content-type': 'image/png' },
        });
      }
      if (url === 'https://public.example/bin') {
        return new Response(new Uint8Array([1, 2, 3]), {
          status: 200,
          headers: { 'content-type': 'application/octet-stream' },
        });
      }
      return new Response('ok', { status: 200, headers: { 'content-type': 'text/plain' } });
    });

    const beforeFetchSeen: string[] = [];
    const session = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      commands: [
        createFetchTextCommand({
          fetchImpl,
          blockedHosts: ['blocked.example'],
          beforeFetch: u => {
            beforeFetchSeen.push(u);
          },
        }),
      ],
    });

    // Direct SSRF targets must be rejected before fetchImpl is called
    const ssrfTargets = [
      'http://127.0.0.1/admin',
      'http://169.254.169.254/latest/meta-data/',
      'http://localhost:8080/',
      'http://10.0.0.5/internal',
      'http://172.16.0.1/',
      'http://192.168.1.1/',
      'http://[::1]/',
      'file:///etc/passwd',
    ];
    for (const target of ssrfTargets) {
      const res = await session.exec(`fetch-text "${target}"`);
      expect(res.exitCode).toBe(1);
      expect(res.untrusted).toBe(true);
    }
    expect(fetchCalls).toBe(0);

    // Blocked host (exact + subdomain)
    const blocked1 = await session.exec('fetch-text https://blocked.example/a');
    expect(blocked1.exitCode).toBe(1);
    expect(blocked1.stderr).toContain('blockedHosts');
    const blocked2 = await session.exec('fetch-text https://sub.blocked.example/b');
    expect(blocked2.exitCode).toBe(1);
    expect(blocked2.stderr).toContain('blockedHosts');
    expect(fetchCalls).toBe(0);

    // Redirect to metadata IP must be blocked on the hop
    const ssrfHop = await session.exec('fetch-text https://public.example/redirect-ssrf');
    expect(ssrfHop.exitCode).toBe(1);
    expect(ssrfHop.stderr).toContain('SSRF');
    expect(seenUrls).toEqual(['https://public.example/redirect-ssrf']);

    // Legitimate relative redirect succeeds and beforeFetch sees both hops
    beforeFetchSeen.length = 0;
    const goodRedirect = await session.exec('fetch-text https://public.example/redirect-ok');
    expect(goodRedirect.exitCode).toBe(0);
    expect(goodRedirect.stdout.trim()).toBe('Reached final target');
    expect(beforeFetchSeen).toEqual(['https://public.example/redirect-ok', 'https://public.example/final']);

    // Redirect count exceeding maxRedirects is rejected
    const loopFetch = makeMockFetch(() => new Response('', { status: 302, headers: { location: 'https://public.example/loop' } }));
    const loopSession = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      commands: [createFetchTextCommand({ fetchImpl: loopFetch, maxRedirects: 2 })],
    });
    const loopRes = await loopSession.exec('fetch-text https://public.example/loop');
    expect(loopRes.exitCode).toBe(1);
    expect(loopRes.stderr).toContain('too many redirects');

    // blockedHosts takes precedence over allowedHosts
    const conflictSession = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      commands: [
        createFetchTextCommand({
          fetchImpl,
          allowedHosts: ['blocked.example'],
          blockedHosts: ['blocked.example'],
        }),
      ],
    });
    const conflictRes = await conflictSession.exec('fetch-text https://blocked.example/secret');
    expect(conflictRes.exitCode).toBe(1);
    expect(conflictRes.stderr).toContain('blockedHosts');

    // Binary media types rejected
    for (const path of ['/doc.pdf', '/pic.png', '/bin']) {
      const binRes = await session.exec(`fetch-text https://public.example${path}`);
      expect(binRes.exitCode).toBe(1);
      expect(binRes.stderr).toContain('unsupported binary or non-text media type');
    }

    // allowedHosts enforcement
    const allowSession = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      commands: [createFetchTextCommand({ fetchImpl, allowedHosts: ['public.example'] })],
    });
    expect((await allowSession.exec('fetch-text https://public.example/final')).exitCode).toBe(0);
    const notAllowed = await allowSession.exec('fetch-text https://other.example/page');
    expect(notAllowed.exitCode).toBe(1);
    expect(notAllowed.stderr).toContain('not in allowedHosts');

    // enableInternet: false
    const noNetSession = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      commands: [createFetchTextCommand({ fetchImpl, enableInternet: false })],
    });
    const noNet = await noNetSession.exec('fetch-text https://public.example/final');
    expect(noNet.exitCode).toBe(1);
    expect(noNet.stderr).toContain('egress is disabled');
    expect(noNet.untrusted).toBe(true);
  });
});

describe('End-to-end composable pipeline & Workers cleanliness', () => {
  it('runs web-search | jq | xargs fetch-text | grep in 1 exec() call with taint propagation and metrics', async () => {
    const provider: Pick<SearchProvider, 'search'> = {
      search: async q => [
        {
          title: 'Acme Pricing Page',
          url: 'https://acme.example/pricing',
          snippet: `Results for ${q.query}`,
        },
        {
          title: 'Acme Blog',
          url: 'https://acme.example/blog',
          snippet: 'Company announcements',
        },
      ],
    };

    const fetchImpl = (async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url === 'https://acme.example/pricing') {
        return new Response(
          `<html><head><title>Acme</title></head><body>
            <p>Welcome to Acme Cloud.</p>
            <p>Enterprise Pricing: $199 per seat/month.</p>
            <p>Contact sales for volume discounts.</p>
          </body></html>`,
          { status: 200, headers: { 'content-type': 'text/html; charset=utf-8' } }
        );
      }
      return new Response('not found', { status: 404 });
    }) as typeof fetch;

    const session = await createVfsSession({
      toolSet: makeMockToolSet(SAMPLE_TOOLS),
      mode: 'thin',
      maxInlineChars: 120,
      commands: [
        createWebSearchCommand({ provider }),
        createFetchTextCommand({ fetchImpl }),
      ],
    });

    const res = await session.exec('web-search "acme" | jq -r \'.[0].url\' | xargs fetch-text | grep -i "pricing"');
    expect(res.exitCode).toBe(0);
    expect(res.untrusted).toBe(true);
    expect(res.truncated).toBe(false);
    expect(res.stdout).toContain('Enterprise Pricing: $199 per seat/month.');
    expect(res.stdout).not.toContain('Contact sales');

    const commandCalls = session.metrics().commandCalls;
    expect(commandCalls.map(c => c.command)).toEqual(['web-search', 'fetch-text']);
    expect(commandCalls[0]!.ok).toBe(true);
    expect(commandCalls[0]!.untrusted).toBe(true);
    expect(commandCalls[1]!.ok).toBe(true);
    expect(commandCalls[1]!.untrusted).toBe(true);
    expect(commandCalls[1]!.args).toEqual(['https://acme.example/pricing']);
  });

  it('has zero node:* imports across all production src/vfs/*.ts files', () => {
    const vfsDir = join(import.meta.dir);
    const files = readdirSync(vfsDir).filter(f => f.endsWith('.ts') && !f.endsWith('.test.ts'));
    expect(files).toContain('commands.ts');
    for (const file of files) {
      const text = readFileSync(join(vfsDir, file), 'utf8');
      expect(text).not.toMatch(/from\s+['"]node:/u);
      expect(text).not.toMatch(/import\s+['"]node:/u);
    }
  });
});
