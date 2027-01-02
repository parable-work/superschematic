import { Database } from 'bun:sqlite';
import { sqliteDatabaseOf } from './sqlite-database.js';
import { afterEach, beforeEach, describe, expect, test } from 'bun:test';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { PING_TIMEOUT_MS, isSqlDatabase, ping, type SqlDatabase } from './d1';
import { openNodeSqlite } from './node-sqlite';
import { openSqlite, sqliteFile, type SqliteDatabase } from './sqlite';

/*
SqlDatabase over bun:sqlite and over node:sqlite (D64, D116): what stack dev
opens a sqlite-first database with, held to the D1 behaviors an
implementation could rely on, on either driver.
*/

const opened: SqliteDatabase[] = [];
const dirs: string[] = [];

/** The driver the cases of each describe open their files with. */
let opener: (path: string) => SqliteDatabase = openSqlite;

function open(): SqliteDatabase {
  const dir = mkdtempSync(join(tmpdir(), 'sqlite-test-'));
  dirs.push(dir);
  const db = opener(join(dir, 'shop.db'));
  opened.push(db);
  return db;
}

afterEach(() => {
  for (const db of opened.splice(0)) db.close();
  for (const dir of dirs.splice(0)) rmSync(dir, { recursive: true, force: true });
});

async function shop(): Promise<SqliteDatabase> {
  const db = open();
  const created = await db.exec(
    [
      'CREATE TABLE product (id INTEGER PRIMARY KEY, sku TEXT NOT NULL UNIQUE, name TEXT NOT NULL, in_stock INTEGER NOT NULL, image BLOB)',
      '',
      'CREATE TABLE stock (product_id INTEGER NOT NULL REFERENCES product (id), level INTEGER NOT NULL)',
    ].join('\n')
  );
  expect(created.count).toBe(2);
  return db;
}

