import { Generic, Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { HttpMethod, auth, paginated, rest, source, tableOperation } from "@superschematic/api";
// The tables the Recipe version graph generates. No schema file of the
// database declares them: its build declares them in its package
// (src/tables.generated.ts), so a view names one as it names any table
// (#1031).
import { PartReleased, RecipeRef } from "@schemas/fixture-version-graph-db";

// A part of a recipe's released tree, as recipe_part_released holds it: the rows
// the graph's release writes for Part.
@source(PartReleased)
export abstract class ReleasedPartView {
  id: Identity.UUID;
  recipeId: Identity.UUID;
  entityKey: Identity.UUID;
  heading: string;
  rank: string;
  sequence: Generic.Int64;
}

// A line of a recipe's graph, as recipe_ref holds it.
@source(RecipeRef)
export abstract class RecipeRefView {
  id: Identity.UUID;
  rootId: Identity.UUID;
  parentRefId: Nullable<Identity.UUID>;
  headCommitId: Nullable<Identity.UUID>;
  name: string;
}

// The released parts, read from the generated table through the
// database's repositories: the build writes both handlers.
export class ReleasedParts {
  // The released parts of every recipe, a page at a time.
  @auth
  @rest(HttpMethod.GET, "released-parts")
  @paginated()
  @tableOperation()
  listReleasedParts(): ReleasedPartView[] {
    throw new Error("schema declaration only");
  }

  // One released part, by its row's id.
  @auth
  @rest(HttpMethod.GET, "released-parts/{id}")
  @tableOperation()
  getReleasedPart(id: Identity.UUID): ReleasedPartView {
    throw new Error("schema declaration only");
  }
}

// The lines of the graphs, read from the generated ref table.
export class RecipeRefs {
  // One ref, by its id.
  @auth
  @rest(HttpMethod.GET, "recipe-refs/{id}")
  @tableOperation()
  getRecipeRef(id: Identity.UUID): RecipeRefView {
    throw new Error("schema declaration only");
  }
}
