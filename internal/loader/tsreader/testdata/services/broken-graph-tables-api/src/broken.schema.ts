import { Identity } from "superscalar";
import { HttpMethod, auth, rest, source, tableOperation } from "@superschematic/api";
import { RecipeRef } from "@schemas/fixture-version-graph-db";

// A line of a recipe's graph, as recipe_ref holds it.
@source(RecipeRef)
export abstract class RecipeRefView {
  id: Identity.UUID;
  name: string;
}

export class RecipeRefs {
  // A ref's row is the graph's to write: its version fences every write
  // through it, so deleting one past the graph is refused (#1031).
  @auth
  @rest(HttpMethod.DELETE, "recipe-refs/{id}")
  @tableOperation()
  deleteRecipeRef(id: Identity.UUID): RecipeRefView {
    throw new Error("schema declaration only");
  }
}
