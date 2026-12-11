-- Generated PostgreSQL DDL for schema: fixture-graph-columns-db
-- This file is auto-generated. Do not edit manually.

-- Enable required PostgreSQL extensions
-- Note: pgcrypto is only needed for PostgreSQL < 13 (for gen_random_uuid)
-- PostgreSQL 13+ has gen_random_uuid() built-in
CREATE EXTENSION IF NOT EXISTS pgcrypto;


-- Create tables (without foreign key constraints)

CREATE TABLE section (
  section_uuid UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  owning_shelf UUID NOT NULL,
  parent_section UUID,
  sort_key TEXT COLLATE "C" NOT NULL,
  heading_text TEXT NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_by UUID NOT NULL,
  entity_key UUID DEFAULT gen_random_uuid() NOT NULL,
  ref_id UUID NOT NULL,
  deleted_on_ref BOOLEAN DEFAULT false NOT NULL,
  _version BIGINT DEFAULT 1 NOT NULL
);

COMMENT ON TABLE section IS 'A section of a shelf, nested under another section and ordered by a
string key, whose released rows are kept. @column names each of its
columns but its audit fields'', which every version-graph storage adapter
stamps by its default name: its key''s, its relation to the root''s, its
parent key''s, its order''s and its heading''s. Its descriptor, its history,
its index and its released table, which holds the root''s and the
content''s columns, take those names.';

CREATE TABLE section_released (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  owning_shelf UUID NOT NULL,
  entity_key UUID NOT NULL,
  parent_section UUID,
  sort_key TEXT COLLATE "C" NOT NULL,
  heading_text TEXT NOT NULL,
  commit_id UUID NOT NULL,
  "sequence" BIGINT NOT NULL,
  CONSTRAINT ck_section_released_sequence CHECK ("sequence" >= -9007199254740991 AND "sequence" <= 9007199254740991)
);

COMMENT ON TABLE section_released IS 'The released rows of Section: what each root''s release of the Shelf version graph holds of it. A release rewrites them.';

CREATE TABLE shelf (
  shelf_uuid UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  shelf_label TEXT NOT NULL
);

