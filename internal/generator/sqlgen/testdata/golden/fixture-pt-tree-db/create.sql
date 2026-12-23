-- Generated PostgreSQL DDL for schema: fixture-pt-tree-db
-- This file is auto-generated. Do not edit manually.

-- Enable required PostgreSQL extensions
-- Note: pgcrypto is only needed for PostgreSQL < 13 (for gen_random_uuid)
-- PostgreSQL 13+ has gen_random_uuid() built-in
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE EXTENSION IF NOT EXISTS citext;


-- Create tables (without foreign key constraints)

CREATE TABLE account (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  email CITEXT NOT NULL,
  UNIQUE (email),
  CONSTRAINT ck_account_email CHECK (length(email) <= 255)
);

COMMENT ON TABLE account IS 'A person who signs in and owns pages.';

CREATE TABLE folder (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  "name" TEXT NOT NULL,
  code TEXT NOT NULL,
  parent_id UUID,
  tree_deleted_with TEXT,
  _version BIGINT DEFAULT 1 NOT NULL,
  UNIQUE (code)
);

COMMENT ON TABLE folder IS 'A folder in a folder: the fewest members of a config, on a table a delete
deletes from. Its code is unique and every folder has one, so a copy is
refused as any second folder of that code is.';

CREATE TABLE oauth_client (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  client_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  "name" TEXT NOT NULL,
  uri TEXT,
  redirect_uris TEXT[] DEFAULT '{}' NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  refreshed_at TIMESTAMPTZ,
  fresh_until TIMESTAMPTZ,
  last_used_at TIMESTAMPTZ,
  UNIQUE (client_id),
  CONSTRAINT ck_oauth_client_client_id CHECK (length(client_id) >= 1)
);

COMMENT ON TABLE oauth_client IS 'An OAuth client: a metadata document''s, cached, or one that registered.';

CREATE TABLE oauth_code (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  client_id UUID NOT NULL,
  user_id UUID,
  grant_id UUID,
  redirect_uri TEXT NOT NULL,
  code_challenge TEXT NOT NULL,
  state TEXT,
  scope TEXT,
  resource TEXT NOT NULL,
  nonce TEXT NOT NULL,
  code_hash VARCHAR(64),
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  expires_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  used_at TIMESTAMPTZ,
  UNIQUE (code_hash),
  CONSTRAINT ck_oauth_code_code_hash CHECK (length(code_hash) >= 64 AND length(code_hash) <= 64 AND code_hash ~ '^[0-9a-f]{64}$')
);

COMMENT ON TABLE oauth_code IS 'An OAuth authorization request: pending while its user consents, then the code its client redeems once.';

CREATE TABLE oauth_grant (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  user_id UUID NOT NULL,
  client_id UUID NOT NULL,
  permissions TEXT[],
  resource TEXT NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  expires_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  last_used_at TIMESTAMPTZ,
  revoked_at TIMESTAMPTZ
);

COMMENT ON TABLE oauth_grant IS 'An OAuth grant: the user who gave it, the client that holds it, the permissions it narrows them to, and when it ends.';

CREATE TABLE oauth_token (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  grant_id UUID NOT NULL,
  kind TEXT NOT NULL,
  token_hash VARCHAR(64) NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  expires_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  used_at TIMESTAMPTZ,
  revoked_at TIMESTAMPTZ,
  UNIQUE (token_hash),
  CONSTRAINT ck_oauth_token_token_hash CHECK (length(token_hash) >= 64 AND length(token_hash) <= 64 AND token_hash ~ '^[0-9a-f]{64}$')
);

COMMENT ON TABLE oauth_token IS 'An OAuth access or refresh token: the grant that issued it, the SHA-256 of its text, and when it ends.';

CREATE TABLE page (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  workspace_id UUID NOT NULL,
  parent_id UUID,
  title TEXT NOT NULL,
  body JSONB,
  "owner" UUID NOT NULL,
  slug CITEXT,
  number DOUBLE PRECISION,
  note TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  created_by UUID NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  deleted_at TIMESTAMPTZ,
  tree_deleted_with TEXT,
  rank TEXT COLLATE "C",
  audience TEXT DEFAULT 'inherit' NOT NULL,
  audience_named UUID[],
  agent_access TEXT DEFAULT 'followRole' NOT NULL,
  effective_audience UUID[],
  effective_agents TEXT DEFAULT 'followRole' NOT NULL,
  _version BIGINT DEFAULT 1 NOT NULL,
  UNIQUE (slug),
  CONSTRAINT ck_page_title CHECK (length(title) <= 200),
  CONSTRAINT ck_page_slug CHECK (length(slug) >= 1 AND length(slug) <= 255 AND slug ~ '^[a-z0-9]+(?:[-_][a-z0-9]+)*$')
);

