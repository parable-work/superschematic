/*
The identity descriptor (internal/generator/identitydesc/README.md): the
tables a schema's users, sessions, credentials, API keys, roles and role
grants live in, and which column of each plays which part. The DB build
writes it as identity/<schema>.json and the TypeScript types export it as
identityDescriptor; a store reads either, the JSON text or its value.
*/

import type { InvitationsDefinition, ShareTargetDefinition } from '../share.js';
import { compileLoginRules, type LoginRules } from './loginrules.js';

/** The descriptor format the stores read. */
export const DESCRIPTOR_VERSION = 1;

export interface IdentityDescriptor {
  readonly version: 1;
  readonly user: {
    readonly type: string;
    readonly table: string;
    readonly columns: { readonly key: string; readonly login: string; readonly name: string;
      /** Whether the user is a guest (#1360). Absent unless the User trait names the field. */
      readonly guest?: string;
    };
    /** The key field's type: a scalar's canonical name, such as Identity.UUID, or a builtin type, such as string. */
    readonly keyScalar: string;
    /** The login field's scalar, such as Contact.Email or Identity.Slug. */
    readonly loginScalar: string;
    /** The name field's type, a scalar such as Identity.Name or a builtin such as string; the login's when the name is the login. */
    readonly nameScalar: string;
    /** The login field's own Validate rules (#1035). Absent when the field declares none, and in a descriptor written before them. */
    readonly loginRules?: LoginRules;
  };
  readonly session: {
    readonly table: string;
    readonly columns: {
      readonly id: string;
      readonly user: string;
      readonly tokenHash: string;
      readonly createdAt: string;
      readonly expiresAt: string;
      readonly lastSeenAt: string;
      readonly revokedAt: string;
    };
  };
  readonly credential: {
    readonly table: string;
    readonly columns: {
      readonly id: string;
      readonly user: string;
      readonly passwordHash: string;
      readonly passwordChangedAt: string;
      readonly disabledAt: string;
      /** Set while a user waits for an administrator's approval (D81). */
      readonly pendingAt: string;
    };
  };
  /** Absent in a descriptor written before the UserApiKey table (D114): its store has no API keys. */
  readonly apiKey?: {
    readonly table: string;
    readonly columns: {
      readonly id: string;
      readonly user: string;
      readonly name: string;
      readonly tokenHash: string;
      readonly tokenHint?: string;
      readonly permissions: string;
      readonly allowedOrigins?: string;
      readonly allowedAddresses?: string;
      readonly createdAt: string;
      readonly expiresAt: string;
      readonly lastUsedAt: string;
      readonly revokedAt: string;
    };
  };
  /** Absent in a descriptor written before the OAuth tables (#695): its store serves no OAuth. */
  readonly oauth?: {
    readonly client: {
      readonly table: string;
      readonly columns: {
        readonly id: string;
        readonly clientId: string;
        readonly kind: string;
        readonly name: string;
        readonly uri: string;
        readonly redirectUris: string;
        readonly createdAt: string;
        readonly refreshedAt: string;
        readonly freshUntil: string;
        readonly lastUsedAt: string;
      };
    };
    readonly grant: {
      readonly table: string;
      readonly columns: {
        readonly id: string;
        readonly user: string;
        readonly client: string;
        readonly permissions: string;
        readonly resource: string;
        readonly createdAt: string;
        readonly expiresAt: string;
        readonly lastUsedAt: string;
        readonly revokedAt: string;
      };
    };
    readonly code: {
      readonly table: string;
      readonly columns: {
        readonly id: string;
        readonly client: string;
        readonly user: string;
        readonly grant: string;
        readonly redirectUri: string;
        readonly codeChallenge: string;
        readonly state: string;
        readonly scope: string;
        readonly resource: string;
        readonly nonce: string;
        readonly codeHash: string;
        readonly createdAt: string;
        readonly expiresAt: string;
        readonly usedAt: string;
      };
    };
    readonly token: {
      readonly table: string;
      readonly columns: {
        readonly id: string;
        readonly grant: string;
        readonly kind: string;
        readonly tokenHash: string;
        readonly createdAt: string;
        readonly expiresAt: string;
        readonly usedAt: string;
        readonly revokedAt: string;
      };
    };
  };
  /** Absent when the schema has no UserRole table, and roleGrant with it. */
  readonly role?: {
    readonly type: string;
    readonly table: string;
    readonly columns: { readonly key: string; readonly name: string; readonly permissions: string };
    /** The role table's key field's type, as user.keyScalar is the user table's. */
    readonly keyScalar: string;
  };
  readonly roleGrant?: {
    readonly table: string;
    readonly columns: { readonly id: string; readonly user: string; readonly role: string; readonly grantedAt: string; readonly tenant?: string };
  };
  /** Absent unless the UserRole table declares review (#625). */
  readonly roleProposal?: {
    readonly table: string;
    readonly columns: {
      readonly id: string;
      readonly kind: string;
      readonly status: string;
      readonly role: string;
      readonly user: string;
      readonly roleName: string;
      readonly permissions: string;
      readonly proposedBy: string;
      readonly proposedAt: string;
      readonly decidedBy: string;
      readonly decidedAt: string;
      readonly tenant?: string;
    };
  };
  /**
   * The schema's @channelIdentities table (#815), present when its login is
   * an email address and its user key an Identity.UUID: a store writes a
   * login there as its user's email identity. A descriptor written before
   * #815 has none.
   */
  readonly channelIdentity?: {
    readonly table: string;
    readonly columns: {
      readonly id: string;
      readonly kind: string;
      readonly address: string;
      readonly principalKind: string;
      readonly principal: string;
      readonly trust: string;
      readonly verifiedAt: string;
      readonly createdAt: string;
      readonly revokedAt: string;
      readonly loginOwned?: string;
      /** The column of the row's tenant, when the table is @tenantScoped (#923). */
      readonly tenant?: string;
    };
  };
  /**
   * The schema's @tenant table and optional @tenantMembers membership table (#923).
   * Absent when the schema declares no @tenant table.
   */
  readonly tenancy?: {
    readonly tenantTable: string;
    readonly tenantKey: string;
    readonly hostColumn?: string;
    readonly members?: {
      readonly table: string;
      readonly columns: {
        readonly id: string;
        readonly tenant: string;
        readonly user: string;
        readonly createdAt: string;
        readonly revokedAt: string;
        /** Whether the member is a guest (#1360). Absent unless the table marks its guests. */
        readonly guest?: string;
      };
    };
  };
  /**
   * The UserExternalIdentity table (#1323): who a user is to the issuer
   * they sign in with. Absent unless the project's auth provider signs its
   * users in.
   */
  readonly externalIdentity?: {
    readonly table: string;
    readonly columns: {
      readonly id: string;
      readonly user: string;
      readonly issuer: string;
      readonly subject: string;
      readonly createdAt: string;
      readonly lastSeenAt: string;
      /** Both present when the issuer's directory creates the project's users, and both absent otherwise. */
      readonly deactivatedAt?: string;
      readonly removedAt?: string;
    };
  };
  /**
   * The tables the directory sync keeps teams in (#1323). Absent unless the
   * issuer's directory creates the project's users and the schema has a
   * @team table.
   */
  readonly directory?: {
    readonly team: {
      readonly table: string;
      readonly nameScalar: string;
      readonly columns: { readonly key: string; readonly name: string; readonly externalId: string; readonly syncedAt: string };
    };
    readonly teamMember: {
      readonly table: string;
      readonly columns: { readonly id: string; readonly team: string; readonly member: string; readonly createdAt: string; readonly syncedAt: string };
    };
    readonly sync: { readonly table: string; readonly columns: { readonly id: string; readonly startedAt: string } };
  };
  /**
   * The @invitations table, and the tables it invites an address to a row
   * of, by type (#1360). Absent for a schema without one.
   */
  readonly invitation?: {
    readonly table: string;
    readonly columns: InvitationsDefinition['columns'];
    readonly targets: Readonly<Record<string, ShareTargetDefinition>>;
  };
}

