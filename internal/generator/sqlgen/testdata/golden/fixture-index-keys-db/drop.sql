-- Drop statements for schema: fixture-index-keys-db
-- This file is auto-generated. Do not edit manually.
-- WARNING: This will drop all tables and data!

-- Drop indexes
DROP INDEX IF EXISTS uq_keyword_word_kind CASCADE;
DROP INDEX IF EXISTS idx_keyword_kind_word_desc CASCADE;
DROP INDEX IF EXISTS uq_import_run_one_open CASCADE;
DROP INDEX IF EXISTS idx_import_request_space_token CASCADE;
DROP INDEX IF EXISTS uq_article_space_title CASCADE;
DROP INDEX IF EXISTS idx_article_space_edited_at_desc_id_desc CASCADE;

-- Drop join tables first

-- Drop tables in reverse order (to handle foreign key dependencies)
DROP TABLE IF EXISTS space CASCADE;
DROP TABLE IF EXISTS keyword CASCADE;
DROP TABLE IF EXISTS import_run CASCADE;
DROP TABLE IF EXISTS import_request CASCADE;
DROP TABLE IF EXISTS article CASCADE;

-- Note: Extensions are not dropped automatically
-- To drop extensions, run:
-- DROP EXTENSION IF EXISTS pgcrypto CASCADE;