for (const [name, openWith] of [
  ['openSqlite', openSqlite],
  ['openNodeSqlite', openNodeSqlite],
] as const) {
describe(name, () => {
  beforeEach(() => {
    opener = openWith;
  });

  test('is a SqlDatabase', async () => {
    const db = open();
    expect(isSqlDatabase(db)).toBe(true);
    expect(isSqlDatabase({ prepare() {} })).toBe(false);
    await ping(db);
    expect(PING_TIMEOUT_MS).toBe(2000);
  });

  test('binds ? and ?N, booleans as 1 and 0, and bytes', async () => {
    const db = await shop();
    const insert = db.prepare('INSERT INTO product (sku, name, in_stock, image) VALUES (?, ?, ?, ?)');
    const tea = await insert.bind('tea', 'Tea', true, new Uint8Array([1, 2])).run();
    expect(tea.success).toBe(true);
    expect(tea.results).toEqual([]);
    expect(tea.meta.changes).toBe(1);
    expect(tea.meta.last_row_id).toBe(1);
    expect(tea.meta.changed_db).toBe(true);
    await insert.bind('cocoa', 'Cocoa', false, new Uint8Array([3]).buffer).run();
    // ?2 and ?1 bind by their numbers, and one value serves both ?1s.
    const row = await db.prepare('SELECT name, in_stock FROM product WHERE sku = ?2 AND id = ?1 AND ?1 = 1').bind(1, 'tea').first();
    expect(row).toEqual({ name: 'Tea', in_stock: 1 });
    expect(await db.prepare('SELECT name FROM product WHERE in_stock = ?').bind(false).first<string>('name')).toBe('Cocoa');
  });

  test('reads a BLOB back as an Array of its bytes, as D1 does', async () => {
    const db = await shop();
    const insert = db.prepare('INSERT INTO product (sku, name, in_stock, image) VALUES (?, ?, 1, ?)');
    await insert.bind('tea', 'Tea', new Uint8Array([1, 2])).run();
    await insert.bind('cocoa', 'Cocoa', new Uint8Array([0, 3, 255]).buffer).run();
    await insert.bind('coffee', 'Coffee', new Uint16Array([0x0201])).run();
    const select = db.prepare('SELECT image FROM product WHERE sku = ?');
    const image = await select.bind('tea').first<number[]>('image');
    expect(Array.isArray(image)).toBe(true);
    expect(image).toEqual([1, 2]);
    const row = await select.bind('cocoa').first<{ image: number[] }>();
    expect(Array.isArray(row!.image)).toBe(true);
    expect(row!.image).toEqual([0, 3, 255]);
    const all = await db.prepare('SELECT sku, image FROM product ORDER BY sku').all<{ sku: string; image: number[] }>();
    expect(all.results.every(r => Array.isArray(r.image))).toBe(true);
    expect(all.results.map(r => r.image.length)).toEqual([3, 2, 2]);
    const returned = await db.prepare('UPDATE product SET image = ? WHERE sku = ? RETURNING image').bind(new Uint8Array([9]), 'tea').run<{ image: number[] }>();
    expect(Array.isArray(returned.results[0]!.image)).toBe(true);
    expect(returned.results[0]!.image).toEqual([9]);
    const [raw] = await select.bind('tea').raw<[number[]]>();
    expect(Array.isArray(raw![0])).toBe(true);
    expect(raw![0]).toEqual([9]);
    const [names, first] = await select.bind('cocoa').raw<[number[]]>({ columnNames: true });
    expect(names).toEqual(['image']);
    expect(Array.isArray(first![0])).toBe(true);
    // A row without bytes reads NULL as null.
    await db.prepare('INSERT INTO product (sku, name, in_stock) VALUES (?, ?, 0)').bind('milk', 'Milk').run();
    expect(await select.bind('milk').first('image')).toBeNull();
  });

  test('refuses undefined and other values D1 refuses, at bind, as D1 does', async () => {
    const db = await shop();
    const insert = db.prepare('INSERT INTO product (sku, name, in_stock, image) VALUES (?, ?, 1, ?)');
    expect(() => insert.bind('tea', 'Tea', undefined as never)).toThrow("D1_TYPE_ERROR: Type 'undefined' not supported for value 'undefined'");
    expect(() => insert.bind('tea', 'Tea', 1n as never)).toThrow("D1_TYPE_ERROR: Type 'bigint' not supported for value '1'");
    expect(() => insert.bind('tea', 'Tea', { bytes: 1 } as never)).toThrow("D1_TYPE_ERROR: Type 'object' not supported");
    // Nothing was written, and null binds as NULL.
    expect(await db.prepare('SELECT count(*) AS n FROM product').first('n')).toBe(0);
    await insert.bind('tea', 'Tea', null).run();
    expect(await db.prepare('SELECT image FROM product').first('image')).toBeNull();
  });

  test('first, all, run and raw answer as D1 does', async () => {
    const db = await shop();
    await db.prepare('INSERT INTO product (sku, name, in_stock) VALUES (?, ?, 1), (?, ?, 0)').bind('tea', 'Tea', 'cocoa', 'Cocoa').run();
    const all = await db.prepare('SELECT sku FROM product ORDER BY sku').all<{ sku: string }>();
    expect(all.results).toEqual([{ sku: 'cocoa' }, { sku: 'tea' }]);
    expect(all.meta.changes).toBe(0);
    expect(all.meta.changed_db).toBe(false);
    expect(await db.prepare('SELECT sku FROM product WHERE sku = ?').bind('none').first()).toBeNull();
    expect(await db.prepare('SELECT sku FROM product WHERE sku = ?').bind('none').first('sku')).toBeNull();
    await expect(db.prepare('SELECT sku FROM product').first('price')).rejects.toThrow('has no column price');
    expect(await db.prepare('SELECT sku, in_stock FROM product ORDER BY sku').raw()).toEqual([
      ['cocoa', 0],
      ['tea', 1],
    ]);
    expect(await db.prepare('SELECT sku FROM product ORDER BY sku').raw({ columnNames: true })).toEqual([['sku'], ['cocoa'], ['tea']]);
    const returned = await db.prepare('UPDATE product SET in_stock = 1 WHERE sku = ? RETURNING sku').bind('cocoa').run();
    expect(returned.results).toEqual([{ sku: 'cocoa' }]);
    expect(returned.meta.changes).toBe(1);
  });

  test('batch is atomic', async () => {
    const db = await shop();
    const insert = db.prepare('INSERT INTO product (sku, name, in_stock) VALUES (?, ?, 1)');
    const done = await db.batch([insert.bind('tea', 'Tea'), insert.bind('cocoa', 'Cocoa'), db.prepare('SELECT count(*) AS n FROM product')]);
    expect(done.map(result => result.meta.changes)).toEqual([1, 1, 0]);
    expect(done[2]!.results).toEqual([{ n: 2 }]);
    // The second insert breaks the unique sku: the first is rolled back.
    await expect(db.batch([insert.bind('coffee', 'Coffee'), insert.bind('tea', 'Tea again')])).rejects.toThrow('UNIQUE');
    expect(await db.prepare('SELECT count(*) AS n FROM product').first('n')).toBe(2);
    await expect(db.batch([open().prepare('SELECT 1')])).rejects.toThrow('was not prepared on the SQLite database');
  });

  test('enforces foreign keys, as D1 does', async () => {
    const db = await shop();
    await expect(db.prepare('INSERT INTO stock (product_id, level) VALUES (?, ?)').bind(42, 1).run()).rejects.toThrow('FOREIGN KEY');
  });

  test('exec runs a script one line per statement', async () => {
    const db = await shop();
    const result = await db.exec("INSERT INTO product (sku, name, in_stock) VALUES ('tea', 'Tea', 1)\n\nDELETE FROM product WHERE sku = 'none'\n");
    expect(result.count).toBe(2);
    expect(result.duration).toBeGreaterThanOrEqual(0);
    expect(await db.prepare('SELECT count(*) AS n FROM product').first('n')).toBe(1);
  });

  test('a closed database answers nothing', async () => {
    const db = open();
    db.close();
    await expect(db.prepare('SELECT 1').first()).rejects.toThrow('is closed');
    await expect(db.exec('SELECT 1')).rejects.toThrow('is closed');
  });

  test('a batch in a transaction its caller began is a savepoint of it, which a failure rolls back alone', async () => {
    const db = await shop();
    const insert = db.prepare('INSERT INTO product (sku, name, in_stock) VALUES (?, ?, 1)');
    await db.exec('BEGIN IMMEDIATE');
    await insert.bind('tea', 'Tea').run();
    await db.batch([insert.bind('cocoa', 'Cocoa')]);
    await expect(db.batch([insert.bind('coffee', 'Coffee'), insert.bind('tea', 'Tea again')])).rejects.toThrow('UNIQUE');
    await db.exec('COMMIT');
    const { results } = await db.prepare('SELECT sku FROM product ORDER BY sku').all();
    expect(results).toEqual([{ sku: 'cocoa' }, { sku: 'tea' }]);
  });

  test("a run's changes are the rows the statement itself changed, as D1 counts them, not a trigger's", async () => {
    const db = await shop();
    await db.exec('CREATE TABLE log (sku TEXT NOT NULL)\nCREATE TRIGGER logged AFTER UPDATE ON product BEGIN INSERT INTO log (sku) VALUES (NEW.sku); INSERT INTO log (sku) VALUES (NEW.sku); END');
    await db.prepare("INSERT INTO product (sku, name, in_stock) VALUES ('tea', 'Tea', 1), ('cocoa', 'Cocoa', 1)").run();
    expect((await db.prepare('UPDATE product SET in_stock = 0').run()).meta.changes).toBe(2);
    expect(await db.prepare('SELECT count(*) AS n FROM log').first('n')).toBe(4);
    // A read after a write changes nothing.
    expect((await db.prepare('SELECT sku FROM product').all()).meta.changes).toBe(0);
  });
});
}

