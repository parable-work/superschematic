-- Generated PostgreSQL DDL for schema: fixture-reactions-db
-- This file is auto-generated. Do not edit manually.

-- Enable required PostgreSQL extensions
-- Note: pgcrypto is only needed for PostgreSQL < 13 (for gen_random_uuid)
-- PostgreSQL 13+ has gen_random_uuid() built-in
CREATE EXTENSION IF NOT EXISTS pgcrypto;


-- Create tables (without foreign key constraints)

CREATE TABLE cycle (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  "name" TEXT NOT NULL,
  team TEXT NOT NULL,
  starts_at TIMESTAMPTZ NOT NULL,
  status TEXT NOT NULL,
  status_entered_at TIMESTAMPTZ,
  _version BIGINT DEFAULT 1 NOT NULL
);

COMMENT ON TABLE cycle IS 'A cycle of a team (#818): a cycle that completes hands each of its
unfinished issues to the next cycle of its team by start, each an update
of the issue, and marks it carried over. A cycle with more than 200 such
issues hands them over 200 a command, from a deadline on the cycle that
goes on from the last issue.';

CREATE TABLE issue (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  title TEXT NOT NULL,
  carried BOOLEAN,
  cycle_id UUID,
  status TEXT NOT NULL,
  status_entered_at TIMESTAMPTZ,
  _version BIGINT DEFAULT 1 NOT NULL
);

COMMENT ON TABLE issue IS 'An issue in a cycle, or in none (#818). One that is done or dropped has
an outcome, and stays in its cycle when the cycle completes.';

CREATE TABLE project (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  "name" TEXT NOT NULL,
  headline TEXT,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  status TEXT NOT NULL,
  status_entered_at TIMESTAMPTZ,
  _version BIGINT DEFAULT 1 NOT NULL
);

