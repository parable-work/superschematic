-- Generated PostgreSQL DDL for schema: docs-db
-- This file is auto-generated. Do not edit manually.

-- Enable required PostgreSQL extensions
-- Note: pgcrypto is only needed for PostgreSQL < 13 (for gen_random_uuid)
-- PostgreSQL 13+ has gen_random_uuid() built-in
CREATE EXTENSION IF NOT EXISTS pgcrypto;


-- Create tables (without foreign key constraints)

CREATE TABLE "comment" (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  doc_id UUID NOT NULL,
  author UUID NOT NULL,
  UNIQUE ("tenant_id", id)
);

COMMENT ON TABLE "comment" IS 'Generated from schema type: Comment';

CREATE TABLE doc (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  title TEXT NOT NULL,
  "owner" UUID,
  editor TEXT,
  watchers UUID[],
  folder_id UUID,
  api_key TEXT,
  deleted_at TIMESTAMPTZ,
  UNIQUE ("tenant_id", id)
);

COMMENT ON TABLE doc IS 'Generated from schema type: Doc';

CREATE TABLE folder (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  "owner" UUID NOT NULL,
  deleted_at TIMESTAMPTZ,
  UNIQUE ("tenant_id", id)
);

COMMENT ON TABLE folder IS 'Generated from schema type: Folder';

CREATE TABLE label (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  "owner" TEXT NOT NULL
);

COMMENT ON TABLE label IS 'Generated from schema type: Label';

CREATE TABLE tag (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  curator UUID,
  UNIQUE ("tenant_id", id)
);

COMMENT ON TABLE tag IS 'Generated from schema type: Tag';

CREATE TABLE workspace (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  domain TEXT NOT NULL,
  UNIQUE (domain)
);

COMMENT ON TABLE workspace IS 'Generated from schema type: Workspace';

-- Create join tables for many-to-many relationships

CREATE TABLE doc_tag (
  "tenant_id" UUID NOT NULL,
  doc_id UUID NOT NULL,
  tag_id UUID NOT NULL,
  PRIMARY KEY ("tenant_id", doc_id, tag_id)
);

COMMENT ON TABLE doc_tag IS 'Join table for doc.tags';

-- Add foreign key constraints

ALTER TABLE "comment"
  ADD CONSTRAINT fk_comment_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE "comment"
  ADD CONSTRAINT fk_comment_doc_id
  FOREIGN KEY ("tenant_id", doc_id)
  REFERENCES doc("tenant_id", id)
  ON DELETE CASCADE;

ALTER TABLE doc
  ADD CONSTRAINT fk_doc_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE doc
  ADD CONSTRAINT fk_doc_folder_id
  FOREIGN KEY ("tenant_id", folder_id)
  REFERENCES folder("tenant_id", id)
  ON DELETE CASCADE;

ALTER TABLE folder
  ADD CONSTRAINT fk_folder_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE tag
  ADD CONSTRAINT fk_tag_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

-- Add foreign key constraints for join tables

ALTER TABLE doc_tag
  ADD CONSTRAINT fk_doc_tag_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE doc_tag
  ADD CONSTRAINT fk_doc_tag_doc_id
  FOREIGN KEY ("tenant_id", doc_id)
  REFERENCES doc("tenant_id", id)
  ON DELETE CASCADE;

ALTER TABLE doc_tag
  ADD CONSTRAINT fk_doc_tag_tag_id
  FOREIGN KEY ("tenant_id", tag_id)
  REFERENCES tag("tenant_id", id)
  ON DELETE CASCADE;

-- Create indexes

CREATE UNIQUE INDEX uq_workspace_tenant_host_lower ON workspace USING BTREE ((lower(domain)));

-- Enable Row-Level Security for tenant-scoped tables

ALTER TABLE "comment" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "comment" FORCE ROW LEVEL SECURITY;
CREATE POLICY "comment_tenant_isolation" ON "comment"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "doc" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "doc" FORCE ROW LEVEL SECURITY;
CREATE POLICY "doc_tenant_isolation" ON "doc"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "folder" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "folder" FORCE ROW LEVEL SECURITY;
CREATE POLICY "folder_tenant_isolation" ON "folder"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "tag" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "tag" FORCE ROW LEVEL SECURITY;
CREATE POLICY "tag_tenant_isolation" ON "tag"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "doc_tag" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "doc_tag" FORCE ROW LEVEL SECURITY;
CREATE POLICY "doc_tag_tenant_isolation" ON "doc_tag"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