describe('sqliteFile', () => {
  test('reads the file a sqlite: URL names, as the migration runner does', () => {
    expect(sqliteFile('sqlite:/tmp/shop.sqlite')).toBe('/tmp/shop.sqlite');
    expect(sqliteFile('sqlite:///tmp/shop.sqlite')).toBe('/tmp/shop.sqlite');
    expect(sqliteFile('sqlite://shop.sqlite')).toBe('shop.sqlite');
    expect(sqliteFile('SQLITE:shop.sqlite')).toBe('shop.sqlite');
  });

  test('refuses any other URL, naming its scheme alone', () => {
    expect(() => sqliteFile('postgres://shop:secret@127.0.0.1/shop')).toThrow(
      "the database's URL is a postgres: URL; a sqlite-first database's is sqlite:<path>"
    );
    expect(() => sqliteFile('postgres://shop:secret@127.0.0.1/shop')).not.toThrow('secret');
    expect(() => sqliteFile('sqlite:shop.sqlite?mode=ro')).toThrow('a sqlite: URL with a query or no path');
    expect(() => sqliteFile('sqlite:')).toThrow('a sqlite: URL with a query or no path');
    expect(() => sqliteFile('/tmp/shop.sqlite')).toThrow('is no URL');
  });

  test('names a file openSqlite opens', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'sqlite-test-'));
    dirs.push(dir);
    const db = openSqlite(sqliteFile(`sqlite:${join(dir, 'shop.sqlite')}`));
    opened.push(db);
    await ping(db);
    expect(db.path).toBe(join(dir, 'shop.sqlite'));
  });
});

