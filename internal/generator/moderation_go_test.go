package generator

import (
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// moderationAPI is the API over moderationDB whose posts, keyed by a UUID,
// and topics, keyed by a text, callers report and moderators act on (#931).
const (
	moderationAPI = "fixture-moderation-api"
	moderationDB  = "fixture-moderation-db"
)

//go:embed testdata/moderation_go.go
var moderationGoTest string

// moderationCases are the cases testdata/moderation_go.go and
// testdata/moderation_rust.rs run, by name: the TypeScript server's
// (tsrestgen's moderation_runtime.test.ts).
var moderationCases = []string{
	"a post is reported by the id its route carries",
	"the queue lists a reported post as it is declared",
	"a ban by the post's id holds its author",
	"a removal by the post's id masks it to its readers",
	"a decision resolves the reports it names, by the ids the queue carries",
	"a decision resolves a report that holds the post's id hyphenated",
	"a timeout says when it ends, and an escalation names its message",
	"a topic keyed by a text is reported, listed and removed by it",
	"the queue is read a page at a time",
}

// TestGoModerationEndToEnd compiles moderationAPI's Go server and serves it
// over its database on Postgres, in a schema of its own: the routes
// @moderationOperations adds (#931). It skips without the database and in
// -short mode.
func TestGoModerationEndToEnd(t *testing.T) {
	if os.Getenv(behaviorServerDatabaseEnv) == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Go server's moderation against Postgres")
	}
	runGoModeration(t, "postgres")
}

// TestGoModerationEndToEndOnSQLite is TestGoModerationEndToEnd over a SQLite
// file, which needs no database server.
func TestGoModerationEndToEndOnSQLite(t *testing.T) {
	runGoModeration(t, "sqlite")
}

func runGoModeration(t *testing.T, dialect string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the generated Go server's moderation in -short mode")
	}
	apiDir := APIDir(buildServed(t, moderationDB, moderationAPI, dialect, "GO", ""), moderationAPI)
	if err := os.WriteFile(filepath.Join(apiDir, "moderation_test.go"), []byte(moderationGoTest), 0o644); err != nil {
		t.Fatal(err)
	}
	var out []byte
	for _, args := range [][]string{{"mod", "tidy"}, {"vet", "./..."}, {"test", "-count=1", "-v", "-run", "^TestModeration$", "./..."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		cmd.Env = append(cmd.Environ(), "CGO_LDFLAGS="+archiveLDFlags(t), "MODERATION_DIALECT="+dialect)
		var err error
		if out, err = cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	for _, name := range moderationCases {
		if want := "--- PASS: TestModeration/" + strings.ReplaceAll(name, " ", "_") + " ("; !strings.Contains(string(out), want) {
			t.Errorf("the generated module's test did not pass %q:\n%s", name, out)
		}
	}
}