-- Create row-rule views: a table's rows as its row rule reaches them for
-- the caller the session's settings name, and none while one is unset
-- (#1097)

CREATE OR REPLACE FUNCTION row_rule_subject_uuid(subject pg_catalog.text) RETURNS pg_catalog.uuid AS $$
DECLARE
  n pg_catalog.numeric := 0;
  digit pg_catalog.int4;
  hex pg_catalog.text := '';
BEGIN
  -- A subject as a UUID, from its hyphenated or its base62 form (D79), or
  -- NULL for a subject that is neither (#1097).
  IF subject IS NULL THEN
    RETURN NULL;
  END IF;
  IF subject ~ '^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$' THEN
    RETURN subject::pg_catalog.uuid;
  END IF;
  IF pg_catalog.length(subject) < 1 OR pg_catalog.length(subject) > 22 THEN
    RETURN NULL;
  END IF;
  FOR i IN 1..pg_catalog.length(subject) LOOP
    digit := pg_catalog.strpos('0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz', pg_catalog.substr(subject, i, 1));
    IF digit = 0 THEN
      RETURN NULL;
    END IF;
    n := n * 62 + (digit - 1);
  END LOOP;
  IF n > 340282366920938463463374607431768211455 THEN
    RETURN NULL;
  END IF;
  FOR i IN 1..32 LOOP
    hex := pg_catalog.substr('0123456789abcdef', pg_catalog.mod(n, 16)::pg_catalog.int4 + 1, 1) || hex;
    n := pg_catalog.div(n, 16);
  END LOOP;
  RETURN hex::pg_catalog.uuid;
END;
$$ LANGUAGE plpgsql IMMUTABLE SET search_path = pg_catalog, pg_temp;

CREATE VIEW doc_row_rule WITH (security_barrier = true) AS
-- The rows of doc its row rule reaches for the caller the settings name
-- (app.subject, app.permissions, app.tenant_id): none while a setting is unset or empty.
SELECT
  doc.tenant_id,
  doc.id,
  doc.title,
  doc."owner",
  doc.editor,
  doc.watchers,
  doc.folder_id,
  doc.deleted_at
FROM doc
WHERE NULLIF(current_setting('app.subject', true), '') IS NOT NULL
  AND NULLIF(current_setting('app.permissions', true), '') IS NOT NULL
  AND NULLIF(current_setting('app.tenant_id', true), '') IS NOT NULL
  AND doc.tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid
  AND doc.deleted_at IS NULL
  AND (
    (SELECT CASE WHEN jsonb_typeof(held.permissions) = 'array' THEN EXISTS (SELECT 1 FROM jsonb_array_elements_text(held.permissions) AS permission(name) WHERE permission.name IN ('docs', 'docs.admin')) ELSE false END FROM (SELECT NULLIF(current_setting('app.permissions', true), '')::jsonb AS permissions) AS held)
    OR doc."owner" = (SELECT row_rule_subject_uuid(NULLIF(current_setting('app.subject', true), '')))
    OR doc.editor = NULLIF(current_setting('app.subject', true), '')::TEXT
    OR (SELECT row_rule_subject_uuid(NULLIF(current_setting('app.subject', true), ''))) = ANY(doc.watchers)
    OR doc.folder_id IN (SELECT folder.id FROM folder WHERE folder."owner" = (SELECT row_rule_subject_uuid(NULLIF(current_setting('app.subject', true), ''))) AND folder.tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid AND folder.deleted_at IS NULL)
    OR doc.id IN (SELECT "comment".doc_id FROM "comment" WHERE "comment".author = (SELECT row_rule_subject_uuid(NULLIF(current_setting('app.subject', true), ''))) AND "comment".tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    OR doc.id IN (SELECT doc_tag.doc_id FROM doc_tag INNER JOIN tag ON tag.id = doc_tag.tag_id AND doc_tag.tenant_id = doc.tenant_id AND doc_tag.tenant_id = tag.tenant_id WHERE tag.curator = (SELECT row_rule_subject_uuid(NULLIF(current_setting('app.subject', true), ''))) AND tag.tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  );

COMMENT ON VIEW doc_row_rule IS 'Rows of doc its row rule reaches (by owner, editor, watchers, folder.owner, comments.author, tags.curator, overridePermission docs.admin); reads app.subject, app.permissions, app.tenant_id';

CREATE VIEW label_row_rule WITH (security_barrier = true) AS
-- The rows of label its row rule reaches for the caller the settings name
-- (app.subject): none while a setting is unset or empty.
SELECT
  label.id,
  label."owner"
FROM label
WHERE NULLIF(current_setting('app.subject', true), '') IS NOT NULL
  AND (
    label."owner" = NULLIF(current_setting('app.subject', true), '')::TEXT
  );

COMMENT ON VIEW label_row_rule IS 'Rows of label its row rule reaches (by owner); reads app.subject';
