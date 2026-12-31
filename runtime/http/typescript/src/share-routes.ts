import type { AccessCaller } from './caller.js';
import { behaviorCaller, coreOperation } from './behavior-routes.js';
import { databaseError } from './database-error.js';
import type { RequestContext } from './operation.js';
import { calledOrm, holdRow, ormDefinition, requireSharing, vouchedOrm, type OrmDefinition, type PlainRepository } from './orm.js';
import { HttpProblem, conflict, forbidden, notFound, unauthorized } from './problem.js';
import { rowAccess } from './rowfeature-routes.js';
import { SHARE_LINK_HEADER, SHARE_LINK_TOKEN_PREFIX, SIGN_IN_REQUIRED, type ShareTargetDefinition } from './share.js';
import { linkEnded, linkPrincipal, openShareLink, repositoryOfType, shareLinkTokenHash, type ShareLinkRow } from './share-links.js';
import { memberRefusal } from './table-routes.js';
import { idKey, uuidValue } from './uuid.js';

/*
The handlers of a generated router's share link and invitation operations
(#1360): the routes the loader adds for an API's @shareLinkOperations and
@invitationOperations sets, which open a row to whoever holds a link or
confirms an address, with no implementation method. The route runs every
step an implemented route runs; the handler then asks, in this order,

  - for a signed-in caller, whom a share link alone is not (401);
  - that the caller sees the row, or it is the 404 of one that is not there;
  - that the caller may change whom the row is shared with (requireSharing),
    the check an update of its audience makes, or it is 403: a list of a
    row's links and addresses is no reader's business;
  - that the request asks something the table has: a level of its own, and an
    end that is not past (400, naming the member);
  - and that the link or the invitation the path names is one of this row's
    (404).

opened alone asks none of it: it tells whoever sends a link what that link
opens (#1401).

A link's id goes into the list of its level by an update of the row the
caller itself makes, through the repositories, so every guard, stamp and
audit entry of an update holds for it. The tables of links and invitations
are read and written past the caller's own reach once the row's check has
passed (vouchedOrm), and stamped with the caller.

The statements are ordered for a database that commits each as it runs, on
D1: a list names a link before the link is there, which opens nothing, and
a revoked link is ended before its id leaves the list.
*/

/** The operations a @shareLinkOperations set serves (ir.ShareLinkOperationNames). */
export type ShareLinkOperationName = 'create' | 'list' | 'revoke' | 'accept' | 'opened';

/** The operations an @invitationOperations set serves (ir.InvitationOperationNames). */
export type InvitationOperationName = 'invite' | 'list' | 'revoke';

/** A share link operation as the generated router carries it: the table, its key's path parameter, the table's levels and the operation. */
export interface ShareLinkOperation {
  readonly type: string;
  readonly key: string;
  readonly levels: readonly string[];
  readonly operation: ShareLinkOperationName;
}

/** An invitation operation as the generated router carries it. */
export interface InvitationOperation {
  readonly type: string;
  readonly key: string;
  readonly levels: readonly string[];
  readonly operation: InvitationOperationName;
}

/** A route's request as a share handler reads it. */
export interface ShareRequest {
  readonly path: Readonly<Record<string, unknown>>;
  /** The body, as the operation's input type's parser read it. */
  readonly input?: unknown;
}

type Values = Record<string, unknown>;

interface ShareOrm {
  as(principal: unknown): ShareOrm;
  withBehaviorCaller(caller: unknown): ShareOrm;
  transaction<T>(fn: (tx: ShareOrm) => Promise<T>): Promise<T>;
  readonly actingUser: string | undefined;
}

/** How many rows of a row's links or invitations one read of a list asks for. */
const LIST_BATCH = 500;

/** The Page of a target and the names its members go by: the repositories name a field where the descriptor names a column. */
interface Target {
  readonly type: string;
  readonly def: ShareTargetDefinition;
  /** The caller's repository, held to what it may do. */
  readonly rows: PlainRepository;
  /** The same rows past the caller's reach, for a read of the list a write changes. */
  readonly all: PlainRepository;
  /** The member of the row's audience and of its owner. */
  readonly audience: string;
  readonly owner: string;
}

