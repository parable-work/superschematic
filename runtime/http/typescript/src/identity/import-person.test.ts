import { describe, expect, test } from 'bun:test';
import { ImportStop } from '../importer.js';
import { restoreWorkerTenantContext, withTenant } from '../tenancy.js';
import { identityImportPerson } from './authenticator.js';
import { IdentityStoreError, type IdentityStore, type StoredUser } from './store.js';

/*
The person an import acts as (#820), as the identity store holds them now:
Go's runtime/http/go/importer/person_test.go and Rust's
tests/identity_store.rs hold the same.
*/

type Key = { id: string; expiresAt: Date };

function storeOf(edit: Partial<StoredUser> = {}, keys: Key[] = [{ id: 'key', expiresAt: new Date(Date.now() + 3_600_000) }]): { store: IdentityStore } {
  const user = {
    id: 'ada',
    disabled: false,
    pending: false,
    roles: [
      { name: 'reader', permissions: ['contacts.read'] },
      { name: 'writer', permissions: ['contacts.read', 'contacts.write'] },
    ],
    ...edit,
  } as unknown as StoredUser;
  const store = {
    getUser: async (id: string) => {
      if (id !== user.id) throw new IdentityStoreError('not_found', 'no user');
      return user;
    },
    hasApiKeys: () => true,
    listApiKeys: async () => keys,
    hasTenants: () => true,
    resolveTenantByKey: async (key: string) => (key === 'closed' ? null : key),
    hasTenantMembers: () => true,
    isTenantMember: async (tenant: string) => tenant === 'acme',
  };
  return { store: store as unknown as IdentityStore };
}

const caller = { subject: 'ada', permissions: ['contacts.write'] };

describe('the person an import acts as', () => {
  test('holds the permissions of the roles they hold now', async () => {
    const person = await identityImportPerson(storeOf())(caller);
    expect([...person!.permissions].sort()).toEqual(['contacts.read', 'contacts.write']);
    expect((await identityImportPerson(storeOf())({ ...caller, apiKeyId: 'key' }))!.subject).toBe('ada');
    expect((await withTenant(restoreWorkerTenantContext('acme'), () => identityImportPerson(storeOf())(caller)))!.subject).toBe('ada');
  });

  const stops: [string, string, { store: IdentityStore }, object, string?][] = [
    ['is gone', 'person_gone', storeOf(), { subject: 'bob' }],
    ['is disabled', 'person_disabled', storeOf({ disabled: true }), {}],
    ['waits for approval', 'person_disabled', storeOf({ pending: true }), {}],
    ['started it with a key that was revoked', 'key_revoked', storeOf({}, []), { apiKeyId: 'key' }],
    ['started it with a key that expired', 'key_revoked', storeOf({}, [{ id: 'key', expiresAt: new Date() }]), { apiKeyId: 'key' }],
    ['is no member of its tenant', 'person_not_member', storeOf(), {}, 'other'],
    ['was a member of a tenant that is closed', 'person_not_member', storeOf(), {}, 'closed'],
  ];
  for (const [what, code, service, edit, tenant] of stops) {
    test(`stops an import when they: ${what}`, async () => {
      const looked = () => identityImportPerson(service)({ ...caller, ...edit }).then(
        () => undefined,
        (error: unknown) => error
      );
      const stopped = await (tenant ? withTenant(restoreWorkerTenantContext(tenant), looked) : looked());
      expect(stopped).toBeInstanceOf(ImportStop);
      expect((stopped as ImportStop).code).toBe(code);
    });
  }
});
