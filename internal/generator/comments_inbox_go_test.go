package generator

import (
	_ "embed"
	"testing"
)

//go:embed testdata/comments_inbox_go.go
var commentsInboxGoTest string

// commentsInboxGoCases are the cases testdata/comments_inbox_go.go runs: a
// table's conversation in the notifier's inbox (#713) in the Go
// repositories and the HTTP runtime's notify package, the TypeScript
// repositories' cases (tsgen's commentsInboxCases).
var commentsInboxGoCases = []string{
	"a mention reaches the mentioned principal's inbox, and a principal who cannot read the row is not notified",
	"a reply reaches the thread's followers, a follower it mentions once, and never its author",
	"markRead clears a reader's unread, and follow turns a thread's replies on and off",
	"a message posted for a sender over a channel records its via and its for",
}

// TestGoCommentsInboxEndToEnd generates fixture-comments-inbox-db's Go
// types and ORM (#713), writes testdata/comments_inbox_go.go into the
// ORM's module, which requires the HTTP runtime for its notify package,
// and runs it, after go vet, on a SQLite file with the build's SQLite DDL
// applied and, when behaviorServerDatabaseEnv is set, on Postgres in a
// schema of its own with create.sql applied: a ticket's Comments emits its
// mentions and replies, the table's event queue hands each to the notifier,
// whose routes reach the subjects the events name who may read the ticket;
// markRead, follow and View run on the table; and a message posted as an
// agent for a party over SMS records its for and its via. Every case of
// commentsInboxGoCases must pass on SQLite, and on Postgres too with both
// answering alike. It skips in -short mode.
func TestGoCommentsInboxEndToEnd(t *testing.T) {
	runOnSQLite(t, sqliteGoRun{
		db:     "fixture-comments-inbox-db",
		name:   "comments_inbox",
		source: commentsInboxGoTest,
		test:   "TestCommentsInbox",
		env:    "COMMENTS_TEST_DATABASE_URL",
		cases:  commentsInboxGoCases,
	})
}
