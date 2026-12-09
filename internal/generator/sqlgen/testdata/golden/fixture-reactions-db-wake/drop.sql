-- Drop statements for schema: fixture-reactions-db
-- This file is auto-generated. Do not edit manually.
-- WARNING: This will drop all tables and data!

-- Drop the behavior wake triggers and functions, and this schema's rows of
-- the database's wake table, which stays (#1095)
DROP TRIGGER IF EXISTS "trg_cycle_change_queue_wake" ON "cycle_change_queue";
DROP TRIGGER IF EXISTS "trg_cycle_deadline_queue_wake" ON "cycle_deadline_queue";
DROP TRIGGER IF EXISTS "trg_project_change_queue_wake" ON "project_change_queue";
DROP TRIGGER IF EXISTS "trg_task_change_queue_wake" ON "task_change_queue";
DROP FUNCTION IF EXISTS "behavior_wake_arm"();
DROP FUNCTION IF EXISTS "behavior_wake_settle"(TEXT);
DO $wake$
BEGIN
  IF pg_catalog.to_regclass('"coordination"."behavior_wake"') IS NOT NULL THEN
    DELETE FROM "coordination"."behavior_wake"
      WHERE schema_name = pg_catalog.current_schema() AND queue_name IN ('cycle_change_queue', 'cycle_deadline_queue', 'project_change_queue', 'task_change_queue');
  END IF;
END
$wake$;

-- Drop the triggers and functions that write a table's change queue
DROP TRIGGER IF EXISTS trg_cycle_changes ON cycle;
DROP FUNCTION IF EXISTS cycle_changes();
DROP TRIGGER IF EXISTS trg_project_changes ON project;
DROP FUNCTION IF EXISTS project_changes();
DROP TRIGGER IF EXISTS trg_task_changes ON task;
DROP FUNCTION IF EXISTS task_changes();

-- Drop indexes
DROP INDEX IF EXISTS idx_task_change_queue_due_at CASCADE;
DROP INDEX IF EXISTS idx_task_change_queue_claim_expires_at CASCADE;
DROP INDEX IF EXISTS idx_task_change_queue_updated_at CASCADE;
DROP INDEX IF EXISTS idx_task_change_queue_ready_key CASCADE;
DROP INDEX IF EXISTS uq_task_change_queue_claimed_key CASCADE;
DROP INDEX IF EXISTS idx_project_change_queue_due_at CASCADE;
DROP INDEX IF EXISTS idx_project_change_queue_claim_expires_at CASCADE;
DROP INDEX IF EXISTS idx_project_change_queue_updated_at CASCADE;
DROP INDEX IF EXISTS idx_project_change_queue_ready_key CASCADE;
DROP INDEX IF EXISTS uq_project_change_queue_claimed_key CASCADE;
DROP INDEX IF EXISTS idx_cycle_deadline_queue_due_at CASCADE;
DROP INDEX IF EXISTS idx_cycle_deadline_queue_claim_expires_at CASCADE;
DROP INDEX IF EXISTS idx_cycle_deadline_queue_updated_at CASCADE;
DROP INDEX IF EXISTS idx_cycle_deadline_queue_row_key_use_id_name CASCADE;
DROP INDEX IF EXISTS idx_cycle_deadline_queue_row_key CASCADE;
DROP INDEX IF EXISTS idx_cycle_change_queue_due_at CASCADE;
DROP INDEX IF EXISTS idx_cycle_change_queue_claim_expires_at CASCADE;
DROP INDEX IF EXISTS idx_cycle_change_queue_updated_at CASCADE;
DROP INDEX IF EXISTS idx_cycle_change_queue_ready_key CASCADE;
DROP INDEX IF EXISTS uq_cycle_change_queue_claimed_key CASCADE;

-- Drop version bump triggers and functions
DROP TRIGGER IF EXISTS trg_task_bump_version ON task;
DROP FUNCTION IF EXISTS task_bump_version();
DROP TRIGGER IF EXISTS trg_project_bump_version ON project;
DROP FUNCTION IF EXISTS project_bump_version();
DROP TRIGGER IF EXISTS trg_issue_bump_version ON issue;
DROP FUNCTION IF EXISTS issue_bump_version();
DROP TRIGGER IF EXISTS trg_cycle_bump_version ON cycle;
DROP FUNCTION IF EXISTS cycle_bump_version();

-- Drop join tables first

-- Drop tables in reverse order (to handle foreign key dependencies)
DROP TABLE IF EXISTS task_change_queue CASCADE;
DROP TABLE IF EXISTS project_change_queue CASCADE;
DROP TABLE IF EXISTS cycle_deadline_queue CASCADE;
DROP TABLE IF EXISTS cycle_change_queue CASCADE;
DROP TABLE IF EXISTS task CASCADE;
DROP TABLE IF EXISTS project CASCADE;
DROP TABLE IF EXISTS issue CASCADE;
DROP TABLE IF EXISTS cycle CASCADE;

-- Note: Extensions are not dropped automatically
-- To drop extensions, run:
-- DROP EXTENSION IF EXISTS pgcrypto CASCADE;
