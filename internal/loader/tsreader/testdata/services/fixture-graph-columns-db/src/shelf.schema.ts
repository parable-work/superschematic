import { Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, Relation, column, graphMember, index, key, versionGraph, versioned } from "@superschematic/db";

// A shelf: the root its sections are versioned under. @column names its
// key's column and its label's (#661).
@versionGraph
export abstract class Shelf {
  @key
  @column("shelf_uuid")
  id: AutoGenerate<Identity.UUID>;

  @column("shelf_label")
  label: string;
}

// A section of a shelf, nested under another section and ordered by a
// string key, whose released rows are kept. @column names each of its
// columns but its audit fields', which every version-graph storage adapter
// stamps by its default name: its key's, its relation to the root's, its
// parent key's, its order's and its heading's. Its descriptor, its history,
// its index and its released table, which holds the root's and the
// content's columns, take those names.
@versioned({ retentionDays: 30 })
@index<Section>(["parentKey", "rank"])
@graphMember({ graph: Shelf, parent: { key: "parentKey", of: Section }, order: "rank", released: true })
export abstract class Section {
  @key
  @column("section_uuid")
  id: AutoGenerate<Identity.UUID>;

  @column("owning_shelf")
  shelf: Relation<Shelf>;

  @column("parent_section")
  parentKey: Nullable<Identity.UUID>;

  @column("sort_key")
  rank: string;

  @column("heading_text")
  heading: string;

  updatedAt: Temporal.DateTime;
  updatedBy: Identity.UUID;
}
