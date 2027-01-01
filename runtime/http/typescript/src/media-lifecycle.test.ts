import { describe, expect, test } from 'bun:test';
import { createHash } from 'node:crypto';
import type { Principal } from './auth.js';
import {
  ObjectNotFoundError,
  contentBucket,
  contentObjectName,
  checkObjectName,
  checkSignedUrlOptions,
  type Bucket,
  type BucketBody,
  type BucketObject,
  type PutOptions,
  type PutResult,
} from './bucket.js';
import { processAttachment } from './file-processing.js';
import type { RequestContext } from './operation.js';
import { HttpProblem } from './problem.js';
import { defineProvider, providersFrom, type FileProcessor } from './providers/index.js';
import { rowFeatureOperation } from './rowfeature-routes.js';
import {
  derivativeObjectOf,
  previewObjectOf,
  rowFeatureMembers,
  RowFeatureError,
  type AttachmentHolderDefinition,
  type RowFeatureHost,
} from './rowfeatures.js';
import { openSqlite } from './sqlite.js';

function memoryBucket(): Bucket & {
  readonly objects: Map<string, { bytes: Uint8Array; contentType?: string }>;
  signedGets: string[];
  deletes: string[];
} {
  const objects = new Map<string, { bytes: Uint8Array; contentType?: string }>();
  const signedGets: string[] = [];
  const deletes: string[] = [];
  const objectOf = (name: string): BucketObject => {
    const held = objects.get(name)!;
    return { name, size: held.bytes.byteLength, ...(held.contentType ? { contentType: held.contentType } : {}) };
  };
  return {
    name: 'mem',
    objects,
    signedGets,
    deletes,
    async put(name: string, body: BucketBody, options: PutOptions = {}): Promise<PutResult> {
      checkObjectName(name);
      const bytes = typeof body === 'string' ? new TextEncoder().encode(body) : body instanceof Uint8Array ? body : new Uint8Array(await new Response(body).arrayBuffer());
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
      if (options.method === 'GET') signedGets.push(name);
      return `https://mem.example/${name}?method=${options.method}&expires=${options.expiresInSeconds}`;
    },
  };
}

function sha256Hex(bytes: Uint8Array): string {
  return createHash('sha256').update(bytes).digest('hex');
}

function pngHeader(width: number, height: number): Uint8Array {
  const b = new Uint8Array(24);
  b.set([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13, 0x49, 0x48, 0x44, 0x52], 0);
  const dv = new DataView(b.buffer);
  dv.setUint32(16, width, false);
  dv.setUint32(20, height, false);
  return b;
}

/** Builds a minimal valid JPEG header containing an APP1 EXIF GPS segment and a 16x8 SOF0 frame. */
function jpegWithGpsExif(width: number, height: number): Uint8Array {
  const exifPayload = new TextEncoder().encode('Exif\0\0MM\0*\0\0\0\x08GPSLatitude=37.7749,GPSLongitude=-122.4194');
  const app1Len = exifPayload.length + 2;
  const out = new Uint8Array(2 + 2 + 2 + exifPayload.length + 13 + 2);
  let p = 0;
  // SOI
  out[p++] = 0xff;
  out[p++] = 0xd8;
  // APP1 EXIF
  out[p++] = 0xff;
  out[p++] = 0xe1;
  out[p++] = (app1Len >> 8) & 0xff;
  out[p++] = app1Len & 0xff;
  out.set(exifPayload, p);
  p += exifPayload.length;
  // SOF0 (length 11)
  out[p++] = 0xff;
  out[p++] = 0xc0;
  out[p++] = 0x00;
  out[p++] = 0x0b;
  out[p++] = 0x08;
  out[p++] = (height >> 8) & 0xff;
  out[p++] = height & 0xff;
  out[p++] = (width >> 8) & 0xff;
  out[p++] = width & 0xff;
  out[p++] = 0x01;
  out[p++] = 0x01;
  out[p++] = 0x11;
  out[p++] = 0x00;
  // EOI
  out[p++] = 0xff;
  out[p++] = 0xd9;
  return out;
}

