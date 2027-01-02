import { describe, expect, test } from 'bun:test';
import * as builder from './builder';
import * as d1 from './d1';
import * as index from './index';
import * as planes from './planes';
import * as postgres from './postgres';
import * as search from './search-environment';
import * as shared from './shared-entry';

describe('database entry points', () => {
  test('D1 and Postgres expose the same shared bindings', () => {
    for (const name of ['bestPolicy', 'budgetCrossing', 'narrowPermissions', 'redactTokens', 'readHolding']) {
      expect(Object.hasOwn(shared, name)).toBe(true);
    }
    for (const name of Object.keys(shared) as (keyof typeof shared)[]) {
      expect(d1[name]).toBe(shared[name]);
      expect(postgres[name]).toBe(shared[name]);
    }
  });

  test('each driver and keyring stays on its own entry', () => {
    for (const name of ['connectPostgres', 'ormOf', 'postgresRulesStore', 'postgresQueue', 'FieldKeyring']) {
      expect(Object.hasOwn(postgres, name)).toBe(true);
      expect(Object.hasOwn(d1, name)).toBe(false);
    }
    for (const name of ['sqliteOrm', 'sqliteRulesStore', 'enqueueSqlite', 'WebFieldKeyring']) {
      expect(Object.hasOwn(d1, name)).toBe(true);
      expect(Object.hasOwn(postgres, name)).toBe(false);
    }
    expect(d1.parseFieldKeys).toBe(d1.parseWebFieldKeys);
    expect(postgres.parseFieldKeys).not.toBe(d1.parseFieldKeys);
  });

  test('builder and the main entry retain their overlapping exports', () => {
    for (const name of Object.keys(planes) as (keyof typeof planes)[]) {
      expect(builder[name]).toBe(planes[name]);
      expect(shared[name]).toBe(planes[name]);
    }
    for (const name of Object.keys(search) as (keyof typeof search)[]) {
      expect(index[name]).toBe(search[name]);
      expect(postgres[name]).toBe(search[name]);
    }
  });
});
