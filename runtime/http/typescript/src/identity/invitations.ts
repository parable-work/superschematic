import { internalErrorFields } from '../internal-error.js';
import { createLogger, type Logger } from '../logger.js';
import type { IdentityStore } from './store.js';

export interface ClaimInvitationsOptions {
  /** When the claim is, which an invitation must not have ended before; now when absent. */
  readonly now?: Date;
  /** Claims those of the active tenant alone, and of no tenant when none is active. */
  readonly activeTenantOnly?: boolean;
  /** Where one that could not be claimed is logged; stdout when absent. */
  readonly logger?: Logger;
}

/**
 * Claims the open invitations of address for the user (#1360): each row
 * they were invited to names them in its audience, and a tenant that does
 * not know them gets them as a guest. How many it claimed.
 *
 * The caller vouches for the address: whoever is passed here gets every
 * row anybody shared with it, in every tenant. Pass only an address the
 * person has proven to hold, such as one an identity provider says it
 * verified, and never one they typed. The identity service calls it at its
 * own sign-ins; a project whose authenticator is its own calls it at that
 * one's.
 *
 * One that cannot be claimed is logged and left open for the next sign-in,
 * and never fails this one. A user who is disabled or waits for approval
 * claims nothing.
 */
export async function claimInvitations(store: IdentityStore, userId: string, address: string, options: ClaimInvitationsOptions = {}): Promise<number> {
  const at = options.now ?? new Date();
  const invitations = store.invitations?.();
  if (!invitations) return 0;
  let claimed = 0;
  // Neither line names the address or the row: a log's reader may see neither.
  const failed = (error: unknown, fields: Record<string, unknown>) =>
    (options.logger ?? createLogger()).warn('an invitation could not be claimed', { ...fields, ...internalErrorFields(error) });
  try {
    for (const invitation of await invitations.open(address, at, options.activeTenantOnly)) {
      try {
        if (await invitations.claim(invitation, userId, address, at)) claimed++;
      } catch (error) {
        failed(error, { invitation: invitation.id });
      }
    }
  } catch (error) {
    failed(error, {});
  }
  return claimed;
}
