import { Contact, Identity } from "superscalar";
import { Authenticated, HttpMethod, SortBy, mcp, paginated, requirePermission, rest, source, tableOperation } from "@superschematic/api";
import { User } from "@people/people-db";

@source(User)
export abstract class PersonView {
  id: Identity.UUID;
  email: Contact.Email;
  name: Identity.Name;
}

@mcp({ reads: "auto", writes: "ask" })
export class People extends Authenticated {
  // The people who have signed in, by name.
  @rest(HttpMethod.GET, "people")
  @requirePermission(["people.read"])
  @paginated({ defaultLimit: 25, maxLimit: 100, defaultSort: "name" })
  @tableOperation()
  listPeople(sort: SortBy<PersonView, ["name", "email"]>): PersonView[] {
    throw new Error("schema declaration only");
  }
}
