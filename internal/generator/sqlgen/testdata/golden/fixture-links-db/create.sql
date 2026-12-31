-- Generated PostgreSQL DDL for schema: fixture-links-db
-- This file is auto-generated. Do not edit manually.

-- Enable required PostgreSQL extensions
-- Note: pgcrypto is only needed for PostgreSQL < 13 (for gen_random_uuid)
-- PostgreSQL 13+ has gen_random_uuid() built-in
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE EXTENSION IF NOT EXISTS citext;


-- Create tables (without foreign key constraints)

CREATE TABLE album (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  title TEXT NOT NULL,
  created_by UUID NOT NULL
);

COMMENT ON TABLE album IS 'An album. Two albums of one trip merge.';

CREATE TABLE "comment" (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  album_id UUID NOT NULL,
  photo_id UUID NOT NULL,
  text TEXT NOT NULL,
  reply_to UUID,
  author UUID NOT NULL,
  reviewer CITEXT,
  written_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  UNIQUE (album_id, id),
  CONSTRAINT ck_comment_reviewer CHECK (length(reviewer) <= 255)
);

COMMENT ON TABLE "comment" IS 'A comment under a photo, in the photo''s own album. It goes with its author.';

CREATE TABLE frame (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  wall TEXT NOT NULL,
  place TEXT NOT NULL,
  photo UUID NOT NULL
);

COMMENT ON TABLE frame IS 'A frame on a wall, which shows one photo and is named by its place.';

CREATE TABLE label (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  wall TEXT NOT NULL,
  place TEXT NOT NULL,
  text TEXT NOT NULL
);

COMMENT ON TABLE label IS 'A label under a frame: the frame by its place, on the label''s own wall.';

CREATE TABLE member (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  "name" TEXT NOT NULL,
  email CITEXT,
  invited_by UUID,
  UNIQUE (email),
  CONSTRAINT ck_member_email CHECK (length(email) <= 255)
);

COMMENT ON TABLE member IS 'Somebody who takes photos and comments on them. Two rows of one person merge.';

CREATE TABLE photo (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  album_id UUID NOT NULL,
  slot TEXT NOT NULL,
  original_id UUID,
  UNIQUE (album_id, id)
);

COMMENT ON TABLE photo IS 'A photo of an album. Two photos merge when they are of one album.';

-- A foreign key refers to this unique index
CREATE UNIQUE INDEX idx_frame_wall_place ON frame USING BTREE (wall, place);

-- Add foreign key constraints

ALTER TABLE album
  ADD CONSTRAINT fk_album_created_by
  FOREIGN KEY (created_by)
  REFERENCES member(id)
  ON DELETE NO ACTION;

ALTER TABLE "comment"
  ADD CONSTRAINT fk_comment_album_id
  FOREIGN KEY (album_id)
  REFERENCES album(id)
  ON DELETE CASCADE;

ALTER TABLE "comment"
  ADD CONSTRAINT fk_comment_photo_id
  FOREIGN KEY (album_id, photo_id)
  REFERENCES photo(album_id, id)
  ON DELETE CASCADE
  DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE "comment"
  ADD CONSTRAINT fk_comment_reply_to
  FOREIGN KEY (album_id, reply_to)
  REFERENCES "comment"(album_id, id)
  ON DELETE SET NULL ("reply_to")
  DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE "comment"
  ADD CONSTRAINT fk_comment_author
  FOREIGN KEY (author)
  REFERENCES member(id)
  ON DELETE CASCADE;

ALTER TABLE "comment"
  ADD CONSTRAINT fk_comment_reviewer
  FOREIGN KEY (reviewer)
  REFERENCES member(email)
  ON DELETE SET NULL;

ALTER TABLE frame
  ADD CONSTRAINT fk_frame_photo
  FOREIGN KEY (photo)
  REFERENCES photo(id)
  ON DELETE RESTRICT;

ALTER TABLE label
  ADD CONSTRAINT fk_label_place
  FOREIGN KEY (wall, place)
  REFERENCES frame(wall, place)
  ON DELETE CASCADE
  DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE member
  ADD CONSTRAINT fk_member_invited_by
  FOREIGN KEY (invited_by)
  REFERENCES member(id)
  ON DELETE SET NULL;

ALTER TABLE photo
  ADD CONSTRAINT fk_photo_album_id
  FOREIGN KEY (album_id)
  REFERENCES album(id)
  ON DELETE CASCADE;

ALTER TABLE photo
  ADD CONSTRAINT fk_photo_original_id
  FOREIGN KEY (album_id, original_id)
  REFERENCES photo(album_id, id)
  ON DELETE SET NULL ("original_id")
  DEFERRABLE INITIALLY IMMEDIATE;

-- Create indexes

CREATE UNIQUE INDEX idx_photo_album_slot ON photo USING BTREE (album_id, slot);
