-- Drop statements for schema: fixture-graph-columns-db
-- This file is auto-generated. Do not edit manually.
-- WARNING: This will drop all tables and data!

-- Drop indexes
DROP INDEX IF EXISTS uq_shelf_snapshot_entry_entity CASCADE;
DROP INDEX IF EXISTS idx_shelf_snapshot_entry_entity_version CASCADE;
DROP INDEX IF EXISTS uq_shelf_release_root CASCADE;
DROP INDEX IF EXISTS uq_shelf_ref_root_name CASCADE;
DROP INDEX IF EXISTS uq_shelf_patch_entity CASCADE;
DROP INDEX IF EXISTS idx_shelf_patch_entity_version CASCADE;
DROP INDEX IF EXISTS uq_shelf_commit_root_sequence CASCADE;
DROP INDEX IF EXISTS uq_section_released_root_entity CASCADE;
DROP INDEX IF EXISTS idx_section_released_parent_section_sort_key CASCADE;
DROP INDEX IF EXISTS idx_section_parent_section_sort_key CASCADE;
DROP INDEX IF EXISTS uq_section_entity_ref CASCADE;

-- Drop history capture triggers and functions
DROP TRIGGER IF EXISTS trg_shelf_release_bump_version ON shelf_release;
DROP TRIGGER IF EXISTS trg_shelf_release_capture_history_write ON shelf_release;
DROP TRIGGER IF EXISTS trg_shelf_release_capture_history_delete ON shelf_release;
DROP FUNCTION IF EXISTS shelf_release_capture_history();
DROP TRIGGER IF EXISTS trg_shelf_ref_bump_version ON shelf_ref;
DROP TRIGGER IF EXISTS trg_shelf_ref_capture_history_write ON shelf_ref;
DROP TRIGGER IF EXISTS trg_shelf_ref_capture_history_delete ON shelf_ref;
DROP FUNCTION IF EXISTS shelf_ref_capture_history();
DROP TRIGGER IF EXISTS trg_section_bump_version ON section;
DROP TRIGGER IF EXISTS trg_section_capture_history_write ON section;
DROP TRIGGER IF EXISTS trg_section_capture_history_delete ON section;
DROP FUNCTION IF EXISTS section_prune_history(INTEGER, INTEGER);
DROP FUNCTION IF EXISTS section_capture_history();

-- Drop history indexes
DROP INDEX IF EXISTS idx_shelf_release_history_id_recorded CASCADE;
DROP INDEX IF EXISTS uq_shelf_release_history_id_version CASCADE;
DROP INDEX IF EXISTS idx_shelf_ref_history_id_recorded CASCADE;
DROP INDEX IF EXISTS uq_shelf_ref_history_id_version CASCADE;
DROP INDEX IF EXISTS idx_section_history_section_uuid_recorded CASCADE;
DROP INDEX IF EXISTS uq_section_history_section_uuid_version CASCADE;

-- Drop history tables
DROP TABLE IF EXISTS shelf_release_history CASCADE;
DROP TABLE IF EXISTS shelf_ref_history CASCADE;
DROP TABLE IF EXISTS section_history CASCADE;

-- Drop join tables first

-- Drop tables in reverse order (to handle foreign key dependencies)
DROP TABLE IF EXISTS shelf_snapshot_entry CASCADE;
DROP TABLE IF EXISTS shelf_release CASCADE;
DROP TABLE IF EXISTS shelf_ref CASCADE;
DROP TABLE IF EXISTS shelf_patch CASCADE;
DROP TABLE IF EXISTS shelf_commit CASCADE;
DROP TABLE IF EXISTS shelf CASCADE;
DROP TABLE IF EXISTS section_released CASCADE;
DROP TABLE IF EXISTS section CASCADE;

-- Note: Extensions are not dropped automatically
-- To drop extensions, run:
-- DROP EXTENSION IF EXISTS pgcrypto CASCADE;
