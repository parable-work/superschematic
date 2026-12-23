-- Generated SQLite DDL for schema: people-db
-- This file is auto-generated. Do not edit manually.
-- It is the migration plan from an empty database to model 675ba74060c1b1b0843cfd47b388b221982ed0318fd1f51041287bfae900238b.

CREATE TABLE "directory_sync" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "started_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("id")
);

CREATE TABLE "oauth_client" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "client_id" TEXT NOT NULL CHECK (length("client_id") >= 1),
  "kind" TEXT NOT NULL,
  "name" TEXT NOT NULL,
  "uri" TEXT,
  "redirect_uris" TEXT DEFAULT '[]' NOT NULL,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "refreshed_at" TEXT,
  "fresh_until" TEXT,
  "last_used_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX "oauth_client_client_id_key" ON "oauth_client" ("client_id");

CREATE TABLE "oauth_code" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "client_id" TEXT NOT NULL,
  "user_id" TEXT,
  "grant_id" TEXT,
  "redirect_uri" TEXT NOT NULL,
  "code_challenge" TEXT NOT NULL,
  "state" TEXT,
  "scope" TEXT,
  "resource" TEXT NOT NULL,
  "nonce" TEXT NOT NULL,
  "code_hash" TEXT CHECK (length("code_hash") >= 64 AND length("code_hash") <= 64),
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "expires_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "used_at" TEXT,
  PRIMARY KEY ("id"),
  FOREIGN KEY ("client_id") REFERENCES "oauth_client" ("id") ON DELETE CASCADE,
  FOREIGN KEY ("grant_id") REFERENCES "oauth_grant" ("id") ON DELETE CASCADE,
  FOREIGN KEY ("user_id") REFERENCES "person" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "oauth_code_code_hash_key" ON "oauth_code" ("code_hash");

CREATE TABLE "oauth_grant" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "user_id" TEXT NOT NULL,
  "client_id" TEXT NOT NULL,
  "permissions" TEXT,
  "resource" TEXT NOT NULL,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "expires_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "last_used_at" TEXT,
  "revoked_at" TEXT,
  PRIMARY KEY ("id"),
  FOREIGN KEY ("client_id") REFERENCES "oauth_client" ("id") ON DELETE CASCADE,
  FOREIGN KEY ("user_id") REFERENCES "person" ("id") ON DELETE CASCADE
);

CREATE TABLE "oauth_token" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "grant_id" TEXT NOT NULL,
  "kind" TEXT NOT NULL,
  "token_hash" TEXT NOT NULL CHECK (length("token_hash") >= 64 AND length("token_hash") <= 64),
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "expires_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "used_at" TEXT,
  "revoked_at" TEXT,
  PRIMARY KEY ("id"),
  FOREIGN KEY ("grant_id") REFERENCES "oauth_grant" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "oauth_token_token_hash_key" ON "oauth_token" ("token_hash");

CREATE TABLE "person" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "email" TEXT COLLATE NOCASE NOT NULL CHECK (length("email") <= 255),
  "display_name" TEXT NOT NULL CHECK (length("display_name") >= 2 AND length("display_name") <= 80),
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX "person_email_key" ON "person" ("email");

CREATE TABLE "role" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "name" TEXT NOT NULL,
  "permissions" TEXT DEFAULT '[]' NOT NULL,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX "role_name_key" ON "role" ("name");

CREATE TABLE "session" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "user_id" TEXT NOT NULL,
  "token_hash" TEXT NOT NULL CHECK (length("token_hash") >= 64 AND length("token_hash") <= 64),
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "expires_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "last_seen_at" TEXT,
  "revoked_at" TEXT,
  PRIMARY KEY ("id"),
  FOREIGN KEY ("user_id") REFERENCES "person" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "session_token_hash_key" ON "session" ("token_hash");

CREATE TABLE "team" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "name" TEXT NOT NULL,
  "directory_external_id" TEXT,
  "directory_synced_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX "team_directory_external_id_key" ON "team" ("directory_external_id");
CREATE UNIQUE INDEX "team_name_key" ON "team" ("name");

CREATE TABLE "team_member" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "team" TEXT NOT NULL,
  "member" TEXT NOT NULL,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "directory_synced_at" TEXT,
  PRIMARY KEY ("id"),
  FOREIGN KEY ("team") REFERENCES "team" ("id") ON DELETE CASCADE
);

