-- Drop statements for schema: fixture-ordered-db
-- This file is auto-generated. Do not edit manually.
-- WARNING: This will drop all tables and data!

-- Drop indexes
DROP INDEX IF EXISTS idx_view_rank CASCADE;
DROP INDEX IF EXISTS idx_task_rank CASCADE;
DROP INDEX IF EXISTS idx_row_rank CASCADE;

-- Drop version bump triggers and functions
DROP TRIGGER IF EXISTS trg_view_rank_ends_bump_version ON view_rank_ends;
DROP FUNCTION IF EXISTS view_rank_ends_bump_version();
DROP TRIGGER IF EXISTS trg_view_bump_version ON "view";
DROP FUNCTION IF EXISTS view_bump_version();
DROP TRIGGER IF EXISTS trg_task_rank_ends_bump_version ON task_rank_ends;
DROP FUNCTION IF EXISTS task_rank_ends_bump_version();
DROP TRIGGER IF EXISTS trg_task_bump_version ON task;
DROP FUNCTION IF EXISTS task_bump_version();
DROP TRIGGER IF EXISTS trg_row_rank_ends_bump_version ON row_rank_ends;
DROP FUNCTION IF EXISTS row_rank_ends_bump_version();
DROP TRIGGER IF EXISTS trg_row_bump_version ON "row";
DROP FUNCTION IF EXISTS row_bump_version();

-- Drop join tables first

-- Drop tables in reverse order (to handle foreign key dependencies)
DROP TABLE IF EXISTS view_rank_ends CASCADE;
DROP TABLE IF EXISTS "view" CASCADE;
DROP TABLE IF EXISTS task_rank_ends CASCADE;
DROP TABLE IF EXISTS task CASCADE;
DROP TABLE IF EXISTS sheet CASCADE;
DROP TABLE IF EXISTS row_rank_ends CASCADE;
DROP TABLE IF EXISTS "row" CASCADE;

-- Note: Extensions are not dropped automatically
-- To drop extensions, run:
-- DROP EXTENSION IF EXISTS pgcrypto CASCADE;
