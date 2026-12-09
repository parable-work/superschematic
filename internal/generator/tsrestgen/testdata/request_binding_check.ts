/*
The types of fixture-tracker-api's request binding (#1094, #1097), checked
with the package by TestGeneratedRequestRouterServesTwoSchemasOnPostgres: a
binder resolves the API's Implementations, its database's ORM opened for a
schema, a transaction of that ORM, and a caller whose permissions are named
apart from its principal; buildRequestRouter takes the binder and no
repositories of its own, and buildRouter takes one beside its own.
*/
import type pg from 'pg';
import type { RequestBinder } from '@superschematic/http-runtime/hono';
import { createOrm, type FixtureTrackerDbOrm } from '@schemas/fixture-tracker-db-types/orm';
import type { Implementations } from './interfaces';
import { buildRequestRouter, buildRouter, type RequestRouterOptions } from './router';

declare const pool: pg.Pool;
declare const implementations: Implementations;

/** The repositories of one schema: a name that is no schema's throws when they are opened. */
const orm: FixtureTrackerDbOrm = createOrm(pool, { schema: 'tenant_a', requireSchema: true });

/** What a transaction of the ORM hands its function. */
type Tx = Parameters<Parameters<FixtureTrackerDbOrm['transaction']>[0]>[0];

/** A host whose middleware opens a transaction for each request. */
type HostEnv = { Variables: { tx: Tx } };

export const binder: RequestBinder<HostEnv, Implementations, FixtureTrackerDbOrm> = c => ({
  implementations,
  orm,
  tx: c.get('tx'),
  caller: { principal: { subject: 'u1', kind: 'user' }, permissions: ['issues.read'] },
});

export const requestRouter = buildRequestRouter(binder, {});

const options: RequestRouterOptions = { bodyLimitBytes: 1024 };
export const withOptions = buildRequestRouter(async () => ({ implementations, orm, caller: null }), options);

// buildRouter keeps its implementations and its repositories, and a binder brings each request's.
export const bound = buildRouter(implementations, { orm, bind: () => ({ orm }) });

// @ts-expect-error the request router takes no repositories of its own
export const own = buildRequestRouter(() => ({ implementations, orm }), { orm });

export const mixed = buildRequestRouter(
  () => ({
    implementations,
    orm,
    // @ts-expect-error a caller's permissions are the binding's to name, not its principal's
    caller: { principal: { subject: 'u1', permissions: ['issues'] }, permissions: [] },
  }),
  {}
);
