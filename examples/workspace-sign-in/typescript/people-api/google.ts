import { identityService, type Deps, type ManualRoutes } from '@people/people-api-api';
import { identityDescriptor } from '@people/people-db-types/identity';
import { parseIdentityConfigJSON, postgresIdentityStore } from '@superschematic/http-runtime/identity';
import { createOidcSignInRoutes, googleOidc, type OidcSignInRoutesOptions } from '@superschematic/http-runtime/oidc';
import { Hono } from 'hono';

/** The role a person has from their first sign-in. people.schema.ts seeds it. */
const FIRST_ROLE = 'member';

/**
 * The routes of GoogleSignIn. The runtime checks the state, the nonce, the
 * signature and the Workspace domain, and sets the session cookie; which
 * person of ours signed in is the one thing decided here.
 *
 * network is Google's side of the sign-in, which the test plays.
 */
export function googleSignIn({ config, db }: Pick<Deps, 'config' | 'db'>, network: Pick<OidcSignInRoutesOptions, 'fetch' | 'fetchKeys'> = {}): ManualRoutes {
  // A session is a row, so a service of the handler's own starts one that
  // the server's service then reads. Both take the same config, which names
  // the cookie.
  const settings = process.env.PEOPLE_API_IDENTITY;
  const identity = identityService({
    store: postgresIdentityStore(db, identityDescriptor),
    ...(settings ? { config: parseIdentityConfigJSON(settings) } : {})
  });
  const routes = new Hono().route(
    '/api/auth/google',
    createOidcSignInRoutes({
      ...googleOidc({
        clientId: config.GOOGLE_CLIENT_ID,
        clientSecret: config.GOOGLE_CLIENT_SECRET.reveal(),
        redirectUri: config.GOOGLE_REDIRECT_URI,
        allowedDomains: [config.GOOGLE_WORKSPACE_DOMAIN]
      }),
      ...network,
      sessionSecret: config.SIGN_IN_SECRET.reveal(),
      identity,
      // Where a sign-in with no return_to ends. With a site, leave it out: '/'.
      defaultReturnTo: '/api/auth/me',
      // To let in only the people an administrator added, leave this out.
      resolveUser: async ({ email, name }) =>
        (await identity.userOfLogin(email)) ??
        // An empty hash is a user no password signs in.
        (await identity.store.createUser({ login: email, name: name ?? email, passwordHash: '', roles: [FIRST_ROLE], at: new Date() })).id
    })
  );
  return {
    startSignIn: c => routes.fetch(c.req.raw),
    finishSignIn: c => routes.fetch(c.req.raw)
  };
}
