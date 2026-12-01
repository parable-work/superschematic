import { describe, expect, test } from 'bun:test';
import {
  callEnvironmentSearchTool,
  environmentSearchMcpTool,
  environmentSearchRoutes,
  searchEnvironment,
  type EnvironmentIndex,
  type EnvironmentSearchDefinition,
} from './search-environment.js';
import type { SearchableDefinition } from './search-tables.js';

const noteDef: SearchableDefinition = {
  index: '"search_index"',
  document: 'doc(si)',
  table: '"note"',
  key: '"id"',
  keyType: 'uuid',
  uuid: true,
  title: '"title"',
};

const envDef: EnvironmentSearchDefinition = {
  index: '"environment_search_index"',
  document: "to_tsvector('simple'::regconfig, coalesce(si.title, ''))",
  config: 'simple',
};

function recordingIndex(rows: readonly Record<string, unknown>[] = []) {
  const statements: { text: string; values: readonly unknown[] }[] = [];
  const orm = {
    as: () => orm,
    asSystem: () => orm,
    query: async (text: string, values: readonly unknown[] = []) => {
      statements.push({ text, values });
      return { rows: [...rows] };
    },
  };
  const index: EnvironmentIndex = { orm, definition: envDef };
  return { index, statements };
}

describe('environment search helpers (#740)', () => {
  test('searchEnvironment accepts static OrmDefinition objects as sources without opening a connection', async () => {
    const { index, statements } = recordingIndex([
      {
        database: 'west-db',
        source_table: 'Note',
        source_key: '00000000-0000-4000-8000-000000000002',
        title: 'Walnut desk',
        matched: 'title',
        snippet: '\u0002Walnut\u0003 desk',
        place: 1,
        total: 1,
      },
    ]);
    // Static OrmDefinition shape ({ tables: { ... } }), as emitted by tsgen ORMConst.
    const staticSource = {
      tables: {
        note: { name: 'Note', searchable: noteDef },
      },
    };
    const liveSource = {
      note: { def: { name: 'Note', searchable: noteDef }, conditions: () => [] },
    };
    const result = await searchEnvironment(
      index,
      { 'east-db': liveSource, 'west-db': staticSource },
      { subject: '00000000-0000-4000-8000-0000000000a1', permissions: [] },
      { q: 'walnut', databases: ['west-db'] }
    );
    expect(result.total).toBe(1);
    expect(result.items).toHaveLength(1);
    expect(result.items[0]!.database).toBe('west-db');
    expect(result.items[0]!.table).toBe('Note');
    expect(statements).toHaveLength(1);
    expect(statements[0]!.text).toContain('ORDER BY h.rank DESC, h.database, h.source_table, h.source_key');
    expect(statements[0]!.values).toContain('west-db');
  });

  test('environmentSearchRoutes authenticates, parses databases/tables/scope/limit/offset, and handles errors', async () => {
    const { index } = recordingIndex();
    const sources = { 'east-db': { tables: { note: { name: 'Note', searchable: noteDef } } } };
    const route = environmentSearchRoutes({
      index,
      sources,
      authenticate: async request => (request.headers.has('authorization') ? { subject: '00000000-0000-4000-8000-0000000000a1', permissions: [] } : null),
    });

    expect(await route(new Request('http://api.test/api/other'))).toBeNull();
    expect((await route(new Request('http://api.test/api/search', { method: 'POST' })))!.status).toBe(405);
    expect((await route(new Request('http://api.test/api/search?q=walnut')))!.status).toBe(401);

    const asked = (q: string) => route(new Request(`http://api.test/api/search?${q}`, { headers: { authorization: 'Bearer x' } }));
    expect((await asked('q=walnut&databases=missing'))!.status).toBe(400);
    expect((await asked('q=walnut&limit=0'))!.status).toBe(400);

    const ok = (await asked('q=walnut&databases=east-db&tables=Note&limit=10&offset=0'))!;
    expect(ok.status).toBe(200);
    expect(await ok.json()).toEqual({ data: { items: [], total: 0, more: false, reranked: false } });
  });

  test('environmentSearchMcpTool advertises databases and callEnvironmentSearchTool validates args', async () => {
    const { index } = recordingIndex();
    const sources = { 'east-db': { tables: { note: { name: 'Note', searchable: noteDef } } } };

    expect(environmentSearchMcpTool.name).toBe('search');
    expect(environmentSearchMcpTool.annotations.readOnlyHint).toBe(true);
    expect(environmentSearchMcpTool.inputSchema.properties.databases).toBeDefined();

    expect(await callEnvironmentSearchTool(index, sources, null, {})).toEqual({
      problem: { status: 400, title: 'Bad Request', detail: 'q is required' },
    });
    expect(await callEnvironmentSearchTool(index, sources, null, { q: 'walnut', databases: ['unknown'] })).toMatchObject({
      problem: { status: 400 },
    });
    const ok = await callEnvironmentSearchTool(index, sources, null, { q: 'walnut', databases: ['east-db'], limit: 5 });
    expect(ok).toEqual({ result: { items: [], total: 0, more: false, reranked: false } });
  });
});