CREATE TABLE "user_api_key" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "user_id" TEXT NOT NULL,
  "name" TEXT NOT NULL CHECK (length("name") >= 1 AND length("name") <= 100),
  "token_hash" TEXT NOT NULL CHECK (length("token_hash") >= 64 AND length("token_hash") <= 64),
  "token_hint" TEXT,
  "permissions" TEXT,
  "allowed_origins" TEXT,
  "allowed_addresses" TEXT,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "expires_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "last_used_at" TEXT,
  "revoked_at" TEXT,
  PRIMARY KEY ("id"),
  FOREIGN KEY ("user_id") REFERENCES "person" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "user_api_key_token_hash_key" ON "user_api_key" ("token_hash");

CREATE TABLE "user_credential" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "user_id" TEXT NOT NULL,
  "password_hash" TEXT NOT NULL,
  "password_changed_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "disabled_at" TEXT,
  "pending_at" TEXT,
  PRIMARY KEY ("id"),
  FOREIGN KEY ("user_id") REFERENCES "person" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "user_credential_user_id_key" ON "user_credential" ("user_id");

CREATE TABLE "user_external_identity" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "user_id" TEXT NOT NULL,
  "issuer" TEXT NOT NULL,
  "subject" TEXT NOT NULL,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "last_seen_at" TEXT,
  "deactivated_at" TEXT,
  "removed_at" TEXT,
  PRIMARY KEY ("id"),
  FOREIGN KEY ("user_id") REFERENCES "person" ("id") ON DELETE CASCADE
);

CREATE TABLE "user_role_grant" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "user_id" TEXT NOT NULL,
  "role_id" TEXT NOT NULL,
  "granted_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("id"),
  FOREIGN KEY ("role_id") REFERENCES "role" ("id") ON DELETE CASCADE,
  FOREIGN KEY ("user_id") REFERENCES "person" ("id") ON DELETE CASCADE
);

CREATE INDEX "idx_oauth_grant_user" ON "oauth_grant" ("user_id");

CREATE INDEX "idx_oauth_token_grant" ON "oauth_token" ("grant_id");

CREATE INDEX "idx_session_user" ON "session" ("user_id");

CREATE INDEX "idx_team_member_member" ON "team_member" ("member");

CREATE UNIQUE INDEX "uq_team_member_membership" ON "team_member" ("team", "member");

CREATE INDEX "idx_user_api_key_user" ON "user_api_key" ("user_id");

CREATE INDEX "idx_user_external_identity_user" ON "user_external_identity" ("user_id");

CREATE UNIQUE INDEX "uq_user_external_identity_issuer_subject" ON "user_external_identity" ("issuer", "subject");

CREATE UNIQUE INDEX "uq_user_role_grant_user_role" ON "user_role_grant" ("user_id", "role_id");