/** The member of repository that column is. */
function memberOf(repository: PlainRepository, column: string): string {
  const found = repository.def.columns.find(each => each.column.replaceAll('"', '') === column);
  if (!found) throw new Error(`share operation: ${repository.def.name} has no column ${column}; rebuild the database's types`);
  return found.name;
}

function definitionOf(orm: object): OrmDefinition {
  const definition = ormDefinition(orm);
  if (!definition) throw new TypeError('share operation: not an ORM the runtime opened');
  return definition;
}

function repositoryOf(orm: object, type: string): PlainRepository {
  const repository = repositoryOfType(orm, type);
  if (!repository) throw new Error(`share operation: the repositories hold no ${type}`);
  return repository;
}

function targetOf(tx: ShareOrm, all: ShareOrm, type: string): Target {
  const def = definitionOf(tx).share?.targets?.[type];
  if (!def) throw new Error(`share operation: the database's share descriptor names no ${type}; rebuild the database's types`);
  const rows = repositoryOf(tx, type);
  return { type, def, rows, all: repositoryOf(all, type), audience: memberOf(rows, def.audience), owner: memberOf(rows, def.owner) };
}

/** The signed-in caller of a request, whom a share link alone, a service and nobody are not. */
function signedIn(ctx: RequestContext): NonNullable<RequestContext['principal']> {
  const principal = ctx.principal;
  if (!principal || principal.subject === '' || principal.kind === 'link') throw unauthorized();
  return principal;
}

/** The members of the route's body, an object the input type's parser read. */
function bodyOf(request: ShareRequest): Values {
  const input = request.input;
  return input !== null && typeof input === 'object' && !Array.isArray(input) ? (input as Values) : {};
}

/** The row's key as the path holds it. */
function keyOf(operation: { readonly key: string }, request: ShareRequest): string {
  const key = request.path[operation.key];
  return typeof key === 'bigint' ? key.toString() : String(key ?? '');
}

/** The level a body asks for, one the table lists. */
function levelOf(operation: { readonly type: string; readonly levels: readonly string[] }, body: Values): string {
  const level = body.level;
  if (typeof level === 'string' && operation.levels.includes(level)) return level;
  throw memberRefusal('level', 'level', `${operation.type} has the levels ${operation.levels.join(', ')}`, undefined);
}

/** The end a body gives, or null for none; one that is past is refused. */
function endOf(body: Values, now: Date): Date | null {
  if (body.endsAt === undefined || body.endsAt === null) return null;
  const end = new Date(body.endsAt as string | Date);
  if (Number.isNaN(end.getTime())) throw memberRefusal('endsAt', 'format', 'is no time', undefined);
  if (end.getTime() <= now.getTime()) throw memberRefusal('endsAt', 'future', 'must be in the future', undefined);
  return end;
}

/** What an answer shows of a row: the members named, those that hold nothing left out. */
function viewOf(row: Values, members: readonly string[]): Values {
  return Object.fromEntries(members.flatMap(member => (row[member] === null || row[member] === undefined ? [] : [[member, row[member]]])));
}

/** A link as an answer shows it: never its token's hash. */
const LINK_VIEW = ['id', 'targetType', 'targetId', 'level', 'endsAt', 'revokedAt', 'createdBy', 'createdAt'] as const;
const INVITATION_VIEW = ['id', 'email', 'targetType', 'targetId', 'level', 'invitedBy', 'createdAt', 'endsAt', 'acceptedAt', 'acceptedBy', 'revokedAt'] as const;

/** A new token: its prefix and 32 random bytes of base64url. */
function newToken(): string {
  const random = new Uint8Array(32);
  crypto.getRandomValues(random);
  let text = '';
  for (const byte of random) text += String.fromCharCode(byte);
  return SHARE_LINK_TOKEN_PREFIX + btoa(text).replaceAll('+', '-').replaceAll('/', '_').replaceAll('=', '');
}

