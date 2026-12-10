-- Generated PostgreSQL DDL for schema: shop-db
-- This file is auto-generated. Do not edit manually.
-- It is the migration plan from an empty database to model a4afc8d3dfacd8bb3f34d2d3d378b91695fb77eab70e19362e863369239a92c0.

CREATE EXTENSION IF NOT EXISTS pgcrypto;

CREATE TABLE "order" (
  id UUID DEFAULT gen_random_uuid() NOT NULL,
  total DOUBLE PRECISION NOT NULL,
  status TEXT NOT NULL,
  paid BOOLEAN,
  card_number TEXT NOT NULL,
  note TEXT,
  _version BIGINT DEFAULT 1 NOT NULL,
  CONSTRAINT order_pkey PRIMARY KEY (id)
);
COMMENT ON TABLE "order" IS 'Generated from schema type: Order';

CREATE TABLE order_history (
  history_id UUID DEFAULT gen_random_uuid() NOT NULL,
  id UUID NOT NULL,
  _version BIGINT NOT NULL,
  operation TEXT NOT NULL,
  "data" JSONB NOT NULL,
  recorded_at TIMESTAMPTZ DEFAULT clock_timestamp() NOT NULL,
  CONSTRAINT order_history_pkey PRIMARY KEY (history_id)
);
COMMENT ON TABLE order_history IS 'Version history for order';

CREATE TABLE order_placed_queue (
  id UUID DEFAULT gen_random_uuid() NOT NULL,
  order_id UUID NOT NULL,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT order_placed_queue_pkey PRIMARY KEY (id)
);
COMMENT ON TABLE order_placed_queue IS 'Messages of the queue OrderPlaced, one row each.';

CREATE INDEX idx_order_history_id_recorded ON order_history USING BTREE (id, recorded_at);

CREATE UNIQUE INDEX uq_order_history_id_version ON order_history USING BTREE (id, _version);

CREATE INDEX idx_order_placed_queue_claim_expires_at ON order_placed_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_order_placed_queue_due_at ON order_placed_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_order_placed_queue_updated_at ON order_placed_queue USING BTREE (updated_at) WHERE state = 'done';

CREATE OR REPLACE FUNCTION order_capture_history() RETURNS trigger AS $$
BEGIN
  IF (TG_WHEN = 'BEFORE') THEN
    -- BEFORE UPDATE: the stored row takes the next version.
    NEW._version := OLD._version + 1;
    RETURN NEW;
  END IF;
  IF (TG_OP = 'DELETE') THEN
    -- Tombstone at OLD._version + 1: keeps (key, _version) strictly monotonic so
    -- the unique history index holds and the latest history row for a deleted key
    -- is the DELETE. The data payload is the pre-delete image at the tombstone's
    -- version.
    INSERT INTO order_history (id, _version, operation, data)
    VALUES (
      OLD.id,
      OLD._version + 1,
      'DELETE',
      pg_catalog.to_jsonb(OLD) || pg_catalog.jsonb_build_object(
        '_version', OLD._version + 1
      )
    );
    RETURN OLD;
  END IF;
  -- AFTER INSERT OR UPDATE: record the row as stored, so an INSERT ... ON
  -- CONFLICT DO UPDATE records the one UPDATE it made.
  INSERT INTO order_history (id, _version, operation, data)
  VALUES (NEW.id, NEW._version, TG_OP, pg_catalog.to_jsonb(NEW));
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_order_bump_version
  BEFORE UPDATE ON "order"
  FOR EACH ROW EXECUTE FUNCTION order_capture_history();

CREATE TRIGGER trg_order_capture_history_delete
  AFTER DELETE ON "order"
  FOR EACH ROW EXECUTE FUNCTION order_capture_history();

CREATE TRIGGER trg_order_capture_history_write
  AFTER INSERT OR UPDATE ON "order"
  FOR EACH ROW EXECUTE FUNCTION order_capture_history();