/** A descriptor a store cannot read. */
export class IdentityDescriptorError extends Error {
  constructor(message: string) {
    super(`identity: descriptor: ${message}`);
    this.name = 'IdentityDescriptorError';
  }
}

// Each member's shape: a required name, an optional name (for backward-compatible v1 extensions), the login's rules, an optional nested object, or an object of members.
type Shape = 'name' | 'optionalName' | 'optionalFlag' | 'loginRules' | { readonly each: Shape } | { readonly optional: true; readonly members: { readonly [member: string]: Shape } } | { readonly [member: string]: Shape };

const optionalObject = (members: { readonly [member: string]: Shape }): Shape => ({ optional: true, members });

const columns = (...names: string[]): Record<string, Shape> => Object.fromEntries(names.map(name => [name, 'name' as const]));

const SHAPE: Record<string, Shape> = {
  user: {
    type: 'name',
    table: 'name',
    columns: { ...columns('key', 'login', 'name'), guest: 'optionalName' },
    keyScalar: 'name',
    loginScalar: 'name',
    nameScalar: 'name',
    loginRules: 'loginRules',
  },
  session: { table: 'name', columns: columns('id', 'user', 'tokenHash', 'createdAt', 'expiresAt', 'lastSeenAt', 'revokedAt') },
  credential: { table: 'name', columns: columns('id', 'user', 'passwordHash', 'passwordChangedAt', 'disabledAt', 'pendingAt') },
  apiKey: {
    table: 'name',
    columns: {
      ...columns('id', 'user', 'name', 'tokenHash', 'permissions', 'createdAt', 'expiresAt', 'lastUsedAt', 'revokedAt'),
      tokenHint: 'optionalName',
      allowedOrigins: 'optionalName',
      allowedAddresses: 'optionalName',
    },
  },
  oauth: {
    client: {
      table: 'name',
      columns: columns('id', 'clientId', 'kind', 'name', 'uri', 'redirectUris', 'createdAt', 'refreshedAt', 'freshUntil', 'lastUsedAt'),
    },
    grant: { table: 'name', columns: columns('id', 'user', 'client', 'permissions', 'resource', 'createdAt', 'expiresAt', 'lastUsedAt', 'revokedAt') },
    code: {
      table: 'name',
      columns: columns(
        'id', 'client', 'user', 'grant', 'redirectUri', 'codeChallenge', 'state', 'scope', 'resource', 'nonce', 'codeHash', 'createdAt', 'expiresAt', 'usedAt'
      ),
    },
    token: { table: 'name', columns: columns('id', 'grant', 'kind', 'tokenHash', 'createdAt', 'expiresAt', 'usedAt', 'revokedAt') },
  },
  role: { type: 'name', table: 'name', columns: columns('key', 'name', 'permissions'), keyScalar: 'name' },
  roleGrant: { table: 'name', columns: { ...columns('id', 'user', 'role', 'grantedAt'), tenant: 'optionalName' } },
  roleProposal: {
    table: 'name',
    columns: {
      ...columns('id', 'kind', 'status', 'role', 'user', 'roleName', 'permissions', 'proposedBy', 'proposedAt', 'decidedBy', 'decidedAt'),
      tenant: 'optionalName',
    },
  },
  channelIdentity: {
    table: 'name',
    columns: {
      ...columns('id', 'kind', 'address', 'principalKind', 'principal', 'trust', 'verifiedAt', 'createdAt', 'revokedAt'),
      loginOwned: 'optionalName',
      tenant: 'optionalName',
    },
  },
  tenancy: {
    tenantTable: 'name',
    tenantKey: 'name',
    hostColumn: 'optionalName',
    members: optionalObject({
      table: 'name',
      columns: { ...columns('id', 'tenant', 'user', 'createdAt', 'revokedAt'), guest: 'optionalName' },
    }),
  },
  externalIdentity: {
    table: 'name',
    columns: { ...columns('id', 'user', 'issuer', 'subject', 'createdAt', 'lastSeenAt'), deactivatedAt: 'optionalName', removedAt: 'optionalName' },
  },
  directory: {
    team: { table: 'name', nameScalar: 'name', columns: columns('key', 'name', 'externalId', 'syncedAt') },
    teamMember: { table: 'name', columns: columns('id', 'team', 'member', 'createdAt', 'syncedAt') },
    sync: { table: 'name', columns: columns('id', 'startedAt') },
  },
  invitation: {
    table: 'name',
    columns: {
      ...columns('id', 'email', 'targetType', 'targetId', 'level', 'invitedBy', 'createdAt', 'endsAt', 'acceptedAt', 'acceptedBy', 'revokedAt'),
      tenant: 'optionalName',
    },
    targets: {
      each: {
        ...columns('table', 'key', 'audience', 'everyone', 'owner'),
        uuid: 'optionalFlag',
        tenant: 'optionalName',
        version: 'optionalName',
        deletedAt: 'optionalName',
        updatedAt: 'optionalName',
        members: 'optionalFlag',
        public: 'optionalFlag',
        links: 'optionalFlag',
        inherits: 'optionalFlag',
        permission: 'optionalName',
        levels: { each: columns('level', 'field', 'column', 'resolved') },
      },
    },
  },
};

