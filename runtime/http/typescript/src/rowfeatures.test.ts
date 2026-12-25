import { describe, expect, test } from 'bun:test';
import { createHash } from 'node:crypto';
import {
  ObjectNotFoundError,
  checkObjectName,
  checkSignedUrlOptions,
  contentBucket,
  contentObjectName,
  type Bucket,
  type BucketBody,
  type BucketObject,
  type PutOptions,
  type PutResult,
} from './bucket.js';
import { rowFeatureMembers, previewObjectOf, RowFeatureError, type RowFeatureHost } from './rowfeatures.js';
import { openSqlite } from './sqlite.js';

function memoryBucket(): Bucket & {
  readonly objects: Map<string, { bytes: Uint8Array; contentType?: string }>;
  signedPuts: string[];
  signedGets: string[];
  deletes: string[];
} {
  const objects = new Map<string, { bytes: Uint8Array; contentType?: string }>();
  const signedPuts: string[] = [];
  const signedGets: string[] = [];
  const deletes: string[] = [];
  const objectOf = (name: string): BucketObject => {
    const held = objects.get(name)!;
    return { name, size: held.bytes.byteLength, ...(held.contentType ? { contentType: held.contentType } : {}) };
  };
  return {
    name: 'mem',
    objects,
    signedPuts,
    signedGets,
    deletes,
    async put(name: string, body: BucketBody, options: PutOptions = {}): Promise<PutResult> {
      checkObjectName(name);
      const bytes = typeof body === 'string' ? new TextEncoder().encode(body) : body instanceof Uint8Array ? body : new Uint8Array(await new Response(body).arrayBuffer());
      if (options.ifAbsent && objects.has(name)) return { ...objectOf(name), created: false };
      objects.set(name, { bytes, ...(options.contentType ? { contentType: options.contentType } : {}) });
      return { ...objectOf(name), created: true };
    },
    async head(name: string) {
      return objects.has(name) ? objectOf(name) : undefined;
    },
    async get(name: string) {
      if (!objects.has(name)) throw new ObjectNotFoundError('mem', name);
      return { object: objectOf(name), body: new Response(objects.get(name)!.bytes).body! };
    },
    async delete(name: string) {
      deletes.push(name);
      if (!objects.delete(name)) throw new ObjectNotFoundError('mem', name);
    },
    async list() {
      return { objects: [...objects.keys()].sort().map(objectOf) };
    },
    async signedUrl(name: string, options: { method: 'GET' | 'PUT'; expiresInSeconds: number; contentType?: string }) {
      checkSignedUrlOptions(options);
      if (options.method === 'PUT') signedPuts.push(name);
      else signedGets.push(name);
      return `https://mem.example/${name}?method=${options.method}&expires=${options.expiresInSeconds}`;
    },
  };
}

function sha256Hex(bytes: Uint8Array): string {
  return createHash('sha256').update(bytes).digest('hex');
}

async function sqliteAttachmentHost(visibleRows: ReadonlySet<string>) {
  const db = openSqlite(':memory:');
  const uuidDefault = "(lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)),2) || '-' || substr('89ab',abs(random())%4+1,1) || substr(hex(randomblob(2)),2) || '-' || hex(randomblob(6))))";
  const attachCols = (parent: string) =>
    `"id" TEXT PRIMARY KEY DEFAULT ${uuidDefault}, "${parent}" TEXT NOT NULL REFERENCES "${parent}"("id") ON DELETE CASCADE, "name" TEXT NOT NULL, "media_type" TEXT NOT NULL, "size" INTEGER NOT NULL, "content_hash" TEXT NOT NULL, "object_key" TEXT NOT NULL, "caption" TEXT, "state" TEXT NOT NULL DEFAULT 'pending', "uploaded_by" TEXT, "uploaded_at" TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')), "expires_at" TEXT, "filed_from" TEXT, "extraction" TEXT NOT NULL DEFAULT 'none', "extracted_text" TEXT, "preview" TEXT NOT NULL DEFAULT 'none', "preview_object" TEXT`;
  await db.exec([
    'CREATE TABLE "ticket" ("id" TEXT PRIMARY KEY);',
    `CREATE TABLE "ticket_attachments" (${attachCols('ticket')});`,
    'CREATE TABLE "note" ("id" TEXT PRIMARY KEY);',
    `CREATE TABLE "note_attachments" (${attachCols('note')});`,
    'CREATE TABLE "released" ("id" INTEGER PRIMARY KEY AUTOINCREMENT, "object_key" TEXT NOT NULL, "content_hash" TEXT NOT NULL, "reason" TEXT NOT NULL, "due_at" TEXT);',
  ].join('\n'));

  const normalize = (v: unknown): unknown => (v instanceof Date ? v.toISOString() : v);

  const host: RowFeatureHost = {
    dialect: 'sqlite',
    attachments: {
      holders: {
        Ticket: {
          member: 'tickets',
          table: '"ticket_attachments"',
          row: '"ticket"',
          maxFileBytes: 1024 * 1024,
          maxRowBytes: 10 * 1024 * 1024,
          maxFiles: 10,
          released: '"released"',
        },
        Note: {
          member: 'notes',
          table: '"note_attachments"',
          row: '"note"',
          maxFileBytes: 1024 * 1024,
          maxRowBytes: 10 * 1024 * 1024,
          maxFiles: 10,
          released: '"released"',
        },
      },
    },
    async query(text, values) {
      const result = await db
        .prepare(text)
        .bind(...values.map(normalize))
        .all();
      return { rows: result.results as Record<string, unknown>[], rowCount: result.meta.changes ?? result.results.length };
    },
    repository(member) {
      return {
        async getManyByIds(ids) {
          const out = new Map<unknown, unknown>();
          for (const id of ids) {
            if (visibleRows.has(`${member}:${String(id)}`)) out.set(id, { id });
          }
          return out;
        },
      };
    },
    requireWrite: async () => {},
    async transaction(fn) {
      return fn(host);
    },
    actingUser: () => undefined,
    sees: () => 'all',
    notFound: message => Object.assign(new Error(message), { name: 'NotFoundError' }),
  };

  return { db, host, attachments: rowFeatureMembers(host).attachments! };
}