function cleanJpeg(width: number, height: number): Uint8Array {
  return new Uint8Array([
    0xff, 0xd8,
    0xff, 0xc0, 0x00, 0x0b, 0x08,
    (height >> 8) & 0xff, height & 0xff,
    (width >> 8) & 0xff, width & 0xff,
    0x01, 0x01, 0x11, 0x00,
    0xff, 0xd9,
  ]);
}

function testImageProcessor(decodedCounter: { count: number }) {
  return defineProvider({
    name: 'test-image-media',
    implements: 'files',
    config: {},
    create(): FileProcessor {
      return {
        mediaTypes: ['image/*'],
        async extractText() {
          return undefined;
        },
        async preview(_file, options = {}) {
          decodedCounter.count++;
          const fmt = options.format ?? 'webp';
          const bytes = new TextEncoder().encode(`THUMB:${fmt}:${options.maxWidth}x${options.maxHeight}`);
          return {
            mediaType: fmt === 'jpeg' ? 'image/jpeg' : fmt === 'png' ? 'image/png' : 'image/webp',
            bytes,
            width: Math.min(8, options.maxWidth ?? 256),
            height: Math.min(16, options.maxHeight ?? 256),
          };
        },
        async sanitize(_file, options) {
          decodedCounter.count++;
          // Simulate orientation-baked EXIF strip: 16x8 rotated 90deg -> 8x16 with zero EXIF bytes.
          const bytes = options.stripExif ? cleanJpeg(8, 16) : cleanJpeg(16, 8);
          return {
            bytes,
            mediaType: 'image/jpeg',
            sha256: sha256Hex(bytes),
            strippedMetadata: true,
            metadata: { width: 8, height: 16, blurhash: 'LEHV6nWB2yk8pyo0adR*.7kCMdnj' },
          };
        },
        async inspect() {
          return { width: 8, height: 16, blurhash: 'LEHV6nWB2yk8pyo0adR*.7kCMdnj' };
        },
      };
    },
  });
}