/** A shape each member of an object, or each item of a list, has. */
function isEachShape(shape: Shape): shape is { readonly each: Shape } {
  return typeof shape === 'object' && Object.keys(shape).length === 1 && Object.hasOwn(shape, 'each');
}

function isOptionalShape(shape: Shape): shape is { readonly optional: true; readonly members: { readonly [member: string]: Shape } } {
  return typeof shape === 'object' && shape !== null && (shape as { optional?: unknown }).optional === true && typeof (shape as { members?: unknown }).members === 'object';
}

function check(value: unknown, shape: Shape, path: string): void {
  if (shape === 'optionalName' && value === undefined) return;
  if (shape === 'loginRules') {
    try {
      compileLoginRules(value);
    } catch (error) {
      throw new IdentityDescriptorError((error as Error).message);
    }
    return;
  }
  if (shape === 'name' || shape === 'optionalName') {
    if (typeof value !== 'string') throw new IdentityDescriptorError(`${path} must be a string`);
    if (value === '') throw new IdentityDescriptorError(`${path} is empty`);
    if (value.includes('\0')) throw new IdentityDescriptorError(`${path} holds a NUL`);
    return;
  }
  if (shape === 'optionalFlag') {
    if (value !== undefined && typeof value !== 'boolean') throw new IdentityDescriptorError(`${path} must be true or false`);
    return;
  }
  if (isEachShape(shape)) {
    if (typeof value !== 'object' || value === null) throw new IdentityDescriptorError(`${path} must be an object or a list`);
    for (const [member, inner] of Object.entries(value)) check(inner, shape.each, `${path}.${member}`);
    return;
  }
  let members: { readonly [member: string]: Shape };
  if (isOptionalShape(shape)) {
    if (value === undefined || value === null) return;
    members = shape.members;
  } else {
    members = shape as { readonly [member: string]: Shape };
  }
  if (typeof value !== 'object' || value === null || Array.isArray(value)) throw new IdentityDescriptorError(`${path} must be an object`);
  const object = value as Record<string, unknown>;
  for (const member of Object.keys(object)) {
    if (!Object.hasOwn(members, member)) throw new IdentityDescriptorError(`unknown member ${path}.${member}`);
  }
  for (const [member, inner] of Object.entries(members)) check(object[member], inner, `${path}.${member}`);
}