describe('content-addressed @attachments (D142)', () => {
  test('names objects sha256/<hex>, skips upload URL on dedup hit, and refcounts release across tables', async () => {
    const visible = new Set(['tickets:t1', 'notes:n1']);
    const { db, attachments } = await sqliteAttachmentHost(visible);
    try {
      await db.prepare('INSERT INTO "ticket" ("id") VALUES (?1)').bind('t1').run();
      await db.prepare('INSERT INTO "note" ("id") VALUES (?1)').bind('n1').run();

      const raw = memoryBucket();
      const bucket = contentBucket(raw);
      const bytes = new TextEncoder().encode('hello content-addressed attachments');
      const hash = sha256Hex(bytes);
      const expectedKey = contentObjectName(hash);

      // First upload: object not yet in bucket, so pending + signed PUT to sha256/<hex>.
      const first = await attachments.begin(
        { to: { table: 'Ticket', key: 't1' }, name: 'first.txt', mediaType: 'text/plain', size: bytes.byteLength, sha256: hash },
        { bucket }
      );
      expect(first.attachment.objectKey).toBe(expectedKey);
      expect(first.attachment.state).toBe('pending');
      expect(first.upload).toBeDefined();
      expect(first.upload!.method).toBe('PUT');
      expect(raw.signedPuts).toEqual([expectedKey]);

      await raw.put(expectedKey, bytes, { contentType: 'text/plain' });
      const completed = await attachments.complete({ table: 'Ticket', id: first.attachment.id }, { bucket });
      expect(completed.state).toBe('ready');
      expect(completed.objectKey).toBe(expectedKey);

      // Second upload of identical bytes on another table: bucket holds hash with matching size,
      // so begin marks it ready directly and skips signing an upload URL.
      const second = await attachments.begin(
        { to: { table: 'Note', key: 'n1' }, name: 'copy.txt', mediaType: 'text/plain', size: bytes.byteLength, sha256: hash, caption: 'reused' },
        { bucket }
      );
      expect(second.attachment.objectKey).toBe(expectedKey);
      expect(second.attachment.state).toBe('ready');
      expect(second.attachment.expiresAt).toBeUndefined();
      expect(second.attachment.extraction).toBe('pending');
      expect(second.attachment.caption).toBe('reused');
      expect(second.upload).toBeUndefined();
      expect(raw.signedPuts).toEqual([expectedKey]);

      // No expired release message was enqueued for the immediately ready row.
      const releasedRows = (await db.prepare('SELECT reason FROM "released" WHERE "object_key" = ?1').bind(expectedKey).all()).results;
      expect(releasedRows.length).toBe(1);

      // Download works through ContentBucket and signs GET on sha256/<hex>.
      const dl = await attachments.download({ table: 'Note', id: second.attachment.id }, { bucket });
      expect(dl.url).toContain(expectedKey);
      expect(raw.signedGets).toEqual([expectedKey]);

      // Put a preview object so release cleans up both when refcount hits zero.
      await raw.put(previewObjectOf(expectedKey), 'preview', { contentType: 'text/plain' });

      // Detach first file: second file still references expectedKey, so release does NOT delete.
      await attachments.detach({ table: 'Ticket', id: first.attachment.id });
      expect(await attachments.release({ objectKey: expectedKey }, { bucket })).toEqual({ deleted: false });
      expect(raw.objects.has(expectedKey)).toBe(true);

      // Detach second file: zero references remain across all tables, so release deletes object + preview.
      await attachments.detach({ table: 'Note', id: second.attachment.id });
      expect(await attachments.release({ objectKey: expectedKey }, { bucket })).toEqual({ deleted: true });
      expect(raw.objects.has(expectedKey)).toBe(false);
      expect(raw.objects.has(previewObjectOf(expectedKey))).toBe(false);
    } finally {
      db.close();
    }
  });

  test('size mismatch on existing content object does not skip upload verification', async () => {
    const visible = new Set(['tickets:t1']);
    const { db, attachments } = await sqliteAttachmentHost(visible);
    try {
      await db.prepare('INSERT INTO "ticket" ("id") VALUES (?1)').bind('t1').run();
      const raw = memoryBucket();
      const bucket = contentBucket(raw);
      const bytes = new TextEncoder().encode('real bytes');
      const hash = sha256Hex(bytes);
      const expectedKey = contentObjectName(hash);
      await raw.put(expectedKey, bytes, { contentType: 'text/plain' });

      // Wrong declared size: head size does not match, so begin does NOT mark ready directly.
      const begun = await attachments.begin(
        { to: { table: 'Ticket', key: 't1' }, name: 'bad-size.txt', mediaType: 'text/plain', size: bytes.byteLength + 5, sha256: hash },
        { bucket }
      );
      expect(begun.attachment.state).toBe('pending');
      expect(begun.upload).toBeDefined();

      // Completing against the stored bytes fails with mismatch.
      await expect(attachments.complete({ table: 'Ticket', id: begun.attachment.id }, { bucket })).rejects.toMatchObject({
        name: 'RowFeatureError',
        code: 'mismatch',
      } satisfies Partial<RowFeatureError>);
    } finally {
      db.close();
    }
  });
});
