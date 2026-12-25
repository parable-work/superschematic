CREATE TABLE workspace (id UUID PRIMARY KEY, name TEXT NOT NULL, lead_id UUID);
CREATE TABLE task (task_id UUID PRIMARY KEY, workspace_id UUID NOT NULL REFERENCES workspace(id));
ALTER TABLE workspace ADD FOREIGN KEY (lead_id) REFERENCES task(task_id);
CREATE TABLE step (id UUID PRIMARY KEY, task_id UUID NOT NULL REFERENCES task(task_id));
CREATE TABLE step_history (history_id SERIAL PRIMARY KEY, id UUID NOT NULL);
CREATE TABLE receipt (id UUID PRIMARY KEY, workspace_id UUID REFERENCES workspace(id), payer TEXT);
CREATE TABLE link (target_table TEXT NOT NULL, target_key TEXT NOT NULL);
CREATE TYPE erasure_stage AS ENUM ('submitted', 'inventoried', 'approved', 'fenced', 'drained', 'purging', 'verifying', 'deleted', 'aborted');
CREATE TABLE erasure_request (
  id UUID PRIMARY KEY, root_type TEXT NOT NULL, root_id UUID NOT NULL, stage erasure_stage NOT NULL,
  requested_by UUID, mediating_actor UUID, inventory_digest TEXT, approved_by UUID, approved_at TIMESTAMPTZ,
  lease_holder TEXT, lease_generation BIGINT NOT NULL, lease_expires_at TIMESTAMPTZ, diagnostic TEXT, fence_writers TEXT,
  created_at TIMESTAMPTZ NOT NULL, updated_at TIMESTAMPTZ NOT NULL, aborted_at TIMESTAMPTZ, completed_at TIMESTAMPTZ);
CREATE UNIQUE INDEX one_active_erasure ON erasure_request (root_type, root_id) WHERE stage NOT IN ('aborted', 'deleted');
CREATE TABLE erasure_manifest_chunk (
  id UUID PRIMARY KEY, request_id UUID NOT NULL REFERENCES erasure_request(id), store_kind TEXT NOT NULL, chunk_seq BIGINT NOT NULL,
  payload JSONB NOT NULL, chunk_digest TEXT NOT NULL, purged_at TIMESTAMPTZ, created_at TIMESTAMPTZ NOT NULL,
  UNIQUE (request_id, store_kind, chunk_seq));
CREATE TABLE serving_write_lease (
  id UUID PRIMARY KEY, root_type TEXT NOT NULL, root_id UUID NOT NULL, operation TEXT NOT NULL, holder TEXT NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL, released_at TIMESTAMPTZ, created_at TIMESTAMPTZ NOT NULL);
CREATE FUNCTION fence() RETURNS trigger AS $$ BEGIN
  IF current_setting('app.erasure_bypass', true) IS DISTINCT FROM 'on' AND EXISTS (SELECT 1 FROM erasure_request WHERE stage IN ('fenced', 'drained', 'purging', 'verifying')) THEN
    RAISE EXCEPTION 'root_fenced' USING ERRCODE = 'SSE01';
  END IF;
  IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
  RETURN NEW;
END $$ LANGUAGE plpgsql;
CREATE TRIGGER step_fence BEFORE INSERT OR UPDATE OR DELETE ON step FOR EACH ROW EXECUTE FUNCTION fence();
