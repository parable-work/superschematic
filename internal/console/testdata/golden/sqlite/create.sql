-- Generated SQLite DDL for schema: shop-db
-- This file is auto-generated. Do not edit manually.
-- It is the migration plan from an empty database to model f55a89c0cda365c699f9cedca1438c2044f22b186afac81978f42fc6bc0cc7e7.

CREATE TABLE "order" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "total" REAL NOT NULL,
  "status" TEXT NOT NULL,
  "paid" INTEGER,
  "card_number" TEXT NOT NULL,
  "note" TEXT,
  "_version" INTEGER DEFAULT 1 NOT NULL,
  PRIMARY KEY ("id")
);

CREATE TABLE "order_history" (
  "history_id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "id" TEXT NOT NULL,
  "_version" INTEGER NOT NULL,
  "operation" TEXT NOT NULL,
  "data" TEXT NOT NULL,
  "recorded_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("history_id")
);

CREATE TABLE "order_placed_queue" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "order_id" TEXT NOT NULL,
  "state" TEXT DEFAULT 'ready' NOT NULL,
  "attempts" INTEGER DEFAULT 0 NOT NULL,
  "due_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "claim_expires_at" TEXT,
  "claim_token" TEXT,
  "last_error" TEXT,
  "traceparent" TEXT,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("id")
);

CREATE INDEX "idx_order_history_id_recorded" ON "order_history" ("id", "recorded_at");

CREATE UNIQUE INDEX "uq_order_history_id_version" ON "order_history" ("id", "_version");

CREATE INDEX "idx_order_placed_queue_claim_expires_at" ON "order_placed_queue" ("claim_expires_at") WHERE state = 'claimed';

CREATE INDEX "idx_order_placed_queue_due_at" ON "order_placed_queue" ("due_at") WHERE state = 'ready';

CREATE INDEX "idx_order_placed_queue_updated_at" ON "order_placed_queue" ("updated_at") WHERE state = 'done';

CREATE TRIGGER "trg_order_bump_version" AFTER UPDATE ON "order" FOR EACH ROW WHEN NEW._version = OLD._version BEGIN UPDATE "order" SET _version = OLD._version + 1 WHERE rowid = NEW.rowid; END;

CREATE TRIGGER "trg_order_capture_history_delete" AFTER DELETE ON "order" FOR EACH ROW
BEGIN
  INSERT INTO "order_history" ("id", _version, operation, data) VALUES (OLD."id", OLD._version + 1, 'DELETE', json_object('id', OLD."id", 'total', OLD."total", 'status', OLD."status", 'paid', OLD."paid", 'card_number', OLD."card_number", 'note', OLD."note", '_version', OLD._version + 1));
END;

CREATE TRIGGER "trg_order_capture_history_write_insert" AFTER INSERT ON "order" FOR EACH ROW
BEGIN
  INSERT INTO "order_history" ("id", _version, operation, data) SELECT "id", _version, 'INSERT', json_object('id', "id", 'total', "total", 'status', "status", 'paid', "paid", 'card_number', "card_number", 'note', "note", '_version', "_version") FROM "order" WHERE rowid = NEW.rowid;
END;

CREATE TRIGGER "trg_order_capture_history_write_update" AFTER UPDATE ON "order" FOR EACH ROW WHEN NEW._version IS NOT OLD._version
BEGIN
  INSERT INTO "order_history" ("id", _version, operation, data) SELECT "id", _version, 'UPDATE', json_object('id', "id", 'total', "total", 'status', "status", 'paid', "paid", 'card_number', "card_number", 'note', "note", '_version', "_version") FROM "order" WHERE rowid = NEW.rowid;
END;
