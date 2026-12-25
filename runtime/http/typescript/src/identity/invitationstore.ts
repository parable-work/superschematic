import { quoteIdentifier as quote } from '../sql-text.js';
import type { ShareTargetDefinition } from '../share.js';
import { currentTenant, restoreWorkerTenantContext, withSystemBypass, withTenant } from '../tenancy.js';
import { isHyphenatedUUID } from '../uuid.js';
import type { IdentityDescriptor } from './descriptor.js';
import { KeyCodec, exec, loginAddress, rows, textOf, timeParam, type SqlParam, type SqlRunner, type SqlStatement, type SqlWork } from './sqlstore.js';

/*
The invitations of an address (#1360), as a sign-in claims them. An
invitation names an address and a row, and is of no use to anybody until
the person who holds the address signs in: then their id goes into the
list of the row's audience that the invitation names, and a tenant that did
not know them gets them as a guest.

The store does it without the ORM, by the identity descriptor's
invitation, so a sign-in needs no more than the identity tables' binding.
The database resolves the row's audience by its triggers, whoever writes
its lists.
*/

/** The most invitations one sign-in claims, oldest first. The next one claims the rest. */
export const CLAIM_LIMIT = 200;

/** An open invitation as the claim finds it: which it is, of which row, and in which tenant. Its text is not read. */
export interface OpenInvitation {
  /** The invitation's key as the database holds it. */
  readonly id: string;
  /** Its tenant, absent for a table of no tenant. */
  readonly tenant?: string;
}

/** What the identity service claims invitations with (IdentityStore.invitations). */
export interface InvitationStore {
  /**
   * The address of the user's login when they have confirmed it, and
   * undefined otherwise: a live email channel identity of theirs with the
   * trust verified holds the login they have now (#815). entered, which an
   * API with emailConfirmation 'trusted' writes, confirms nothing.
   */
  confirmedAddress(userId: string): Promise<string | undefined>;
  /**
   * The open invitations of address, oldest first, at most CLAIM_LIMIT: of
   * the active tenant alone when inTenant is set, and of every tenant
   * otherwise, read under the tenant bypass.
   */
  open(address: string, at: Date, inTenant?: boolean): Promise<OpenInvitation[]>;
  /**
   * Claims one for the user, in one transaction of the invitation's own
   * tenant, and whether it did. One that is no longer open, whose address
   * is not address, whose row is gone or private, or whose tenant ended the
   * user's membership is left as it is, and stays open.
   */
  claim(invitation: OpenInvitation, userId: string, address: string, at: Date): Promise<boolean>;
}

/** An address as an invitation's row holds it: trimmed and in lower case, as the operation that invites writes it. */
export function invitationAddress(address: string): string | undefined {
  return loginAddress(address);
}

type InvitationTable = NonNullable<IdentityDescriptor['invitation']>;

/** The invitation as the claim reads it again. */
interface Found {
  readonly target: ShareTargetDefinition;
  readonly targetType: string;
  readonly targetId: string;
  readonly level: string;
  readonly list: string;
}

export class SqlInvitationStore implements InvitationStore {
  private readonly table: string;
  private readonly c: Record<keyof InvitationTable['columns'], string>;

  constructor(
    private readonly runner: SqlRunner,
    private readonly d: IdentityDescriptor & { readonly invitation: InvitationTable },
    private readonly userKey: KeyCodec
  ) {
    this.table = quote(d.invitation.table);
    this.c = Object.fromEntries(Object.entries(d.invitation.columns).map(([name, column]) => [name, quote(column)])) as typeof this.c;
  }

  async confirmedAddress(userId: string): Promise<string | undefined> {
    const { user, channelIdentity: identity } = this.d;
    const key = this.userKey.toDB(userId);
    if (key === undefined || identity === undefined) return undefined;
    const tenant = currentTenant();
    // A tenant's identities confirm in that tenant alone (#923).
    if (identity.columns.tenant && tenant === undefined) return undefined;
    const found = await this.runner.run(
      () =>
        rows(
          `SELECT i.${quote(identity.columns.address)} AS "address", u.${quote(user.columns.login)} AS "user_login" ` +
            `FROM ${quote(identity.table)} i JOIN ${quote(user.table)} u ON u.${quote(user.columns.key)} = i.${quote(identity.columns.principal)} ` +
            `WHERE i.${quote(identity.columns.principal)} = ? AND i.${quote(identity.columns.principalKind)} = 'user' AND i.${quote(identity.columns.kind)} = 'email' ` +
            `AND i.${quote(identity.columns.trust)} = 'verified' AND i.${quote(identity.columns.revokedAt)} IS NULL` +
            (identity.columns.tenant ? ` AND i.${quote(identity.columns.tenant)} = ?` : ''),
          identity.columns.tenant ? [key, tenant!.tenantId] : [key]
        ),
      false
    );
    for (const row of found) {
      const address = loginAddress(textOf(row.user_login));
      if (address !== undefined && address === loginAddress(textOf(row.address))) return address;
    }
    return undefined;
  }

