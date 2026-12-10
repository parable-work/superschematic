import { Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, Collaborative, key } from "@superschematic/db";

// A note its editors write together (#697): its title and content are one
// shared draft, which commits to the row whenever it validates, and whose
// stream carries each change and each editor's presence as signals.
export abstract class Note implements Collaborative<Note, { fields: ["title", "content"] }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  content: Nullable<string>;
}
