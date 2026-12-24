import { Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { HttpMethod, auth, behaviorWorker, moderationOperations, rest, source, tableOperation } from "@superschematic/api";
import { Post, Topic } from "@schemas/fixture-moderation-db";

// A post as its readers see it.
@source(Post)
export abstract class PostView {
  id: Identity.UUID;
  body: Nullable<string>;
  createdBy: Identity.UUID;
  moderationRemovedAt: Nullable<Temporal.DateTime>;
  moderationTombstoneReason: Nullable<string>;
}

// What a caller sets to post.
@source(Post)
export abstract class CreatePostInput {
  body: string;
}

// A topic as its readers see it.
@source(Topic)
export abstract class TopicView {
  slug: string;
  about: Nullable<string>;
  moderationRemovedAt: Nullable<Temporal.DateTime>;
}

// What a caller sets to open a topic.
@source(Topic)
export abstract class CreateTopicInput {
  slug: string;
  about: string;
}

export class ForumOperations {
  // Posts, as the caller.
  @auth
  @rest(HttpMethod.POST, "posts")
  @tableOperation()
  createPost(_input: CreatePostInput): PostView {
    throw new Error("schema declaration only");
  }

  // Reads a post.
  @auth
  @rest(HttpMethod.GET, "posts/{id}")
  @tableOperation()
  getPost(_id: Identity.UUID): PostView {
    throw new Error("schema declaration only");
  }

  // Opens a topic, as the caller.
  @auth
  @rest(HttpMethod.POST, "topics")
  @tableOperation()
  createTopic(_input: CreateTopicInput): TopicView {
    throw new Error("schema declaration only");
  }

  // Reads a topic.
  @auth
  @rest(HttpMethod.GET, "topics/{slug}")
  @tableOperation()
  getTopic(_slug: string): TopicView {
    throw new Error("schema declaration only");
  }
}

@moderationOperations(Post)
export abstract class PostModeration {}

@moderationOperations(Topic)
export abstract class TopicModeration {}

// Drain what Moderation emits of each table, which an environment that runs
// the database needs a worker for.
@behaviorWorker(Post)
export abstract class PostEvents {}

@behaviorWorker(Topic)
export abstract class TopicEvents {}
