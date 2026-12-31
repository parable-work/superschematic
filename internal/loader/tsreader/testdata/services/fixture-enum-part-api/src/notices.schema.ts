import { Nullable, Validate } from "@superschematic/schema";
import { HttpMethod, QueryParam, rest } from "@superschematic/api";

// How someone hears of a notice.
export enum Channel {
  Email = "email",
  Push = "push",
  Letter = "letter"
}

// A notice as the API shows it. A second word comes as a push alone.
export abstract class NoticeView {
  channel: Channel;
  again: Nullable<Validate<Channel, { in: [Channel.Push] }>>;
}

// A notice to send. No letter goes out.
export abstract class NoticeInput {
  channel: Validate<Channel, { in: [Channel.Email, Channel.Push] }>;
  again?: Validate<Channel, { in: [Channel.Push] }>;
}

export class Notices {
  // Sends a notice.
  @rest(HttpMethod.POST, "notices")
  addNotice(input: NoticeInput): NoticeView {
    throw new Error("schema declaration only");
  }

  // Sends a notice by its channel alone.
  @rest(HttpMethod.POST, "notices/tell")
  tell(
    channel: Validate<Channel, { in: [Channel.Email, Channel.Push] }>,
    again: Nullable<Validate<Channel, { in: [Channel.Push] }>>
  ): NoticeView {
    throw new Error("schema declaration only");
  }

  // The last notice of a channel.
  @rest(HttpMethod.GET, "notices/by/{channel}")
  byChannel(
    channel: Validate<Channel, { in: [Channel.Email, Channel.Push] }>,
    must: QueryParam<Validate<Channel, { in: [Channel.Push, Channel.Email] }>>,
    again: QueryParam<Nullable<Validate<Channel, { in: [Channel.Push] }>>>
  ): NoticeView {
    throw new Error("schema declaration only");
  }

  // The last notice, by values that a GET operation reads from its query string.
  @rest(HttpMethod.GET, "notices/last")
  last(
    channel: Validate<Channel, { in: [Channel.Email, Channel.Push] }>,
    again: Nullable<Validate<Channel, { in: [Channel.Push] }>>
  ): NoticeView {
    throw new Error("schema declaration only");
  }
}