/**
 * Runs work in one transaction of the repositories as the route's caller,
 * and gives it the transaction, and the same one past the caller's reach.
 * The repositories' own errors are answered as a table operation's are.
 */
async function inShareTransaction<T>(orm: object, type: string, ctx: RequestContext, work: (tx: ShareOrm, all: ShareOrm) => Promise<T>): Promise<T> {
  const principal = signedIn(ctx);
  try {
    return await coreOperation(() =>
      (calledOrm(orm, principal) as ShareOrm)
        .withBehaviorCaller(behaviorCaller(ctx))
        .transaction(tx => work(tx, vouchedOrm(tx, principal as AccessCaller & { readonly subject: string })))
    );
  } catch (error) {
    throw problemOf(type, error);
  }
}

/** The problem an error of the repositories is; any other error is the server's own. */
function problemOf(type: string, error: unknown): unknown {
  if (error instanceof HttpProblem || !(error instanceof Error)) return error;
  switch (error.name) {
    case 'NotFoundError':
      return notFound(`${type} not found`, { cause: error });
    case 'AccessRefusedError':
      return forbidden(error.message, { cause: error });
    case 'NoUserError':
      return unauthorized(undefined, { cause: error });
    case 'NoTenantError':
      return forbidden('Tenant context is required', { cause: error });
    case 'VersionConflictError':
      return conflict(error.message, { cause: error });
    case 'ListLimitError':
      return new HttpProblem(422, error.message, { cause: error });
  }
  return error;
}

/**
 * Holds the caller to what sharing the row asks (requireSharing), and
 * answers the row, read past its reach. An operation that writes holds the
 * row from here on, before any link or invitation of it: a claim and another
 * operation take them in the same order. A list and a revoke take a row in
 * the trash too: what they show opens nothing while it is there, and would
 * open the row again once it is restored.
 */
async function sharedRow(target: Target, key: string, operation: 'create' | 'invite' | 'list' | 'revoke'): Promise<Values> {
  const includeDeleted = operation === 'list' || operation === 'revoke';
  await requireSharing(target.rows, key, includeDeleted);
  if (operation !== 'list') await holdRow(target.all, key);
  const row = await target.all.findOne({ [target.all.def.key]: { eq: key } }, { includeDeleted });
  if (!row) throw notFound(`${target.type} not found`);
  return row as Values;
}

/** Whether row is in the trash, whose own lists no update reaches. */
function inTrash(target: Target, row: Values): boolean {
  if (target.def.deletedAt === undefined) return false;
  const at = row[memberOf(target.all, target.def.deletedAt)];
  return at !== null && at !== undefined;
}

/**
 * The update that shares row with id in the list field, or with nobody yet:
 * undefined when it would change nothing. A private row is closed, and its
 * lists may still name whom it was taken from, so sharing it again names its
 * people anew: every level's list is emptied, and nobody comes back.
 */
function sharing(target: Target, row: Values, field?: string, id?: string): Values | undefined {
  if (row[target.audience] === 'private') {
    const lists = Object.fromEntries(target.def.levels.map(each => [each.field, each.field === field ? [id] : []]));
    return { ...lists, [target.audience]: 'named' };
  }
  return field === undefined ? undefined : { [field]: { add: [id] } };
}

/**
 * Revokes what was given to a row while it was closed or before: every link
 * of it, and every open invitation but the one to keep's address. Opening a
 * private row runs it in its transaction: an edit link from before is in no
 * list, and would work again once the owner shares the row with one other
 * person. It runs before the row's update, since D1 commits each as it runs:
 * a request that ends between the two leaves the row closed.
 */
async function revokeBefore(tx: ShareOrm, all: ShareOrm, type: string, key: string, keep?: string): Promise<void> {
  const share = definitionOf(tx).share;
  const given = { targetType: { eq: type }, targetId: { eq: key }, revokedAt: { isNull: true } };
  const revokedAt = new Date();
  if (share?.links) await repositoryOf(all, share.links.type).updateMany(given, { revokedAt });
  if (share?.invitations) {
    await repositoryOf(all, share.invitations.type).updateMany({ ...given, acceptedAt: { isNull: true }, ...(keep === undefined ? {} : { email: { ne: keep } }) }, { revokedAt });
  }
}

