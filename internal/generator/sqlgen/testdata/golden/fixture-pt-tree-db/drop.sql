-- Drop statements for schema: fixture-pt-tree-db
-- This file is auto-generated. Do not edit manually.
-- WARNING: This will drop all tables and data!

-- Drop the triggers and functions that keep an @audience table's
-- effective audience
DROP TRIGGER IF EXISTS trg_page_audience_cascade ON page;
DROP FUNCTION IF EXISTS page_audience_cascade();
DROP TRIGGER IF EXISTS trg_page_audience ON page;
DROP FUNCTION IF EXISTS page_audience();

-- Drop indexes
DROP INDEX IF EXISTS idx_page_deadline_queue_due_at CASCADE;
DROP INDEX IF EXISTS idx_page_deadline_queue_claim_expires_at CASCADE;
DROP INDEX IF EXISTS idx_page_deadline_queue_updated_at CASCADE;
DROP INDEX IF EXISTS idx_page_deadline_queue_row_key_use_id_name CASCADE;
DROP INDEX IF EXISTS idx_page_deadline_queue_row_key CASCADE;
DROP INDEX IF EXISTS idx_user_api_key_user CASCADE;
DROP INDEX IF EXISTS idx_session_user CASCADE;
DROP INDEX IF EXISTS idx_page_workspace_number CASCADE;
DROP INDEX IF EXISTS idx_page_parent CASCADE;
DROP INDEX IF EXISTS idx_page_rank CASCADE;
DROP INDEX IF EXISTS idx_page_effective_audience CASCADE;
DROP INDEX IF EXISTS idx_oauth_token_grant CASCADE;
DROP INDEX IF EXISTS idx_oauth_grant_user CASCADE;
DROP INDEX IF EXISTS idx_folder_parent CASCADE;

-- Drop version bump triggers and functions
DROP TRIGGER IF EXISTS trg_page_rank_ends_bump_version ON page_rank_ends;
DROP FUNCTION IF EXISTS page_rank_ends_bump_version();
DROP TRIGGER IF EXISTS trg_page_bump_version ON page;
DROP FUNCTION IF EXISTS page_bump_version();
DROP TRIGGER IF EXISTS trg_folder_bump_version ON folder;
DROP FUNCTION IF EXISTS folder_bump_version();

-- Drop join tables first

-- Drop tables in reverse order (to handle foreign key dependencies)
DROP TABLE IF EXISTS page_deadline_queue CASCADE;
DROP TABLE IF EXISTS workspace CASCADE;
DROP TABLE IF EXISTS user_credential CASCADE;
DROP TABLE IF EXISTS user_api_key CASCADE;
DROP TABLE IF EXISTS "session" CASCADE;
DROP TABLE IF EXISTS page_rank_ends CASCADE;
DROP TABLE IF EXISTS page CASCADE;
DROP TABLE IF EXISTS oauth_token CASCADE;
DROP TABLE IF EXISTS oauth_grant CASCADE;
DROP TABLE IF EXISTS oauth_code CASCADE;
DROP TABLE IF EXISTS oauth_client CASCADE;
DROP TABLE IF EXISTS folder CASCADE;
DROP TABLE IF EXISTS account CASCADE;

-- Note: Extensions are not dropped automatically
-- To drop extensions, run:
-- DROP EXTENSION IF EXISTS pgcrypto CASCADE;
-- DROP EXTENSION IF EXISTS citext CASCADE;
