import { Contact, Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { Authenticated, FilterBy, HttpMethod, paginated, rest, source, tableOperation } from "@superschematic/api";
import { Album, Comment, Label, Member, Photo } from "@schemas/fixture-links-db";

// A member as the others see them. No link of these views says what it refers
// to: it is the view of the row that its foreign key names, where a list of
// that view is served.
@source(Member)
export abstract class MemberView {
  id: Identity.UUID;
  name: string;
  email: Nullable<Contact.Email>;
  invitedBy: Nullable<Identity.UserID>;
}

// What a caller sets to add a member.
@source(Member)
export abstract class CreateMemberInput {
  name: string;
  email: Nullable<Contact.Email>;
  invitedBy: Nullable<Identity.UserID>;
}

// What a caller may change of a member.
@source(Member)
export abstract class UpdateMemberInput {
  name: Nullable<string>;
  email: Nullable<Contact.Email>;
}

@source(Album)
export abstract class AlbumView {
  id: Identity.UUID;
  title: string;
  createdBy: Identity.UserID;
}

@source(Album)
export abstract class CreateAlbumInput {
  title: string;
}

@source(Photo)
export abstract class PhotoView {
  id: Identity.UUID;
  albumId: Identity.UUID;
  slot: string;
  originalId: Nullable<Identity.UUID>;
}

@source(Photo)
export abstract class CreatePhotoInput {
  albumId: Identity.UUID;
  slot: string;
  originalId: Nullable<Identity.UUID>;
}

@source(Photo)
export abstract class UpdatePhotoInput {
  albumId: Nullable<Identity.UUID>;
  slot: Nullable<string>;
}

@source(Comment)
export abstract class CommentView {
  id: Identity.UUID;
  albumId: Identity.UUID;
  photoId: Identity.UUID;
  text: string;
  replyTo: Nullable<Identity.UUID>;
  author: Identity.UserID;
  reviewer: Nullable<Contact.Email>;
}

@source(Comment)
export abstract class CreateCommentInput {
  albumId: Identity.UUID;
  photoId: Identity.UUID;
  text: string;
  replyTo: Nullable<Identity.UUID>;
  author: Identity.UserID;
  reviewer: Nullable<Contact.Email>;
}

@source(Comment)
export abstract class UpdateCommentInput {
  albumId: Nullable<Identity.UUID>;
  photoId: Nullable<Identity.UUID>;
  text: Nullable<string>;
  replyTo: Nullable<Identity.UUID>;
  reviewer: Nullable<Contact.Email>;
}

@source(Label)
export abstract class LabelView {
  id: Identity.UUID;
  wall: string;
  place: string;
  text: string;
}

@source(Label)
export abstract class CreateLabelInput {
  wall: string;
  place: string;
  text: string;
}

export class Members extends Authenticated {
  @rest(HttpMethod.GET, "members")
  @paginated({ defaultLimit: 50 })
  @tableOperation()
  listMembers(): MemberView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "members/{id}")
  @tableOperation()
  getMember(id: Identity.UUID): MemberView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "members")
  @tableOperation()
  createMember(input: CreateMemberInput): MemberView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "members/{id}")
  @tableOperation()
  updateMember(id: Identity.UUID, input: UpdateMemberInput): MemberView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.DELETE, "members/{id}")
  @tableOperation()
  deleteMember(id: Identity.UUID): MemberView {
    throw new Error("schema declaration only");
  }

  // Folds one member into another: what they wrote and made moves along.
  @rest(HttpMethod.POST, "members/{id}/merge/{into}")
  @tableOperation()
  mergeMember(id: Identity.UUID, into: Identity.UUID): MemberView {
    throw new Error("schema declaration only");
  }
}

export class Albums extends Authenticated {
  @rest(HttpMethod.POST, "albums")
  @tableOperation()
  createAlbum(input: CreateAlbumInput): AlbumView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "albums/{id}/merge/{into}")
  @tableOperation()
  mergeAlbum(id: Identity.UUID, into: Identity.UUID): AlbumView {
    throw new Error("schema declaration only");
  }
}

export class Photos extends Authenticated {
  @rest(HttpMethod.GET, "photos")
  @paginated({ defaultLimit: 50 })
  @tableOperation()
  listPhotos(): PhotoView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "photos/{id}")
  @tableOperation()
  getPhoto(id: Identity.UUID): PhotoView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "photos")
  @tableOperation()
  createPhoto(input: CreatePhotoInput): PhotoView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "photos/{id}")
  @tableOperation()
  updatePhoto(id: Identity.UUID, input: UpdatePhotoInput): PhotoView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.DELETE, "photos/{id}")
  @tableOperation()
  deletePhoto(id: Identity.UUID): PhotoView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "photos/{id}/merge/{into}")
  @tableOperation()
  mergePhoto(id: Identity.UUID, into: Identity.UUID): PhotoView {
    throw new Error("schema declaration only");
  }
}

export class Comments extends Authenticated {
  // The comments, by who wrote them and by what they answer.
  @rest(HttpMethod.GET, "comments")
  @paginated({ defaultLimit: 50 })
  @tableOperation()
  listComments(where: FilterBy<CommentView, ["author", "replyTo"]>): CommentView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "comments/{id}")
  @tableOperation()
  getComment(id: Identity.UUID): CommentView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "comments")
  @tableOperation()
  createComment(input: CreateCommentInput): CommentView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "comments/{id}")
  @tableOperation()
  updateComment(id: Identity.UUID, input: UpdateCommentInput): CommentView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.DELETE, "comments/{id}")
  @tableOperation()
  deleteComment(id: Identity.UUID): CommentView {
    throw new Error("schema declaration only");
  }
}

export class Labels extends Authenticated {
  @rest(HttpMethod.POST, "labels")
  @tableOperation()
  createLabel(input: CreateLabelInput): LabelView {
    throw new Error("schema declaration only");
  }
}
