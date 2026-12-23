-- Generated PostgreSQL DDL for schema: people-db
-- This file is auto-generated. Do not edit manually.

-- Enable required PostgreSQL extensions
-- Note: pgcrypto is only needed for PostgreSQL < 13 (for gen_random_uuid)
-- PostgreSQL 13+ has gen_random_uuid() built-in
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE EXTENSION IF NOT EXISTS citext;


-- Create tables (without foreign key constraints)

CREATE TABLE directory_sync (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  started_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL
);

COMMENT ON TABLE directory_sync IS 'A row while the directory sync writes teams, inside its transaction alone: the table is empty to every other.';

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

CREATE TABLE person (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  email CITEXT NOT NULL,
  display_name VARCHAR(80) NOT NULL,
  UNIQUE (email),
  CONSTRAINT ck_person_email CHECK (length(email) <= 255),
  CONSTRAINT ck_person_display_name CHECK (length(display_name) >= 2 AND length(display_name) <= 80)
);

COMMENT ON TABLE person IS 'A person the issuer signs in.';

CREATE TABLE role (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  "name" TEXT NOT NULL,
  permissions TEXT[] DEFAULT '{}' NOT NULL,
  UNIQUE ("name")
);

COMMENT ON TABLE role IS 'A named set of permissions people are granted.';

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

CREATE TABLE team (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  "name" TEXT NOT NULL,
  directory_external_id TEXT,
  directory_synced_at TIMESTAMPTZ,
  UNIQUE ("name"),
  UNIQUE (directory_external_id)
);

COMMENT ON TABLE team IS 'A team, of the app''s own or a group of the issuer''s directory.';

CREATE TABLE team_member (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  team UUID NOT NULL,
  member UUID NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  directory_synced_at TIMESTAMPTZ
);

COMMENT ON TABLE team_member IS 'A member of a team, a person or another team.';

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

CREATE TABLE user_external_identity (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  user_id UUID NOT NULL,
  issuer TEXT NOT NULL,
  subject TEXT NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  last_seen_at TIMESTAMPTZ,
  deactivated_at TIMESTAMPTZ,
  removed_at TIMESTAMPTZ
);

COMMENT ON TABLE user_external_identity IS 'A user''s identity at an external issuer: the issuer and the subject its tokens name the user by.';

CREATE TABLE user_role_grant (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  user_id UUID NOT NULL,
  role_id UUID NOT NULL,
  granted_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL
);

COMMENT ON TABLE user_role_grant IS 'A role a user holds.';

-- Add foreign key constraints

