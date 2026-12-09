// The implementation of the fixture-event-sinks-api API.
//
// superschematic wrote this package once, as a scaffold, because it was
// missing. It never writes it again: the package is yours. Each method
// answers 501 Not Implemented until you implement it.
// Each host sink fails every event until you implement it.

import { notImplemented } from '@superschematic/http-runtime';
import { eventSinkDispatcher } from '@superschematic/http-runtime/event-sinks';
import type {
  AuthenticatorFactory,
  Constructor,
  Deps,
  EventSinkPayloads,
  EventSinksConstructor,
} from '@schemas/fixture-event-sinks-api-api';

/** Builds the implementation of fixture-event-sinks-api from its dependencies. Its type is the generated Constructor. */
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
 * Builds the host's dispatcher of fixture-event-sinks-api's host sinks from its
 * dependencies (#1096). Its type is the generated EventSinksConstructor. A
 * behavior worker's entrypoint hands each event the schema binds to a host
 * sink to the sink's handler, before the event's transaction commits; the
 * event is taken when the handler resolves, and fails, to be retried, when
 * it rejects. An event may come again with the same eventId, so a handler
 * tells a repeat by it.
 */
export const createEventSinks: EventSinksConstructor = deps =>
  eventSinkDispatcher<EventSinkPayloads>({
    async 'wake'(delivery) {
      throw notImplemented('host sink wake');
    },
  });
