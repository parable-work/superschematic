package sqlutil

// SQLiteNewUUID is an expression of a new version 4 UUID on SQLite, in its
// lowercase string form, the form the schema runtime reads: 122 random
// bits, the version nibble 4, and the variant bits 10. It is a UUID
// column's default in the SQLite model, and what a raise trigger gives its
// step's event as its id (#824), where Postgres has gen_random_uuid().
const SQLiteNewUUID = "(lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || " +
	"substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || " +
	"substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6))))"

// PostgresNewUUIDv7 is an expression of a new version 7 UUID (RFC 9562) on
// Postgres: the milliseconds since 1970 in its first 48 bits, the version
// nibble 7, and the random and variant bits of a version 4 UUID. It is the
// default of an AutoGenerate<T, { version: 7 }> column on every Postgres,
// one with the built-in uuidv7() among them, so one DDL and one plan serve
// all.
const PostgresNewUUIDv7 = "encode(set_bit(set_bit(overlay(uuid_send(gen_random_uuid()) " +
	"PLACING substring(int8send(floor(extract(epoch FROM clock_timestamp()) * 1000)::bigint) FROM 3) " +
	"FROM 1 FOR 6), 52, 1), 53, 1), 'hex')::uuid"

// SQLiteNewUUIDv7 is PostgresNewUUIDv7 on SQLite, in SQLiteNewUUID's string
// form. 'now' is one moment for a whole statement there.
const SQLiteNewUUIDv7 = "(substr(" + sqliteMilliseconds + ", 1, 8) || '-' || substr(" + sqliteMilliseconds + ", 9) || '-7' || " +
	"lower(substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || " +
	"substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6))))"

const sqliteMilliseconds = "printf('%012x', CAST(strftime('%s', 'now') AS INTEGER) * 1000 + CAST(substr(strftime('%f', 'now'), 4) AS INTEGER))"
