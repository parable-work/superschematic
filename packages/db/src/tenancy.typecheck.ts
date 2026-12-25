// Type-level checks of row-level multi-tenancy decorators (#923). Nothing
// imports this file: `bun run typecheck` checks it and fails on an expected
// error (@ts-expect-error) that no longer errors.
import { tenant, tenantGlobal, tenantMembers, tenantScoped } from "./index";
import type { TenantOptions } from "./index";

@tenant()
export abstract class BasicTenant {
  id: string;
}

@tenant({ hostField: "host" })
export abstract class HostTenant {
  id: string;
  host: string;
}

@tenantMembers()
export abstract class Membership {}

@tenantScoped()
export abstract class Project {
  id: string;
}

@tenantGlobal()
export abstract class Country {
  code: string;
}

const opts: TenantOptions = { hostField: "subdomain" };
const emptyOpts: TenantOptions = {};
void opts;
void emptyOpts;

// @ts-expect-error hostField must be a string
const badHostField: TenantOptions = { hostField: 123 };
void badHostField;

// @ts-expect-error TenantOptions takes hostField only
const unknownOpt: TenantOptions = { slugField: "slug" };
void unknownOpt;

@tenantMembers({ guests: true })
export abstract class GuestMembership {}

// @ts-expect-error @tenantMembers takes guests only
@tenantMembers({ outsiders: true })
export abstract class BadMembership {}

// @ts-expect-error @tenantScoped takes no arguments
@tenantScoped({})
export abstract class BadScoped {}

// @ts-expect-error @tenantGlobal takes no arguments
@tenantGlobal({})
export abstract class BadGlobal {}
