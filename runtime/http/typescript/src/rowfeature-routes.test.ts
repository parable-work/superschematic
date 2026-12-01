import { describe, expect, test } from 'bun:test';
import type { Principal } from './auth.js';
import { contentBucket, type Bucket } from './bucket.js';
import type { RequestContext } from './operation.js';
import { HttpProblem } from './problem.js';
import { rowFeatureOperation, type RowFeatureOperationName } from './rowfeature-routes.js';
import { RowFeatureError } from './rowfeatures.js';

const alice: Principal = {
  subject: '00000000-0000-4000-8000-000000000001',
  kind: 'user',
  permissions: [],
};

const ctx = (principal: Principal | null = alice) => ({ principal }) as unknown as RequestContext;

function op(operation: RowFeatureOperationName) {
  return { type: 'Ticket', key: 'id', operation };
}

function stubBucket(): Bucket {
  return {
    name: 'stub',
    async put() {
      throw new Error('unused');
    },
    async head() {
      return undefined;
    },
    async get() {
      throw new Error('unused');
    },
    async delete() {},
    async list() {
      return { objects: [] };
    },
    async signedUrl(name) {
      return `https://stub.example/${name}`;
    },
  };
}

describe('rowFeatureOperation', () => {
  test('threads query limit to backlinks and supports captionAttachment set and clear', async () => {
    const calls: unknown[] = [];
    const orm = {
      as(principal: unknown) {
        calls.push(['as', principal]);
        return {
          references: {
            async add(input: unknown) {
              calls.push(['add', input]);
              return {};
            },
            async remove(input: unknown) {
              calls.push(['remove', input]);
              return 1;
            },
            async of(row: unknown) {
              calls.push(['of', row]);
              return [];
            },
            async referencedBy(row: unknown, options?: { readonly limit?: number }) {
              calls.push(['referencedBy', row, options]);
              if (options?.limit !== undefined && (options.limit < 1 || options.limit > 1000)) {
                throw new RowFeatureError('invalid', 'limit out of bounds');
              }
              return { items: [] };
            },
          },
          attachments: {
            async begin(input: unknown, options: { bucket: unknown }) {
              calls.push(['begin', input, options.bucket]);
              return { attachment: { id: 'f1', state: 'ready' } };
            },
            async complete() {
              return {};
            },
            async list() {
              return [];
            },
            async get(file: { table: string; id: string }) {
              calls.push(['get', file]);
              return { table: file.table, key: 't1' };
            },
            async download() {
              return {};
            },
            async caption(file: { table: string; id: string; caption: string | null }) {
              calls.push(['caption', file]);
              return { id: file.id, table: file.table, key: 't1', ...(file.caption !== null ? { caption: file.caption } : {}) };
            },
            async detach() {},
            async file() {
              return {};
            },
          },
        };
      },
    };

    await rowFeatureOperation(orm, op('backlinks'), ctx(), { path: { id: 't1' }, query: { limit: 5 } });
    expect(calls).toContainEqual(['referencedBy', { table: 'Ticket', key: 't1' }, { limit: 5 }]);

    await rowFeatureOperation(orm, op('backlinks'), ctx(), { path: { id: 't1' }, query: {} });
    expect(calls).toContainEqual(['referencedBy', { table: 'Ticket', key: 't1' }, undefined]);

    try {
      await rowFeatureOperation(orm, op('backlinks'), ctx(), { path: { id: 't1' }, query: { limit: 0 } });
      throw new Error('expected refusal');
    } catch (error) {
      expect(error).toBeInstanceOf(HttpProblem);
      expect((error as HttpProblem).status).toBe(422);
      expect((error as HttpProblem).code).toBe('invalid');
    }

    const set = await rowFeatureOperation(orm, op('captionAttachment'), ctx(), {
      path: { id: 't1', file: 'f1' },
      input: { caption: 'Updated caption' },
    });
    expect(set).toEqual({ id: 'f1', table: 'Ticket', key: 't1', caption: 'Updated caption' });
    expect(calls).toContainEqual(['caption', { table: 'Ticket', id: 'f1', caption: 'Updated caption' }]);

    const cleared = await rowFeatureOperation(orm, op('captionAttachment'), ctx(), {
      path: { id: 't1', file: 'f1' },
      input: { caption: null },
    });
    expect(cleared).toEqual({ id: 'f1', table: 'Ticket', key: 't1' });
    expect(calls).toContainEqual(['caption', { table: 'Ticket', id: 'f1', caption: null }]);

    // ContentBucket is accepted directly by beginUpload.
    const cb = contentBucket(stubBucket());
    const begun = await rowFeatureOperation(
      orm,
      op('beginUpload'),
      ctx(),
      { path: { id: 't1' }, input: { name: 'a.txt', mediaType: 'text/plain', size: 1, sha256: '0'.repeat(64) } },
      cb
    );
    expect(begun).toEqual({ attachment: { id: 'f1', state: 'ready' } });
    expect(calls.some(c => Array.isArray(c) && c[0] === 'begin' && c[2] === cb)).toBe(true);
  });

  test('captionAttachment rejects files owned by another row with 404', async () => {
    const orm = {
      as() {
        return {
          attachments: {
            async get() {
              return { table: 'Ticket', key: 'other-ticket' };
            },
            async caption() {
              throw new Error('should not be called');
            },
          },
        };
      },
    };
    try {
      await rowFeatureOperation(orm, op('captionAttachment'), ctx(), {
        path: { id: 't1', file: 'f1' },
        input: { caption: 'nope' },
      });
      throw new Error('expected 404');
    } catch (error) {
      expect(error).toBeInstanceOf(HttpProblem);
      expect((error as HttpProblem).status).toBe(404);
    }
  });
});
