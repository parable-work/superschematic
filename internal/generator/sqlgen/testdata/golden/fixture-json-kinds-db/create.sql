-- Generated PostgreSQL DDL for schema: fixture-json-kinds-db
-- This file is auto-generated. Do not edit manually.

-- Enable required PostgreSQL extensions
-- Note: pgcrypto is only needed for PostgreSQL < 13 (for gen_random_uuid)
-- PostgreSQL 13+ has gen_random_uuid() built-in
CREATE EXTENSION IF NOT EXISTS pgcrypto;


-- Create tables (without foreign key constraints)

CREATE TABLE depot (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  signs JSONB NOT NULL,
  changes JSONB[] DEFAULT '{}' NOT NULL,
  CONSTRAINT ck_depot_signs CHECK (jsonb_typeof(signs) = 'object')
);

COMMENT ON TABLE depot IS 'A depot, whose signs are a scalar that is an object, and whose changes are a
native array of JSON values, which is no JSON list.';

CREATE TABLE parcel (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  tags JSONB NOT NULL,
  stops JSONB NOT NULL,
  grid JSONB NOT NULL,
  marks JSONB,
  steps JSONB NOT NULL,
  labels JSONB NOT NULL,
  address JSONB NOT NULL,
  former JSONB,
  notes JSONB,
  payload JSONB NOT NULL,
  extra JSONB,
  rules JSONB DEFAULT '["weigh","seal"]'::jsonb NOT NULL,
  limits JSONB DEFAULT '{"height":3,"weight":20}'::jsonb NOT NULL,
  seen JSONB DEFAULT '[]'::jsonb NOT NULL,
  CONSTRAINT ck_parcel_tags CHECK (jsonb_typeof(tags) = 'array'),
  CONSTRAINT ck_parcel_stops CHECK (jsonb_typeof(stops) = 'array'),
  CONSTRAINT ck_parcel_grid CHECK (jsonb_typeof(grid) = 'array'),
  CONSTRAINT ck_parcel_marks CHECK (jsonb_typeof(marks) = 'array'),
  CONSTRAINT ck_parcel_steps CHECK (steps IS NULL OR CASE WHEN jsonb_typeof(steps) = 'array' THEN jsonb_array_length(steps) >= 1 AND jsonb_array_length(steps) <= 3 ELSE false END),
  CONSTRAINT ck_parcel_labels CHECK (jsonb_typeof(labels) = 'object'),
  CONSTRAINT ck_parcel_address CHECK (jsonb_typeof(address) = 'object'),
  CONSTRAINT ck_parcel_former CHECK (jsonb_typeof(former) = 'object'),
  CONSTRAINT ck_parcel_notes CHECK (jsonb_typeof(notes) = 'object'),
  CONSTRAINT ck_parcel_rules CHECK (jsonb_typeof(rules) = 'array'),
  CONSTRAINT ck_parcel_limits CHECK (jsonb_typeof(limits) = 'object'),
  CONSTRAINT ck_parcel_seen CHECK (jsonb_typeof(seen) = 'array')
);

COMMENT ON TABLE parcel IS 'A parcel on its way: lists, objects, values of any kind, and defaults that
the columns hold too.';

CREATE TABLE parcel_left_queue (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  parcel_id UUID NOT NULL,
  stops JSONB NOT NULL,
  labels JSONB NOT NULL,
  signs JSONB NOT NULL,
  rules JSONB DEFAULT '["sign"]'::jsonb NOT NULL,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT ck_parcel_left_queue_stops CHECK (jsonb_typeof(stops) = 'array'),
  CONSTRAINT ck_parcel_left_queue_labels CHECK (jsonb_typeof(labels) = 'object'),
  CONSTRAINT ck_parcel_left_queue_signs CHECK (jsonb_typeof(signs) = 'object'),
  CONSTRAINT ck_parcel_left_queue_rules CHECK (jsonb_typeof(rules) = 'array')
);

COMMENT ON TABLE parcel_left_queue IS 'Sent when a parcel leaves, with what its driver reads.';

-- Add foreign key constraints

-- Create indexes

CREATE INDEX idx_parcel_left_queue_due_at ON parcel_left_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_parcel_left_queue_claim_expires_at ON parcel_left_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_parcel_left_queue_updated_at ON parcel_left_queue USING BTREE (updated_at) WHERE state = 'done';
