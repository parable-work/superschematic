-- Drop statements for schema: fixture-links-db
-- This file is auto-generated. Do not edit manually.
-- WARNING: This will drop all tables and data!

-- Drop indexes
DROP INDEX IF EXISTS idx_photo_album_slot CASCADE;
DROP INDEX IF EXISTS idx_frame_wall_place CASCADE;

-- Drop join tables first

-- Drop tables in reverse order (to handle foreign key dependencies)
DROP TABLE IF EXISTS photo CASCADE;
DROP TABLE IF EXISTS member CASCADE;
DROP TABLE IF EXISTS label CASCADE;
DROP TABLE IF EXISTS frame CASCADE;
DROP TABLE IF EXISTS "comment" CASCADE;
DROP TABLE IF EXISTS album CASCADE;

-- Note: Extensions are not dropped automatically
-- To drop extensions, run:
-- DROP EXTENSION IF EXISTS pgcrypto CASCADE;
-- DROP EXTENSION IF EXISTS citext CASCADE;
