import { Contact, Identity, Temporal } from "superscalar";
import { Default, Nullable } from "@superschematic/schema";
import { AutoGenerate, ForeignKey, Mergeable, Relation, index, key, unique } from "@superschematic/db";

// Links beyond a relation and its onDelete, on both dialects: plain IDs that a
// foreign key holds, one of them by a value, and pairs of fields that hold the
// same value on both rows.

// Somebody who takes photos and comments on them. Two rows of one person merge.
export abstract class Member implements Mergeable {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
  @unique
  email: Nullable<Contact.Email>;
  // Who brought the member in: gone with their row.
  invitedBy: Nullable<ForeignKey<Identity.UserID, Member, { onDelete: "SET NULL" }>>;
}

// An album. Two albums of one trip merge.
export abstract class Album implements Mergeable {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  // Who made it. A member who made an album cannot be deleted.
  createdBy: ForeignKey<Identity.UserID, Member, { onDelete: "NO ACTION" }>;
}

// A photo of an album. Two photos merge when they are of one album.
@index<Photo>(["album", "slot"], { unique: true })
export abstract class Photo implements Mergeable {
  @key
  id: AutoGenerate<Identity.UUID>;
  album: Relation<Album>;
  slot: string;
  // The photo it is a crop of, in the same album.
  original: Nullable<Relation<Photo, { onDelete: "SET NULL"; within: { album: "album" } }>>;
}

// A comment under a photo, in the photo's own album. It goes with its author.
export abstract class Comment {
  @key
  id: AutoGenerate<Identity.UUID>;
  album: Relation<Album>;
  photo: Relation<Photo, { within: { album: "album" } }>;
  text: string;
  // The comment it answers, in the same album.
  replyTo: Nullable<ForeignKey<Identity.UUID, Comment, { onDelete: "SET NULL"; within: { album: "album" } }>>;
  author: ForeignKey<Identity.UserID, Member, { onDelete: "CASCADE" }>;
  // Who has to look at it, by the address they read their mail at.
  reviewer: Nullable<ForeignKey<Contact.Email, Member, { onDelete: "SET NULL"; value: "email" }>>;
  writtenAt: Default<Temporal.DateTime, "now">;
}

// A frame on a wall, which shows one photo and is named by its place.
@index<Frame>(["wall", "place"], { unique: true })
export abstract class Frame {
  @key
  id: AutoGenerate<Identity.UUID>;
  wall: string;
  place: string;
  photo: ForeignKey<Identity.UUID, Photo, { onDelete: "RESTRICT" }>;
}

// A label under a frame: the frame by its place, on the label's own wall.
export abstract class Label {
  @key
  id: AutoGenerate<Identity.UUID>;
  wall: string;
  place: ForeignKey<string, Frame, { onDelete: "CASCADE"; value: "place"; within: { wall: "wall" } }>;
  text: string;
}
