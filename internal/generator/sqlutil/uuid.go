package sqlutil

// SQLiteNewUUID is an expression of a new version 4 UUID on SQLite, in its
// lowercase string form, the form the schema runtime reads: 122 random
// bits, the version nibble 4, and the variant bits 10. It is a UUID
// column's default in the SQLite model, and what a raise trigger gives its
// step's event as its id (#824), where Postgres has gen_random_uuid().
const SQLiteNewUUID = "(lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || " +
	"substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || " +
	"substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6))))"
