// Who membershipOf takes for a member and a guest (#1360): a project's own
// isTenantMember, over the runtime's store, still decides.
import { describe, expect, test } from 'bun:test';

import { SqlIdentityStore } from './sqlstore.js';
import { membershipOf, type IdentityStore, type TenantMembership } from './store.js';

/** The runtime's store, over a table that holds member and guest, and counts its reads. */
class Table extends SqlIdentityStore {
  reads = 0;

  override tenantMembership(_tenant: string, user: string): Promise<TenantMembership | null> {
    this.reads++;
    return Promise.resolve(user === 'member' || user === 'guest' ? { guest: user === 'guest' } : null);
  }
}

const table = (): Table => Object.assign(Object.create(Table.prototype) as Table, { reads: 0 });
const each = async (store: IdentityStore) => {
  const out: Record<string, unknown> = {};
  for (const user of ['member', 'guest', 'stranger']) out[user] = (await membershipOf(store, 't', user))?.guest;
  return out;
};

describe('membershipOf', () => {
  test("asks the runtime's own store once", async () => {
    const store = table();
    expect(await each(store)).toEqual({ member: false, guest: true, stranger: undefined });
    expect(store.reads).toBe(3);
  });

  test('a member a subclass or a patched store refuses is none', async () => {
    class Strict extends Table {
      override isTenantMember(): Promise<boolean> {
        return Promise.resolve(false);
      }
    }
    const patched = table();
    patched.isTenantMember = async () => false;
    for (const store of [Object.assign(Object.create(Strict.prototype) as Strict, { reads: 0 }), patched]) {
      expect(await each(store)).toEqual({ member: undefined, guest: undefined, stranger: undefined });
      expect(store.reads).toBe(0);
    }
  });

  test('one it admits is a member, and a guest the table marks stays one', async () => {
    const store = table();
    store.isTenantMember = async () => true;
    expect(await each(store)).toEqual({ member: false, guest: true, stranger: false });
  });

  test('a store that knows no guests has members alone', async () => {
    expect(await each({ isTenantMember: async (_: string, user: string) => user === 'member' } as unknown as IdentityStore)).toEqual({ member: false, guest: undefined, stranger: undefined });
  });
});
