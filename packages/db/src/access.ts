/*
Per-record access (D156): who may see a row of a table, the grants that let a
caller who is no user reach rows, and the log of sensitive reads.
*/

import type { SchemaClass } from "./decorators";
import type { RelationKeyOf } from "./wrappers";

/**
 * Who may see a row: every principal the route admits, the owner alone, the owner and the principals it names, or what
 * its parent sees; and on a table with public, anyone at all, signed in or not (#1360).
 */
export type AudienceValue = "everyone" | "private" | "named" | "inherit" | "public";

/** What an agent run may do with a row: what its role allows, read it only, or nothing. */
export type AgentAccessValue = "followRole" | "readOnly" | "none";

/** What a caller may do with a row, from the least: see it, add beside it (a comment, a proposed change), or change it. Each includes the ones before it. */
export type AudienceLevelValue = "read" | "comment" | "edit";

/** The options of @audience. */
export interface AudienceOptions<T> {
  /**
   * The field that holds the row's owner, the one principal a private row is
   * visible to: a field that holds a UUID, or a to-one relation, by its
   * name or by the field that holds its key (ownerId). Unset, the owner is
   * createdBy, which the table then declares.
   */
  readonly owner?: (keyof T & string) | RelationKeyOf<T>;
  /**
   * A to-one relation to a table that is @audience too: a row whose audience
   * is inherit sees what its parent sees, and keeps doing so when the
   * parent's audience changes.
   */
  readonly inheritFrom?: keyof T & string;
  /** The audience of a row whose create names none: inherit with inheritFrom, everyone without, unless set. */
  readonly default?: AudienceValue;
  /** What an agent run may do with a row whose create names nothing: followRole unless set. */
  readonly agents?: AgentAccessValue;
  /**
   * A @queue class, beside inheritFrom, declared with no fields, which the
   * build fills (childTable, parentKey): when a parent's audience changes,
   * its rows of this table are resolved again by the queue's worker after
   * the parent's write commits, a batch at a time, instead of in the
   * writer's transaction. For a parent with very many children; until the
   * worker has run, a read of such a row keeps to the audience it had
   * (#734). On Postgres, SQLite and D1.
   */
  readonly queue?: SchemaClass;
  /**
   * What a caller may do with a row, from the least, starting with read:
   * ["read", "comment", "edit"] or ["read", "edit"] (#1324). A row then
   * names its commenters (audienceComment) and editors (audienceEdit) beside
   * its readers (audienceNamed), and audienceEveryone is the level everyone
   * holds on a row whose audience is everyone, read unless a write sets
   * another. An update or a delete needs the last level, and a behavior's
   * operation the level its declaration gives: comment for a comment and a
   * proposal. A caller who may only read is refused with a 403 that names
   * the level. Unset, whoever sees a row may write it as their permissions
   * allow. A table and the one it inherits from list the same levels.
   */
  readonly levels?: readonly AudienceLevelValue[];
  /**
   * The permission that lets a caller who may edit a row, and does not own
   * it, change whom it is shared with: its audience, audienceEveryone, the
   * lists, and its owner. Unset, the owner alone does. With levels.
   */
  readonly sharePermission?: string;
  /**
   * The levels of the table's behavior operations that differ from the ones
   * their declarations give, by Behavior.operation: { "Comments.pin": "edit" }.
   * With levels.
   */
  readonly operationLevels?: Readonly<Record<string, AudienceLevelValue>>;
  /**
   * Lets a row's audience be public: anyone may read it, signed in or not
   * (#1360). everyone then means every signed-in caller who is no guest, and
   * holds no request without a caller, no guest and no share link alone.
   * With levels, and the same on the table a row inherits from. Turning it
   * on hides the rows whose audience is everyone from requests with no
   * caller.
   */
  readonly public?: true;
  /**
   * The @shareLinks class whose links open the table's rows (#1360), at a
   * level each. A row whose audience is inherit then adds the principals its
   * own lists name to the ones its parent's audience holds, so a page inside
   * a shared one can be shared further. With levels, and the same on the
   * table a row inherits from. everyone then means every signed-in caller
   * who is no guest, as with public: a guest or a link opens the rows whose
   * lists name them. Turning it on hides the rows whose audience is everyone
   * from requests with no caller, and opens each row that inherits to the
   * principals its lists already name.
   */
  readonly links?: SchemaClass;
}

