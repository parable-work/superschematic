import { describe, expect, it } from 'bun:test';
import {
  createPerceptionsClient,
  deriveApiBaseUrlFromIssuer,
  PerceptionsClientError,
} from './perceptions';

describe('perceptions client', () => {
  it('derives API base URL from issuer URLs cleanly', () => {
    expect(deriveApiBaseUrlFromIssuer('https://api.example.com/api/oauth')).toBe('https://api.example.com');
    expect(deriveApiBaseUrlFromIssuer('https://api.example.com/api/oauth/')).toBe('https://api.example.com');
    expect(deriveApiBaseUrlFromIssuer('https://auth.example.com/oauth')).toBe('https://auth.example.com');
    expect(deriveApiBaseUrlFromIssuer('https://api.example.com/')).toBe('https://api.example.com');
  });

  it('lists concepts, fetches schema, and builds dropdown options with searchOptions', async () => {
    const seen: { url: string; method: string; auth: string | null; body?: unknown }[] = [];
    const fakeFetch: typeof globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      const headers = new Headers(init?.headers);
      seen.push({
        url,
        method: init?.method ?? 'GET',
        auth: headers.get('Authorization'),
        body: init?.body ? JSON.parse(String(init.body)) : undefined,
      });

      if (url.endsWith('/api/v1/perceptions')) {
        return Response.json({
          sourceSlug: 'perceptions',
          sourceId: '00000000-0000-0000-0000-000000000001',
          rootRefId: '00000000-0000-0000-0000-000000000002',
          defaultLevelPath: ['workspace'],
          perceptions: [
            {
              concept: 'prospects',
              handle: 'prospects',
              entityKey: '00000000-0000-0000-0000-000000000003',
              sourceSlug: 'perceptions',
              sourceId: '00000000-0000-0000-0000-000000000001',
              rootRefId: '00000000-0000-0000-0000-000000000002',
              idColumn: 'entity_id',
              labelColumn: 'name',
              columns: [
                { name: 'entity_id', scalarRef: null, primitive: 'String', sortable: true },
                { name: 'name', scalarRef: null, primitive: 'String', sortable: true },
              ],
            },
          ],
        });
      }
      if (url.endsWith('/api/v1/perceptions/prospects/schema')) {
        return Response.json({
          concept: 'prospects',
          handle: 'prospects',
          entityKey: '00000000-0000-0000-0000-000000000003',
          sourceSlug: 'perceptions',
          sourceId: '00000000-0000-0000-0000-000000000001',
          rootRefId: '00000000-0000-0000-0000-000000000002',
          idColumn: 'entity_id',
          labelColumn: 'name',
          columns: [
            { name: 'entity_id', scalarRef: null, primitive: 'String', sortable: true },
            { name: 'name', scalarRef: null, primitive: 'String', sortable: true },
          ],
          levels: [{ key: 'workspace', name: 'Acme', path: ['workspace'] }],
          defaultLevelPath: ['workspace'],
        });
      }
      if (url.endsWith('/api/v1/perceptions/prospects/query')) {
        return Response.json({
          concept: 'prospects',
          sourceSlug: 'perceptions',
          idColumn: 'entity_id',
          labelColumn: 'name',
          columns: [
            { name: 'entity_id', scalarRef: null, primitive: 'String', sortable: true },
            { name: 'name', scalarRef: null, primitive: 'String', sortable: true },
          ],
          rows: [
            { entity_id: 'p_1', name: 'Acme Robotics' },
            { entity_id: 'p_2', name: 'Acme Cloud' },
          ],
          totalReturned: 2,
          materialized: true,
        });
      }
      return new Response('not found', { status: 404 });
    }) as typeof globalThis.fetch;

    const client = createPerceptionsClient({
      apiBaseUrl: 'https://api.example.com/',
      fetch: fakeFetch,
    });

    const listed = await client.list('tok-123');
    expect(listed.perceptions).toHaveLength(1);
    expect(listed.perceptions[0]?.concept).toBe('prospects');

    const schema = await client.schema('tok-123', 'prospects');
    expect(schema.levels).toHaveLength(1);

    const options = await client.searchOptions('tok-123', 'prospects', 'acme', { limit: 20 });
    expect(options).toHaveLength(2);
    expect(options[0]).toEqual({
      value: 'p_1',
      label: 'Acme Robotics',
      row: { entity_id: 'p_1', name: 'Acme Robotics' },
    });
    expect(seen[2]?.auth).toBe('Bearer tok-123');
    expect(seen[2]?.body).toEqual({ q: 'acme', limit: 20 });
  });

  it('chunks hydrateByIds over 200 ids and indexes rows by idColumn', async () => {
    const batches: string[][] = [];
    const fakeFetch: typeof globalThis.fetch = (async (_input: string | URL | Request, init?: RequestInit) => {
      const payload = JSON.parse(String(init?.body)) as { ids: string[] };
      batches.push(payload.ids);
      return Response.json({
        concept: 'prospects',
        sourceSlug: 'perceptions',
        idColumn: 'id',
        labelColumn: 'name',
        columns: [{ name: 'id', scalarRef: null, primitive: 'String', sortable: true }],
        rows: payload.ids.map(id => ({ id, name: `Company ${id}` })),
        totalReturned: payload.ids.length,
        materialized: true,
      });
    }) as typeof globalThis.fetch;

    const client = createPerceptionsClient({ apiBaseUrl: 'https://api.example.com', fetch: fakeFetch });
    const ids = Array.from({ length: 205 }, (_, i) => `id_${i}`);
    // Include duplicates and blanks to verify deduplication.
    const hydrated = await client.hydrateByIds('tok-123', 'prospects', [...ids, 'id_0', '  ']);
    expect(batches).toHaveLength(2);
    expect(batches[0]).toHaveLength(200);
    expect(batches[1]).toHaveLength(5);
    expect(hydrated.size).toBe(205);
    expect(hydrated.get('id_204')).toEqual({ id: 'id_204', name: 'Company id_204' });
  });

  it('surfaces OAuth scope and auth errors as PerceptionsClientError', async () => {
    const fakeFetch: typeof globalThis.fetch = (async () =>
      Response.json(
        { error: 'insufficient_scope', error_description: 'missing perceptions:read' },
        { status: 403 },
      )) as typeof globalThis.fetch;

    const client = createPerceptionsClient({ apiBaseUrl: 'https://api.example.com', fetch: fakeFetch });
    try {
      await client.list('tok-no-scope');
      throw new Error('expected rejection');
    } catch (err) {
      expect(err).toBeInstanceOf(PerceptionsClientError);
      const pe = err as PerceptionsClientError;
      expect(pe.status).toBe(403);
      expect(pe.code).toBe('insufficient_scope');
      expect(pe.message).toBe('missing perceptions:read');
    }
  });
});
