// What a database's definition says of its share links, its invitations and
// the people its documents mention (#1360, #1348): which tables hold them,
// which column plays which part, and which tables' rows they open. orm.ts
// writes it as the definition's share. Every name is a table's or a
// column's, not quoted.

import { uuidValue } from './uuid.js';

/**
 * The reserved principal id that stands, in a resolved audience of a table
 * whose rows may be public or be opened by a link, for every signed-in caller
 * who is no guest. Such a caller has it among its ids where it reads a table
 * whose definition says members, and nowhere else.
 */
export const MEMBERS_PRINCIPAL = '00000000-0000-8000-8000-000000000e01';

const MEMBERS_VALUE = uuidValue(MEMBERS_PRINCIPAL)!;

/** Whether id is MEMBERS_PRINCIPAL, in either form of a UUID. */
export function isMembersPrincipal(id: unknown): boolean {
  return typeof id === 'string' && uuidValue(id) === MEMBERS_VALUE;
}

/** The error of a principal that claims MEMBERS_PRINCIPAL as an id of its own. */
export class ReservedPrincipalError extends Error {
  constructor() {
    super(`the id ${MEMBERS_PRINCIPAL} stands for the members, and is no principal's`);
    this.name = 'ReservedPrincipalError';
  }
}

/**
 * Throws ReservedPrincipalError for a principal whose subject, team, link or
 * whom it acts for is MEMBERS_PRINCIPAL: an authenticator that passes on a
 * claimed id could otherwise make anyone a member (#1360).
 */
export function refuseMembersPrincipal(principal: {
  readonly subject: string;
  readonly teams?: readonly string[];
  readonly links?: readonly string[];
  readonly actingFor?: { readonly subject: string };
}): void {
  if (
    isMembersPrincipal(principal.subject) ||
    isMembersPrincipal(principal.actingFor?.subject) ||
    principal.teams?.some(isMembersPrincipal) ||
    principal.links?.some(isMembersPrincipal)
  ) {
    throw new ReservedPrincipalError();
  }
}

/** The request header a share link's token travels in. */
export const SHARE_LINK_HEADER = 'Share-Link';

/** What a share link's token begins with. */
export const SHARE_LINK_TOKEN_PREFIX = 'link_';

/** The code of the 403 every link that opens nothing is answered with. */
export const LINK_ENDED = 'link_ended';

/** The code of the 401 a link of the level edit is answered with where nobody is signed in. */
export const SIGN_IN_REQUIRED = 'sign_in_required';

/** A database's share descriptor. */
export interface ShareDefinition {
  readonly version: number;
  /** The @shareLinks table; absent without one. */
  readonly links?: ShareLinksDefinition;
  /** The @invitations table; absent without one. */
  readonly invitations?: InvitationsDefinition;
  /** The tables whose rows a link or an invitation opens, by type. */
  readonly targets?: Readonly<Record<string, ShareTargetDefinition>>;
  /** The @mentions tables, by type. */
  readonly mentions?: Readonly<Record<string, MentionsDefinition>>;
}

/** The @shareLinks table. A link whose target's type is not in targets opens nothing. */
export interface ShareLinksDefinition {
  readonly type: string;
  readonly table: string;
  readonly columns: {
    readonly id: string;
    readonly targetType: string;
    readonly targetId: string;
    readonly level: string;
    readonly endsAt: string;
    readonly revokedAt: string;
    readonly tokenHash: string;
    readonly createdBy: string;
    readonly createdAt: string;
    /** Absent for a table of no tenant. */
    readonly tenant?: string;
  };
  readonly targets: readonly string[];
}

/** The @invitations table, and the types an address may be invited to a row of. */
export interface InvitationsDefinition {
  readonly type: string;
  readonly table: string;
  readonly columns: {
    readonly id: string;
    readonly email: string;
    readonly targetType: string;
    readonly targetId: string;
    readonly level: string;
    readonly invitedBy: string;
    readonly createdAt: string;
    readonly endsAt: string;
    readonly acceptedAt: string;
    readonly acceptedBy: string;
    readonly revokedAt: string;
    readonly tenant?: string;
  };
  readonly targets: readonly string[];
}

/** A table whose rows a link or an invitation opens. */
export interface ShareTargetDefinition {
  readonly table: string;
  readonly key: string;
  readonly uuid?: boolean;
  /** The columns the table has of those it may have none of. */
  readonly tenant?: string;
  readonly version?: string;
  readonly deletedAt?: string;
  readonly updatedAt?: string;
  /** The columns of the row's own audience, of the level everyone has, and of its owner. */
  readonly audience: string;
  readonly everyone: string;
  readonly owner: string;
  /** Whether MEMBERS_PRINCIPAL in a resolved column is everyone, as on a table with public or links. */
  readonly members?: boolean;
  /** What the table's @audience takes: public rows, share links, and the audience of the row above. */
  readonly public?: boolean;
  readonly links?: boolean;
  readonly inherits?: boolean;
  /** The @audience's sharePermission. */
  readonly permission?: string;
  /** The table's levels, in order. */
  readonly levels: readonly ShareLevelDefinition[];
}

/** One level of a target: the field a write names its own list by, that field's column, and the column of whom it resolves to. */
export interface ShareLevelDefinition {
  readonly level: string;
  readonly field: string;
  readonly column: string;
  readonly resolved: string;
}

/**
 * The sub-table of the people the documents of a table's rows mention: those
 * they mention now have no removedAt. queue is the class whose messages name
 * whom a write added.
 */
export interface MentionsDefinition {
  readonly table: string;
  readonly columns: {
    readonly row: string;
    readonly person: string;
    readonly mentionedAt: string;
    readonly removedAt: string;
    readonly tenant?: string;
  };
  readonly people: string;
  readonly queue: string;
}

/**
 * Where a database holds who may sign in, who is a member of a tenant and
 * who is a guest (#1360), a part of the identity descriptor: orm.ts writes it
 * as the definition's people, for the reads that ask about another person
 * than the caller (./people). Every name is a table's or a column's, not
 * quoted.
 */
export interface PeopleDefinition {
  /** The User table, its key, and the column that marks a guest where the User trait names one. */
  readonly table: string;
  readonly key: string;
  readonly guest?: string;
  readonly credential?: {
    readonly table: string;
    readonly user: string;
    readonly disabledAt: string;
    readonly pendingAt?: string;
  };
  /** The @tenantMembers table, and the column that marks a guest of a tenant. */
  readonly members?: {
    readonly table: string;
    readonly tenant: string;
    readonly user: string;
    readonly revokedAt?: string;
    readonly guest?: string;
  };
}

/** Whether people marks guests, among its users or a tenant's members. */
export function marksGuests(people: PeopleDefinition | undefined): boolean {
  return people?.guest !== undefined || people?.members?.guest !== undefined;
}
