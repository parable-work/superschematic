import { Identity, Temporal } from "superscalar";
import { AutoGenerate, Moderation, key, moderation, queue } from "@superschematic/db";

// A post, keyed by a UUID: its routes carry the key in base62, and its
// column holds it hyphenated.
export abstract class Post
  implements
    Moderation<
      Post,
      {
        reasons: ["spam", "harassment"];
        moderatorPermission: "moderation.act";
        escalatePermission: "moderation.escalate";
        ownerPermission: "moderation.owner";
        tombstoneField: "body";
        authorField: "createdBy";
      }
    >
{
  @key
  id: AutoGenerate<Identity.UUID>;
  body: string;
  createdBy: Identity.UUID;
  createdAt: Temporal.DateTime;
}

// A topic, keyed by a text a caller chooses, which may be shaped as a
// base62 UUID is: "news" is no UUID.
export abstract class Topic
  implements
    Moderation<
      Topic,
      {
        reasons: ["spam"];
        moderatorPermission: "moderation.act";
        escalatePermission: "moderation.escalate";
        tombstoneField: "about";
        authorField: "createdBy";
      }
    >
{
  @key
  slug: string;
  about: string;
  createdBy: Identity.UUID;
  createdAt: Temporal.DateTime;
}

@moderation("reports")
export abstract class ModerationReport {}

@moderation("restrictions")
export abstract class ModerationRestriction {}

@moderation("audit")
export abstract class ModerationDecision {}

@moderation("escalations")
@queue()
export abstract class PlatformEscalation {}
