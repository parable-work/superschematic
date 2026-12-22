package generator

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/richtypetest"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// richTypeBuild builds the RichText fixture (#1348) into outputRoot, its
// API in language and its database with dialect listed first, which the
// API's server then runs on.
func richTypeBuild(t *testing.T, outputRoot, language, dialect string) {
	t.Helper()
	configure := func(service string, cfg *schemaconfig.SchemaConfig) {
		if service == richtypetest.API {
			cfg.Outputs["api"] = map[string]any{"enabled": true, "language": language}
			return
		}
		dialects := []any{"postgres", "sqlite"}
		if dialect == "sqlite" {
			dialects = []any{"sqlite", "postgres"}
		}
		cfg.Outputs["sql"] = map[string]any{"dialects": dialects}
	}
	for _, service := range []string{richtypetest.DB, richtypetest.API} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		configure(service, cfg)
		if _, err := Run(schema, cfg, Options{
			OutputRoot: outputRoot,
			Paths:      testpaths.Local(t),
			Naming:     naming.Default(),
			Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			LoadDependency: func(name string) (*ir.Schema, error) {
				return loader.LoadService(filepath.Join(tsFixtures, name))
			},
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				_, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, name))
				if err != nil {
					return nil, false
				}
				configure(name, cfg)
				return cfg, true
			},
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}
}

// richTypeEnv is the environment of a server of outputRoot's build on
// dialect, and skips the test on Postgres without the database.
func richTypeEnv(t *testing.T, outputRoot, language, dialect string) []string {
	t.Helper()
	dir := SQLDir(outputRoot, richtypetest.DB)
	if dialect == "sqlite" {
		return richtypetest.SQLite(t, filepath.Join(dir, SQLiteSubdir, "create.sql"))
	}
	return richtypetest.Postgres(t, os.Getenv(behaviorServerDatabaseEnv), "rich_type_"+strings.ToLower(language), filepath.Join(dir, "create.sql"))
}

// richTypeDialects runs a subtest on each dialect, Postgres where
// behaviorServerDatabaseEnv names one.
func richTypeDialects(t *testing.T, run func(t *testing.T, dialect string)) {
	if testing.Short() {
		t.Skip("skipping the generated servers' documents in -short mode")
	}
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			if dialect == "postgres" && os.Getenv(behaviorServerDatabaseEnv) == "" {
				t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated server's documents against Postgres")
			}
			run(t, dialect)
		})
	}
}

