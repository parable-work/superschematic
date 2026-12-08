import { Identity } from "superscalar";
import { AutoGenerate, HasMany, Relation, graphMember, key, searchField, versionGraph, versioned } from "@superschematic/db";

// A document: the root of a version graph.
@versionGraph()
export abstract class Doc {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
}

// A shelf lists items, and Item declares no relation to it, so the list
// adds shelf_id to Item's table.
export abstract class Shelf {
  @key
  id: AutoGenerate<Identity.UUID>;
  items: HasMany<Item>;
}

// An item of a document. Its search field adds the generated column
// search_text to its table. A graph's descriptor declares neither column,
// so no row of Item could be saved (#1030).
@versioned
@graphMember({ graph: Doc })
export abstract class Item {
  @key
  id: AutoGenerate<Identity.UUID>;
  doc: Relation<Doc>;

  @searchField
  name: string;
}