COMMENT ON TABLE project IS 'A project (D103): its status is a Workflow, which its tasks move. It is
done once every task is done with success, and failed once one fails. The
rules hear Task''s writes through task.project, whoever makes them. Its
headline is the title of the task that last started, which that task''s
rule sets (#818), and the set stamps its updatedAt, as a repository''s
update would.';

CREATE TABLE task (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  title TEXT NOT NULL,
  priority TEXT,
  project_id UUID NOT NULL,
  status TEXT NOT NULL,
  status_entered_at TIMESTAMPTZ,
  _version BIGINT DEFAULT 1 NOT NULL
);

COMMENT ON TABLE task IS 'A task of a project (D103): a task that starts moves its project to
active, and one marked urgent starts. A task that starts gives its
project its title as the headline, an update of the project, and one
that is done clears its own priority, an update of itself (#818).';

CREATE TABLE cycle_change_queue (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  row_key UUID NOT NULL,
  write TEXT NOT NULL,
  at BIGINT NOT NULL,
  before JSONB,
  "after" JSONB,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT ck_cycle_change_queue_at CHECK (at >= -9007199254740991 AND at <= 9007199254740991)
);

COMMENT ON TABLE cycle_change_queue IS 'The writes of Cycle''s rows its behaviors hear, one message per write, whoever makes it, which a trigger of the table writes and a behavior worker runs (D103).';

CREATE TABLE cycle_deadline_queue (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  row_key UUID NOT NULL,
  use_id TEXT NOT NULL,
  "name" TEXT NOT NULL,
  at BIGINT NOT NULL,
  payload JSONB,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT ck_cycle_deadline_queue_at CHECK (at >= -9007199254740991 AND at <= 9007199254740991)
);

COMMENT ON TABLE cycle_deadline_queue IS 'The deadlines Cycle''s behaviors arm, one message per row, use and deadline, due when it falls due (D103).';

CREATE TABLE project_change_queue (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  row_key UUID NOT NULL,
  write TEXT NOT NULL,
  at BIGINT NOT NULL,
  before JSONB,
  "after" JSONB,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT ck_project_change_queue_at CHECK (at >= -9007199254740991 AND at <= 9007199254740991)
);

COMMENT ON TABLE project_change_queue IS 'The writes of Project''s rows its behaviors hear, one message per write, whoever makes it, which a trigger of the table writes and a behavior worker runs (D103).';

CREATE TABLE task_change_queue (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  row_key UUID NOT NULL,
  write TEXT NOT NULL,
  at BIGINT NOT NULL,
  before JSONB,
  "after" JSONB,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT ck_task_change_queue_at CHECK (at >= -9007199254740991 AND at <= 9007199254740991)
);

COMMENT ON TABLE task_change_queue IS 'The writes of Task''s rows its behaviors hear, one message per write, whoever makes it, which a trigger of the table writes and a behavior worker runs (D103).';

-- Add foreign key constraints

ALTER TABLE issue
  ADD CONSTRAINT fk_issue_cycle_id
  FOREIGN KEY (cycle_id)
  REFERENCES cycle(id)
  ON DELETE CASCADE;

ALTER TABLE task
  ADD CONSTRAINT fk_task_project_id
  FOREIGN KEY (project_id)
  REFERENCES project(id)
  ON DELETE CASCADE;

-- Create indexes

CREATE INDEX idx_cycle_change_queue_due_at ON cycle_change_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_cycle_change_queue_claim_expires_at ON cycle_change_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_cycle_change_queue_updated_at ON cycle_change_queue USING BTREE (updated_at) WHERE state = 'done';

CREATE INDEX idx_cycle_change_queue_ready_key ON cycle_change_queue USING BTREE (row_key) WHERE state = 'ready';

CREATE UNIQUE INDEX uq_cycle_change_queue_claimed_key ON cycle_change_queue USING BTREE (row_key) WHERE state = 'claimed';

CREATE INDEX idx_cycle_deadline_queue_due_at ON cycle_deadline_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_cycle_deadline_queue_claim_expires_at ON cycle_deadline_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_cycle_deadline_queue_updated_at ON cycle_deadline_queue USING BTREE (updated_at) WHERE state = 'done';

CREATE UNIQUE INDEX idx_cycle_deadline_queue_row_key_use_id_name ON cycle_deadline_queue USING BTREE (row_key, use_id, "name") WHERE state IN ('ready', 'claimed');

CREATE INDEX idx_cycle_deadline_queue_row_key ON cycle_deadline_queue USING BTREE (row_key);

CREATE INDEX idx_project_change_queue_due_at ON project_change_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_project_change_queue_claim_expires_at ON project_change_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_project_change_queue_updated_at ON project_change_queue USING BTREE (updated_at) WHERE state = 'done';

CREATE INDEX idx_project_change_queue_ready_key ON project_change_queue USING BTREE (row_key) WHERE state = 'ready';

CREATE UNIQUE INDEX uq_project_change_queue_claimed_key ON project_change_queue USING BTREE (row_key) WHERE state = 'claimed';

CREATE INDEX idx_task_change_queue_due_at ON task_change_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_task_change_queue_claim_expires_at ON task_change_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_task_change_queue_updated_at ON task_change_queue USING BTREE (updated_at) WHERE state = 'done';

CREATE INDEX idx_task_change_queue_ready_key ON task_change_queue USING BTREE (row_key) WHERE state = 'ready';

CREATE UNIQUE INDEX uq_task_change_queue_claimed_key ON task_change_queue USING BTREE (row_key) WHERE state = 'claimed';

-- Create version bump functions and triggers for optimistic entities

CREATE OR REPLACE FUNCTION cycle_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_cycle_bump_version
  BEFORE UPDATE ON cycle
  FOR EACH ROW EXECUTE FUNCTION cycle_bump_version();

CREATE OR REPLACE FUNCTION issue_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_issue_bump_version
  BEFORE UPDATE ON issue
  FOR EACH ROW EXECUTE FUNCTION issue_bump_version();

CREATE OR REPLACE FUNCTION project_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_project_bump_version
  BEFORE UPDATE ON project
  FOR EACH ROW EXECUTE FUNCTION project_bump_version();

CREATE OR REPLACE FUNCTION task_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_task_bump_version
  BEFORE UPDATE ON task
  FOR EACH ROW EXECUTE FUNCTION task_bump_version();

-- Create the functions and triggers that write a table's change queue: a
-- message for each write of a row its behaviors hear, whoever writes it

DO $pin$
DECLARE
  path text;
BEGIN
  -- The function runs with its owner's rights, on the schemas this
  -- statement is applied with and pg_temp last, never on its caller's
  -- search_path (D103).
  SELECT pg_catalog.string_agg(pg_catalog.quote_ident(s.name), ', ' ORDER BY s.at) INTO path
  FROM pg_catalog.unnest(pg_catalog.current_schemas(false)) WITH ORDINALITY AS s(name, at)
  WHERE pg_catalog.left(s.name, 7) <> 'pg_temp';
  IF path IS NULL THEN
    RAISE EXCEPTION 'the search_path names no schema to create the function in';
  END IF;
  EXECUTE $fn$CREATE OR REPLACE FUNCTION "cycle_changes"() RETURNS trigger AS $$
DECLARE
  written pg_catalog.timestamptz := pg_catalog.clock_timestamp();
BEGIN
  -- Writes a message of CycleChange for each write of a row of cycle
  -- its behaviors hear, whoever makes it (D103).
  IF TG_RELID IS DISTINCT FROM pg_catalog.to_regclass('"cycle"') THEN
    RAISE EXCEPTION 'cycle_changes is the trigger function of cycle alone, not of %.%', TG_TABLE_SCHEMA, TG_TABLE_NAME
      USING ERRCODE = 'insufficient_privilege';
  END IF;
  IF TG_OP OPERATOR(pg_catalog.=) 'UPDATE' AND NOT (OLD."name" IS DISTINCT FROM NEW."name" OR OLD."team" IS DISTINCT FROM NEW."team" OR OLD."starts_at" IS DISTINCT FROM NEW."starts_at" OR OLD."status" IS DISTINCT FROM NEW."status" OR OLD."status_entered_at" IS DISTINCT FROM NEW."status_entered_at") THEN
    RETURN NULL;
  END IF;
  IF TG_OP OPERATOR(pg_catalog.=) 'INSERT' THEN
    INSERT INTO "cycle_change_queue" ("row_key", "write", "at", "before", "after", "due_at", "created_at")
    VALUES (NEW."id", 'insert', pg_catalog.floor(extract(epoch FROM written) OPERATOR(pg_catalog.*) 1000)::bigint, NULL, pg_catalog.jsonb_build_object('name', NEW."name", 'team', NEW."team", 'starts_at', NEW."starts_at", 'status', NEW."status", 'status_entered_at', NEW."status_entered_at"), written, written);
  ELSIF TG_OP OPERATOR(pg_catalog.=) 'UPDATE' THEN
    INSERT INTO "cycle_change_queue" ("row_key", "write", "at", "before", "after", "due_at", "created_at")
    VALUES (NEW."id", 'update', pg_catalog.floor(extract(epoch FROM written) OPERATOR(pg_catalog.*) 1000)::bigint, pg_catalog.jsonb_build_object('name', OLD."name", 'team', OLD."team", 'starts_at', OLD."starts_at", 'status', OLD."status", 'status_entered_at', OLD."status_entered_at"), pg_catalog.jsonb_build_object('name', NEW."name", 'team', NEW."team", 'starts_at', NEW."starts_at", 'status', NEW."status", 'status_entered_at', NEW."status_entered_at"), written, written);
  ELSE
    INSERT INTO "cycle_change_queue" ("row_key", "write", "at", "before", "after", "due_at", "created_at")
    VALUES (OLD."id", 'delete', pg_catalog.floor(extract(epoch FROM written) OPERATOR(pg_catalog.*) 1000)::bigint, pg_catalog.jsonb_build_object('name', OLD."name", 'team', OLD."team", 'starts_at', OLD."starts_at", 'status', OLD."status", 'status_entered_at', OLD."status_entered_at"), NULL, written, written);
  END IF;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql SECURITY DEFINER SET search_path = $fn$ || path || ', pg_temp';
END
$pin$;

CREATE TRIGGER trg_cycle_changes
  AFTER INSERT OR UPDATE OR DELETE ON cycle
  FOR EACH ROW EXECUTE FUNCTION cycle_changes();

DO $pin$
DECLARE
  path text;
BEGIN
  -- The function runs with its owner's rights, on the schemas this
  -- statement is applied with and pg_temp last, never on its caller's
  -- search_path (D103).
  SELECT pg_catalog.string_agg(pg_catalog.quote_ident(s.name), ', ' ORDER BY s.at) INTO path
  FROM pg_catalog.unnest(pg_catalog.current_schemas(false)) WITH ORDINALITY AS s(name, at)
  WHERE pg_catalog.left(s.name, 7) <> 'pg_temp';
  IF path IS NULL THEN
    RAISE EXCEPTION 'the search_path names no schema to create the function in';
  END IF;
  EXECUTE $fn$CREATE OR REPLACE FUNCTION "project_changes"() RETURNS trigger AS $$
DECLARE
  written pg_catalog.timestamptz := pg_catalog.clock_timestamp();
BEGIN
  -- Writes a message of ProjectChange for each write of a row of project
  -- its behaviors hear, whoever makes it (D103).
  IF TG_RELID IS DISTINCT FROM pg_catalog.to_regclass('"project"') THEN
    RAISE EXCEPTION 'project_changes is the trigger function of project alone, not of %.%', TG_TABLE_SCHEMA, TG_TABLE_NAME
      USING ERRCODE = 'insufficient_privilege';
  END IF;
  IF TG_OP OPERATOR(pg_catalog.=) 'UPDATE' AND NOT (OLD."name" IS DISTINCT FROM NEW."name" OR OLD."headline" IS DISTINCT FROM NEW."headline" OR OLD."status" IS DISTINCT FROM NEW."status" OR OLD."status_entered_at" IS DISTINCT FROM NEW."status_entered_at") THEN
    RETURN NULL;
  END IF;
  IF TG_OP OPERATOR(pg_catalog.=) 'INSERT' THEN
    INSERT INTO "project_change_queue" ("row_key", "write", "at", "before", "after", "due_at", "created_at")
    VALUES (NEW."id", 'insert', pg_catalog.floor(extract(epoch FROM written) OPERATOR(pg_catalog.*) 1000)::bigint, NULL, pg_catalog.jsonb_build_object('name', NEW."name", 'headline', NEW."headline", 'status', NEW."status", 'status_entered_at', NEW."status_entered_at"), written, written);
  ELSIF TG_OP OPERATOR(pg_catalog.=) 'UPDATE' THEN
    INSERT INTO "project_change_queue" ("row_key", "write", "at", "before", "after", "due_at", "created_at")
    VALUES (NEW."id", 'update', pg_catalog.floor(extract(epoch FROM written) OPERATOR(pg_catalog.*) 1000)::bigint, pg_catalog.jsonb_build_object('name', OLD."name", 'headline', OLD."headline", 'status', OLD."status", 'status_entered_at', OLD."status_entered_at"), pg_catalog.jsonb_build_object('name', NEW."name", 'headline', NEW."headline", 'status', NEW."status", 'status_entered_at', NEW."status_entered_at"), written, written);
  ELSE
    INSERT INTO "project_change_queue" ("row_key", "write", "at", "before", "after", "due_at", "created_at")
    VALUES (OLD."id", 'delete', pg_catalog.floor(extract(epoch FROM written) OPERATOR(pg_catalog.*) 1000)::bigint, pg_catalog.jsonb_build_object('name', OLD."name", 'headline', OLD."headline", 'status', OLD."status", 'status_entered_at', OLD."status_entered_at"), NULL, written, written);
  END IF;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql SECURITY DEFINER SET search_path = $fn$ || path || ', pg_temp';
END
$pin$;

CREATE TRIGGER trg_project_changes
  AFTER INSERT OR UPDATE OR DELETE ON project
  FOR EACH ROW EXECUTE FUNCTION project_changes();

DO $pin$
DECLARE
  path text;
BEGIN
  -- The function runs with its owner's rights, on the schemas this
  -- statement is applied with and pg_temp last, never on its caller's
  -- search_path (D103).
  SELECT pg_catalog.string_agg(pg_catalog.quote_ident(s.name), ', ' ORDER BY s.at) INTO path
  FROM pg_catalog.unnest(pg_catalog.current_schemas(false)) WITH ORDINALITY AS s(name, at)
  WHERE pg_catalog.left(s.name, 7) <> 'pg_temp';
  IF path IS NULL THEN
    RAISE EXCEPTION 'the search_path names no schema to create the function in';
  END IF;
  EXECUTE $fn$CREATE OR REPLACE FUNCTION "task_changes"() RETURNS trigger AS $$
DECLARE
  written pg_catalog.timestamptz := pg_catalog.clock_timestamp();
BEGIN
  -- Writes a message of TaskChange for each write of a row of task
  -- its behaviors hear, whoever makes it (D103).
  IF TG_RELID IS DISTINCT FROM pg_catalog.to_regclass('"task"') THEN
    RAISE EXCEPTION 'task_changes is the trigger function of task alone, not of %.%', TG_TABLE_SCHEMA, TG_TABLE_NAME
      USING ERRCODE = 'insufficient_privilege';
  END IF;
  IF TG_OP OPERATOR(pg_catalog.=) 'UPDATE' AND NOT (OLD."title" IS DISTINCT FROM NEW."title" OR OLD."priority" IS DISTINCT FROM NEW."priority" OR OLD."project_id" IS DISTINCT FROM NEW."project_id" OR OLD."status" IS DISTINCT FROM NEW."status" OR OLD."status_entered_at" IS DISTINCT FROM NEW."status_entered_at") THEN
    RETURN NULL;
  END IF;
  IF TG_OP OPERATOR(pg_catalog.=) 'INSERT' THEN
    INSERT INTO "task_change_queue" ("row_key", "write", "at", "before", "after", "due_at", "created_at")
    VALUES (NEW."id", 'insert', pg_catalog.floor(extract(epoch FROM written) OPERATOR(pg_catalog.*) 1000)::bigint, NULL, pg_catalog.jsonb_build_object('title', NEW."title", 'priority', NEW."priority", 'project_id', NEW."project_id", 'status', NEW."status", 'status_entered_at', NEW."status_entered_at"), written, written);
  ELSIF TG_OP OPERATOR(pg_catalog.=) 'UPDATE' THEN
    INSERT INTO "task_change_queue" ("row_key", "write", "at", "before", "after", "due_at", "created_at")
    VALUES (NEW."id", 'update', pg_catalog.floor(extract(epoch FROM written) OPERATOR(pg_catalog.*) 1000)::bigint, pg_catalog.jsonb_build_object('title', OLD."title", 'priority', OLD."priority", 'project_id', OLD."project_id", 'status', OLD."status", 'status_entered_at', OLD."status_entered_at"), pg_catalog.jsonb_build_object('title', NEW."title", 'priority', NEW."priority", 'project_id', NEW."project_id", 'status', NEW."status", 'status_entered_at', NEW."status_entered_at"), written, written);
  ELSE
    INSERT INTO "task_change_queue" ("row_key", "write", "at", "before", "after", "due_at", "created_at")
    VALUES (OLD."id", 'delete', pg_catalog.floor(extract(epoch FROM written) OPERATOR(pg_catalog.*) 1000)::bigint, pg_catalog.jsonb_build_object('title', OLD."title", 'priority', OLD."priority", 'project_id', OLD."project_id", 'status', OLD."status", 'status_entered_at', OLD."status_entered_at"), NULL, written, written);
  END IF;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql SECURITY DEFINER SET search_path = $fn$ || path || ', pg_temp';
END
$pin$;

CREATE TRIGGER trg_task_changes
  AFTER INSERT OR UPDATE OR DELETE ON task
  FOR EACH ROW EXECUTE FUNCTION task_changes();

-- Create the behavior wake table of the database when it is missing, the
-- function a worker settles a drained queue's row with, and the trigger
-- that lowers a queue's row when a message of it is written ready (#1095)
DO $wake$
DECLARE
  path text;
BEGIN
  -- The wake table is the database's: every schema whose behaviors it
  -- wakes shares it, so it is created when it is missing and never dropped
  -- (#1095).
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtext('behavior_wake'), 0);
  IF pg_catalog.to_regnamespace('"coordination"') IS NULL THEN
    CREATE SCHEMA "coordination";
  END IF;
  IF pg_catalog.to_regclass('"coordination"."behavior_wake"') IS NULL THEN
    CREATE TABLE "coordination"."behavior_wake" (
      schema_name TEXT NOT NULL,
      queue_name TEXT NOT NULL,
      next_due_at TIMESTAMPTZ NOT NULL,
      updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
      PRIMARY KEY (schema_name, queue_name)
    );
    CREATE INDEX "behavior_wake_next_due_at" ON "coordination"."behavior_wake" (next_due_at);
  END IF;
  -- The settle function reads this schema's queues on the schemas this
  -- statement is applied with and pg_temp last, never on its caller's
  -- search_path.
  SELECT pg_catalog.string_agg(pg_catalog.quote_ident(s.name), ', ' ORDER BY s.at) INTO path
  FROM pg_catalog.unnest(pg_catalog.current_schemas(false)) WITH ORDINALITY AS s(name, at)
  WHERE pg_catalog.left(s.name, 7) <> 'pg_temp';
  IF path IS NULL THEN
    RAISE EXCEPTION 'the search_path names no schema to create the function in';
  END IF;
  EXECUTE $fn$CREATE OR REPLACE FUNCTION "behavior_wake_settle"(queue pg_catalog.text) RETURNS pg_catalog.timestamptz AS $$
DECLARE
  own pg_catalog.text := pg_catalog.current_schema();
  held pg_catalog.timestamptz;
  pending pg_catalog.timestamptz;
BEGIN
  -- Moves the row of one of this schema's behavior queues in
  -- "coordination"."behavior_wake" to the earliest time a message of it is due
  -- again, once a worker has drained it (#1095). It answers that time,
  -- or NULL for a row a writer holds or that is not there, which it leaves.
  IF queue IS NULL OR NOT (queue OPERATOR(pg_catalog.=) 'cycle_change_queue' OR queue OPERATOR(pg_catalog.=) 'cycle_deadline_queue' OR queue OPERATOR(pg_catalog.=) 'project_change_queue' OR queue OPERATOR(pg_catalog.=) 'task_change_queue') THEN
    RAISE EXCEPTION '% is no behavior queue of %', queue, own USING ERRCODE = 'invalid_parameter_value';
  END IF;
  -- It reads the queue after it locks the row, which only a statement of
  -- its own snapshot sees.
  IF pg_catalog.current_setting('transaction_isolation') OPERATOR(pg_catalog.<>) 'read committed' THEN
    RAISE EXCEPTION 'a settle runs in a read committed transaction' USING ERRCODE = 'feature_not_supported';
  END IF;
  SELECT w.next_due_at INTO held FROM "coordination"."behavior_wake" AS w
    WHERE w.schema_name OPERATOR(pg_catalog.=) own AND w.queue_name OPERATOR(pg_catalog.=) queue
    FOR UPDATE SKIP LOCKED;
  IF NOT FOUND THEN
    RETURN NULL;
  END IF;
  EXECUTE pg_catalog.format('SELECT pg_catalog.min(m.at) FROM (SELECT pg_catalog.min("due_at") AS at FROM %1$I WHERE "state" OPERATOR(pg_catalog.=) ''ready'' UNION ALL SELECT pg_catalog.min("claim_expires_at") FROM %1$I WHERE "state" OPERATOR(pg_catalog.=) ''claimed'') AS m', queue) INTO pending;
  pending := COALESCE(pending, 'infinity'::pg_catalog.timestamptz);
  UPDATE "coordination"."behavior_wake" AS w SET next_due_at = pending, updated_at = pg_catalog.clock_timestamp()
    WHERE w.schema_name OPERATOR(pg_catalog.=) own AND w.queue_name OPERATOR(pg_catalog.=) queue;
  RETURN pending;
END;
$$ LANGUAGE plpgsql SET search_path = $fn$ || path || ', pg_temp';
END
$wake$;

CREATE OR REPLACE FUNCTION "behavior_wake_arm"() RETURNS trigger AS $$
BEGIN
  -- Lowers the row of the written queue in "coordination"."behavior_wake" to the message's
  -- due time, in the writer's transaction, at its commit (#1095). The row
  -- is the queue's own schema's, the table's, whatever the search_path.
  -- A row that is already as early is left, locked FOR KEY SHARE, which
  -- writers share and a settle does not pass.
  PERFORM 1 FROM "coordination"."behavior_wake" AS w
    WHERE w.schema_name = TG_TABLE_SCHEMA::pg_catalog.text AND w.queue_name = TG_TABLE_NAME::pg_catalog.text
      AND w.next_due_at <= NEW."due_at"
    FOR KEY SHARE;
  IF FOUND THEN
    RETURN NULL;
  END IF;
  -- A row that is later, or missing, is lowered under the schema's lock,
  -- so writers of two queues take their rows in one order.
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtext('behavior_wake'), pg_catalog.hashtext(TG_TABLE_SCHEMA::pg_catalog.text));
  INSERT INTO "coordination"."behavior_wake" AS w (schema_name, queue_name, next_due_at)
  VALUES (TG_TABLE_SCHEMA::pg_catalog.text, TG_TABLE_NAME::pg_catalog.text, NEW."due_at")
  ON CONFLICT (schema_name, queue_name) DO UPDATE
    SET next_due_at = EXCLUDED.next_due_at, updated_at = pg_catalog.clock_timestamp()
    WHERE w.next_due_at > EXCLUDED.next_due_at;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE CONSTRAINT TRIGGER "trg_cycle_change_queue_wake"
  AFTER INSERT OR UPDATE ON "cycle_change_queue"
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW WHEN (NEW."state" = 'ready') EXECUTE FUNCTION "behavior_wake_arm"();

CREATE CONSTRAINT TRIGGER "trg_cycle_deadline_queue_wake"
  AFTER INSERT OR UPDATE ON "cycle_deadline_queue"
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW WHEN (NEW."state" = 'ready') EXECUTE FUNCTION "behavior_wake_arm"();

CREATE CONSTRAINT TRIGGER "trg_project_change_queue_wake"
  AFTER INSERT OR UPDATE ON "project_change_queue"
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW WHEN (NEW."state" = 'ready') EXECUTE FUNCTION "behavior_wake_arm"();

CREATE CONSTRAINT TRIGGER "trg_task_change_queue_wake"
  AFTER INSERT OR UPDATE ON "task_change_queue"
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW WHEN (NEW."state" = 'ready') EXECUTE FUNCTION "behavior_wake_arm"();
