/*
Compile-time checks for share links, guests, invitations and mentions (#1360,
#1348). Typechecked by `bun run typecheck`; exports nothing.
*/

import type { User } from "./user";
import type { AudienceOptions } from "./access";
import type { MentionsOptions } from "./share";
import { audience } from "./access";
import { queue } from "./decorators";
import { invitations, mentions, shareLinks } from "./share";
import { tenantMembers } from "./tenancy";

@shareLinks()
export abstract class ShareLink {}

@invitations()
export abstract class Invitation {}

@tenantMembers({ guests: true })
export abstract class Member {}

@queue()
export abstract class PageMentions {}

export abstract class Person implements User<{ login: "email"; guest: "guest" }> {
  id: string;
  email: string;
  guest: boolean;
}

@audience<Page>({ default: "public", levels: ["read", "comment", "edit"], public: true, links: ShareLink })
@mentions<Page>({ people: Person, queue: PageMentions })
export abstract class Page {
  id: string;
  createdBy: string;
}

// @ts-expect-error public is true or left out
const closed: AudienceOptions<Page> = { public: false };
void closed;

// @ts-expect-error links names a class
const named: AudienceOptions<Page> = { links: "ShareLink" };
void named;

// @ts-expect-error a mention needs its queue
const unqueued: MentionsOptions = { people: Person };
void unqueued;