/**
 * Gives a DB table an audience on each row (D156): who may see it and what
 * an agent run may do with it.
 *
 * ```ts
 * @audience<Folder>({ owner: "ownerId" })
 * export abstract class Folder { ... }
 *
 * @audience<Document>({ owner: "ownerId", inheritFrom: "folder", agents: "readOnly" })
 * export abstract class Document { ... }
 * ```
 *
 * The build adds the columns audience, audienceNamed and agentAccess, which
 * a row's writes set, and effectiveAudience and effectiveAgents, which a
 * trigger keeps: the audience resolved through the parent, recomputed for
 * every child when a parent changes. Every read of the table in an
 * operation, through its repository, a projection of it or a generated
 * table operation, keeps to the rows the caller is in the audience of. A
 * job, a worker and the database's own role read every row.
 *
 * With levels (#1324) the build also adds audienceEveryone, and
 * audienceComment and audienceEdit with the resolved effectiveComment and
 * effectiveEdit, one pair per level after read:
 *
 * ```ts
 * @audience<Document>({ levels: ["read", "comment", "edit"], sharePermission: "documents.share" })
 * export abstract class Document { ... }
 * ```
 *
 * A create that names a parent to inherit from, and an update that moves a
 * row under one, needs the caller to be able to write the parent.
 */
export function audience<T>(_options?: AudienceOptions<T>): ClassDecorator {
  return () => {};
}

/**
 * Marks the class that is the table of grants (D156). The build fills its
 * fields: the holder (a party's or an agent run's id) and its kind, the role
 * it acts with, the target row, when it starts, and when it ends (a date, or
 * the target reaching a state), when it was revoked, the SHA-256 of the
 * token its holder presents, and who made it. A role's reaches, a list of
 * "Type:path" on the UserRole table, say which rows beside the target a
 * grant of the role reaches. A revoked or ended grant is refused at the next
 * call.
 *
 * ```ts
 * @accessGrants()
 * export abstract class Grant {}
 * ```
 */
export function accessGrants(): ClassDecorator {
  return () => {};
}

/** The options of @accessLog (D156, #925). */
export interface AccessLogOptions {
  /**
   * When true, upgrades the access log to a tamper-evident hash chain with
   * seq, prev_hash, entry_hash, created_at, SQL immutability triggers, and
   * repository append/verifyChain/exportChain methods (#925).
   */
  readonly chained?: boolean;
  /**
   * Field that partitions independent hash chains (for example, "tenantId").
   * On tenant-scoped schemas this defaults to "tenantId"; on non-tenant
   * schemas omitting it uses a single global chain.
   */
  readonly scopeField?: string;
  /**
   * Name of a Secret<string> field in @envVars holding an Ed25519 signing key
   * used to sign chain export head checkpoints.
   */
  readonly signingKeyEnv?: string;
  /**
   * Minimum retention period in days enforced against premature deletion.
   */
  readonly retentionDays?: number;
}

/**
 * Marks the class that is the access log (D156, #925). The build fills its
 * fields: when, what (a reveal, an agent run's read, an API key's call, a
 * grant's call), who and for whom, the credential, the operation, and the row
 * and field read. Pass `{ chained: true }` to make it a tamper-evident hash
 * chain.
 *
 * ```ts
 * @accessLog({ chained: true, scopeField: "tenantId", retentionDays: 2555 })
 * export abstract class AccessEntry {}
 * ```
 */
export function accessLog(_options?: AccessLogOptions): ClassDecorator {
  return () => {};
}

/** The options of @auditChain (#925). */
export interface AuditChainOptions<T> {
  /**
   * Field of T that partitions independent hash chains (for example,
   * "workspaceId" or "tenantId"). On @tenantScoped tables this defaults to
   * "tenantId"; omitting it on non-tenant tables creates a single global chain.
   */
  readonly scopeField?: (keyof T & string) | RelationKeyOf<T>;
  /**
   * Name of a Secret<string> field in @envVars holding an Ed25519 signing key
   * used to sign export head checkpoints.
   */
  readonly signingKeyEnv?: string;
  /**
   * Minimum retention period in days enforced against premature deletion.
   */
  readonly retentionDays?: number;
}

/**
 * Marks a DB table as a tamper-evident, append-only hash-chained audit log
 * (#925). The build adds seq, prevHash, entryHash, and createdAt columns, a
 * unique (scopeField, seq) index, database immutability triggers, and
 * repository append, verifyChain, and exportChain methods.
 *
 * ```ts
 * @auditChain<GovernanceAudit>({
 *   scopeField: "workspaceId",
 *   signingKeyEnv: "AUDIT_SIGNING_KEY",
 * })
 * export abstract class GovernanceAudit { ... }
 * ```
 */
export function auditChain<T = Record<string, unknown>>(_options?: AuditChainOptions<T>): ClassDecorator {
  return () => {};
}

/**
 * Marks the table whose rows are teams (#735): principals an @audience row's
 * audienceNamed may name by their ids, as it names users, so a row named for
 * a team is visible to each of its members. The membership is the class
 * marked @teamMembers.
 *
 * ```ts
 * @team()
 * export abstract class Team { ... }
 * ```
 */
