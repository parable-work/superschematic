import { Generic, Identity, Temporal } from "superscalar";
import { Nullable, Secret, check, source, virtual } from "@superschematic/schema";
import { Authenticated, HttpMethod, rest } from "@superschematic/api";
import { Grant, GrantScope } from "@schemas/fixture-checks-db";

// A grant as the API shows it. It holds both people and no period, so it
// takes the check about them alone.
@source(Grant)
export abstract class GrantView {
  id: Identity.UUID;
  scope: GrantScope;
  requesterId: Identity.UUID;
  approverId: Nullable<Identity.UUID>;
}

// What a caller sends to ask for access: the table's checks about its
// period and about whose access it is, and one of its own.
@check<CreateGrantInput>({
  name: "reason_with_end",
  when: { endsAt: { isNull: true } },
  require: { reason: { isNull: false } },
  message: "Say why it has no end."
})
@source(Grant)
export abstract class CreateGrantInput {
  scope: GrantScope;
  memberId?: Identity.UUID;
  startsAt?: Temporal.DateTime;
  endsAt?: Temporal.DateTime;
  createdFor: Temporal.DateTime;
  // No column of the table holds it.
  @virtual
  reason?: string;
}

// What a caller sends to prove a grant: the table's check about its proof.
@source(Grant)
export abstract class ProveGrantInput {
  createdFor: Temporal.DateTime;
  token: Nullable<Secret<string>>;
  extra: Nullable<Generic.JSON>;
  tags: Nullable<string[]>;
}

export class Grants extends Authenticated {
  // One grant.
  @rest(HttpMethod.GET, "grants/{id}")
  getGrant(id: Identity.UUID): GrantView {
    throw new Error("schema declaration only");
  }

  // Asks for access.
  @rest(HttpMethod.POST, "grants")
  createGrant(input: CreateGrantInput): GrantView {
    throw new Error("schema declaration only");
  }
}
