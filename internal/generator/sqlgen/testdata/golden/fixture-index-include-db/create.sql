-- Generated PostgreSQL DDL for schema: fixture-index-include-db
-- This file is auto-generated. Do not edit manually.

-- Enable required PostgreSQL extensions
-- Note: pgcrypto is only needed for PostgreSQL < 13 (for gen_random_uuid)
-- PostgreSQL 13+ has gen_random_uuid() built-in
CREATE EXTENSION IF NOT EXISTS pgcrypto;


-- Create tables (without foreign key constraints)

CREATE TABLE article (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  author UUID NOT NULL,
  slug TEXT NOT NULL,
  title TEXT NOT NULL,
  state TEXT NOT NULL,
  body TEXT NOT NULL,
  edited_at TIMESTAMPTZ,
  CONSTRAINT ck_article_slug CHECK (length(slug) <= 60),
  CONSTRAINT ck_article_title CHECK (length(title) <= 200),
  CONSTRAINT ck_article_state CHECK (state IN ('draft', 'published'))
);

COMMENT ON TABLE article IS 'An article. A list of an author''s reads each title and state from the
index alone, its slug is unique, and a search by the start of a title
takes the operator class for patterns.';

-- Add foreign key constraints

-- Create indexes

CREATE INDEX idx_article_author_list ON article USING BTREE (author, edited_at DESC NULLS LAST) INCLUDE (title, state);

CREATE UNIQUE INDEX idx_article_slug ON article USING BTREE (slug) INCLUDE (title);

CREATE INDEX idx_article_author_title ON article USING BTREE (author, (lower(title)) text_pattern_ops DESC NULLS LAST);