COMMENT ON TABLE page IS 'A workspace''s page, under another or at the top, in the order a person
sets (#1360). Its readers are its parent''s unless it names its own. A
deleted page takes the pages under it along and is in the trash for
thirty days. Its slug, its number in the workspace and its note belong to
the one row: a copy has none of them.';

CREATE TABLE page_rank_ends (
  scope TEXT NOT NULL PRIMARY KEY,
  first TEXT,
  last TEXT,
  moves BIGINT,
  _version BIGINT DEFAULT 1 NOT NULL,
  CONSTRAINT ck_page_rank_ends_moves CHECK (moves >= -9007199254740991 AND moves <= 9007199254740991)
);

COMMENT ON TABLE page_rank_ends IS 'On a table, one row per group, kept for the table as a whole: the lowest and the highest position the group has given, which a delete leaves where they were, and how many placements it has made. Every placement writes it held to the version it read, so two at once never take one position.';

CREATE TABLE "session" (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  user_id UUID NOT NULL,
  token_hash VARCHAR(64) NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  expires_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  last_seen_at TIMESTAMPTZ,
  revoked_at TIMESTAMPTZ,
  UNIQUE (token_hash),
  CONSTRAINT ck_session_token_hash CHECK (length(token_hash) >= 64 AND length(token_hash) <= 64 AND token_hash ~ '^[0-9a-f]{64}$')
);

COMMENT ON TABLE "session" IS 'A signed-in session: the user it signs in, the SHA-256 of its token, and when it ends.';

CREATE TABLE user_api_key (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  user_id UUID NOT NULL,
  "name" TEXT NOT NULL,
  token_hash VARCHAR(64) NOT NULL,
  token_hint TEXT,
  permissions TEXT[],
  allowed_origins TEXT[],
  allowed_addresses TEXT[],
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  expires_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  last_used_at TIMESTAMPTZ,
  revoked_at TIMESTAMPTZ,
  UNIQUE (token_hash),
  CONSTRAINT ck_user_api_key_name CHECK (length("name") >= 1 AND length("name") <= 100),
  CONSTRAINT ck_user_api_key_token_hash CHECK (length(token_hash) >= 64 AND length(token_hash) <= 64 AND token_hash ~ '^[0-9a-f]{64}$')
);

COMMENT ON TABLE user_api_key IS 'An API key: the user it calls as, its name, the SHA-256 of its token, and when it ends.';

CREATE TABLE user_credential (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  user_id UUID NOT NULL,
  password_hash TEXT NOT NULL,
  password_changed_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  disabled_at TIMESTAMPTZ,
  pending_at TIMESTAMPTZ,
  UNIQUE (user_id)
);

COMMENT ON TABLE user_credential IS 'A user''s password hash, kept apart from the user row.';

CREATE TABLE workspace (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  "name" TEXT NOT NULL
);

COMMENT ON TABLE workspace IS 'Generated from schema type: Workspace';

CREATE TABLE page_deadline_queue (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  row_key UUID NOT NULL,
  use_id TEXT NOT NULL,
  "name" TEXT NOT NULL,
  at BIGINT NOT NULL,
  payload JSONB,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT ck_page_deadline_queue_at CHECK (at >= -9007199254740991 AND at <= 9007199254740991)
);

COMMENT ON TABLE page_deadline_queue IS 'The deadlines Page''s behaviors arm, one message per row, use and deadline, due when it falls due (D103).';

-- Add foreign key constraints

ALTER TABLE folder
  ADD CONSTRAINT fk_folder_parent_id
  FOREIGN KEY (parent_id)
  REFERENCES folder(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_code
  ADD CONSTRAINT fk_oauth_code_client_id
  FOREIGN KEY (client_id)
  REFERENCES oauth_client(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_code
  ADD CONSTRAINT fk_oauth_code_user_id
  FOREIGN KEY (user_id)
  REFERENCES account(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_code
  ADD CONSTRAINT fk_oauth_code_grant_id
  FOREIGN KEY (grant_id)
  REFERENCES oauth_grant(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_grant
  ADD CONSTRAINT fk_oauth_grant_user_id
  FOREIGN KEY (user_id)
  REFERENCES account(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_grant
  ADD CONSTRAINT fk_oauth_grant_client_id
  FOREIGN KEY (client_id)
  REFERENCES oauth_client(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_token
  ADD CONSTRAINT fk_oauth_token_grant_id
  FOREIGN KEY (grant_id)
  REFERENCES oauth_grant(id)
  ON DELETE CASCADE;

ALTER TABLE page
  ADD CONSTRAINT fk_page_workspace_id
  FOREIGN KEY (workspace_id)
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page
  ADD CONSTRAINT fk_page_parent_id
  FOREIGN KEY (parent_id)
  REFERENCES page(id)
  ON DELETE SET NULL;

ALTER TABLE "session"
  ADD CONSTRAINT fk_session_user_id
  FOREIGN KEY (user_id)
  REFERENCES account(id)
  ON DELETE CASCADE;

ALTER TABLE user_api_key
  ADD CONSTRAINT fk_user_api_key_user_id
  FOREIGN KEY (user_id)
  REFERENCES account(id)
  ON DELETE CASCADE;

ALTER TABLE user_credential
  ADD CONSTRAINT fk_user_credential_user_id
  FOREIGN KEY (user_id)
  REFERENCES account(id)
  ON DELETE CASCADE;

-- Create indexes

CREATE INDEX idx_folder_parent ON folder USING BTREE (parent_id);

CREATE INDEX idx_oauth_grant_user ON oauth_grant USING BTREE (user_id);

CREATE INDEX idx_oauth_token_grant ON oauth_token USING BTREE (grant_id);

CREATE UNIQUE INDEX idx_page_workspace_number ON page USING BTREE (workspace_id, number) WHERE deleted_at IS NULL;

CREATE INDEX idx_page_parent ON page USING BTREE (parent_id);

CREATE INDEX idx_page_rank ON page USING BTREE (rank);

CREATE INDEX idx_page_effective_audience ON page USING GIN (effective_audience);

CREATE INDEX idx_session_user ON "session" USING BTREE (user_id);

CREATE INDEX idx_user_api_key_user ON user_api_key USING BTREE (user_id);

CREATE INDEX idx_page_deadline_queue_due_at ON page_deadline_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_page_deadline_queue_claim_expires_at ON page_deadline_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_page_deadline_queue_updated_at ON page_deadline_queue USING BTREE (updated_at) WHERE state = 'done';

CREATE UNIQUE INDEX idx_page_deadline_queue_row_key_use_id_name ON page_deadline_queue USING BTREE (row_key, use_id, "name") WHERE state IN ('ready', 'claimed');

CREATE INDEX idx_page_deadline_queue_row_key ON page_deadline_queue USING BTREE (row_key);

-- Create version bump functions and triggers for optimistic entities

CREATE OR REPLACE FUNCTION folder_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_folder_bump_version
  BEFORE UPDATE ON folder
  FOR EACH ROW EXECUTE FUNCTION folder_bump_version();

CREATE OR REPLACE FUNCTION page_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_page_bump_version
  BEFORE UPDATE ON page
  FOR EACH ROW EXECUTE FUNCTION page_bump_version();

CREATE OR REPLACE FUNCTION page_rank_ends_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_page_rank_ends_bump_version
  BEFORE UPDATE ON page_rank_ends
  FOR EACH ROW EXECUTE FUNCTION page_rank_ends_bump_version();

-- Create the functions and triggers that keep an @audience table's
-- effective audience: the row's audience resolved, through its parent for
-- inherit, whatever writes the row, and again for each child that inherits
-- when a parent's changes

CREATE OR REPLACE FUNCTION page_audience() RETURNS trigger AS $$
DECLARE
  parent_audience UUID[];
  parent_agents TEXT;
  has_parent BOOLEAN := FALSE;
  own UUID[];
BEGIN
  -- The @audience of Page (D156): the row's audience resolved into
  -- effective_audience and effective_agents, whatever writes the row.
  IF NEW.audience IS NULL OR NEW.audience NOT IN ('everyone', 'private', 'named', 'inherit') THEN
    RAISE EXCEPTION 'page.audience is none of everyone, private, named, inherit: %', NEW.audience
      USING ERRCODE = 'check_violation', CONSTRAINT = 'page_audience';
  END IF;
  IF NEW.agent_access IS NULL OR NEW.agent_access NOT IN ('followRole', 'readOnly', 'none') THEN
    RAISE EXCEPTION 'page.agent_access is none of followRole, readOnly, none: %', NEW.agent_access
      USING ERRCODE = 'check_violation', CONSTRAINT = 'page_audience';
  END IF;
  own := array_remove(ARRAY[NEW."owner"]::UUID[], NULL);
  IF NEW.audience = 'inherit' AND NEW.parent_id IS NOT NULL THEN
    SELECT p.effective_audience, p.effective_agents INTO parent_audience, parent_agents
      FROM page p WHERE p.id = NEW.parent_id;
    has_parent := FOUND;
  END IF;
  NEW.effective_audience := CASE NEW.audience
    WHEN 'everyone' THEN NULL
    WHEN 'private' THEN own
    WHEN 'named' THEN own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL)
    -- inherit: the parent's, or the owner's alone with no parent.
    ELSE CASE WHEN has_parent THEN parent_audience ELSE own END
  END;
  NEW.effective_agents := NEW.agent_access;
  -- An inherited agent access is the least open of the two.
  IF has_parent AND array_position(ARRAY['followRole', 'readOnly', 'none'], parent_agents) > array_position(ARRAY['followRole', 'readOnly', 'none'], NEW.agent_access) THEN
    NEW.effective_agents := parent_agents;
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_page_audience
  BEFORE INSERT OR UPDATE ON page
  FOR EACH ROW EXECUTE FUNCTION page_audience();

CREATE OR REPLACE FUNCTION page_audience_cascade() RETURNS trigger AS $$
BEGIN
  -- The children that inherit the audience of Page (D156), resolved
  -- again when its own resolved audience changes.
  IF NEW.effective_audience IS DISTINCT FROM OLD.effective_audience OR NEW.effective_agents IS DISTINCT FROM OLD.effective_agents THEN
    UPDATE page SET audience = audience WHERE parent_id = NEW.id AND audience = 'inherit';
  END IF;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_page_audience_cascade
  AFTER UPDATE ON page
  FOR EACH ROW EXECUTE FUNCTION page_audience_cascade();