describe('ping', () => {
  test('rejects a database that does not answer in time', async () => {
    const never: SqlDatabase = {
      prepare: () => ({ first: () => new Promise(() => {}) }) as never,
      batch: async () => [],
      exec: async () => ({ count: 0, duration: 0 }),
    };
    await expect(ping(never, 20)).rejects.toThrow('did not answer within 20 ms');
  });

  test('rejects a database that answers SELECT 1 wrongly', async () => {
    const wrong: SqlDatabase = {
      prepare: () => ({ first: async () => 2 }) as never,
      batch: async () => [],
      exec: async () => ({ count: 0, duration: 0 }),
    };
    await expect(ping(wrong)).rejects.toThrow('answered SELECT 1 with 2');
  });
});

test('file statements reuse one metadata query and evict cold SQL', async () => {
  const sqlite = new Database(':memory:');
  let probes = 0;
  let released = 0;
  const preparations = new Map<string, number>();
  const db = sqliteDatabaseOf({
    exclusive: true,
    prepare(sql) {
      preparations.set(sql, (preparations.get(sql) ?? 0) + 1);
      const stmt = sqlite.prepare(sql);
      return {
        all: stmt.all.bind(stmt),
        get() {
          if (sql.includes('total_changes()')) probes++;
          return stmt.get();
        },
        finalize() { released++; stmt.finalize(); },
      };
    },
    exec(sql) { sqlite.run(sql); },
    close() { sqlite.close(); },
  }, ':memory:');
  opened.push(db);
  await db.exec('CREATE TABLE event(id INTEGER PRIMARY KEY)');
  const hot = db.prepare('SELECT * FROM event');
  probes = 0;
  const write = await db.prepare('INSERT INTO event DEFAULT VALUES').run();
  expect(write.meta.changes).toBe(1);
  expect((await hot.all()).meta.changes).toBe(0);
  expect(probes).toBe(2);
  const cold = db.prepare('SELECT 0');
  for (let i = 0; i < 150; i++) {
    await db.prepare('SELECT ' + i).all();
    await hot.all();
  }
  expect(released).toBeGreaterThan(0);
  await cold.all();
  expect(preparations.get('SELECT 0')).toBe(2);
  expect(preparations.get('SELECT * FROM event')).toBe(1);
  await db.prepare('INSERT INTO event DEFAULT VALUES RETURNING id').first();
  const result = await hot.all();
  expect(result.meta.changes).toBe(0);
  expect(result.meta.last_row_id).toBe(2);
  db.close();
  expect(released).toBe([...preparations.values()].reduce((a, b) => a + b, 0));
});
