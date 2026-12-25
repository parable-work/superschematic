import { parseIdentityUUID } from 'superscalar/scalars';

// Who may use the wiki. A bearer token names a person, which is for a demo
// alone: a real app puts its own sign-in here.
export interface Person {
  readonly id: string;
  readonly name: string;
  readonly token: string;
  /** Somebody from outside: a guest reads the pages that name them, and none that is for everyone. */
  readonly guest?: boolean;
}

export const people: readonly Person[] = [
  { id: '11111111-1111-4111-8111-111111111111', name: 'Ann', token: 'ann-token' },
  { id: '22222222-2222-4222-8222-222222222222', name: 'Bob', token: 'bob-token' },
  { id: '33333333-3333-4333-8333-333333333333', name: 'Cara', token: 'cara-token', guest: true },
];

/** The person an id names. An id column answers a UUID's short form, and the list above holds the long one. */
export const personOf = (id: unknown): Person | undefined => people.find(one => one.id === id || parseIdentityUUID(one.id) === id);
