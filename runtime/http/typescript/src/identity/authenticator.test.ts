import { describe, expect, test } from 'bun:test';
import { uuidFromDb } from '../uuid.js';
import { IdentityStoreError, identityPermissionsOf, type IdentityStore } from './index.js';

const MODERATOR = '0f8b6c4e-1b2a-4c3d-9e8f-123456789abc';

/** A store of one user, whom it knows by their id's base62 form, as a generated one does. */
const store = {
  async getUser(id: string) {
    if (id === 'down') throw new Error('the store is down');
    if (id !== uuidFromDb(MODERATOR)) throw new IdentityStoreError('not_found', 'no such user');
    return {
      roles: [
        { id: 'r1', name: 'moderator', permissions: ['moderation.act'] },
        { id: 'r2', name: 'reader', permissions: ['notes.read'] },
      ],
    };
  },
} as unknown as IdentityStore;

describe('identityPermissionsOf', () => {
  const permissionsOf = identityPermissionsOf({ store });

  test("answers the permissions of a user's roles, by their id as a row holds it or as the wire does", async () => {
    expect([...(await permissionsOf(MODERATOR))].sort()).toEqual(['moderation.act', 'notes.read']);
    expect([...(await permissionsOf(uuidFromDb(MODERATOR)))].sort()).toEqual(['moderation.act', 'notes.read']);
  });

  test('answers none for someone who is no user of the store, and fails when the store does', async () => {
    expect(await permissionsOf('00000000-0000-4000-8000-000000000000')).toEqual([]);
    expect(await permissionsOf('nobody')).toEqual([]);
    await expect(permissionsOf('down')).rejects.toThrow('the store is down');
  });
});
