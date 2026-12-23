import type { Context, Env, Hono } from 'hono';
import { mountManualOperation, type RouterRuntimeOptions } from '../hono.js';
import type { OperationSpec } from '../operation.js';
import { readCapped } from '../read-capped.js';
import { oauthBaseOf } from './oauth-hono.js';
import { SCIM_PATH, ScimServer, scimError, type ScimAnswer, type ScimMethod } from './scim.js';
import type { IdentityService } from './service.js';

/*
The SCIM routes (#1323) on a Hono app, for an API whose issuer's directory
creates its users (IdentityService.directory). They are no operations of the
router's table, as the OAuth server's are none: mountScimRoutes mounts them
as manual, public routes of the router's pipeline under SCIM_PATH, beside
the API's /api. Each takes the directory's secret as its bearer token and
nothing else, and that secret opens no other route: it is no token of the
issuer's.

The router's own answers on these routes, a 500 among them, are the
problems every route answers.
*/

/** The most bytes a request's body holds: a group of some tens of thousands of members. */
const MAX_BODY_BYTES = 4 * 1024 * 1024;

const HEADERS = { 'content-type': 'application/scim+json', 'cache-control': 'no-store' } as const;

function response(answer: ScimAnswer): Response {
  if (answer.body === null) return new Response(null, { status: answer.status, headers: { 'cache-control': 'no-store', ...answer.headers } });
  return new Response(JSON.stringify(answer.body), { status: answer.status, headers: { ...HEADERS, ...answer.headers } });
}

/** Mounts the SCIM routes on app when service has a directory with a secret, and nothing otherwise. */
export function mountScimRoutes<E extends Env = Env>(app: Hono<E>, service: IdentityService, runtime: RouterRuntimeOptions = {}): void {
  const { directory } = service;
  if (!directory?.hasSecret) return;
  const server = new ScimServer(directory);
  const serve = (method: ScimMethod) => async (c: Context<E>) => {
    const token = /^bearer +(\S+)$/iu.exec((c.req.header('authorization') ?? '').trim())?.[1];
    if (token === undefined || !directory.verifySecret(token)) {
      return response({ ...scimError(401, 'the SCIM secret is required'), headers: { 'www-authenticate': 'Bearer' } });
    }
    let body: string | undefined;
    if (method !== 'GET' && method !== 'DELETE') {
      const bytes = await readCapped(c.req.raw.body, MAX_BODY_BYTES);
      if (bytes === undefined) return response(scimError(413, 'the body is larger than 4 MB'));
      try {
        body = new TextDecoder('utf-8', { fatal: true }).decode(bytes);
      } catch {
        // Left undefined, which the server refuses as no JSON.
      }
    }
    const id = c.req.param('id' as never) as string | undefined;
    return response(
      await server.handle({
        method,
        endpoint: c.req.param('endpoint' as never) as unknown as string,
        ...(id === undefined ? {} : { id }),
        query: new URL(c.req.url).searchParams,
        ...(body === undefined ? {} : { body }),
        base: oauthBaseOf(service, c.req.raw),
      })
    );
  };
  for (const method of ['GET', 'POST', 'PUT', 'PATCH', 'DELETE'] as const) {
    for (const path of [`${SCIM_PATH}/{endpoint}`, `${SCIM_PATH}/{endpoint}/{id}`]) {
      const spec: OperationSpec = {
        name: 'scim',
        namespace: 'scim',
        method,
        path,
        pathParams: [],
        queryParams: [],
        bodyParams: [],
        auth: { public: true, required: false, permissions: [] },
        manual: true,
      };
      mountManualOperation(app, spec, async c => serve(method)(c as Context<E>), runtime);
    }
  }
}