/** Every row of repository of the target's row, newest first. */
async function rowsOf(repository: PlainRepository, type: string, key: string): Promise<Values[]> {
  const out: Values[] = [];
  for (;;) {
    const { rows } = await repository.findMany(
      { targetType: { eq: type }, targetId: { eq: key } },
      { limit: LIST_BATCH, offset: out.length, count: false, orderBy: [{ field: 'createdAt', desc: true }, { field: 'id', desc: true }] }
    );
    out.push(...(rows as Values[]));
    if (rows.length < LIST_BATCH) return out;
  }
}

/** The row of repository that id names, one of the target's row's, or the 404. */
async function rowOf(repository: PlainRepository, type: string, key: string, id: unknown, what: string): Promise<Values> {
  const text = String(id ?? '');
  const row = uuidValue(text) === undefined ? null : ((await repository.findOne({ id: { eq: text } })) as Values | null);
  if (!row || row.targetType !== type || idKey(row.targetId) !== idKey(key)) throw notFound(`${what} not found`);
  return row;
}

/**
 * Runs a share link operation of the table's row the path names (#1360),
 * through the repositories in orm, as the route's caller, and answers it.
 * Only create's answer holds a token, once.
 */
export async function shareLinkOperation(orm: object, operation: ShareLinkOperation, ctx: RequestContext, request: ShareRequest): Promise<unknown> {
  if (operation.operation === 'accept') return acceptLink(orm, operation, ctx, request);
  if (operation.operation === 'opened') return openedLink(orm, operation, ctx);
  const key = keyOf(operation, request);
  return inShareTransaction(orm, operation.type, ctx, async (tx, all) => {
    const target = targetOf(tx, all, operation.type);
    const row = await sharedRow(target, key, operation.operation as 'create' | 'list' | 'revoke');
    const share = definitionOf(tx).share;
    if (!share?.links) throw new Error("share link operation: the database's share descriptor names no @shareLinks table; rebuild the database's types");
    const links = repositoryOf(all, share.links.type);
    switch (operation.operation) {
      case 'list':
        return (await rowsOf(links, operation.type, key)).map(link => viewOf(link, LINK_VIEW));
      case 'create': {
        const now = new Date();
        const body = bodyOf(request);
        const level = levelOf(operation, body);
        const endsAt = endOf(body, now);
        const id = crypto.randomUUID();
        // A link of the level edit is in no list: a person accepts it, and is.
        const change = level === 'edit' ? sharing(target, row) : sharing(target, row, listOf(target, level), id);
        if (row[target.audience] === 'private') await revokeBefore(tx, all, operation.type, key);
        if (change) await target.rows.updateOne(key, change);
        const token = newToken();
        const link = (await links.createOne({ id, targetType: operation.type, targetId: key, level, endsAt, tokenHash: shareLinkTokenHash(token) })) as Values;
        return { link: viewOf(link, LINK_VIEW), token };
      }
      case 'revoke': {
        const link = await rowOf(links, operation.type, key, request.path.link, 'Link');
        if (link.revokedAt !== null) return viewOf(link, LINK_VIEW);
        const revoked = (await links.updateOne(link.id, { revokedAt: new Date() })) as Values;
        const field = target.def.levels.find(each => each.level === link.level)?.field;
        // The id a row in the trash keeps in its list names a link that opens nothing.
        if (field !== undefined && link.level !== 'edit' && !inTrash(target, row)) await target.rows.updateOne(key, { [field]: { remove: [String(link.id)] } });
        return viewOf(revoked, LINK_VIEW);
      }
    }
    throw new Error(`share link operation: ${String(operation.operation)} is no operation of a table's links`);
  });
}

/** The member of the row's own list of level. */
function listOf(target: Target, level: string): string {
  const found = target.def.levels.find(each => each.level === level);
  if (!found) throw new Error(`share operation: ${target.type}'s descriptor has no level ${level}; rebuild the database's types`);
  return found.field;
}