ALTER TABLE oauth_code
  ADD CONSTRAINT fk_oauth_code_client_id
  FOREIGN KEY (client_id)
  REFERENCES oauth_client(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_code
  ADD CONSTRAINT fk_oauth_code_user_id
  FOREIGN KEY (user_id)
  REFERENCES person(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_code
  ADD CONSTRAINT fk_oauth_code_grant_id
  FOREIGN KEY (grant_id)
  REFERENCES oauth_grant(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_grant
  ADD CONSTRAINT fk_oauth_grant_user_id
  FOREIGN KEY (user_id)
  REFERENCES person(id)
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

ALTER TABLE "session"
  ADD CONSTRAINT fk_session_user_id
  FOREIGN KEY (user_id)
  REFERENCES person(id)
  ON DELETE CASCADE;

ALTER TABLE team_member
  ADD CONSTRAINT fk_team_member_team
  FOREIGN KEY (team)
  REFERENCES team(id)
  ON DELETE CASCADE;

ALTER TABLE user_api_key
  ADD CONSTRAINT fk_user_api_key_user_id
  FOREIGN KEY (user_id)
  REFERENCES person(id)
  ON DELETE CASCADE;

ALTER TABLE user_credential
  ADD CONSTRAINT fk_user_credential_user_id
  FOREIGN KEY (user_id)
  REFERENCES person(id)
  ON DELETE CASCADE;

ALTER TABLE user_external_identity
  ADD CONSTRAINT fk_user_external_identity_user_id
  FOREIGN KEY (user_id)
  REFERENCES person(id)
  ON DELETE CASCADE;

ALTER TABLE user_role_grant
  ADD CONSTRAINT fk_user_role_grant_user_id
  FOREIGN KEY (user_id)
  REFERENCES person(id)
  ON DELETE CASCADE;

ALTER TABLE user_role_grant
  ADD CONSTRAINT fk_user_role_grant_role_id
  FOREIGN KEY (role_id)
  REFERENCES role(id)
  ON DELETE CASCADE;

-- Create indexes

CREATE INDEX idx_oauth_grant_user ON oauth_grant USING BTREE (user_id);

CREATE INDEX idx_oauth_token_grant ON oauth_token USING BTREE (grant_id);

CREATE INDEX idx_session_user ON "session" USING BTREE (user_id);

CREATE UNIQUE INDEX uq_team_member_membership ON team_member USING BTREE (team, member);

CREATE INDEX idx_team_member_member ON team_member USING BTREE (member);

CREATE INDEX idx_user_api_key_user ON user_api_key USING BTREE (user_id);

CREATE UNIQUE INDEX uq_user_external_identity_issuer_subject ON user_external_identity USING BTREE (issuer, subject);

CREATE INDEX idx_user_external_identity_user ON user_external_identity USING BTREE (user_id);

CREATE UNIQUE INDEX uq_user_role_grant_user_role ON user_role_grant USING BTREE (user_id, role_id);

-- Create the functions and triggers of @teamMembers: refuse self-membership
-- and unknown members, and clear memberships when a user or team is deleted

CREATE OR REPLACE FUNCTION team_member_member_check() RETURNS trigger AS $$
BEGIN
  -- The member of TeamMember (#809): a team cannot be a member of itself,
  -- and every member names a row of Person or of Team.
  IF NEW.member = NEW.team THEN
    RAISE EXCEPTION 'team_member.member % cannot be its own team', NEW.member
      USING ERRCODE = 'foreign_key_violation',
        COLUMN = 'member',
        CONSTRAINT = 'fk_team_member_member',
        DETAIL = format('Key (member)=(%s) cannot reference its own team.', NEW.member);
  END IF;
  IF NOT EXISTS (SELECT 1 FROM person WHERE id = NEW.member)
    AND NOT EXISTS (SELECT 1 FROM team WHERE id = NEW.member)
  THEN
    RAISE EXCEPTION 'team_member.member % names no user or team', NEW.member
      USING ERRCODE = 'foreign_key_violation',
        COLUMN = 'member',
        CONSTRAINT = 'fk_team_member_member',
        DETAIL = format('Key (member)=(%s) is not present in table "person" or "team".', NEW.member);
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_team_member_member_check
  BEFORE INSERT OR UPDATE ON team_member
  FOR EACH ROW EXECUTE FUNCTION team_member_member_check();

CREATE OR REPLACE FUNCTION person_team_members_clear() RETURNS trigger AS $$
BEGIN
  -- The team memberships of the rows of Person a statement deleted (#809).
  DELETE FROM team_member AS m USING old_rows AS o WHERE m.member = o.id;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_person_team_members_clear
  AFTER DELETE ON person
  REFERENCING OLD TABLE AS old_rows FOR EACH STATEMENT EXECUTE FUNCTION person_team_members_clear();

CREATE OR REPLACE FUNCTION team_team_members_clear() RETURNS trigger AS $$
BEGIN
  -- The team memberships of the rows of Team a statement deleted (#809).
  DELETE FROM team_member AS m USING old_rows AS o WHERE m.member = o.id;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_team_team_members_clear
  AFTER DELETE ON team
  REFERENCING OLD TABLE AS old_rows FOR EACH STATEMENT EXECUTE FUNCTION team_team_members_clear();

-- Create the functions and triggers that keep the teams of the issuer's
-- directory, and their members, to the directory sync's writes (#1323)

CREATE OR REPLACE FUNCTION team_directory_guard() RETURNS trigger AS $$
DECLARE
  refused BOOLEAN;
BEGIN
  -- A row of Team the issuer's directory keeps (#1323) is written by the
  -- directory sync alone.
  IF TG_OP = 'DELETE' THEN
    refused := (OLD.directory_synced_at IS NOT NULL OR OLD.directory_external_id IS NOT NULL);
  ELSIF TG_OP = 'UPDATE' THEN
    refused := (OLD.directory_synced_at IS NOT NULL OR OLD.directory_external_id IS NOT NULL) OR (NEW.directory_synced_at IS NOT NULL OR NEW.directory_external_id IS NOT NULL);
  ELSE
    refused := (NEW.directory_synced_at IS NOT NULL OR NEW.directory_external_id IS NOT NULL);
  END IF;
  IF refused AND NOT EXISTS (SELECT 1 FROM directory_sync) THEN
    RAISE EXCEPTION 'team is the directory''s: only the directory sync writes the row'
      USING ERRCODE = 'check_violation', CONSTRAINT = 'team_directory_guard';
  END IF;
  IF TG_OP = 'DELETE' THEN
    RETURN OLD;
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_team_directory_guard
  BEFORE INSERT OR UPDATE OR DELETE ON team
  FOR EACH ROW EXECUTE FUNCTION team_directory_guard();

CREATE OR REPLACE FUNCTION team_member_directory_guard() RETURNS trigger AS $$
DECLARE
  refused BOOLEAN;
BEGIN
  -- A row of TeamMember the issuer's directory keeps (#1323) is written by the
  -- directory sync alone.
  IF TG_OP = 'DELETE' THEN
    refused := (OLD.directory_synced_at IS NOT NULL OR EXISTS (SELECT 1 FROM team AS t WHERE t.id = OLD.team AND t.directory_synced_at IS NOT NULL))
    AND EXISTS (SELECT 1 FROM team AS t WHERE t.id = OLD.team)
    AND (EXISTS (SELECT 1 FROM person AS u WHERE u.id = OLD.member) OR EXISTS (SELECT 1 FROM team AS t WHERE t.id = OLD.member));
  ELSIF TG_OP = 'UPDATE' THEN
    refused := (OLD.directory_synced_at IS NOT NULL OR EXISTS (SELECT 1 FROM team AS t WHERE t.id = OLD.team AND t.directory_synced_at IS NOT NULL)) OR (NEW.directory_synced_at IS NOT NULL OR EXISTS (SELECT 1 FROM team AS t WHERE t.id = NEW.team AND t.directory_synced_at IS NOT NULL));
  ELSE
    refused := (NEW.directory_synced_at IS NOT NULL OR EXISTS (SELECT 1 FROM team AS t WHERE t.id = NEW.team AND t.directory_synced_at IS NOT NULL));
  END IF;
  IF refused AND NOT EXISTS (SELECT 1 FROM directory_sync) THEN
    RAISE EXCEPTION 'team_member is the directory''s: only the directory sync writes the row'
      USING ERRCODE = 'check_violation', CONSTRAINT = 'team_member_directory_guard';
  END IF;
  IF TG_OP = 'DELETE' THEN
    RETURN OLD;
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_team_member_directory_guard
  BEFORE INSERT OR UPDATE OR DELETE ON team_member
  FOR EACH ROW EXECUTE FUNCTION team_member_directory_guard();
