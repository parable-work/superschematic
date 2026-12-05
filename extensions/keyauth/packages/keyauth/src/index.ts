/**
 * Marks an abstract DB table class as the PublicKeyBinding store for the
 * keyauth AuthProvider extension (#929).
 *
 * When the class declares no fields, the schema loader auto-fills:
 * - id (Identity.UUID, primary key)
 * - pubkey (string, unique lowercase hex)
 * - algorithm (string, default "ed25519")
 * - principal_id (string)
 * - principal_kind (string, default "user")
 * - pinned_owner_pubkey (string, optional; immutably pinned first agent owner)
 * - revoked_at (Temporal.DateTime, optional)
 * - created_at (Temporal.DateTime, default now())
 */
export function publicKeyBindings(): ClassDecorator {
  return () => {};
}