/**
 * Accepts the link the body's token names, for the signed-in caller: a link
 * of the level edit adds them to the row's list of it, and the link is the
 * right to that one write, so the caller's own to share the row is not
 * asked. A caller of another kind than a user is 403 whatever the token.
 * Every token that opens no row of the table is 403 link_ended, one
 * whose row is gone among them, and one whose row is private for everybody
 * but its owner: accepting never changes whom a row is for. The owner,
 * accepting again, and accepting a link of another level, which the header
 * alone gives, change nothing.
 */
async function acceptLink(orm: object, operation: ShareLinkOperation, ctx: RequestContext, request: ShareRequest): Promise<unknown> {
  const principal = signedIn(ctx);
  // The lists name people. A run's id would be let in for the run alone, and
  // whom it acts for did not choose this.
  if ((principal.kind ?? 'user') !== 'user') throw forbidden('Only a person accepts a link');
  return inShareTransaction(orm, operation.type, ctx, async (tx, all) => {
    const token = bodyOf(request).token;
    const link: ShareLinkRow | undefined = typeof token === 'string' ? await openShareLink(tx, token.trim()) : undefined;
    if (link === undefined || link.targetType !== operation.type) throw linkEnded();
    const target = targetOf(tx, all, operation.type);
    await holdRow(target.all, link.targetId);
    const row = (await target.all.findOne({ [target.all.def.key]: { eq: link.targetId } })) as Values | null;
    if (!row) throw linkEnded();
    const owns = idKey(row[target.owner]) === idKey(principal.subject);
    if (row[target.audience] === 'private' && !owns) throw linkEnded();
    if (link.level === 'edit') {
      // The list holds ids that are UUIDs.
      if (uuidValue(principal.subject) === undefined) throw forbidden('This caller cannot accept a link');
      const field = listOf(target, 'edit');
      const held = Array.isArray(row[field]) ? (row[field] as unknown[]) : [];
      const has = owns || held.some(id => idKey(id) === idKey(principal.subject));
      if (!has) {
        const updated = (await target.all.updateOne(link.targetId, { [field]: { add: [principal.subject] } })) as Values;
        // Made private since it was read, or opened anew, which revoked the
        // link. D1 has no transaction to take the id back out.
        if (updated[target.audience] === 'private' || (await openShareLink(tx, (token as string).trim())) === undefined) {
          await target.all.updateOne(link.targetId, { [field]: { remove: [principal.subject] } });
          throw linkEnded();
        }
      }
    }
    return { targetType: link.targetType, targetId: link.targetId, level: link.level };
  });
}

/**
 * Answers which row the link in the request's header opens, and what the
 * link lets its bearer do with it now (#1401). The answer is about the link,
 * so it is one for everyone who sends it, whoever is signed in beside it:
 * what the caller may do is the row's access (#1400). A link of the level
 * read or comment is asked as itself what it may do with the row, so one
 * whose row is gone, private, or no longer names it is 403 link_ended, as
 * one that was revoked. A link of the level edit opens the row to whoever
 * accepts it, which a private or deleted row lets nobody do. A link of
 * another table's row is link_ended too, as it is to accept.
 */
async function openedLink(orm: object, operation: ShareLinkOperation, ctx: RequestContext): Promise<unknown> {
  const token = ctx.headers.get(SHARE_LINK_HEADER);
  if (token === null) throw notFound('This request carries no link');
  const link = await openShareLink(orm, token.trim());
  if (link === undefined || link.targetType !== operation.type) throw linkEnded();
  const { targetType, targetId } = link;
  if (link.level === 'edit') {
    if (!ctx.principal || ctx.principal.kind === 'link') throw unauthorized('Sign in to use this link', { code: SIGN_IN_REQUIRED });
    const all = (orm as { asSystem(): ShareOrm }).asSystem();
    const target = targetOf(all, all, operation.type);
    const row = (await target.all.findOne({ [target.all.def.key]: { eq: targetId } })) as Values | null;
    if (!row || row[target.audience] === 'private') throw linkEnded();
    return { targetType, targetId, level: link.level };
  }
  const alone = linkPrincipal(link);
  try {
    const { level } = await rowAccess(calledOrm(orm, alone), { subject: alone.subject, permissions: [] }, targetType, String(targetId));
    return { targetType, targetId, level };
  } catch (error) {
    if (error instanceof Error && error.name === 'NotFoundError') throw linkEnded();
    throw problemOf(operation.type, error);
  }
}

