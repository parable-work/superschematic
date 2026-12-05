/*
Moderation tables (#931): private structural tables outside user-readable tables
that store open/resolved abuse reports, active principal restrictions (timeouts
and bans), immutable moderation audit decisions, and durable platform-safety
escalations.
*/

/** The structural parts of moderation, each an empty class the build fills. */
export type ModerationPart = "reports" | "restrictions" | "audit" | "escalations";

/**
 * Marks a class as one of the moderation system's structural tables (#931),
 * whose fields and indexes the build fills:
 * - `"reports"`: private abuse-report queue with a unique partial index
 *   preventing duplicate open reports per caller on the same target.
 * - `"restrictions"`: time-bounded write timeouts and full bans checked at the
 *   identity seam on every request.
 * - `"audit"`: immutable moderation decision and enforcement log.
 * - `"escalations"`: a `@queue()` table holding durable platform-safety
 *   escalations with frozen target snapshots.
 *
 * ```ts
 * @moderation("reports") export abstract class ModerationReport {}
 * @moderation("restrictions") export abstract class ModerationRestriction {}
 * @moderation("audit") export abstract class ModerationDecision {}
 * @queue() @moderation("escalations") export abstract class PlatformEscalation {}
 * ```
 */
export function moderation(_part: ModerationPart): ClassDecorator {
  return () => {};
}