// TestRichTypeGoServer runs richtypetest.Scenario against the generated Go
// server of fixture-rich-type-api on each dialect, and the Go repository's
// own refusal of a document its field may not hold (#1348).
func TestRichTypeGoServer(t *testing.T) {
	richTypeDialects(t, func(t *testing.T, dialect string) {
		outputRoot := t.TempDir()
		richTypeBuild(t, outputRoot, APILanguageGo, dialect)
		apiDir := APIDir(outputRoot, richtypetest.API)
		if err := os.MkdirAll(filepath.Join(apiDir, "cmd", "pages"), 0o755); err != nil {
			t.Fatal(err)
		}
		open, driver := richTypeGoPostgres, "github.com/jackc/pgx/v5"
		if dialect == "sqlite" {
			open, driver = richTypeGoSQLite, "modernc.org/sqlite"
		}
		for name, content := range map[string]string{"main.go": richTypeGoServer, "open.go": open} {
			if err := os.WriteFile(filepath.Join(apiDir, "cmd", "pages", name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		steps := [][]string{{"mod", "tidy"}, {"vet", "./..."}, {"build", "-o", "pages", "./cmd/pages"}}
		if driver == "modernc.org/sqlite" {
			steps = append([][]string{{"mod", "edit", "-require=" + driver + "@" + sqliteDriverVersion}}, steps...)
		}
		for _, args := range steps {
			cmd := exec.Command("go", args...)
			cmd.Dir = apiDir
			cmd.Env = append(cmd.Environ(), "CGO_LDFLAGS="+archiveLDFlags(t))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("go %s in the generated API module: %v\n%s", strings.Join(args, " "), err, out)
			}
		}
		server := exec.Command(filepath.Join(apiDir, "pages"))
		server.Env = append(os.Environ(), richTypeEnv(t, outputRoot, APILanguageGo, dialect)...)
		richtypetest.Scenario(t, richtypetest.Start(t, server))
	})
}

// richTypeGoServer is the Go server's main: the generated routes behind an
// authenticator that takes any bearer token.
const richTypeGoServer = `package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/parable-work/superschematic/ir/richtext"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"go.uber.org/zap"

	api "example.com/schemas/api/fixture-rich-type-api"
	orm "example.com/schemas/orm/fixture-rich-type-db"
	types "example.com/schemas/types/go/fixture-rich-type-db"
)

func main() {
	ctx := context.Background()
	create, err := os.ReadFile(os.Getenv("RICH_TYPE_CREATE"))
	if err != nil {
		log.Fatal(err)
	}
	db, err := open(ctx, os.Getenv("RICH_TYPE_DATABASE"), string(create))
	if err != nil {
		log.Fatal(err)
	}
	if err := repositoryRefuses(ctx, db); err != nil {
		log.Fatal(err)
	}
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if subject, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
				r = r.WithContext(session.ContextWithPrincipalID(r.Context(), subject))
			}
			next.ServeHTTP(w, r)
		})
	})
	if err := api.RegisterRoutes(router, api.Config{DB: db, Logger: zap.NewNop()}); err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("listening on http://%s\n", listener.Addr())
	log.Fatal(http.Serve(listener, router))
}

// repositoryRefuses: a write through the repository is held to the
// document's rules too, and its typed blocks read back.
func repositoryRefuses(ctx context.Context, db orm.DatabaseInterface) error {
	memos := db.GetMemoRepository()
	bad := types.RichText(` + "`" + `{"type":"doc","content":[{"type":"nope"}]}` + "`" + `)
	var refused *richtext.Error
	if _, err := memos.CreateOne(ctx, &types.Memo{Title: "Bad", Body: bad}); !errors.As(err, &refused) || refused.Field != "body" {
		return fmt.Errorf("a create of a bad document: %v", err)
	}
	if _, err := memos.CreateOne(ctx, &types.Memo{Title: "None"}); err == nil {
		return errors.New("a create with no body wrote")
	}

	card, err := richtext.Block("InvoiceCard", types.InvoiceCard{Invoice: "i7"})
	if err != nil {
		return err
	}
	document, err := richtext.New(card)
	if err != nil {
		return err
	}
	memo, err := memos.CreateOne(ctx, &types.Memo{Title: "Typed", Body: document})
	if err != nil {
		return err
	}
	if _, err := memos.UpdateOne(ctx, *memo.Id, &orm.MemoUpdate{Summary: &bad}); !errors.As(err, &refused) || refused.Field != "summary" {
		return fmt.Errorf("an update to a bad document: %v", err)
	}
	root, err := memo.Body.Decode()
	if err != nil {
		return err
	}
	var read types.InvoiceCard
	if err := root.Content[0].DecodeAttrs(&read); err != nil || read.Invoice != "i7" {
		return fmt.Errorf("the card reads back as %+v, %v", read, err)
	}
	if refs := memo.Body.Refs(types.MemoBodyRichText.Spec()); len(refs) != 1 || refs[0] != (richtext.Ref{Table: "Invoice", Key: "i7"}) {
		return fmt.Errorf("the document's references are %v", refs)
	}
	if memo.Summary != nil {
		return fmt.Errorf("a summary nobody wrote is %s", *memo.Summary)
	}
	return memos.DeleteOne(ctx, *memo.Id)
}
`

const richTypeGoPostgres = `package main

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	orm "example.com/schemas/orm/fixture-rich-type-db"
)

func open(ctx context.Context, url, create string) (orm.DatabaseInterface, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if _, err := pool.Exec(ctx, create); err != nil {
		return nil, err
	}
	return orm.ConnectWithPool(pool)
}
`

const richTypeGoSQLite = `package main

import (
	"context"
	"database/sql"

	_ "modernc.org/sqlite"

	orm "example.com/schemas/orm/fixture-rich-type-db"
)

func open(ctx context.Context, path, create string) (orm.DatabaseInterface, error) {
	raw, err := sql.Open("sqlite", orm.SQLiteDSN(path))
	if err != nil {
		return nil, err
	}
	if _, err := raw.ExecContext(ctx, create); err != nil {
		return nil, err
	}
	return orm.OpenSQLite(ctx, raw)
}
`