COMMENT ON TABLE shelf IS 'A shelf: the root its sections are versioned under. @column names its
key''s column and its label''s (#661).';

CREATE TABLE shelf_commit (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  root_id UUID NOT NULL,
  ref_id UUID NOT NULL,
  parent_commit_id UUID,
  message TEXT,
  schema_epoch BIGINT NOT NULL,
  content_hash TEXT NOT NULL,
  "sequence" BIGINT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  created_by UUID NOT NULL,
  CONSTRAINT ck_shelf_commit_schema_epoch CHECK (schema_epoch >= -9007199254740991 AND schema_epoch <= 9007199254740991),
  CONSTRAINT ck_shelf_commit_sequence CHECK ("sequence" >= -9007199254740991 AND "sequence" <= 9007199254740991)
);

COMMENT ON TABLE shelf_commit IS 'A commit of the Shelf version graph: the exact row versions one ref sealed.';

CREATE TABLE shelf_patch (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  commit_id UUID NOT NULL,
  entity_kind TEXT NOT NULL,
  entity_key UUID NOT NULL,
  entity_id UUID NOT NULL,
  entity_version BIGINT NOT NULL,
  operation TEXT NOT NULL,
  CONSTRAINT ck_shelf_patch_entity_kind CHECK (entity_kind IN ('section')),
  CONSTRAINT ck_shelf_patch_entity_version CHECK (entity_version >= -9007199254740991 AND entity_version <= 9007199254740991),
  CONSTRAINT ck_shelf_patch_operation CHECK (operation IN ('ADD', 'UPDATE', 'DELETE'))
);

COMMENT ON TABLE shelf_patch IS 'One entity a commit of the Shelf version graph changed, pinned to the row version it sealed.';

CREATE TABLE shelf_ref (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  root_id UUID NOT NULL,
  parent_ref_id UUID,
  base_commit_id UUID,
  head_commit_id UUID,
  "name" TEXT NOT NULL,
  sealed_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  created_by UUID NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_by UUID NOT NULL,
  deleted_at TIMESTAMPTZ,
  deleted_by UUID,
  _version BIGINT DEFAULT 1 NOT NULL
);

COMMENT ON TABLE shelf_ref IS 'A line of the Shelf version graph: a primary line when parentRef is null, else a change set.';

CREATE TABLE shelf_release (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  root_id UUID NOT NULL,
  commit_id UUID NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  created_by UUID NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_by UUID NOT NULL,
  _version BIGINT DEFAULT 1 NOT NULL
);

COMMENT ON TABLE shelf_release IS 'The released commit of one root of the Shelf version graph; its history is the release log.';

CREATE TABLE shelf_snapshot_entry (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  commit_id UUID NOT NULL,
  entity_kind TEXT NOT NULL,
  entity_key UUID NOT NULL,
  entity_id UUID NOT NULL,
  entity_version BIGINT NOT NULL,
  CONSTRAINT ck_shelf_snapshot_entry_entity_kind CHECK (entity_kind IN ('section')),
  CONSTRAINT ck_shelf_snapshot_entry_entity_version CHECK (entity_version >= -9007199254740991 AND entity_version <= 9007199254740991)
);

COMMENT ON TABLE shelf_snapshot_entry IS 'One entity of a snapshotted commit of the Shelf version graph, pinned to the row version its tree holds.';

-- Create history tables for versioned entities

CREATE TABLE section_history (
  history_id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  section_uuid UUID NOT NULL,
  _version BIGINT NOT NULL,
  operation TEXT NOT NULL,
  data JSONB NOT NULL,
  recorded_at TIMESTAMPTZ DEFAULT clock_timestamp() NOT NULL
);

CREATE UNIQUE INDEX uq_section_history_section_uuid_version ON section_history (section_uuid, _version);
CREATE INDEX idx_section_history_section_uuid_recorded ON section_history (section_uuid, recorded_at);
-- The prune function filters on recorded_at alone; the index above leads with
-- the row key and cannot serve it, so retention would seq-scan the whole
-- history table on every pass.
CREATE INDEX idx_section_history_recorded ON section_history (recorded_at);

COMMENT ON TABLE section_history IS 'Version history for section';

CREATE TABLE shelf_ref_history (
  history_id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  id UUID NOT NULL,
  _version BIGINT NOT NULL,
  operation TEXT NOT NULL,
  data JSONB NOT NULL,
  recorded_at TIMESTAMPTZ DEFAULT clock_timestamp() NOT NULL
);

CREATE UNIQUE INDEX uq_shelf_ref_history_id_version ON shelf_ref_history (id, _version);
CREATE INDEX idx_shelf_ref_history_id_recorded ON shelf_ref_history (id, recorded_at);

COMMENT ON TABLE shelf_ref_history IS 'Version history for shelf_ref';

CREATE TABLE shelf_release_history (
  history_id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  id UUID NOT NULL,
  _version BIGINT NOT NULL,
  operation TEXT NOT NULL,
  data JSONB NOT NULL,
  recorded_at TIMESTAMPTZ DEFAULT clock_timestamp() NOT NULL
);

CREATE UNIQUE INDEX uq_shelf_release_history_id_version ON shelf_release_history (id, _version);
CREATE INDEX idx_shelf_release_history_id_recorded ON shelf_release_history (id, recorded_at);

COMMENT ON TABLE shelf_release_history IS 'Version history for shelf_release';

-- Add foreign key constraints

ALTER TABLE section
  ADD CONSTRAINT fk_section_owning_shelf
  FOREIGN KEY (owning_shelf)
  REFERENCES shelf(shelf_uuid)
  ON DELETE CASCADE;

ALTER TABLE section
  ADD CONSTRAINT fk_section_ref_id
  FOREIGN KEY (ref_id)
  REFERENCES shelf_ref(id)
  ON DELETE RESTRICT;

ALTER TABLE section_released
  ADD CONSTRAINT fk_section_released_owning_shelf
  FOREIGN KEY (owning_shelf)
  REFERENCES shelf(shelf_uuid)
  ON DELETE CASCADE;

ALTER TABLE section_released
  ADD CONSTRAINT fk_section_released_commit_id
  FOREIGN KEY (commit_id)
  REFERENCES shelf_commit(id)
  ON DELETE CASCADE;

ALTER TABLE shelf_commit
  ADD CONSTRAINT fk_shelf_commit_root_id
  FOREIGN KEY (root_id)
  REFERENCES shelf(shelf_uuid)
  ON DELETE RESTRICT;

ALTER TABLE shelf_commit
  ADD CONSTRAINT fk_shelf_commit_ref_id
  FOREIGN KEY (ref_id)
  REFERENCES shelf_ref(id)
  ON DELETE RESTRICT;

ALTER TABLE shelf_commit
  ADD CONSTRAINT fk_shelf_commit_parent_commit_id
  FOREIGN KEY (parent_commit_id)
  REFERENCES shelf_commit(id)
  ON DELETE RESTRICT;

ALTER TABLE shelf_patch
  ADD CONSTRAINT fk_shelf_patch_commit_id
  FOREIGN KEY (commit_id)
  REFERENCES shelf_commit(id)
  ON DELETE RESTRICT;

ALTER TABLE shelf_ref
  ADD CONSTRAINT fk_shelf_ref_root_id
  FOREIGN KEY (root_id)
  REFERENCES shelf(shelf_uuid)
  ON DELETE RESTRICT;

ALTER TABLE shelf_ref
  ADD CONSTRAINT fk_shelf_ref_parent_ref_id
  FOREIGN KEY (parent_ref_id)
  REFERENCES shelf_ref(id)
  ON DELETE RESTRICT;

ALTER TABLE shelf_ref
  ADD CONSTRAINT fk_shelf_ref_base_commit_id
  FOREIGN KEY (base_commit_id)
  REFERENCES shelf_commit(id)
  ON DELETE RESTRICT;

ALTER TABLE shelf_ref
  ADD CONSTRAINT fk_shelf_ref_head_commit_id
  FOREIGN KEY (head_commit_id)
  REFERENCES shelf_commit(id)
  ON DELETE RESTRICT;

ALTER TABLE shelf_release
  ADD CONSTRAINT fk_shelf_release_root_id
  FOREIGN KEY (root_id)
  REFERENCES shelf(shelf_uuid)
  ON DELETE RESTRICT;

ALTER TABLE shelf_release
  ADD CONSTRAINT fk_shelf_release_commit_id
  FOREIGN KEY (commit_id)
  REFERENCES shelf_commit(id)
  ON DELETE RESTRICT;

ALTER TABLE shelf_snapshot_entry
  ADD CONSTRAINT fk_shelf_snapshot_entry_commit_id
  FOREIGN KEY (commit_id)
  REFERENCES shelf_commit(id)
  ON DELETE RESTRICT;

-- Create indexes

CREATE INDEX idx_section_parent_section_sort_key ON section USING BTREE (parent_section, sort_key);

CREATE UNIQUE INDEX uq_section_entity_ref ON section USING BTREE (entity_key, ref_id);

CREATE UNIQUE INDEX uq_section_released_root_entity ON section_released USING BTREE (owning_shelf, entity_key);

CREATE INDEX idx_section_released_parent_section_sort_key ON section_released USING BTREE (parent_section, sort_key);

CREATE UNIQUE INDEX uq_shelf_commit_root_sequence ON shelf_commit USING BTREE (root_id, "sequence");

CREATE UNIQUE INDEX uq_shelf_patch_entity ON shelf_patch USING BTREE (commit_id, entity_kind, entity_key);

CREATE INDEX idx_shelf_patch_entity_version ON shelf_patch USING BTREE (entity_id, entity_version);

CREATE UNIQUE INDEX uq_shelf_ref_root_name ON shelf_ref USING BTREE (root_id, "name") WHERE deleted_at IS NULL;

CREATE UNIQUE INDEX uq_shelf_release_root ON shelf_release USING BTREE (root_id);

CREATE UNIQUE INDEX uq_shelf_snapshot_entry_entity ON shelf_snapshot_entry USING BTREE (commit_id, entity_kind, entity_key);

CREATE INDEX idx_shelf_snapshot_entry_entity_version ON shelf_snapshot_entry USING BTREE (entity_id, entity_version);

-- Create history capture functions and triggers

CREATE OR REPLACE FUNCTION section_capture_history() RETURNS trigger AS $$
BEGIN
  IF (TG_WHEN = 'BEFORE') THEN
    -- BEFORE UPDATE: the stored row takes the next version.
    NEW._version := OLD._version + 1;
    RETURN NEW;
  END IF;
  IF (TG_OP = 'DELETE') THEN
    -- Tombstone at OLD._version + 1: keeps (key, _version) strictly monotonic so
    -- the unique history index holds and the latest history row for a deleted key
    -- is the DELETE. The data payload is the pre-delete image at the tombstone's
    -- version. Its updated_by is the actor a hard delete set in
    -- superschematic.history_actor_id for the statement, else the row's own value.
    INSERT INTO section_history (section_uuid, _version, operation, data)
    VALUES (
      OLD.section_uuid,
      OLD._version + 1,
      'DELETE',
      pg_catalog.to_jsonb(OLD) || pg_catalog.jsonb_build_object(
        '_version', OLD._version + 1,
        'updated_by', COALESCE(
          NULLIF(pg_catalog.current_setting('superschematic.history_actor_id', true), '')::UUID,
          OLD.updated_by
        )
      )
    );
    RETURN OLD;
  END IF;
  -- AFTER INSERT OR UPDATE: record the row as stored, so an INSERT ... ON
  -- CONFLICT DO UPDATE records the one UPDATE it made.
  INSERT INTO section_history (section_uuid, _version, operation, data)
  VALUES (NEW.section_uuid, NEW._version, TG_OP, pg_catalog.to_jsonb(NEW));
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_section_bump_version
  BEFORE UPDATE ON section
  FOR EACH ROW EXECUTE FUNCTION section_capture_history();

CREATE TRIGGER trg_section_capture_history_write
  AFTER INSERT OR UPDATE ON section
  FOR EACH ROW EXECUTE FUNCTION section_capture_history();

CREATE TRIGGER trg_section_capture_history_delete
  AFTER DELETE ON section
  FOR EACH ROW EXECUTE FUNCTION section_capture_history();

-- max_rows caps one call so a caller can drain a backlog in committed chunks
-- instead of one unbounded DELETE; NULL means no cap. The retention filter uses
-- now() (STABLE, folded once per statement and indexable) rather than
-- clock_timestamp() (VOLATILE, re-evaluated per row).
CREATE OR REPLACE FUNCTION section_prune_history(retention_days INTEGER DEFAULT 30, max_rows INTEGER DEFAULT NULL) RETURNS BIGINT AS $$
DECLARE
  deleted_count BIGINT;
BEGIN
  WITH candidates AS (
    SELECT h.history_id
    FROM section_history h
    WHERE h.recorded_at < now() - make_interval(days => retention_days)
      AND EXISTS (
        SELECT 1
        FROM section_history newer
        WHERE newer.section_uuid = h.section_uuid
          AND newer._version > h._version
      )
      AND NOT EXISTS (
        SELECT 1
        FROM shelf_patch pin_1
        WHERE pin_1.entity_id = h.section_uuid
          AND pin_1.entity_version = h._version
      )
      AND NOT EXISTS (
        SELECT 1
        FROM shelf_snapshot_entry pin_2
        WHERE pin_2.entity_id = h.section_uuid
          AND pin_2.entity_version = h._version
      )
    LIMIT max_rows
  ),
  deleted AS (
    DELETE FROM section_history h
    USING candidates c
    WHERE h.history_id = c.history_id
    RETURNING 1
  )
  SELECT count(*) INTO deleted_count FROM deleted;
  RETURN deleted_count;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION shelf_ref_capture_history() RETURNS trigger AS $$
BEGIN
  IF (TG_WHEN = 'BEFORE') THEN
    -- BEFORE UPDATE: the stored row takes the next version.
    NEW._version := OLD._version + 1;
    RETURN NEW;
  END IF;
  IF (TG_OP = 'DELETE') THEN
    -- Tombstone at OLD._version + 1: keeps (key, _version) strictly monotonic so
    -- the unique history index holds and the latest history row for a deleted key
    -- is the DELETE. The data payload is the pre-delete image at the tombstone's
    -- version. Its deleted_by is the actor a hard delete set in
    -- superschematic.history_actor_id for the statement, else the row's own value.
    INSERT INTO shelf_ref_history (id, _version, operation, data)
    VALUES (
      OLD.id,
      OLD._version + 1,
      'DELETE',
      pg_catalog.to_jsonb(OLD) || pg_catalog.jsonb_build_object(
        '_version', OLD._version + 1,
        'deleted_by', COALESCE(
          NULLIF(pg_catalog.current_setting('superschematic.history_actor_id', true), '')::UUID,
          OLD.deleted_by
        )
      )
    );
    RETURN OLD;
  END IF;
  -- AFTER INSERT OR UPDATE: record the row as stored, so an INSERT ... ON
  -- CONFLICT DO UPDATE records the one UPDATE it made.
  INSERT INTO shelf_ref_history (id, _version, operation, data)
  VALUES (NEW.id, NEW._version, TG_OP, pg_catalog.to_jsonb(NEW));
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_shelf_ref_bump_version
  BEFORE UPDATE ON shelf_ref
  FOR EACH ROW EXECUTE FUNCTION shelf_ref_capture_history();

CREATE TRIGGER trg_shelf_ref_capture_history_write
  AFTER INSERT OR UPDATE ON shelf_ref
  FOR EACH ROW EXECUTE FUNCTION shelf_ref_capture_history();

CREATE TRIGGER trg_shelf_ref_capture_history_delete
  AFTER DELETE ON shelf_ref
  FOR EACH ROW EXECUTE FUNCTION shelf_ref_capture_history();

CREATE OR REPLACE FUNCTION shelf_release_capture_history() RETURNS trigger AS $$
BEGIN
  IF (TG_WHEN = 'BEFORE') THEN
    -- BEFORE UPDATE: the stored row takes the next version.
    NEW._version := OLD._version + 1;
    RETURN NEW;
  END IF;
  IF (TG_OP = 'DELETE') THEN
    -- Tombstone at OLD._version + 1: keeps (key, _version) strictly monotonic so
    -- the unique history index holds and the latest history row for a deleted key
    -- is the DELETE. The data payload is the pre-delete image at the tombstone's
    -- version. Its updated_by is the actor a hard delete set in
    -- superschematic.history_actor_id for the statement, else the row's own value.
    INSERT INTO shelf_release_history (id, _version, operation, data)
    VALUES (
      OLD.id,
      OLD._version + 1,
      'DELETE',
      pg_catalog.to_jsonb(OLD) || pg_catalog.jsonb_build_object(
        '_version', OLD._version + 1,
        'updated_by', COALESCE(
          NULLIF(pg_catalog.current_setting('superschematic.history_actor_id', true), '')::UUID,
          OLD.updated_by
        )
      )
    );
    RETURN OLD;
  END IF;
  -- AFTER INSERT OR UPDATE: record the row as stored, so an INSERT ... ON
  -- CONFLICT DO UPDATE records the one UPDATE it made.
  INSERT INTO shelf_release_history (id, _version, operation, data)
  VALUES (NEW.id, NEW._version, TG_OP, pg_catalog.to_jsonb(NEW));
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_shelf_release_bump_version
  BEFORE UPDATE ON shelf_release
  FOR EACH ROW EXECUTE FUNCTION shelf_release_capture_history();

CREATE TRIGGER trg_shelf_release_capture_history_write
  AFTER INSERT OR UPDATE ON shelf_release
  FOR EACH ROW EXECUTE FUNCTION shelf_release_capture_history();

CREATE TRIGGER trg_shelf_release_capture_history_delete
  AFTER DELETE ON shelf_release
  FOR EACH ROW EXECUTE FUNCTION shelf_release_capture_history();
