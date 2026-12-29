// The implementation of the fixture-webhook-endpoints-api API.
//
// superschematic wrote this package once, as a scaffold, because it was
// missing. It never writes it again: the package is yours. Each method
// answers 501 Not Implemented until you implement it.
// Each worker fails every message until you implement it.

import { notImplemented } from '@superschematic/http-runtime';
import type {
  AuthenticatorFactory,
  Constructor,
  Deps,
  WorkersConstructor,
} from '@schemas/fixture-webhook-endpoints-api-api';

/** Builds the implementation of fixture-webhook-endpoints-api from its dependencies. Its type is the generated Constructor. */
export const create: Constructor = deps => ({
});

/**
 * Builds the authenticator that establishes the end user on the routes
 * that require one. The scaffold's establishes none, so each such route
 * answers 401: verify the request's credential (ctx.bearerToken, or a
 * header) with your identity provider and return its Principal.
 */
export const authenticate: AuthenticatorFactory = () => async () => null;

/**
 * Builds the workers of fixture-webhook-endpoints-api from its dependencies. Its type is the
 * generated WorkersConstructor. A worker's entrypoint calls one method per
 * message it claims; the message is done when it resolves, and fails, to be
 * retried, when it rejects. A message may come again, so a method is
 * idempotent.
 */
export const createWorkers: WorkersConstructor = deps => ({
  async notify(message) {
    throw notImplemented('worker Notify');
  },
});