async function createMediaHost(holders: Record<string, AttachmentHolderDefinition>, visibleRows: ReadonlySet<string>) {
  const db = openSqlite(':memory:');
  const uuidDefault = "(lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)),2) || '-' || substr('89ab',abs(random())%4+1,1) || substr(hex(randomblob(2)),2) || '-' || hex(randomblob(6))))";
  const mediaCols = (parent: string) =>
    `"id" TEXT PRIMARY KEY DEFAULT ${uuidDefault}, "${parent}" TEXT NOT NULL REFERENCES "${parent}"("id") ON DELETE CASCADE, "name" TEXT NOT NULL, "media_type" TEXT NOT NULL, "size" INTEGER NOT NULL, "content_hash" TEXT NOT NULL, "object_key" TEXT NOT NULL, "caption" TEXT, "state" TEXT NOT NULL DEFAULT 'pending', "uploaded_by" TEXT, "uploaded_at" TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')), "expires_at" TEXT, "filed_from" TEXT, "extraction" TEXT NOT NULL DEFAULT 'none', "extracted_text" TEXT, "preview" TEXT NOT NULL DEFAULT 'none', "preview_object" TEXT, "sniffed_media_type" TEXT, "width" INTEGER, "height" INTEGER, "blurhash" TEXT, "sanitized" INTEGER NOT NULL DEFAULT 0, "derivatives" TEXT`;
  await db.exec([
    'CREATE TABLE "photo" ("id" TEXT PRIMARY KEY);',
    `CREATE TABLE "photo_attachments" (${mediaCols('photo')});`,
    'CREATE TABLE "album" ("id" TEXT PRIMARY KEY);',
    `CREATE TABLE "album_attachments" (${mediaCols('album')});`,
    'CREATE TABLE "released" ("id" INTEGER PRIMARY KEY AUTOINCREMENT, "object_key" TEXT NOT NULL, "content_hash" TEXT NOT NULL, "reason" TEXT NOT NULL, "due_at" TEXT);',
    'CREATE TABLE "media_process" ("id" INTEGER PRIMARY KEY AUTOINCREMENT, "table_name" TEXT NOT NULL, "attachment_id" TEXT NOT NULL, "object_key" TEXT NOT NULL, "media_type" TEXT NOT NULL);',
  ].join('\n'));

  const normalize = (v: unknown): unknown => (v instanceof Date ? v.toISOString() : v);

  const host: RowFeatureHost = {
    dialect: 'sqlite',
    attachments: { holders },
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

const alice: Principal = {
  subject: '00000000-0000-4000-8000-000000000001',
  kind: 'user',
  permissions: [],
};

describe('media sanitization, magic-byte verification, and derivative pipeline (#933)', () => {
  test('refuses spoofed Content-Type, active SVG, and decompression-bomb headers with 422 and deletes bucket object', async () => {
    const visible = new Set(['photos:p1']);
    const decoded = { count: 0 };
    const { db, attachments } = await createMediaHost(
      {
        Photo: {
          member: 'photos',
          table: '"photo_attachments"',
          row: '"photo"',
          maxFileBytes: 10 * 1024 * 1024,
          maxRowBytes: 50 * 1024 * 1024,
          maxFiles: 10,
          mediaTypes: ['image/*'],
          released: '"released"',
          mediaColumns: true,
          verifyMagicBytes: true,
          sanitize: { stripExif: true, rejectSvgScripts: true, maxImagePixels: 25_000_000 },
        },
      },
      visible,
    );
    try {
      await db.prepare('INSERT INTO "photo" ("id") VALUES (?1)').bind('p1').run();
      const bucket = memoryBucket();
      const providers = providersFrom({
        slots: { FILES: 'files' },
        config: { FILES: 'test-image-media' },
        definitions: [testImageProcessor(decoded)],
      });
      const processor = await providers.files('FILES');

      // 1. HTML spoofed as image/png -> 422 media_type_mismatch + object & row deleted.
      const htmlBytes = new TextEncoder().encode('<!DOCTYPE html><html><script>alert(1)</script></html>');
      const b1 = await attachments.begin(
        { to: { table: 'Photo', key: 'p1' }, name: 'evil.png', mediaType: 'image/png', size: htmlBytes.byteLength, sha256: sha256Hex(htmlBytes) },
        { bucket },
      );
      await bucket.put(b1.attachment.objectKey, htmlBytes, { contentType: 'image/png' });
      try {
        await attachments.complete({ table: 'Photo', id: b1.attachment.id }, { bucket, processor });
        throw new Error('expected media_type_mismatch');
      } catch (err) {
        expect(err).toBeInstanceOf(RowFeatureError);
        expect((err as RowFeatureError).code).toBe('media_type_mismatch');
      }
      expect(bucket.objects.has(b1.attachment.objectKey)).toBe(false);
      expect(await attachments.list({ table: 'Photo', key: 'p1' })).toHaveLength(0);

      // 2. SVG with <script> -> 422 media_type_mismatch + object deleted.
      const svgBytes = new TextEncoder().encode('<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>');
      const b2 = await attachments.begin(
        { to: { table: 'Photo', key: 'p1' }, name: 'xss.svg', mediaType: 'image/svg+xml', size: svgBytes.byteLength, sha256: sha256Hex(svgBytes) },
        { bucket },
      );
      await bucket.put(b2.attachment.objectKey, svgBytes, { contentType: 'image/svg+xml' });
      try {
        await attachments.complete({ table: 'Photo', id: b2.attachment.id }, { bucket, processor });
        throw new Error('expected media_type_mismatch for scripted SVG');
      } catch (err) {
        expect(err).toBeInstanceOf(RowFeatureError);
        expect((err as RowFeatureError).code).toBe('media_type_mismatch');
      }
      expect(bucket.objects.has(b2.attachment.objectKey)).toBe(false);

      // 3. 50000x50000 PNG decompression bomb -> 422 image_too_large BEFORE any pixel decode + object deleted.
      const bombBytes = pngHeader(50_000, 50_000);
      const b3 = await attachments.begin(
        { to: { table: 'Photo', key: 'p1' }, name: 'bomb.png', mediaType: 'image/png', size: bombBytes.byteLength, sha256: sha256Hex(bombBytes) },
        { bucket },
      );
      await bucket.put(b3.attachment.objectKey, bombBytes, { contentType: 'image/png' });
      try {
        await attachments.complete({ table: 'Photo', id: b3.attachment.id }, { bucket, processor });
        throw new Error('expected image_too_large');
      } catch (err) {
        expect(err).toBeInstanceOf(RowFeatureError);
        expect((err as RowFeatureError).code).toBe('image_too_large');
      }
      expect(decoded.count).toBe(0);
      expect(bucket.objects.has(b3.attachment.objectKey)).toBe(false);
    } finally {
      db.close();
    }
  });

  for (const inline of [true, false]) {
    test(`${inline ? 'inline' : 'queued'} processing refuses a sanitizer that did not strip metadata`, async () => {
      const { db, attachments } = await createMediaHost({
        Photo: {
          member: 'photos', table: '"photo_attachments"', row: '"photo"', released: '"released"',
          maxFileBytes: 1024, maxRowBytes: 1024, maxFiles: 1, mediaTypes: ['image/*'], mediaColumns: true,
          sanitize: { stripExif: true },
        },
      }, new Set(['photos:p1']));
      try {
        await db.prepare('INSERT INTO "photo" ("id") VALUES (?1)').bind('p1').run();
        const bucket = memoryBucket();
        const bytes = jpegWithGpsExif(16, 8);
        const mediaType = 'image/jpeg';
        const processor: FileProcessor = {
          mediaTypes: ['image/*'],
          async extractText() { return null; },
          async preview() { return null; },
          async sanitize() {
            return { bytes, mediaType, sha256: sha256Hex(bytes), metadata: {}, strippedMetadata: false };
          },
        };
        const { attachment: file } = await attachments.begin(
          { to: { table: 'Photo', key: 'p1' }, name: 'gps.jpg', mediaType, size: bytes.byteLength, sha256: sha256Hex(bytes) },
          { bucket },
        );
        await bucket.put(file.objectKey, bytes, { contentType: mediaType });
        const ref = { table: 'Photo', id: file.id };
        if (inline) {
          await expect(attachments.complete(ref, { bucket, processor })).rejects.toMatchObject({ code: 'sanitize_failed' });
        } else {
          expect((await attachments.complete(ref, { bucket })).state).toBe('processing');
          const result = await processAttachment(
            { tableName: ref.table, attachmentId: ref.id, objectKey: file.objectKey, mediaType },
            { orm: { attachments }, bucket, processor },
          );
          expect(result.state).toBe('failed');
        }
        expect(bucket.objects.size).toBe(0);
        expect(await attachments.list({ table: 'Photo', key: 'p1' })).toHaveLength(0);
      } finally {
        db.close();
      }
    });
  }

  test('queued sanitization keeps shared bytes until the last upload finishes', async () => {
    const { db, attachments } = await createMediaHost({
      Photo: {
        member: 'photos', table: '"photo_attachments"', row: '"photo"', released: '"released"',
        maxFileBytes: 1024, maxRowBytes: 8192, maxFiles: 4, mediaTypes: ['image/*'], mediaColumns: true,
        sanitize: { stripExif: true },
      },
    }, new Set(['photos:p1']));
    try {
      await db.prepare('INSERT INTO "photo" ("id") VALUES (?1)').bind('p1').run();
      const raw = memoryBucket();
      const bucket = contentBucket(raw);
      const bytes = jpegWithGpsExif(16, 8);
      const mediaType = 'image/jpeg';
      const sha256 = sha256Hex(bytes);
      const objectKey = contentObjectName(sha256);
      const enqueue = async (name: string) => {
        const { attachment } = await attachments.begin(
          { to: { table: 'Photo', key: 'p1' }, name, mediaType, size: bytes.byteLength, sha256 },
          { bucket },
        );
        expect(attachment.objectKey).toBe(objectKey);
        await raw.put(objectKey, bytes, { contentType: mediaType });
        await attachments.complete({ table: 'Photo', id: attachment.id }, { bucket });
        return { tableName: 'Photo', attachmentId: attachment.id, objectKey, mediaType };
      };
      const first = await enqueue('one.jpg');
      const second = await enqueue('two.jpg');
      const third = await enqueue('three.jpg');
      const decline: FileProcessor = {
        mediaTypes: ['image/*'],
        async extractText() { return null; },
        async preview() { return null; },
        async sanitize() { return { mediaType, bytes, sha256, metadata: {}, strippedMetadata: false }; },
      };
      const opts = { orm: { attachments }, bucket, processor: decline };
      expect((await processAttachment(first, opts)).state).toBe('failed');
      expect(raw.objects.has(objectKey)).toBe(true);
      const providers = providersFrom({
        slots: { FILES: 'files' }, config: { FILES: 'test-image-media' }, definitions: [testImageProcessor({ count: 0 })],
      });
      const clean = contentObjectName(sha256Hex(cleanJpeg(8, 16)));
      expect((await processAttachment(second, { ...opts, providers })).objectKey).toBe(clean);
      expect(raw.objects.has(objectKey)).toBe(true);
      expect((await processAttachment(third, { ...opts, providers })).objectKey).toBe(clean);
      expect(raw.objects.has(objectKey)).toBe(false);
      expect(raw.objects.has(clean)).toBe(true);
    } finally {
      db.close();
    }
  });

  test('inline EXIF strip removes GPS EXIF bytes, deletes raw key, and preserves orientation-baked dimensions', async () => {
    const visible = new Set(['photos:p1']);
    const decoded = { count: 0 };
    const { db, attachments } = await createMediaHost(
      {
        Photo: {
          member: 'photos',
          table: '"photo_attachments"',
          row: '"photo"',
          maxFileBytes: 10 * 1024 * 1024,
          maxRowBytes: 50 * 1024 * 1024,
          maxFiles: 10,
          mediaTypes: ['image/*'],
          released: '"released"',
          mediaColumns: true,
          verifyMagicBytes: true,
          sanitize: { stripExif: true, rejectSvgScripts: true, maxImagePixels: 25_000_000 },
        },
      },
      visible,
    );
    try {
      await db.prepare('INSERT INTO "photo" ("id") VALUES (?1)').bind('p1').run();
      const bucket = memoryBucket();
      const providers = providersFrom({
        slots: { FILES: 'files' },
        config: { FILES: 'test-image-media' },
        definitions: [testImageProcessor(decoded)],
      });
      const processor = await providers.files('FILES');

      const rawJpeg = jpegWithGpsExif(16, 8);
      const began = await attachments.begin(
        { to: { table: 'Photo', key: 'p1' }, name: 'gps.jpg', mediaType: 'image/jpeg', size: rawJpeg.byteLength, sha256: sha256Hex(rawJpeg) },
        { bucket },
      );
      await bucket.put(began.attachment.objectKey, rawJpeg, { contentType: 'image/jpeg' });
      const done = await attachments.complete({ table: 'Photo', id: began.attachment.id }, { bucket, processor });

      expect(done.state).toBe('ready');
      expect(done.sanitized).toBe(true);
      expect(done.width).toBe(8);
      expect(done.height).toBe(16);
      expect(done.objectKey).not.toBe(began.attachment.objectKey);
      expect(bucket.objects.has(began.attachment.objectKey)).toBe(false);
      const stored = bucket.objects.get(done.objectKey)!.bytes;
      expect(new TextDecoder('latin1').decode(stored)).not.toContain('Exif');
      expect(new TextDecoder('latin1').decode(stored)).not.toContain('GPSLatitude');
    } finally {
      db.close();
    }
  });

  test('async derivatives.queue: 409 while processing, ?variant=thumb after worker, preserved across fileAttachment, GC on last release', async () => {
    const visible = new Set(['photos:p1', 'albums:a1']);
    const decoded = { count: 0 };
    const thumbs = [
      { name: 'thumb', maxWidth: 256, maxHeight: 256, format: 'webp' as const },
      { name: 'preview', maxWidth: 1024, maxHeight: 1024, format: 'jpeg' as const },
    ];
    const holders: Record<string, AttachmentHolderDefinition> = {
      Photo: {
        member: 'photos',
        table: '"photo_attachments"',
        row: '"photo"',
        maxFileBytes: 10 * 1024 * 1024,
        maxRowBytes: 50 * 1024 * 1024,
        maxFiles: 10,
        mediaTypes: ['image/*'],
        released: '"released"',
        mediaColumns: true,
        verifyMagicBytes: true,
        sanitize: { stripExif: true, rejectSvgScripts: true, maxImagePixels: 25_000_000 },
        derivatives: { queue: '"media_process"', queueName: 'MediaProcess', blurhash: true, thumbnails: thumbs },
      },
      Album: {
        member: 'albums',
        table: '"album_attachments"',
        row: '"album"',
        maxFileBytes: 10 * 1024 * 1024,
        maxRowBytes: 50 * 1024 * 1024,
        maxFiles: 10,
        mediaTypes: ['image/*'],
        released: '"released"',
        mediaColumns: true,
        verifyMagicBytes: true,
        sanitize: { stripExif: true, rejectSvgScripts: true, maxImagePixels: 25_000_000 },
        derivatives: { queue: '"media_process"', queueName: 'MediaProcess', blurhash: true, thumbnails: thumbs },
      },
    };
    const { db, attachments } = await createMediaHost(holders, visible);
    try {
      await db.prepare('INSERT INTO "photo" ("id") VALUES (?1)').bind('p1').run();
      await db.prepare('INSERT INTO "album" ("id") VALUES (?1)').bind('a1').run();
      const bucket = memoryBucket();
      const providers = providersFrom({
        slots: { FILES: 'files' },
        config: { FILES: 'test-image-media' },
        definitions: [testImageProcessor(decoded)],
      });

      const rawJpeg = jpegWithGpsExif(16, 8);
      const began = await attachments.begin(
        { to: { table: 'Photo', key: 'p1' }, name: 'vacation.jpg', mediaType: 'image/jpeg', size: rawJpeg.byteLength, sha256: sha256Hex(rawJpeg) },
        { bucket },
      );
      await bucket.put(began.attachment.objectKey, rawJpeg, { contentType: 'image/jpeg' });

      // Complete transitions to state='processing' and enqueues a job on media_process.
      const staged = await attachments.complete({ table: 'Photo', id: began.attachment.id }, { bucket });
      expect(staged.state).toBe('processing');
      const queued = (await db.prepare('SELECT table_name, attachment_id, object_key, media_type FROM "media_process"').all()).results as Record<string, string>[];
      expect(queued).toHaveLength(1);
      expect(queued[0]!.table_name).toBe('Photo');
      expect(queued[0]!.attachment_id).toBe(began.attachment.id);

      // Downloading while processing returns HTTP 409 attachment_processing and never signs the raw key!
      const ormStub = { as: () => ({ references: {} as never, attachments }) };
      const dlOp = { type: 'Photo', key: 'id', operation: 'download' as const };
      try {
        await rowFeatureOperation(
          ormStub,
          dlOp,
          { principal: alice } as unknown as RequestContext,
          { path: { id: 'p1', file: began.attachment.id } },
          bucket,
        );
        throw new Error('expected 409 attachment_processing');
      } catch (err) {
        expect(err).toBeInstanceOf(HttpProblem);
        expect((err as HttpProblem).status).toBe(409);
        expect((err as HttpProblem).code).toBe('attachment_processing');
      }
      expect(bucket.signedGets).toHaveLength(0);

      // Worker processes the queued attachment.
      const ready = await processAttachment(
        {
          tableName: queued[0]!.table_name!,
          attachmentId: queued[0]!.attachment_id!,
          objectKey: queued[0]!.object_key!,
          mediaType: queued[0]!.media_type!,
        },
        { orm: { attachments }, providers, bucket },
      );
      expect(ready?.state).toBe('ready');
      expect(ready?.sanitized).toBe(true);
      expect(ready?.width).toBe(8);
      expect(ready?.height).toBe(16);
      expect(ready?.blurhash).toBe('LEHV6nWB2yk8pyo0adR*.7kCMdnj');
      expect(ready?.derivatives?.thumb?.key).toBe(derivativeObjectOf(ready!.objectKey, 'thumb', 'webp'));
      expect(ready?.derivatives?.preview?.key).toBe(derivativeObjectOf(ready!.objectKey, 'preview', 'jpeg'));
      expect(bucket.objects.has(began.attachment.objectKey)).toBe(false);

      // ?variant=thumb signs the thumb derivative key.
      const thumbDl = await rowFeatureOperation(
        ormStub,
        dlOp,
        { principal: alice } as unknown as RequestContext,
        { path: { id: 'p1', file: ready!.id }, query: { variant: 'thumb' } },
        bucket,
      ) as { url: string; variant?: string };
      expect(thumbDl.variant).toBe('thumb');
      expect(thumbDl.url).toContain(derivativeObjectOf(ready!.objectKey, 'thumb', 'webp'));

      // Filing onto Album preserves width, height, blurhash, derivatives without duplicating objects.
      const filed = await attachments.file({
        table: 'Photo',
        id: ready!.id,
        to: { table: 'Album', key: 'a1' },
      });
      expect(filed.width).toBe(8);
      expect(filed.height).toBe(16);
      expect(filed.blurhash).toBe('LEHV6nWB2yk8pyo0adR*.7kCMdnj');
      expect(filed.derivatives?.thumb?.key).toBe(ready!.derivatives!.thumb!.key);

      // Put a legacy preview object too to verify GC cleans original + preview + all derivatives.
      const previewKey = previewObjectOf(ready!.objectKey);
      await bucket.put(previewKey, new Uint8Array([1, 2, 3]), { contentType: 'image/png' });

      // Detach first row + release -> still referenced by Album, so NOTHING deleted.
      await attachments.detach({ table: 'Photo', id: ready!.id });
      const rel1 = await attachments.release({ objectKey: ready!.objectKey }, { bucket });
      expect(rel1.deleted).toBe(false);
      expect(bucket.objects.has(ready!.objectKey)).toBe(true);
      expect(bucket.objects.has(ready!.derivatives!.thumb!.key)).toBe(true);
      expect(bucket.objects.has(ready!.derivatives!.preview!.key)).toBe(true);

      // Detach second row + release -> last reference gone, original + preview + all derivatives deleted!
      await attachments.detach({ table: 'Album', id: filed.id });
      const rel2 = await attachments.release({ objectKey: ready!.objectKey }, { bucket });
      expect(rel2.deleted).toBe(true);
      expect(bucket.objects.has(ready!.objectKey)).toBe(false);
      expect(bucket.objects.has(previewKey)).toBe(false);
      expect(bucket.objects.has(ready!.derivatives!.thumb!.key)).toBe(false);
      expect(bucket.objects.has(ready!.derivatives!.preview!.key)).toBe(false);
    } finally {
      db.close();
    }
  });
});
