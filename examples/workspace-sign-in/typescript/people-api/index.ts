// The implementation of people-api: the sign-in at Google. The build serves
// the people, the sessions, the API keys, OAuth, the users and the roles.
import type { Constructor, ManualRoutesConstructor } from '@people/people-api-api';
import { googleSignIn } from './google.ts';

export const create: Constructor = () => ({});

export const createManualRoutes: ManualRoutesConstructor = deps => googleSignIn(deps);
