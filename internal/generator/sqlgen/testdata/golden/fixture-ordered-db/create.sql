-- Generated PostgreSQL DDL for schema: fixture-ordered-db
-- This file is auto-generated. Do not edit manually.

-- Enable required PostgreSQL extensions
-- Note: pgcrypto is only needed for PostgreSQL < 13 (for gen_random_uuid)
-- PostgreSQL 13+ has gen_random_uuid() built-in
CREATE EXTENSION IF NOT EXISTS pgcrypto;


-- Create tables (without foreign key constraints)

CREATE TABLE "row" (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  sheet_id UUID NOT NULL,
  title TEXT NOT NULL,
  rank TEXT COLLATE "C",
  _version BIGINT DEFAULT 1 NOT NULL
);

COMMENT ON TABLE "row" IS 'A row of a sheet, in the order a person sets (#1316): each sheet''s rows
are ordered among themselves on rank, an order key with a key between
any two, so a move writes the one row. A create puts its row at the end
of its sheet, and a row that changes sheet goes to the end of the one it
joins.';

CREATE TABLE row_rank_ends (
  scope TEXT NOT NULL PRIMARY KEY,
  first TEXT,
  last TEXT,
  moves BIGINT,
  _version BIGINT DEFAULT 1 NOT NULL,
  CONSTRAINT ck_row_rank_ends_moves CHECK (moves >= -9007199254740991 AND moves <= 9007199254740991)
);

COMMENT ON TABLE row_rank_ends IS 'On a table, one row per group, kept for the table as a whole: the lowest and the highest position the group has given, which a delete leaves where they were, and how many placements it has made. Every placement writes it held to the version it read, so two at once never take one position.';

CREATE TABLE sheet (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  "name" TEXT NOT NULL
);

COMMENT ON TABLE sheet IS 'A sheet of rows a person arranges.';

CREATE TABLE task (
  id UUID DEFAULT encode(set_bit(set_bit(overlay(uuid_send(gen_random_uuid()) PLACING substring(int8send(floor(extract(epoch FROM clock_timestamp()) * 1000)::bigint) FROM 3) FROM 1 FOR 6), 52, 1), 53, 1), 'hex')::uuid NOT NULL PRIMARY KEY,
  title TEXT NOT NULL,
  lane TEXT,
  rank TEXT COLLATE "C",
  _version BIGINT DEFAULT 1 NOT NULL
);

COMMENT ON TABLE task IS 'A task in a lane a person names, or in none yet: each lane''s tasks are
ordered among themselves, and so are the tasks of no lane, a group of
their own that reads after every lane''s.';

CREATE TABLE task_rank_ends (
  scope TEXT NOT NULL PRIMARY KEY,
  first TEXT,
  last TEXT,
  moves BIGINT,
  _version BIGINT DEFAULT 1 NOT NULL,
  CONSTRAINT ck_task_rank_ends_moves CHECK (moves >= -9007199254740991 AND moves <= 9007199254740991)
);

COMMENT ON TABLE task_rank_ends IS 'On a table, one row per group, kept for the table as a whole: the lowest and the highest position the group has given, which a delete leaves where they were, and how many placements it has made. Every placement writes it held to the version it read, so two at once never take one position.';

CREATE TABLE "view" (
  id UUID DEFAULT encode(set_bit(set_bit(overlay(uuid_send(gen_random_uuid()) PLACING substring(int8send(floor(extract(epoch FROM clock_timestamp()) * 1000)::bigint) FROM 3) FROM 1 FOR 6), 52, 1), 53, 1), 'hex')::uuid NOT NULL PRIMARY KEY,
  "name" TEXT NOT NULL,
  rank TEXT COLLATE "C",
  _version BIGINT DEFAULT 1 NOT NULL
);

COMMENT ON TABLE "view" IS 'A view of the workspace, all of them in one order. The behaviors'' code
makes its key, a version 7 UUID.';

CREATE TABLE view_rank_ends (
  scope TEXT NOT NULL PRIMARY KEY,
  first TEXT,
  last TEXT,
  moves BIGINT,
  _version BIGINT DEFAULT 1 NOT NULL,
  CONSTRAINT ck_view_rank_ends_moves CHECK (moves >= -9007199254740991 AND moves <= 9007199254740991)
);

COMMENT ON TABLE view_rank_ends IS 'On a table, one row per group, kept for the table as a whole: the lowest and the highest position the group has given, which a delete leaves where they were, and how many placements it has made. Every placement writes it held to the version it read, so two at once never take one position.';

-- Add foreign key constraints

ALTER TABLE "row"
  ADD CONSTRAINT fk_row_sheet_id
  FOREIGN KEY (sheet_id)
  REFERENCES sheet(id)
  ON DELETE CASCADE;

-- Create indexes

CREATE INDEX idx_row_rank ON "row" USING BTREE (rank);

CREATE INDEX idx_task_rank ON task USING BTREE (rank);

CREATE INDEX idx_view_rank ON "view" USING BTREE (rank);

-- Create version bump functions and triggers for optimistic entities

CREATE OR REPLACE FUNCTION row_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_row_bump_version
  BEFORE UPDATE ON "row"
  FOR EACH ROW EXECUTE FUNCTION row_bump_version();

CREATE OR REPLACE FUNCTION row_rank_ends_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_row_rank_ends_bump_version
  BEFORE UPDATE ON row_rank_ends
  FOR EACH ROW EXECUTE FUNCTION row_rank_ends_bump_version();

CREATE OR REPLACE FUNCTION task_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_task_bump_version
  BEFORE UPDATE ON task
  FOR EACH ROW EXECUTE FUNCTION task_bump_version();

CREATE OR REPLACE FUNCTION task_rank_ends_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_task_rank_ends_bump_version
  BEFORE UPDATE ON task_rank_ends
  FOR EACH ROW EXECUTE FUNCTION task_rank_ends_bump_version();

CREATE OR REPLACE FUNCTION view_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_view_bump_version
  BEFORE UPDATE ON "view"
  FOR EACH ROW EXECUTE FUNCTION view_bump_version();

CREATE OR REPLACE FUNCTION view_rank_ends_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_view_rank_ends_bump_version
  BEFORE UPDATE ON view_rank_ends
  FOR EACH ROW EXECUTE FUNCTION view_rank_ends_bump_version();
