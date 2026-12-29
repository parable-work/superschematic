import { derivePrincipal, type Authenticator, type Principal } from './auth.js';
import type { RequestContext } from './operation.js';
import { ormDefinition, ormTenantScope, type PlainRepository } from './orm.js';
import { forbidden, unauthorized, type HttpProblem } from './problem.js';
import { sha256Hex } from './sha256.js';
import { LINK_ENDED, SHARE_LINK_HEADER, SHARE_LINK_TOKEN_PREFIX, SIGN_IN_REQUIRED, type ShareLinksDefinition } from './share.js';

/*
Share links (#1360): a row of a database's @shareLinks table opens one row
of another table, at a level, to whoever holds its token. The token travels
in the Share-Link header alone, the database keeps its SHA-256, and nothing
here writes it anywhere else.

shareLinkAuthenticator resolves the header on every request that carries it,
a public route's too, before the route's own caller is asked for: a link that
is unknown, revoked, past its end, of another tenant or of a table no link
opens any more is one answer, 403 link_ended. A caller with a credential
keeps who they are and gains the link's id among those an audience admits
them by (Principal.links). A request with no other credential is the link
itself, a principal of kind link: everyone who holds the link is that one
caller, with no permission, no role and no team, who reaches the operations
the build opened to links (OperationAuth.links) and, in the repositories, the
rows whose lists name the link. A link of the level edit opens nothing until
a signed-in person accepts it, so alone it is 401 sign_in_required.
*/

/** The shape of a token: its prefix and 32 bytes of base64url. */
const TOKEN = new RegExp(`^${SHARE_LINK_TOKEN_PREFIX}[A-Za-z0-9_-]{43}$`, 'u');

/** The levels a link opens a row at. */
const LEVELS = new Set(['read', 'comment', 'edit']);

/** The 403 of a link that opens nothing. It never says which: an unknown token is answered as a revoked one. */
export function linkEnded(): HttpProblem {
  return forbidden('This link has ended', { code: LINK_ENDED });
}

/** What the database keeps of a token: its SHA-256, in hexadecimal. */
export function shareLinkTokenHash(token: string): string {
  return sha256Hex(new TextEncoder().encode(token));
}

/** A row of a @shareLinks table, as the repositories read it. */
export interface ShareLinkRow {
  readonly id: string;
  readonly targetType: string;
  readonly targetId: string;
  readonly level: string;
  readonly endsAt: Date | null;
  readonly revokedAt: Date | null;
  readonly createdBy: string;
  readonly createdAt: Date;
}

type Repository = Pick<PlainRepository, 'def' | 'findOne'>;

/** The repository of orm whose table is the type name, or undefined. */
export function repositoryOfType<R = PlainRepository>(orm: object, name: string): R | undefined {
  return Object.values(orm).find(value => typeof value === 'object' && value !== null && (value as Repository).def?.name === name && typeof (value as Repository).findOne === 'function') as R | undefined;
}

/** The @shareLinks table of orm's database, or undefined. */
function linksOf(orm: object): ShareLinksDefinition | undefined {
  return ormDefinition(orm)?.share?.links;
}

/**
 * The open link a token names, in orm's tenant, bound or active, or
 * undefined for every token that opens nothing: a malformed one, which asks
 * the database nothing, an unknown one, one of another tenant, one that was
 * revoked or has ended, and one whose table takes no links any more.
 */
export async function openShareLink(orm: object, token: string, now = new Date()): Promise<ShareLinkRow | undefined> {
  const links = linksOf(orm);
  if (links === undefined) throw new TypeError('openShareLink: the ORM has no @shareLinks table');
  if (!TOKEN.test(token)) return undefined;
  // The system reads every tenant where none is active, and a link is only
  // ever one of its own tenant's.
  if (links.columns.tenant !== undefined && ormTenantScope(orm).tenant === undefined) return undefined;
  const system = (orm as { asSystem(): object }).asSystem();
  const repository = repositoryOfType<Repository>(system, links.type);
  if (repository === undefined) throw new Error(`openShareLink: the ORM holds no ${links.type}`);
  const link = (await repository.findOne({ tokenHash: { eq: shareLinkTokenHash(token) } })) as ShareLinkRow | null;
  if (link === null || link.revokedAt !== null || (link.endsAt !== null && new Date(link.endsAt).getTime() <= now.getTime())) return undefined;
  if (!links.targets.includes(link.targetType) || !LEVELS.has(link.level)) return undefined;
  return link;
}

/** The principal a link alone is (#1360): everyone who holds it is that one caller. */
export function linkPrincipal(link: Pick<ShareLinkRow, 'id'>): Principal {
  const id = String(link.id);
  return { subject: id, kind: 'link', permissions: [], links: [id] };
}

/** What shareLinkAuthenticator takes. */
export interface ShareLinkAuthenticatorOptions {
  /** The ORM of the database that holds the @shareLinks table. */
  readonly orm: object;
  /** Establishes the caller of every request, with a link or without. Absent, a request has no caller but its link. */
  readonly inner?: Authenticator;
  /** The time a link's end is held to; the clock's unless set. */
  readonly now?: () => Date;
}

/**
 * The router's Authenticator for share links (#1360): it resolves the
 * Share-Link header of each request that carries it, and every other request
 * is inner's. It goes around every other authenticator, since a link adds to
 * whoever the credential says is calling, and the router runs it on a public
 * route too when the header is there. A refused credential beside the link is
 * the credential's own 401: it never falls back to the link.
 */
export function shareLinkAuthenticator(options: ShareLinkAuthenticatorOptions): Authenticator {
  const { orm, inner } = options;
  if (linksOf(orm) === undefined) throw new TypeError('shareLinkAuthenticator: the ORM has no @shareLinks table');
  const authenticate = async (ctx: RequestContext): Promise<Principal | null> => {
    const token = ctx.headers.get(SHARE_LINK_HEADER);
    if (token === null) return inner ? inner(ctx) : null;
    const link = await openShareLink(orm, token.trim(), options.now?.() ?? new Date());
    if (link === undefined) throw linkEnded();
    const principal = inner ? await inner(ctx) : null;
    if (principal !== null) {
      // A link of the level edit gives a person nothing until they accept it.
      if (link.level === 'edit') return principal;
      return derivePrincipal(principal, { ...principal, links: [String(link.id)] });
    }
    if (link.level === 'edit') throw unauthorized('Sign in to use this link', { code: SIGN_IN_REQUIRED });
    return linkPrincipal(link);
  };
  return Object.assign(authenticate, { resolvesShareLinks: true, ...(inner?.readsAuthorization ? { readsAuthorization: true } : {}) });
}