  async open(address: string, at: Date, inTenant = false): Promise<OpenInvitation[]> {
    const { c } = this;
    const email = invitationAddress(address);
    const types = Object.keys(this.d.invitation.targets);
    const tenant = inTenant ? currentTenant() : undefined;
    if (email === undefined || types.length === 0 || (inTenant && tenant === undefined)) return [];
    const scoped = this.d.invitation.columns.tenant !== undefined;
    const read = () =>
      this.runner.run(
        () =>
          rows(
            `SELECT i.${c.id} AS "id"${scoped ? `, i.${c.tenant} AS "tenant"` : ''} FROM ${this.table} i WHERE i.${c.email} = ? AND ${this.isOpen('i')} ` +
              // A type that takes no more invitations would fill the limit for good.
              `AND i.${c.targetType} IN (${types.map(() => '?').join(', ')})${scoped && tenant ? ` AND i.${c.tenant} = ?` : ''} ` +
              `ORDER BY i.${c.createdAt}, i.${c.id} LIMIT ${CLAIM_LIMIT}`,
            [email, ...this.openParams(at), ...types, ...(scoped && tenant ? [tenant.tenantId] : [])]
          ),
        false
      );
    const found = await (inTenant ? read() : withSystemBypass(read));
    return found.map(row => ({ id: textOf(row.id), ...(scoped ? { tenant: textOf(row.tenant) } : {}) }));
  }

  claim(invitation: OpenInvitation, userId: string, address: string, at: Date): Promise<boolean> {
    const email = invitationAddress(address);
    const user = this.userKey.toDB(userId);
    // A list of an audience holds UUIDs, so it can name no other user.
    if (email === undefined || user === undefined || !isHyphenatedUUID(user)) return Promise.resolve(false);
    const scoped = this.d.invitation.columns.tenant !== undefined;
    if (scoped !== (invitation.tenant !== undefined)) return Promise.resolve(false);
    const run = () => this.claimed(invitation, user, email, at);
    return scoped ? withTenant(restoreWorkerTenantContext(invitation.tenant!), run) : run();
  }

  private async claimed(invitation: OpenInvitation, user: string, email: string, at: Date): Promise<boolean> {
    const store = this;
    const { batch } = this.runner;
    if (batch) {
      // D1 has no transaction to read in, so each statement of its batch
      // asks again what the reads before it found.
      const found = await this.runner.run(() => this.find(invitation, user, email, at), false);
      if (found === undefined) return false;
      const results = await batch.call(this.runner, this.statements(invitation, found, user, email, at));
      return results.at(-1)!.changes > 0;
    }
    return this.runner.run(function* () {
      const found = yield* store.find(invitation, user, email, at);
      if (found === undefined) return false;
      let changed = 0;
      for (const statement of store.statements(invitation, found, user, email, at)) changed = yield* exec(statement.sql, statement.params);
      return changed > 0;
    }, true);
  }

