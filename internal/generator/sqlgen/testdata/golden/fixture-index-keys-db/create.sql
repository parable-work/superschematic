-- Generated PostgreSQL DDL for schema: fixture-index-keys-db
-- This file is auto-generated. Do not edit manually.

-- Enable required PostgreSQL extensions
-- Note: pgcrypto is only needed for PostgreSQL < 13 (for gen_random_uuid)
-- PostgreSQL 13+ has gen_random_uuid() built-in
CREATE EXTENSION IF NOT EXISTS pgcrypto;


-- Create tables (without foreign key constraints)

CREATE TABLE article (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  space_id UUID NOT NULL,
  title TEXT NOT NULL,
  views DOUBLE PRECISION DEFAULT 0 NOT NULL,
  edited_at TIMESTAMPTZ,
  deleted_at TIMESTAMPTZ,
  deleted_by UUID,
  CONSTRAINT ck_article_title CHECK (length(title) >= 1 AND length(title) <= 200)
);

COMMENT ON TABLE article IS 'An article of a space. Its title is unique in the space without regard to
case, among the articles that are not deleted. A space''s list begins with
the article edited last and ends with those never edited.';

CREATE TABLE import_request (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  space_id UUID NOT NULL,
  token TEXT NOT NULL,
  note TEXT,
  deleted_at TIMESTAMPTZ,
  deleted_by UUID
);

COMMENT ON TABLE import_request IS 'A request to import a file into a space, which a caller may send again. Its
token is used once in a space, also after the request was deleted.';

CREATE TABLE import_run (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  space_id UUID NOT NULL,
  open BOOLEAN NOT NULL,
  step TEXT DEFAULT 'start' NOT NULL
);

COMMENT ON TABLE import_run IS 'A run of a space''s imports. A space has one open at a time.';

CREATE TABLE keyword (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  word TEXT NOT NULL,
  kind TEXT NOT NULL,
  weight DOUBLE PRECISION DEFAULT 1 NOT NULL
);

COMMENT ON TABLE keyword IS 'A word people search by: once per kind without regard to case, and listed
with the longest first.';

CREATE TABLE space (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  "name" TEXT NOT NULL
);

COMMENT ON TABLE space IS 'A space of articles. Two that turn out to be one are merged.';

-- Add foreign key constraints

ALTER TABLE article
  ADD CONSTRAINT fk_article_space_id
  FOREIGN KEY (space_id)
  REFERENCES space(id)
  ON DELETE CASCADE;

ALTER TABLE import_request
  ADD CONSTRAINT fk_import_request_space_id
  FOREIGN KEY (space_id)
  REFERENCES space(id)
  ON DELETE CASCADE;

ALTER TABLE import_run
  ADD CONSTRAINT fk_import_run_space_id
  FOREIGN KEY (space_id)
  REFERENCES space(id)
  ON DELETE CASCADE;

-- Create indexes

CREATE UNIQUE INDEX uq_article_space_title ON article USING BTREE (space_id, (lower(title))) WHERE deleted_at IS NULL;

CREATE INDEX idx_article_space_edited_at_desc_id_desc ON article USING BTREE (space_id, edited_at DESC NULLS LAST, id DESC);

CREATE UNIQUE INDEX idx_import_request_space_token ON import_request USING BTREE (space_id, token);

CREATE UNIQUE INDEX uq_import_run_one_open ON import_run USING BTREE (space_id, (TRUE)) WHERE open;

CREATE UNIQUE INDEX uq_keyword_word_kind ON keyword USING BTREE ((lower(word)), (kind || ':' || CAST(length(word) AS text)));

CREATE INDEX idx_keyword_kind_word_desc ON keyword USING BTREE (kind, (length(word)) DESC NULLS LAST);
