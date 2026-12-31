-- Drop statements for schema: fixture-json-kinds-db
-- This file is auto-generated. Do not edit manually.
-- WARNING: This will drop all tables and data!

-- Drop indexes
DROP INDEX IF EXISTS idx_parcel_left_queue_due_at CASCADE;
DROP INDEX IF EXISTS idx_parcel_left_queue_claim_expires_at CASCADE;
DROP INDEX IF EXISTS idx_parcel_left_queue_updated_at CASCADE;

-- Drop join tables first

-- Drop tables in reverse order (to handle foreign key dependencies)
DROP TABLE IF EXISTS parcel_left_queue CASCADE;
DROP TABLE IF EXISTS parcel CASCADE;
DROP TABLE IF EXISTS depot CASCADE;

-- Note: Extensions are not dropped automatically
-- To drop extensions, run:
-- DROP EXTENSION IF EXISTS pgcrypto CASCADE;