/**
 * Reads an identity descriptor, from its JSON text or its value. It refuses
 * any version but 1, unknown members, an empty name, a role table without
 * its grant table or the other way round, and a name holding a NUL, which
 * no quoting can carry. A descriptor without apiKey is one written before
 * D114, one without oauth one written before #695, and one without
 * channelIdentity one written before #815; each is read as it was.
 */
export function parseIdentityDescriptor(input: string | unknown): IdentityDescriptor {
  let value: unknown = input;
  if (typeof input === 'string') {
    try {
      value = JSON.parse(input);
    } catch (error) {
      throw new IdentityDescriptorError(`not JSON: ${(error as Error).message}`);
    }
  }
  if (typeof value !== 'object' || value === null || Array.isArray(value)) throw new IdentityDescriptorError('must be a JSON object');
  const d = value as Record<string, unknown>;
  for (const member of Object.keys(d)) {
    if (member !== 'version' && !Object.hasOwn(SHAPE, member)) throw new IdentityDescriptorError(`unknown member ${member}`);
  }
  if (d.version !== DESCRIPTOR_VERSION) throw new IdentityDescriptorError(`version ${JSON.stringify(d.version)}, want ${DESCRIPTOR_VERSION}`);
  const hasRole = d.role !== undefined && d.role !== null;
  const hasGrant = d.roleGrant !== undefined && d.roleGrant !== null;
  if (hasRole !== hasGrant) throw new IdentityDescriptorError('role and roleGrant are present together or not at all');
  const hasRoleProposal = d.roleProposal !== undefined && d.roleProposal !== null;
  if (hasRoleProposal && !hasRole) throw new IdentityDescriptorError('roleProposal requires role and roleGrant');
  const hasApiKey = d.apiKey !== undefined && d.apiKey !== null;
  const hasOAuth = d.oauth !== undefined && d.oauth !== null;
  const hasChannelIdentity = d.channelIdentity !== undefined && d.channelIdentity !== null;
  const hasTenancy = d.tenancy !== undefined && d.tenancy !== null;
  const hasExternalIdentity = d.externalIdentity !== undefined && d.externalIdentity !== null;
  const hasDirectory = d.directory !== undefined && d.directory !== null;
  const hasInvitation = d.invitation !== undefined && d.invitation !== null;
  for (const member of [
    'user',
    'session',
    'credential',
    ...(hasApiKey ? ['apiKey'] : []),
    ...(hasOAuth ? ['oauth'] : []),
    ...(hasRole ? ['role', 'roleGrant'] : []),
    ...(hasRoleProposal ? ['roleProposal'] : []),
    ...(hasChannelIdentity ? ['channelIdentity'] : []),
    ...(hasTenancy ? ['tenancy'] : []),
    ...(hasExternalIdentity ? ['externalIdentity'] : []),
    ...(hasDirectory ? ['directory'] : []),
    ...(hasInvitation ? ['invitation'] : []),
  ]) {
    check(d[member], SHAPE[member]!, member);
  }
  const externalColumns = hasExternalIdentity ? (d.externalIdentity as { columns: { deactivatedAt?: unknown; removedAt?: unknown } }).columns : {};
  if ((externalColumns.deactivatedAt === undefined) !== (externalColumns.removedAt === undefined)) {
    throw new IdentityDescriptorError('externalIdentity.columns names one of deactivatedAt and removedAt, which the directory sync writes together');
  }
  const { apiKey, oauth, role, roleGrant, roleProposal, channelIdentity, tenancy, externalIdentity, directory, invitation, ...rest } = d;
  return {
    ...rest,
    ...(hasApiKey ? { apiKey } : {}),
    ...(hasOAuth ? { oauth } : {}),
    ...(hasRole ? { role, roleGrant } : {}),
    ...(hasRoleProposal ? { roleProposal } : {}),
    ...(hasChannelIdentity ? { channelIdentity } : {}),
    ...(hasTenancy ? { tenancy } : {}),
    ...(hasExternalIdentity ? { externalIdentity } : {}),
    ...(hasDirectory ? { directory } : {}),
    ...(hasInvitation ? { invitation } : {}),
  } as unknown as IdentityDescriptor;
}
