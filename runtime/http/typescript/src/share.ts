// What a database's definition says of its share links, its invitations and
// the people its documents mention (#1360, #1348): which tables hold them,
// which column plays which part, and which tables' rows they open. orm.ts
// writes it as the definition's share. Every name is a table's or a
// column's, not quoted.

/**
 * The reserved principal id that stands, in a resolved audience of a table
 * whose rows may be public or be opened by a link, for every signed-in caller
 * who is no guest. Such a caller has it among its ids where it reads a table
 * whose definition says members, and nowhere else.
 */
export const MEMBERS_PRINCIPAL = '00000000-0000-8000-8000-000000000e01';

/** The request header a share link's token travels in. */
export const SHARE_LINK_HEADER = 'Share-Link';

/** What a share link's token begins with. */
export const SHARE_LINK_TOKEN_PREFIX = 'link_';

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
