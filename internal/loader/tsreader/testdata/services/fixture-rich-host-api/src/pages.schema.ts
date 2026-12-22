import { Identity } from "superscalar";
import { Nullable, RichText } from "@superschematic/schema";
import { Authenticated, HttpMethod, auth, behaviorOperations, rest, source, tableOperation } from "@superschematic/api";
import { HostPage } from "@schemas/fixture-rich-host-db";

@source(HostPage)
export abstract class HostPageView {
  id: Identity.UUID;
  title: string;
  body?: RichText;
}

@source(HostPage)
export abstract class CreateHostPageInput {
  title: string;
  body?: RichText;
  audience: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
  audienceComment: Nullable<Identity.UUID[]>;
  audienceEdit: Nullable<Identity.UUID[]>;
}

@source(HostPage)
export abstract class UpdateHostPageInput {
  title?: string;
  body?: RichText;
}

export class HostPages extends Authenticated {
  @rest(HttpMethod.GET, "host-pages/{id}")
  @tableOperation()
  getHostPage(id: Identity.UUID): HostPageView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "host-pages")
  @tableOperation()
  createHostPage(input: CreateHostPageInput): HostPageView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "host-pages/{id}")
  @tableOperation()
  updateHostPage(id: Identity.UUID, input: UpdateHostPageInput): HostPageView {
    throw new Error("schema declaration only");
  }
}

// The page's draft and its stream, for any signed-in caller at the level
// each operation needs.
@behaviorOperations(HostPage)
@auth
export abstract class HostPageActions {}