  /**
   * Reads and locks the invitation's row and then the invitation; undefined
   * when there is nothing to claim. The row comes first, as for everybody who
   * writes a row's invitations: whoever opens a private row holds it while
   * they revoke them, and would wait for a claim that waits for the row.
   */
  private *find(invitation: OpenInvitation, user: string, email: string, at: Date): SqlWork<Found | undefined> {
    const { c, d } = this;
    const lock = this.runner.dialect === 'postgres' ? ' FOR UPDATE' : '';
    if (!(yield* this.mayClaim(user))) return undefined;
    const read = (locked: string) =>
      rows(
        `SELECT i.${c.targetType} AS "target_type", i.${c.targetId} AS "target_id", i.${c.level} AS "level" FROM ${this.table} i WHERE ${this.isThis('i', invitation)}${locked}`,
        this.thisParams(invitation, email, at)
      );
    const [before] = yield* read('');
    if (!before) return undefined;
    const targetType = textOf(before.target_type);
    const target = Object.hasOwn(d.invitation.targets, targetType) ? d.invitation.targets[targetType] : undefined;
    // A tenant's row under an invitation of none could be any tenant's.
    if (target === undefined || (target.tenant !== undefined && invitation.tenant === undefined)) return undefined;
    const targetId = textOf(before.target_id);
    if (target.uuid && !isHyphenatedUUID(targetId)) return undefined;
    const params = this.targetParams(target, targetId, invitation);
    // By its key, whatever its audience is: a private row may be opened by whoever holds it.
    if (lock !== '') yield* rows(`SELECT 1 AS "one" FROM ${quote(target.table)} t WHERE ${this.isRow('t', target)}${lock}`, params);
    // Read again, now that nobody else writes it.
    const [row] = yield* read(lock);
    if (!row || textOf(row.target_type) !== targetType || textOf(row.target_id) !== targetId) return undefined;
    const level = textOf(row.level);
    const list = target.levels.find(each => each.level === level)?.column;
    if (list === undefined) return undefined;
    const alive = yield* rows(`SELECT 1 AS "one" FROM ${quote(target.table)} t WHERE ${this.isTarget('t', target)}`, params);
    return alive.length === 0 ? undefined : { target, targetType, targetId, level, list };
  }

  /** Whether the user may sign in: neither disabled, nor waiting for approval, nor out of the issuer's directory. */
  private *mayClaim(user: string): SqlWork<boolean> {
    const { user: u, credential: k, externalIdentity: x } = this.d;
    const found = yield* rows(
      `SELECT 1 AS "one" FROM ${quote(u.table)} u WHERE u.${quote(u.columns.key)} = ? ` +
        `AND NOT EXISTS (SELECT 1 FROM ${quote(k.table)} k WHERE k.${quote(k.columns.user)} = u.${quote(u.columns.key)} ` +
        `AND (k.${quote(k.columns.disabledAt)} IS NOT NULL OR k.${quote(k.columns.pendingAt)} IS NOT NULL))` +
        (x?.columns.removedAt
          ? ` AND NOT EXISTS (SELECT 1 FROM ${quote(x.table)} x WHERE x.${quote(x.columns.user)} = u.${quote(u.columns.key)} AND x.${quote(x.columns.removedAt)} IS NOT NULL)`
          : ''),
      [user]
    );
    return found.length > 0;
  }

