import { Generic, Identity } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import { Authenticated, HttpMethod, paginated, rest, source, tableOperation } from "@superschematic/api";
import { Shelf } from "@schemas/fixture-optimistic-db";

// A shelf as the API shows it, with the row's version (#1054): Shelf is
// @optimistic, so the database keeps _version and bumps it on every
// update, and a caller that read a shelf sends the version it read back
// with its write.
@source(Shelf)
export abstract class ShelfView {
  id: Identity.UUID;
  label: string;
  _version: Generic.Int64;
}

// What a caller sets to add a shelf.
@source(Shelf)
export abstract class CreateShelfInput {
  label: Validate<string, { minLength: 1; maxLength: 80 }>;
}

// What a caller may change of a shelf. A body sets no _version: the
// version a write expects travels in If-Match.
@source(Shelf)
export abstract class UpdateShelfInput {
  label: Nullable<Validate<string, { minLength: 1; maxLength: 80 }>>;
}

// A shelf's label as an operation written by hand answers it, with the
// row's version beside it: the implementation fills both from the row.
@source(Shelf)
export abstract class ShelfLabel {
  label: string;
  _version: Generic.Int64;
}

export class Shelves extends Authenticated {
  // The shelves, a page at a time, each with its version.
  @rest(HttpMethod.GET, "shelves")
  @paginated()
  @tableOperation()
  listShelves(): ShelfView[] {
    throw new Error("schema declaration only");
  }

  // One shelf.
  @rest(HttpMethod.GET, "shelves/{id}")
  @tableOperation()
  getShelf(id: Identity.UUID): ShelfView {
    throw new Error("schema declaration only");
  }

  // A new shelf, at its first version.
  @rest(HttpMethod.POST, "shelves")
  @tableOperation()
  createShelf(input: CreateShelfInput): ShelfView {
    throw new Error("schema declaration only");
  }

  // Changes the members the body sets. A request that sends If-Match is
  // fenced on the row's version: a stale one is a conflict.
  @rest(HttpMethod.PATCH, "shelves/{id}")
  @tableOperation()
  updateShelf(id: Identity.UUID, input: UpdateShelfInput): ShelfView {
    throw new Error("schema declaration only");
  }

  // Deletes the shelf, which is kept, and answers it as it was. Fenced on
  // If-Match as an update is.
  @rest(HttpMethod.DELETE, "shelves/{id}")
  @tableOperation()
  deleteShelf(id: Identity.UUID): ShelfView {
    throw new Error("schema declaration only");
  }

  // A shelf's label, by an operation the implementation writes.
  @rest(HttpMethod.GET, "shelves/{id}/label")
  shelfLabel(id: Identity.UUID): ShelfLabel {
    throw new Error("schema declaration only");
  }
}
