import { Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { HttpMethod, auth, behaviorOperations, rest, source, tableOperation } from "@superschematic/api";
import { Note } from "@schemas/fixture-collaborative-db";

// A note as its table holds it.
@source(Note)
export abstract class NoteView {
  id: Identity.UUID;
  title: string;
  content: Nullable<string>;
}

// What a caller sets to make a note.
@source(Note)
export abstract class CreateNoteInput {
  title: string;
  content: Nullable<string>;
}

// A note's Collaborative operations, run through the behaviors' core
// (#697): apply-update, the draft and its stream, send-presence and the
// rest, for any signed-in caller.
@behaviorOperations(Note)
@auth
export abstract class NoteActions {}

export class Notes {
  // A new note, written through the repositories (D106).
  @auth
  @rest(HttpMethod.POST, "notes")
  @tableOperation()
  createNote(input: CreateNoteInput): NoteView {
    throw new Error("schema declaration only");
  }
}