  /**
   * The claim's writes, in order, the invitation's last: each holds only
   * while the invitation is open, its row is there and, after the first,
   * the user is an active member, so a batch that lost a race writes
   * nothing it should not.
   */
  private statements(invitation: OpenInvitation, found: Found, user: string, email: string, at: Date): SqlStatement[] {
    const { c, d } = this;
    const { target, targetId, list } = found;
    const postgres = this.runner.dialect === 'postgres';
    const out: SqlStatement[] = [];
    const open = `EXISTS (SELECT 1 FROM ${this.table} i WHERE ${this.isThis('i', invitation)})`;
    const openParams = this.thisParams(invitation, email, at);
    const alive = `EXISTS (SELECT 1 FROM ${quote(target.table)} t WHERE ${this.isTarget('t', target)})`;
    const aliveParams = this.targetParams(target, targetId, invitation);
    let member = '';
    let memberParams: SqlParam[] = [];
    const members = d.tenancy?.members;
    if (d.tenancy && members && invitation.tenant !== undefined) {
      const m = members.columns;
      const table = quote(members.table);
      const same = `m.${quote(m.tenant)} = ? AND m.${quote(m.user)} = ?`;
      if (m.guest) {
        // The keys come from their own rows, which types them alike on both
        // dialects. A membership that ended is there still, and stays ended.
        const [tenantKey, userKey] = [`tn.${quote(d.tenancy.tenantKey)}`, `u.${quote(d.user.columns.key)}`];
        out.push({
          kind: 'exec',
          sql:
            `INSERT INTO ${table} (${quote(m.tenant)}, ${quote(m.user)}, ${quote(m.createdAt)}, ${quote(m.guest)}) ` +
            `SELECT ${tenantKey}, ${userKey}, ${postgres ? 'CAST(? AS TIMESTAMPTZ), TRUE' : '?, 1'} FROM ${quote(d.tenancy.tenantTable)} tn CROSS JOIN ${quote(d.user.table)} u ` +
            `WHERE ${tenantKey} = ? AND ${userKey} = ? AND ${open} AND ${alive} AND NOT EXISTS (SELECT 1 FROM ${table} m WHERE ${same}) ON CONFLICT DO NOTHING`,
          params: [timeParam(at), invitation.tenant, user, ...openParams, ...aliveParams, invitation.tenant, user],
        });
      }
      member = ` AND EXISTS (SELECT 1 FROM ${table} m WHERE ${same} AND m.${quote(m.revokedAt)} IS NULL)`;
      memberParams = [invitation.tenant, user];
    }
    const column = quote(list);
    // Whoever the list names already stays there once, and their row as it is.
    const named = postgres
      ? `COALESCE(CAST(? AS UUID) = ANY(${column}), FALSE)`
      : `EXISTS (SELECT 1 FROM json_each(COALESCE(${column}, '[]')) WHERE value = ?)`;
    const added = postgres ? `array_append(COALESCE(${column}, '{}'), CAST(? AS UUID))` : `json_insert(COALESCE(${column}, '[]'), '$[#]', ?)`;
    const sets = [`${column} = ${added}`];
    if (target.version) sets.push(`${quote(target.version)} = ${quote(target.version)} + 1`);
    if (target.updatedAt) sets.push(`${quote(target.updatedAt)} = ${postgres ? 'statement_timestamp()' : "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')"}`);
    out.push({
      kind: 'exec',
      sql: `UPDATE ${quote(target.table)} SET ${sets.join(', ')} WHERE ${this.isTarget('', target)} AND NOT ${named} AND ${open}${member}`,
      params: [user, ...aliveParams, user, ...openParams, ...memberParams],
    });
    const self = this.isThis('', invitation);
    out.push({
      kind: 'exec',
      sql: `UPDATE ${this.table} SET ${c.acceptedAt} = ?, ${c.acceptedBy} = ? WHERE ${self} AND ${alive}${member}`,
      params: [timeParam(at), user, ...openParams, ...aliveParams, ...memberParams],
    });
    return out;
  }

  private isOpen(alias: string): string {
    const { c } = this;
    const at = alias === '' ? '' : `${alias}.`;
    const ends = `${at}${c.endsAt}`;
    // SQLite keeps a time as text, to the millisecond or the microsecond.
    const later = this.runner.dialect === 'postgres' ? `${ends} > ?` : `julianday(${ends}) > julianday(?)`;
    return `${at}${c.acceptedAt} IS NULL AND ${at}${c.revokedAt} IS NULL AND (${ends} IS NULL OR ${later})`;
  }

  private openParams(at: Date): SqlParam[] {
    return [timeParam(at)];
  }

  /** The invitation itself, while it is open and still of the address; thisParams binds it. */
  private isThis(alias: string, invitation: OpenInvitation): string {
    const { c } = this;
    const at = alias === '' ? '' : `${alias}.`;
    return `${at}${c.id} = ? AND ${at}${c.email} = ? AND ${this.isOpen(alias)}${invitation.tenant === undefined ? '' : ` AND ${at}${c.tenant} = ?`}`;
  }

  private thisParams(invitation: OpenInvitation, email: string, at: Date): SqlParam[] {
    return [invitation.id, email, ...this.openParams(at), ...(invitation.tenant === undefined ? [] : [invitation.tenant])];
  }

  /**
   * The invitation's row, unless it is in the trash or private; targetParams
   * binds it. A private row is closed: its lists may still name whom it was
   * taken from, and a claim, which is no act of the row's, opens it to nobody.
   */
  private isTarget(alias: string, target: ShareTargetDefinition): string {
    const at = alias === '' ? '' : `${alias}.`;
    return `${this.isRow(alias, target)}${target.deletedAt ? ` AND ${at}${quote(target.deletedAt)} IS NULL` : ''} AND ${at}${quote(target.audience)} <> 'private'`;
  }

  /** The invitation's row, whatever became of it; targetParams binds it. */
  private isRow(alias: string, target: ShareTargetDefinition): string {
    const at = alias === '' ? '' : `${alias}.`;
    return `${at}${quote(target.key)} = ?${target.tenant ? ` AND ${at}${quote(target.tenant)} = ?` : ''}`;
  }

  private targetParams(target: ShareTargetDefinition, targetId: string, invitation: OpenInvitation): SqlParam[] {
    return [targetId, ...(target.tenant ? [invitation.tenant!] : [])];
  }
}
