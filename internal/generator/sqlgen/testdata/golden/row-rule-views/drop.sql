-- Drop statements for schema: docs-db
-- This file is auto-generated. Do not edit manually.
-- WARNING: This will drop all tables and data!

-- Drop row-rule views and the functions they call (#1097)
DROP VIEW IF EXISTS doc_row_rule;
DROP VIEW IF EXISTS label_row_rule;
DROP FUNCTION IF EXISTS row_rule_subject_uuid(TEXT);

-- Drop indexes
DROP INDEX IF EXISTS uq_workspace_tenant_host_lower CASCADE;

-- Drop join tables first
DROP TABLE IF EXISTS doc_tag CASCADE;

-- Drop tables in reverse order (to handle foreign key dependencies)
DROP TABLE IF EXISTS workspace CASCADE;
DROP TABLE IF EXISTS tag CASCADE;
DROP TABLE IF EXISTS label CASCADE;
DROP TABLE IF EXISTS folder CASCADE;
DROP TABLE IF EXISTS doc CASCADE;
DROP TABLE IF EXISTS "comment" CASCADE;

-- Note: Extensions are not dropped automatically
-- To drop extensions, run:
-- DROP EXTENSION IF EXISTS pgcrypto CASCADE;
