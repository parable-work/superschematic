/*
First-class row-level multi-tenancy (#923): the tenant table, its membership
table, tenant-scoped tables, and explicitly global tables.
*/

/** The options of @tenant. */
export type TenantOptions = {
  /**
   * The field on the @tenant class that holds the tenant's host or hostname
   * for host-based tenant resolution.
   */
  readonly hostField?: string;
};

/**
 * Marks the DB table whose rows are tenants (#923). A schema declares at most
 * one @tenant table.
 *
 * ```ts
 * @tenant({ hostField: "host" })
 * export abstract class Workspace { ... }
 * ```
 */
export function tenant(_options?: TenantOptions): ClassDecorator {
  return () => {};
}

/** The options of @tenantMembers (#1360). */
export interface TenantMembersOptions {
  /**
   * Adds guest, a required boolean that is false unless a write sets it. The
   * caller of such a membership is a guest: they see the rows that name them
   * or a team of theirs and the public ones, and nothing shared with
   * everyone. A table with no @audience and a route that asks only for
   * sign-in stay open to them.
   */
  readonly guests?: true;
}

/**
 * Marks the DB class that holds tenant membership (#923). The loader fills its
 * fields: tenant, user, createdAt, and revokedAt, and guest with
 * `{ guests: true }`. A schema declares at most one @tenantMembers class.
 *
 * ```ts
 * @tenantMembers()
 * export abstract class WorkspaceMember {}
 * ```
 */
export function tenantMembers(_options?: TenantMembersOptions): ClassDecorator {
  return () => {};
}

/**
 * Marks a DB table as row-level tenant-scoped (#923): the loader adds its
 * tenant_id column and every query scopes rows to the active tenant.
 *
 * ```ts
 * @tenantScoped()
 * export abstract class Project { ... }
 * ```
 */
export function tenantScoped(): ClassDecorator {
  return () => {};
}

/**
 * Marks a DB table as explicitly global (not tenant-scoped) in a schema whose
 * tenancy config enables defaultScoped (#923).
 *
 * ```ts
 * @tenantGlobal()
 * export abstract class Currency { ... }
 * ```
 */
export function tenantGlobal(): ClassDecorator {
  return () => {};
}
