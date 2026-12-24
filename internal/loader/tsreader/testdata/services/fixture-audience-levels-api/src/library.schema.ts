import { Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { Authenticated, HttpMethod, behaviorOperations, paginated, rest, source, rowFeatureOperations, tableOperation, auth } from "@superschematic/api";
import { Document, Folder } from "@schemas/fixture-audience-levels-db";

// A folder, with whom it is shared with.
@source(Folder)
export abstract class FolderView {
  id: Identity.UUID;
  parentId: Nullable<Identity.UUID>;
  name: string;
  audience: string;
  audienceEveryone: string;
  audienceNamed: Nullable<Identity.UUID[]>;
  audienceComment: Nullable<Identity.UUID[]>;
  audienceEdit: Nullable<Identity.UUID[]>;
}

// What a caller sets to make a folder: it owns it.
@source(Folder)
export abstract class CreateFolderInput {
  parentId: Nullable<Identity.UUID>;
  name: string;
  audience: Nullable<string>;
  audienceEveryone: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
  audienceComment: Nullable<Identity.UUID[]>;
  audienceEdit: Nullable<Identity.UUID[]>;
}

// What a caller may change of a folder: its name and place, which need an
// editor, and whom it is shared with, which needs its owner or
// library.share.
@source(Folder)
export abstract class UpdateFolderInput {
  parentId: Nullable<Identity.UUID>;
  name: Nullable<string>;
  audience: Nullable<string>;
  audienceEveryone: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
  audienceComment: Nullable<Identity.UUID[]>;
  audienceEdit: Nullable<Identity.UUID[]>;
}

// A document.
@source(Document)
export abstract class DocumentView {
  id: Identity.UUID;
  folderId: Nullable<Identity.UUID>;
  title: string;
  body: Nullable<string>;
  audience: string;
}

// What a caller sets to write a document in a folder, by the body.
@source(Document)
export abstract class CreateDocumentInput {
  folderId: Nullable<Identity.UUID>;
  title: string;
  body: Nullable<string>;
  audience: Nullable<string>;
}

// What a caller sets to write a document in the folder the path names.
@source(Document)
export abstract class CreateFolderDocumentInput {
  title: string;
}

// What a caller may change of a document.
@source(Document)
export abstract class UpdateDocumentInput {
  folderId: Nullable<Identity.UUID>;
  title: Nullable<string>;
  body: Nullable<string>;
}

export class Library extends Authenticated {
  // The folders the caller may read.
  @rest(HttpMethod.GET, "folders")
  @paginated()
  @tableOperation()
  listFolders(): FolderView[] {
    throw new Error("schema declaration only");
  }

  // A new folder.
  @rest(HttpMethod.POST, "folders")
  @tableOperation()
  createFolder(input: CreateFolderInput): FolderView {
    throw new Error("schema declaration only");
  }

  // Changes a folder.
  @rest(HttpMethod.PATCH, "folders/{id}")
  @tableOperation()
  updateFolder(id: Identity.UUID, input: UpdateFolderInput): FolderView {
    throw new Error("schema declaration only");
  }

  // A document of the folder the path names.
  @rest(HttpMethod.POST, "folders/{folderId}/documents")
  @tableOperation()
  createFolderDocument(folderId: Identity.UUID, input: CreateFolderDocumentInput): DocumentView {
    throw new Error("schema declaration only");
  }

  // The documents the caller may read.
  @rest(HttpMethod.GET, "documents")
  @paginated()
  @tableOperation()
  listDocuments(): DocumentView[] {
    throw new Error("schema declaration only");
  }

  // One document.
  @rest(HttpMethod.GET, "documents/{id}")
  @tableOperation()
  getDocument(id: Identity.UUID): DocumentView {
    throw new Error("schema declaration only");
  }

  // A new document.
  @rest(HttpMethod.POST, "documents")
  @tableOperation()
  createDocument(input: CreateDocumentInput): DocumentView {
    throw new Error("schema declaration only");
  }

  // Changes a document.
  @rest(HttpMethod.PATCH, "documents/{id}")
  @tableOperation()
  updateDocument(id: Identity.UUID, input: UpdateDocumentInput): DocumentView {
    throw new Error("schema declaration only");
  }

  // Deletes a document.
  @rest(HttpMethod.DELETE, "documents/{id}")
  @tableOperation()
  deleteDocument(id: Identity.UUID): DocumentView {
    throw new Error("schema declaration only");
  }
}

// A document's conversation and its history, for any signed-in caller:
// each operation needs its level on the document.
@behaviorOperations(Document)
@auth
export abstract class DocumentActions {}

// A document's references and its files, in the API's one bucket: a read of
// them needs read on the document, and a change edit.
@rowFeatureOperations(Document)
@auth
export abstract class DocumentFeatures {}
