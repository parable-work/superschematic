/*
Share links, invitations and mentions (#1360, #1348): the tables that open a
row to someone who is not named on it yet, and the message that tells a person
a document names them.
*/

import type { SchemaClass } from "./decorators";

/**
 * Marks the class that is the table of share links (#1360). The build fills
 * its fields: the row a link opens and at which level, when it ends, when it
 * was revoked, the SHA-256 of its token, and who made it. A table's @audience
 * names it with links, and an API serves a table's links with
 * @shareLinkOperations. A schema has at most one.
 *
 * ```ts
 * @shareLinks()
 * export abstract class ShareLink {}
 *
 * @audience<Page>({ levels: ["read", "comment", "edit"], links: ShareLink })
 * export abstract class Page { ... }
 * ```
 *
 * A link's token travels in the Share-Link header, never in a URL. Alone it
 * reads and comments as far as its level goes, and changes no row.
 */
export function shareLinks(): ClassDecorator {
  return () => {};
}

/**
 * Marks the class that is the table of invitations (#1360): people a row is
 * shared with by an address, before they have an account. The build fills its
 * fields: the address, the row and the level, who invited them and when, and
 * when it ends, was claimed and was revoked. The user who confirms the
 * address joins the row's list. It needs the User trait, whose login is the
 * address, and in a schema with tenants @tenantMembers({ guests: true }),
 * since who claims one joins the tenant as a guest. A schema has at most one.
 *
 * ```ts
 * @invitations()
 * export abstract class Invitation {}
 * ```
 *
 * Sending the mail is the app's: @enqueueOnChange on the class hands each
 * invitation to a queue.
 */
export function invitations(): ClassDecorator {
  return () => {};
}

/** The options of @mentions. */
export interface MentionsOptions {
  /** The table whose rows a document mentions: the users. Its key is an Identity.UUID. */
  readonly people: SchemaClass;
  /**
   * A @queue class, declared with no fields, which the build fills (rowTable, rowKey, people, writer): one message for
   * each write that adds mentions. Its worker hands it to the notifier as the event page.mentioned.
   */
  readonly queue: SchemaClass;
}

/**
 * Tells each person a row's documents newly mention (#1348), on a table with
 * a RichText field and with createdBy and updatedBy.
 *
 * ```ts
 * @queue()
 * export abstract class PageMentions {}
 *
 * @mentions<Page>({ people: User, queue: PageMentions })
 * export abstract class Page { ... }
 * ```
 *
 * A trigger keeps whom the documents mention, so every way to write a row is
 * covered. Nobody is told twice of one mention, of their own, or of one that
 * was taken out and put back within 24 hours. Someone who may not read the
 * row is not told.
 */
export function mentions<T>(_options: MentionsOptions): ClassDecorator {
  return () => {};
}
