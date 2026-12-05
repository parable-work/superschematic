import { afterAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { WebFieldKeyring } from './d1.js';
import { FieldEncryptionError, FieldKeyring } from './fieldcrypt.js';
import type { Clauses, Orm, OrmDefinition, TableStatements, UpsertResult } from './orm.js';
import { sqliteOrm } from './orm-sqlite.js';
import { SecretValue } from './secret.js';
import { openSqlite } from './sqlite.js';

const dir = mkdtempSync(join(tmpdir(), 'fieldcrypt-orm-test-'));
afterAll(() => rmSync(dir, { recursive: true, force: true }));

const key1 = 'AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=';
const key2 = 'ZWZnaGlqa2xtbm9wcXJzdHV2d3h5ent8fX5/gIGCg4Q=';
const keyWrong = '//////////////////////////////////////////8=';

const sqliteClauses: Clauses = {
  eq: '%s = ?%d',
  ne: '%s IS NOT ?%d',
  gt: '%s > ?%d',
  gte: '%s >= ?%d',
  lt: '%s < ?%d',
  lte: '%s <= ?%d',
  ilike: '%s LIKE ?%d',
  in: '%s IN (%s)',
  noneOf: '(%s IN (%s)) IS NOT 1',
  listContains: '',
  listOverlaps: '',
  listEq: '',
  isNull: '%s IS NULL',
  isNotNull: '%s IS NOT NULL',
  search: '',
  exists: 'EXISTS (%s)',
  notExists: 'NOT EXISTS (%s)',
  set: '%s = ?%d',
  setNull: '%s = NULL',
  pageKey: 'page_key.%s',
  placeholder: '?%d',
  default: 'NULL',
  or: ' OR ',
  group: '(%s)',
  where: ' WHERE ',
  and: ' AND ',
  orderBy: ' ORDER BY ',
  orderTerm: '%s %s',
  limit: ' LIMIT %d',
  offset: ' OFFSET %d',
  setExcluded: '%s = EXCLUDED.%s',
  excluded: 'EXCLUDED.%s',
  changed: '(%s) IS NOT (%s)',
  never: '0',
  null: 'NULL',
  notIn: '%s NOT IN (%s)',
};

const cols = '"id", "code", "ssn", "salary", "verified", "tags", "profile", "verified_at", "alt_code"';

const vaultDefinition: OrmDefinition = {
  clauses: sqliteClauses,
  defaultLimit: 100,
  tx: { begin: 'BEGIN', isolation: '', readOnly: '', savepoint: 'SAVEPOINT %s', release: 'RELEASE SAVEPOINT %s', rollbackTo: 'ROLLBACK TO SAVEPOINT %s', savepointPrefix: 'sp_', isolationLevels: {} },
  dialect: 'sqlite',
  tables: {
    vaultRecord: {
      name: 'VaultRecord',
      table: 'vault_record',
      key: 'id',
      columns: [
        { name: 'id', column: '"id"', field: 'id', qualified: 'vault_record."id"', uuid: true, key: true, auto: true, required: true, sortable: true },
        { name: 'code', column: '"code"', field: 'code', qualified: 'vault_record."code"', required: true, sortable: true, filter: ['eq'] },
        {
          name: 'ssn',
          column: '"ssn"',
          field: 'ssn',
          qualified: 'vault_record."ssn"',
          required: true,
          encrypted: true,
          blindIndexColumn: '"ssn_bidx"',
          blindIndexQualified: 'vault_record."ssn_bidx"',
          filter: ['eq', 'in', 'isNull'],
        },
        {
          name: 'salary',
          column: '"salary"',
          field: 'salary',
          qualified: 'vault_record."salary"',
          required: true,
          encrypted: true,
          encryptedTag: 'number',
          blindIndexColumn: '"salary_bidx"',
          blindIndexQualified: 'vault_record."salary_bidx"',
          filter: ['eq', 'in', 'isNull'],
        },
        {
          name: 'verified',
          column: '"verified"',
          field: 'verified',
          qualified: 'vault_record."verified"',
          required: true,
          encrypted: true,
          encryptedTag: 'boolean',
        },
        {
          name: 'tags',
          column: '"tags"',
          field: 'tags',
          qualified: 'vault_record."tags"',
          required: true,
          encrypted: true,
          encryptedTag: 'list.string',
        },
        {
          name: 'profile',
          column: '"profile"',
          field: 'profile',
          qualified: 'vault_record."profile"',
          encrypted: true,
          encryptedTag: 'Profile',
        },
        {
          name: 'verifiedAt',
          column: '"verified_at"',
          field: 'verifiedAt',
          qualified: 'vault_record."verified_at"',
          encrypted: true,
          encryptedTag: 'Temporal.DateTime',
        },
        {
          name: 'altCode',
          column: '"alt_code"',
          field: 'altCode',
          qualified: 'vault_record."alt_code"',
          encrypted: true,
          blindIndexColumn: '"alt_code_bidx"',
          blindIndexQualified: 'vault_record."alt_code_bidx"',
          filter: ['eq', 'in', 'isNull'],
        },
      ],
      statements: {
        columns: cols,
        qualifiedColumns: cols,
        selectColumn: '%s',
        getOne: `SELECT ${cols} FROM vault_record WHERE "id" = ?1`,
        getOneFields: 'SELECT %s FROM vault_record WHERE "id" = ?1',
        getMany: `SELECT ${cols} FROM vault_record WHERE "id" IN (%s)`,
        live: '',
        liveWhere: '',
        liveCondition: '',
        findOne: 'SELECT %s FROM vault_record%s%s LIMIT 1',
        findMany: 'SELECT %s FROM vault_record%s%s%s',
        count: 'SELECT count(*) AS n FROM vault_record%s',
        page: 'SELECT %s FROM vault_record%s%s LIMIT %d',
        pageAfterKey: 'vault_record."id" %s %s',
        pageAfter: '%s %s (SELECT %s FROM vault_record AS page_key WHERE page_key."id" = %s)',
        pageOrder: ' ORDER BY %s %s',
        pageTiebreak: ', vault_record."id" %s',
        pageKeyExists: 'SELECT 1 FROM vault_record WHERE "id" = ?1',
        insert: 'INSERT INTO vault_record (%s) VALUES (%s) RETURNING %s',
        insertMany: 'INSERT INTO vault_record (%s) VALUES %s RETURNING %s',
        update: 'UPDATE vault_record SET %s WHERE "id" = ?%d',
        returning: ` RETURNING ${cols}`,
        updateMany: 'UPDATE vault_record SET %s%s',
        updatedAt: '',
        updatedBy: '',
        upsert: `INSERT INTO vault_record (%s) VALUES %s ON CONFLICT (%s) DO UPDATE SET %s%s RETURNING ${cols}`,
        softDelete: '',
        softDeleteMany: '',
        delete: 'DELETE FROM vault_record WHERE "id" = ?1',
        deleteMany: 'DELETE FROM vault_record%s',
        stale:
          'SELECT "id", "ssn", "salary", "verified", "tags", "profile", "verified_at", "alt_code", "ssn_bidx", "salary_bidx", "alt_code_bidx" FROM vault_record WHERE ("ssn" NOT LIKE ?1 OR ("ssn" IS NOT NULL AND ("ssn_bidx" IS NULL OR "ssn_bidx" NOT LIKE \'b1:\' || SUBSTR(?1, 4)))) OR ("salary" NOT LIKE \'v2:\' || SUBSTR(?1, 4) OR ("salary" IS NOT NULL AND ("salary_bidx" IS NULL OR "salary_bidx" NOT LIKE \'b1:\' || SUBSTR(?1, 4)))) OR "verified" NOT LIKE \'v2:\' || SUBSTR(?1, 4) OR "tags" NOT LIKE \'v2:\' || SUBSTR(?1, 4) OR ("profile" IS NOT NULL AND "profile" NOT LIKE \'v2:\' || SUBSTR(?1, 4)) OR ("verified_at" IS NOT NULL AND "verified_at" NOT LIKE \'v2:\' || SUBSTR(?1, 4)) OR ("alt_code" IS NOT NULL AND ("alt_code" NOT LIKE ?1 OR ("alt_code_bidx" IS NULL OR "alt_code_bidx" NOT LIKE \'b1:\' || SUBSTR(?1, 4)))) ORDER BY "id" LIMIT ?2',
        reseal:
          'UPDATE vault_record SET "ssn" = ?1, "salary" = ?2, "verified" = ?3, "tags" = ?4, "profile" = ?5, "verified_at" = ?6, "alt_code" = ?7, "ssn_bidx" = ?8, "salary_bidx" = ?9, "alt_code_bidx" = ?10 WHERE "id" = ?11 AND "ssn" IS ?12 AND "salary" IS ?13 AND "verified" IS ?14 AND "tags" IS ?15 AND "profile" IS ?16 AND "verified_at" IS ?17 AND "alt_code" IS ?18',
      } as TableStatements,
      uniqueKeys: {
        code: {
          name: 'code',
          fields: ['code'],
          columns: ['code'],
          conflict: '"code"',
          keep: '"code" = vault_record."code"',
          rows: `SELECT ${cols} FROM vault_record WHERE ("code") IN (%s)`,
        },
      },
    },
  },
};

const ddl = [
  'CREATE TABLE vault_record ("id" TEXT NOT NULL PRIMARY KEY, "code" TEXT NOT NULL UNIQUE, "ssn" TEXT NOT NULL, "ssn_bidx" TEXT, "salary" TEXT NOT NULL, "salary_bidx" TEXT, "verified" TEXT NOT NULL, "tags" TEXT NOT NULL, "profile" TEXT, "verified_at" TEXT, "alt_code" TEXT, "alt_code_bidx" TEXT);',
  'CREATE INDEX idx_vault_record_ssn_bidx ON vault_record ("ssn_bidx");',
  'CREATE INDEX idx_vault_record_salary_bidx ON vault_record ("salary_bidx");',
  'CREATE INDEX idx_vault_record_alt_code_bidx ON vault_record ("alt_code_bidx");',
].join('\n');

interface VaultRow {
  id: string;
  code: string;
  ssn: SecretValue<string>;
  salary: SecretValue<number>;
  verified: SecretValue<boolean>;
  tags: SecretValue<string[]>;
  profile: SecretValue<{ city: string; rank: number }> | null;
  verifiedAt: SecretValue<Date> | null;
  altCode: SecretValue<string> | null;
}

interface VaultRepos {
  readonly vaultRecord: {
    createOne(input: Record<string, unknown>): Promise<VaultRow>;
    createMany(inputs: readonly Record<string, unknown>[]): Promise<VaultRow[]>;
    getOne(id: string): Promise<VaultRow>;
    findMany(filter: Record<string, unknown> | null): Promise<{ rows: VaultRow[] }>;
    updateOne(id: string, update: Record<string, unknown>): Promise<VaultRow>;
    upsertOneResult(input: Record<string, unknown>, on: readonly string[], update: Record<string, unknown>): Promise<UpsertResult<VaultRow>>;
    upsertMany(inputs: readonly Record<string, unknown>[], on: readonly string[], update: readonly string[]): Promise<UpsertResult<VaultRow>[]>;
    reencrypt(opts?: { batch?: number }): Promise<number>;
  };
}

for (const [label, makeRing] of [
  ['FieldKeyring (Node/Bun)', (secret: string) => FieldKeyring.parse(secret)],
  ['WebFieldKeyring (Workers/D1)', (secret: string) => WebFieldKeyring.parse(secret)],
] as const) {
  describe(`Typed Encrypted<T> and @blindIndex SQLite E2E (${label})`, () => {
    test('round-trips non-string Encrypted<T>, enforces type tags, and supports @blindIndex equality across key rotation and reencrypt', async () => {
      const db = openSqlite(join(dir, `${label.replace(/[^a-z0-9]/gi, '_')}.sqlite`));
      try {
        await db.exec(ddl);
        const orm1 = sqliteOrm(db, vaultDefinition, { fieldKeys: makeRing(key1) }) as unknown as Orm<VaultRepos>;
        const when = new Date('2026-06-15T12:30:00.000Z');

        const alice = await orm1.vaultRecord.createOne({
          code: 'u-alice',
          ssn: '111-11-1111',
          salary: 185000.5,
          verified: true,
          tags: ['vip', 'founder'],
          profile: { city: 'San Francisco', rank: 1 },
          verifiedAt: when,
          altCode: 'ALT-A',
        });
        expect(alice.ssn.reveal()).toBe('111-11-1111');
        expect(alice.salary.reveal()).toBe(185000.5);
        expect(alice.verified.reveal()).toBe(true);
        expect(alice.tags.reveal()).toEqual(['vip', 'founder']);
        expect(alice.profile?.reveal()).toEqual({ city: 'San Francisco', rank: 1 });
        expect(alice.verifiedAt?.reveal()).toEqual(when);
        expect(alice.altCode?.reveal()).toBe('ALT-A');

        // CreateMany with another row having null optional fields.
        const [bob] = await orm1.vaultRecord.createMany([
          {
            code: 'u-bob',
            ssn: '222-22-2222',
            salary: 210000,
            verified: false,
            tags: ['eng'],
            profile: null,
            verifiedAt: null,
            altCode: null,
          },
        ]);
        expect(bob!.salary.reveal()).toBe(210000);
        expect(bob!.verified.reveal()).toBe(false);
        expect(bob!.altCode).toBeNull();

        // Raw DB columns hold v1 for string, v2:<kid>:<tag>: for typed, and b1: for blind index.
        const raw = (await db.prepare('SELECT ssn, ssn_bidx, salary, salary_bidx, verified, tags FROM vault_record WHERE code = ?1').bind('u-alice').all()).results[0] as Record<string, string>;
        expect(raw.ssn.startsWith('v1:')).toBe(true);
        expect(raw.ssn_bidx.startsWith('b1:')).toBe(true);
        expect(raw.salary.startsWith('v2:')).toBe(true);
        expect(raw.salary).toContain(':number:');
        expect(raw.salary_bidx.startsWith('b1:')).toBe(true);
        expect(raw.verified).toContain(':boolean:');
        expect(raw.tags).toContain(':list.string:');

        // Blind index eq, in, and isNull filters.
        expect((await orm1.vaultRecord.findMany({ ssn: { eq: '111-11-1111' } })).rows.map(r => r.code)).toEqual(['u-alice']);
        expect((await orm1.vaultRecord.findMany({ salary: { eq: 210000 } })).rows.map(r => r.code)).toEqual(['u-bob']);
        expect((await orm1.vaultRecord.findMany({ salary: { in: [185000.5, 210000] } })).rows.map(r => r.code).sort()).toEqual(['u-alice', 'u-bob']);
        expect((await orm1.vaultRecord.findMany({ altCode: { isNull: true } })).rows.map(r => r.code)).toEqual(['u-bob']);
        expect((await orm1.vaultRecord.findMany({ altCode: { isNull: false } })).rows.map(r => r.code)).toEqual(['u-alice']);

        // Refuses range/substring filters on blind-indexed encrypted column.
        await expect(orm1.vaultRecord.findMany({ salary: { gt: 100000 } })).rejects.toThrow();

        // UpdateOne updates ciphertext + blind index, and clears blind index on null.
        await orm1.vaultRecord.updateOne(alice.id, { salary: 195000, altCode: null });
        expect((await orm1.vaultRecord.findMany({ salary: { eq: 185000.5 } })).rows).toHaveLength(0);
        expect((await orm1.vaultRecord.findMany({ salary: { eq: 195000 } })).rows.map(r => r.code)).toEqual(['u-alice']);
        expect((await orm1.vaultRecord.findMany({ altCode: { isNull: true } })).rows.map(r => r.code).sort()).toEqual(['u-alice', 'u-bob']);

        // UpsertOne and UpsertMany keep typed ciphertexts and blind indexes in sync.
        const up = await orm1.vaultRecord.upsertOneResult(
          { code: 'u-alice', ssn: '111-11-1111', salary: 195000, verified: true, tags: ['vip'], altCode: 'ALT-2' },
          ['code'],
          { salary: 199000, altCode: 'ALT-2' }
        );
        expect(up.status).toBe('updated');
        expect(up.row.salary.reveal()).toBe(199000);
        expect((await orm1.vaultRecord.findMany({ salary: { eq: 199000 } })).rows.map(r => r.code)).toEqual(['u-alice']);
        expect((await orm1.vaultRecord.findMany({ altCode: { eq: 'ALT-2' } })).rows.map(r => r.code)).toEqual(['u-alice']);

        const upMany = await orm1.vaultRecord.upsertMany(
          [{ code: 'u-bob', ssn: '222-22-2222', salary: 225000, verified: true, tags: ['staff'], altCode: 'ALT-B' }],
          ['code'],
          ['salary', 'verified', 'tags', 'altCode']
        );
        expect(upMany[0]!.status).toBe('updated');
        expect(upMany[0]!.row.tags.reveal()).toEqual(['staff']);
        expect((await orm1.vaultRecord.findMany({ salary: { eq: 225000 } })).rows.map(r => r.code)).toEqual(['u-bob']);
        expect((await orm1.vaultRecord.findMany({ altCode: { eq: 'ALT-B' } })).rows.map(r => r.code)).toEqual(['u-bob']);

        // Key rotation: rotated keyring [key2, key1] finds rows written with key1 BEFORE reencrypt!
        const ormRotated = sqliteOrm(db, vaultDefinition, { fieldKeys: makeRing(`${key2},${key1}`) }) as unknown as Orm<VaultRepos>;
        expect((await ormRotated.vaultRecord.findMany({ ssn: { eq: '111-11-1111' } })).rows.map(r => r.code)).toEqual(['u-alice']);
        expect((await ormRotated.vaultRecord.findMany({ salary: { in: [199000, 225000] } })).rows.map(r => r.code).sort()).toEqual(['u-alice', 'u-bob']);

        // Reencrypt rotates both ciphertexts AND blind-index tokens to key2.
        const resealedCount = await ormRotated.vaultRecord.reencrypt();
        expect(resealedCount).toBe(2);
        expect(await ormRotated.vaultRecord.reencrypt()).toBe(0);

        // After dropping key1 (key2 only), lookups and reads still succeed!
        const ormKey2Only = sqliteOrm(db, vaultDefinition, { fieldKeys: makeRing(key2) }) as unknown as Orm<VaultRepos>;
        expect((await ormKey2Only.vaultRecord.findMany({ ssn: { eq: '111-11-1111' } })).rows.map(r => r.code)).toEqual(['u-alice']);
        expect((await ormKey2Only.vaultRecord.findMany({ salary: { eq: 225000 } })).rows.map(r => r.code)).toEqual(['u-bob']);
        const loadedAlice = await ormKey2Only.vaultRecord.getOne(alice.id);
        expect(loadedAlice.profile?.reveal()).toEqual({ city: 'San Francisco', rank: 1 });
        expect(loadedAlice.verifiedAt?.reveal()).toEqual(when);

        // Wrong key fails with unknown-key.
        const ormWrong = sqliteOrm(db, vaultDefinition, { fieldKeys: makeRing(keyWrong) }) as unknown as Orm<VaultRepos>;
        try {
          await ormWrong.vaultRecord.getOne(alice.id);
          throw new Error('expected unknown-key error');
        } catch (err) {
          expect(err).toBeInstanceOf(FieldEncryptionError);
          expect((err as FieldEncryptionError).reason).toBe('unknown-key');
        }

        // Tampered type tag in DB fails with type-mismatch.
        const curSal = ((await db.prepare('SELECT salary FROM vault_record WHERE code = ?1').bind('u-alice').all()).results[0] as { salary: string }).salary;
        await db.prepare('UPDATE vault_record SET salary = ?1 WHERE code = ?2').bind(curSal.replace(':number:', ':boolean:'), 'u-alice').all();
        try {
          await ormKey2Only.vaultRecord.getOne(alice.id);
          throw new Error('expected type-mismatch error');
        } catch (err) {
          expect(err).toBeInstanceOf(FieldEncryptionError);
          expect((err as FieldEncryptionError).reason).toBe('type-mismatch');
        }
      } finally {
        db.close();
      }
    });
  });
}