/** Whether error is a unique constraint's refusal. */
function takenAlready(error: unknown): boolean {
  return databaseError(error)?.code === '23505';
}

/**
 * Runs an invitation operation of the table's row the path names (#1360).
 * invite asks the database nothing of the address but whether this row has
 * an open invitation for it, so no answer says whether somebody signs in
 * with it.
 */
export async function invitationOperation(orm: object, operation: InvitationOperation, ctx: RequestContext, request: ShareRequest): Promise<unknown> {
  const key = keyOf(operation, request);
  return inShareTransaction(orm, operation.type, ctx, async (tx, all) => {
    const target = targetOf(tx, all, operation.type);
    const row = await sharedRow(target, key, operation.operation);
    const share = definitionOf(tx).share;
    if (!share?.invitations) throw new Error("invitation operation: the database's share descriptor names no @invitations table; rebuild the database's types");
    const invitations = repositoryOf(all, share.invitations.type);
    switch (operation.operation) {
      case 'list':
        return (await rowsOf(invitations, operation.type, key)).map(row => viewOf(row, INVITATION_VIEW));
      case 'invite': {
        const body = bodyOf(request);
        const email = typeof body.email === 'string' ? body.email.trim().toLowerCase() : '';
        if (email === '') throw memberRefusal('email', 'required', 'required field', undefined);
        const level = levelOf(operation, body);
        const endsAt = endOf(body, new Date());
        const invitedBy = tx.actingUser;
        if (invitedBy === undefined) throw unauthorized();
        const change = sharing(target, row);
        if (row[target.audience] === 'private') await revokeBefore(tx, all, operation.type, key, email);
        if (change) await target.rows.updateOne(key, change);
        const open = { targetType: { eq: operation.type }, targetId: { eq: key }, email: { eq: email }, acceptedAt: { isNull: true }, revokedAt: { isNull: true } };
        const again = async (): Promise<Values | undefined> => {
          const found = (await invitations.findOne(open)) as Values | null;
          return found ? ((await invitations.updateOne(found.id, { level, endsAt, invitedBy })) as Values) : undefined;
        };
        let invitation = await again();
        if (invitation === undefined) {
          try {
            // Nested, so that a race another invite of the address won leaves this transaction to go on.
            invitation = (await all.transaction(async nested =>
              repositoryOf(nested, invitations.def.name).createOne({ email, targetType: operation.type, targetId: key, level, endsAt, invitedBy })
            )) as Values;
          } catch (error) {
            if (!takenAlready(error)) throw error;
            invitation = await again();
            if (invitation === undefined) throw conflict('The invitation changed while it was made; try again', { cause: error });
          }
        }
        return viewOf(invitation, INVITATION_VIEW);
      }
      case 'revoke': {
        const invitation = await rowOf(invitations, operation.type, key, request.path.invitation, 'Invitation');
        if (invitation.acceptedAt !== null) throw conflict('The invitation was accepted: take the person out of the row instead');
        if (invitation.revokedAt !== null) return viewOf(invitation, INVITATION_VIEW);
        // Fenced on its being unclaimed: whoever claims it meanwhile is in the row's list.
        const revoked = await invitations.updateMany({ id: { eq: invitation.id }, acceptedAt: { isNull: true } }, { revokedAt: new Date() });
        if (Number(revoked) === 0) throw conflict('The invitation was accepted: take the person out of the row instead');
        return viewOf(await rowOf(invitations, operation.type, key, invitation.id, 'Invitation'), INVITATION_VIEW);
      }
    }
    throw new Error(`invitation operation: ${String(operation.operation)} is no operation of a table's invitations`);
  });
}