CREATE TRIGGER "trg_person_team_members_clear" AFTER DELETE ON "person" FOR EACH ROW
BEGIN
  -- The team memberships of the row of Person deleted (#809).
  DELETE FROM "team_member" WHERE "member" = OLD."id";
END;

CREATE TRIGGER "trg_team_directory_guard_delete" BEFORE DELETE ON "team" FOR EACH ROW
BEGIN
  -- A row of Team the issuer's directory keeps (#1323) is written by the
  -- directory sync alone.
  SELECT RAISE(ABORT, 'team is the directory''s: only the directory sync writes the row')
    WHERE ((OLD."directory_synced_at" IS NOT NULL OR OLD."directory_external_id" IS NOT NULL))
    AND NOT EXISTS (SELECT 1 FROM "directory_sync");
END;

CREATE TRIGGER "trg_team_directory_guard_insert" BEFORE INSERT ON "team" FOR EACH ROW
BEGIN
  -- A row of Team the issuer's directory keeps (#1323) is written by the
  -- directory sync alone.
  SELECT RAISE(ABORT, 'team is the directory''s: only the directory sync writes the row')
    WHERE ((NEW."directory_synced_at" IS NOT NULL OR NEW."directory_external_id" IS NOT NULL))
    AND NOT EXISTS (SELECT 1 FROM "directory_sync");
END;

CREATE TRIGGER "trg_team_directory_guard_update" BEFORE UPDATE ON "team" FOR EACH ROW
BEGIN
  -- A row of Team the issuer's directory keeps (#1323) is written by the
  -- directory sync alone.
  SELECT RAISE(ABORT, 'team is the directory''s: only the directory sync writes the row')
    WHERE ((OLD."directory_synced_at" IS NOT NULL OR OLD."directory_external_id" IS NOT NULL) OR (NEW."directory_synced_at" IS NOT NULL OR NEW."directory_external_id" IS NOT NULL))
    AND NOT EXISTS (SELECT 1 FROM "directory_sync");
END;

CREATE TRIGGER "trg_team_team_members_clear" AFTER DELETE ON "team" FOR EACH ROW
BEGIN
  -- The team memberships of the row of Team deleted (#809).
  DELETE FROM "team_member" WHERE "member" = OLD."id";
END;

CREATE TRIGGER "trg_team_member_directory_guard_delete" BEFORE DELETE ON "team_member" FOR EACH ROW
BEGIN
  -- A row of TeamMember the issuer's directory keeps (#1323) is written by the
  -- directory sync alone.
  SELECT RAISE(ABORT, 'team_member is the directory''s: only the directory sync writes the row')
    WHERE ((OLD."directory_synced_at" IS NOT NULL OR EXISTS (SELECT 1 FROM "team" AS t WHERE t."id" = OLD."team" AND t."directory_synced_at" IS NOT NULL))
    AND EXISTS (SELECT 1 FROM "team" AS t WHERE t."id" = OLD."team")
    AND (EXISTS (SELECT 1 FROM "person" AS u WHERE u."id" = OLD."member") OR EXISTS (SELECT 1 FROM "team" AS t WHERE t."id" = OLD."member")))
    AND NOT EXISTS (SELECT 1 FROM "directory_sync");
END;

CREATE TRIGGER "trg_team_member_directory_guard_insert" BEFORE INSERT ON "team_member" FOR EACH ROW
BEGIN
  -- A row of TeamMember the issuer's directory keeps (#1323) is written by the
  -- directory sync alone.
  SELECT RAISE(ABORT, 'team_member is the directory''s: only the directory sync writes the row')
    WHERE ((NEW."directory_synced_at" IS NOT NULL OR EXISTS (SELECT 1 FROM "team" AS t WHERE t."id" = NEW."team" AND t."directory_synced_at" IS NOT NULL)))
    AND NOT EXISTS (SELECT 1 FROM "directory_sync");
END;

CREATE TRIGGER "trg_team_member_directory_guard_update" BEFORE UPDATE ON "team_member" FOR EACH ROW
BEGIN
  -- A row of TeamMember the issuer's directory keeps (#1323) is written by the
  -- directory sync alone.
  SELECT RAISE(ABORT, 'team_member is the directory''s: only the directory sync writes the row')
    WHERE ((OLD."directory_synced_at" IS NOT NULL OR EXISTS (SELECT 1 FROM "team" AS t WHERE t."id" = OLD."team" AND t."directory_synced_at" IS NOT NULL)) OR (NEW."directory_synced_at" IS NOT NULL OR EXISTS (SELECT 1 FROM "team" AS t WHERE t."id" = NEW."team" AND t."directory_synced_at" IS NOT NULL)))
    AND NOT EXISTS (SELECT 1 FROM "directory_sync");
END;

CREATE TRIGGER "trg_team_member_member_check_insert" BEFORE INSERT ON "team_member" FOR EACH ROW
BEGIN
  -- The member of TeamMember (#809): a team cannot be a member of itself,
  -- and every member names a row of Person or of Team.
  SELECT RAISE(ABORT, 'FOREIGN KEY constraint failed: team_member.member (team cannot be a member of itself)')
    WHERE NEW."member" = NEW."team";
  SELECT RAISE(ABORT, 'FOREIGN KEY constraint failed: team_member.member (names no user or team)')
    WHERE NOT EXISTS (SELECT 1 FROM "person" WHERE "id" = NEW."member")
      AND NOT EXISTS (SELECT 1 FROM "team" WHERE "id" = NEW."member");
END;

CREATE TRIGGER "trg_team_member_member_check_update" BEFORE UPDATE ON "team_member" FOR EACH ROW
BEGIN
  -- The member of TeamMember (#809): a team cannot be a member of itself,
  -- and every member names a row of Person or of Team.
  SELECT RAISE(ABORT, 'FOREIGN KEY constraint failed: team_member.member (team cannot be a member of itself)')
    WHERE NEW."member" = NEW."team";
  SELECT RAISE(ABORT, 'FOREIGN KEY constraint failed: team_member.member (names no user or team)')
    WHERE NOT EXISTS (SELECT 1 FROM "person" WHERE "id" = NEW."member")
      AND NOT EXISTS (SELECT 1 FROM "team" WHERE "id" = NEW."member");
END;