export function team(): ClassDecorator {
  return () => {};
}

/**
 * Marks the class that is the membership of the @team table's teams (#735).
 * The build fills its fields: the team, the member (a user's id, or another
 * team's, which nests that team in this one) and when the member joined.
 * Teams nest: a caller's ids are its own and those of every team it belongs
 * to, directly or through another team, which the authenticator reads on
 * every call, so a member removed from a team sees its rows no more at the
 * next call. A cycle in the membership ends the read.
 *
 * ```ts
 * @teamMembers()
 * export abstract class TeamMember {}
 * ```
 */
export function teamMembers(): ClassDecorator {
  return () => {};
}

/** The options of @calendarSource (D152). */
export interface CalendarSourceOptions<T> {
  /** The source's name, which a calendar read's sources and a feed's scope name; the table's name, with its first letter lowered, unless set (and the field's, or occurrences, after a dot when the table has more than one source). */
  readonly name?: string;
  /** The date or date-time field each row is dated by. Exactly one of field and occurrences. */
  readonly field?: keyof T & string;
  /** The date or date-time field a row's span ends at; a point in time when absent. */
  readonly end?: keyof T & string;
  /** Dates each occurrence of the table's Recurrence by its due time, in place of a field. */
  readonly occurrences?: true;
  /** The field an entry is titled by. */
  readonly title: keyof T & string;
  /** What an entry of the source is, for a reader: deadline, meeting, renewal. */
  readonly kind: string;
  /** The key a reader colours its entries by. */
  readonly color?: string;
  /** The field that holds a row's owner, which a read's scope "mine" keeps to the caller. */
  readonly owner?: keyof T & string;
  /** The permission a caller needs to read any entry of the source, beside its table's audience and grants (#601). A server's calendar options may name another for the source, which wins. */
  readonly permission?: string;
}

/**
 * Puts a table's rows on the calendar (D152): each row dated by a field, or
 * each occurrence of its Recurrence by its due, titled by a field, with a
 * kind and a colour key. A table repeats it for each source.
 *
 * ```ts
 * @calendarSource<Contract>({ field: "endsOn", title: "title", kind: "renewal" })
 * export abstract class Contract { ... }
 *
 * @calendarSource<Filing>({ occurrences: true, title: "title", kind: "deadline", color: "filing" })
 * export abstract class Filing implements Recurrence<Filing, { ... }> { ... }
 * ```
 *
 * The calendar read (readCalendar, its route and its MCP tool) and the
 * iCalendar feed merge every source, each row read through its table's
 * repository as the caller, so a row's audience and the caller's grants
 * hold, and a feed shows only what its token's principal reads.
 */
export function calendarSource<T>(_options: CalendarSourceOptions<T>): ClassDecorator {
  return () => {};
}

/** IFC egress enforcement mode on an agent definition (#924). */
export type IfcMode = "enforce" | "ask-declassify" | "audit-only";

/** The options of @classificationPolicy (#924). */
export interface ClassificationPolicyOptions {
  /** Policy identifier referenced by @classification and maxClearance maps (e.g. "personnel"). */
  readonly name: string;
  /** Strictly ordered confidentiality levels from least sensitive (index 0) to most sensitive. */
  readonly levels: readonly [string, ...string[]];
}

/**
 * Declares an ordered confidentiality policy alongside @audience (#924).
 *
 * ```ts
 * @classificationPolicy({
 *   name: "personnel",
 *   levels: ["none", "internal", "confidential"],
 * })
 * export abstract class PersonnelPolicy {}
 * ```
 */
export function classificationPolicy(_options: ClassificationPolicyOptions): ClassDecorator {
  return () => {};
}

/** The options of @classification (#924). */
export interface ClassificationOptions<T> {
  /** The @classificationPolicy class (or its policy name) governing this table. */
  readonly policy: SchemaClass | string;
  /** Row field holding the per-row classification level; mutually exclusive with level. */
  readonly field?: keyof T & string;
  /** Static classification level applied to every row of the table; mutually exclusive with field. */
  readonly level?: string;
  /** When true, the classification field may only move up unless the caller holds overridePermission. */
  readonly monotonic?: boolean;
  /** Permission required to lower a monotonic classification field. */
  readonly overridePermission?: string;
}

/**
 * Attaches an ordered @classificationPolicy level to a DB table for agent
 * information-flow control (#924).
 *
 * ```ts
 * @audience<CandidateNote>({ owner: "ownerId" })
 * @classification<CandidateNote>({
 *   policy: PersonnelPolicy,
 *   field: "sensitivity",
 *   monotonic: true,
 * })
 * export abstract class CandidateNote { ... }
 * ```
 */
export function classification<T>(_options: ClassificationOptions<T>): ClassDecorator {
  return () => {};
}
