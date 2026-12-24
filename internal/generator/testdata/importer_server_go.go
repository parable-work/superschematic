// The generated Go server of fixture-importer-api (#820) as
// internal/importtest drives it: the API's routes, and the routes under
// /test its cases reach behind them with. CREATE_SQL is the database's
// create.sql, and DATABASE_URL a Postgres database, or SQLITE_FILE a file.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	api "example.com/schemas/api/fixture-importer-api"
	types "example.com/schemas/types/go/fixture-importer-api"
	"github.com/parable-work/superschematic/runtime/http/go/bucket"
	"github.com/parable-work/superschematic/runtime/http/go/importer"
	"github.com/parable-work/superschematic/runtime/http/go/middleware"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

type object = map[string]any

// people is what a person holds now in place of what their header says: a
// []string, nil for one no one can look up, a string for the code of one who
// may not go on.
var people sync.Map

func authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Test ")
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		subject, held, _ := strings.Cut(token, ":")
		caller := session.Caller{Kind: access.KindUser}
		if extra := r.Header.Get("X-Test-Principal"); extra != "" {
			if err := json.Unmarshal([]byte(extra), &caller); err != nil {
				http.Error(w, err.Error(), http.StatusTeapot)
				return
			}
		}
		caller.Subject = subject
		permissions := []string{}
		if held != "" {
			permissions = strings.Split(held, ",")
		}
		ctx := session.ContextWithCaller(r.Context(), caller)
		ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "test", Permissions: permissions}})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func person(_ context.Context, caller importer.Caller) (*importer.Person, error) {
	now, ok := people.Load(caller.Subject)
	if !ok {
		return &importer.Person{Permissions: caller.Permissions}, nil
	}
	switch now := now.(type) {
	case []string:
		return &importer.Person{Permissions: now}, nil
	case string:
		return nil, &importer.Stop{Code: now, Detail: "The person who started the import may not go on"}
	}
	return nil, nil
}

func answer(w http.ResponseWriter, body any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		body = object{"error": err.Error()}
	}
	_ = json.NewEncoder(w).Encode(body)
}

var reads = regexp.MustCompile(`(?i)^\s*select`)

func query(ctx context.Context, db *sql.DB, text string) (any, error) {
	out := []object{}
	if !reads.MatchString(text) {
		_, err := db.ExecContext(ctx, text)
		return out, err
	}
	rows, err := db.QueryContext(ctx, text)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		values, into := make([]any, len(names)), make([]any, len(names))
		for i := range values {
			into[i] = &values[i]
		}
		if err := rows.Scan(into...); err != nil {
			return nil, err
		}
		row := object{}
		for i, name := range names {
			switch value := values[i].(type) {
			case []byte:
				values[i] = string(value)
			case time.Time:
				values[i] = value.UTC()
			}
			row[name] = values[i]
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// request is the body of a route under /test.
type request struct {
	Text    string
	Subject string
	Now     json.RawMessage
	Last    bool
	Workers int
	Message struct {
		ImportID types.IdentityUUID
		Part     float64
	}
}

func run(ctx context.Context) error {
	ddl, err := os.ReadFile(os.Getenv("CREATE_SQL"))
	if err != nil {
		return err
	}
	db, raw, end, err := openDatabase(ctx, string(ddl))
	if err != nil {
		return err
	}
	defer end()

	// What the server logs is on its standard error, which a test that fails
	// prints.
	logger, err := zap.NewDevelopment()
	if err != nil {
		return err
	}
	files := bucket.NewMemory("files")
	deps := api.Deps{DB: db, FixtureImporterFiles: files, Logger: zap.NewNop()}
	implementations := api.Implementations{ImportPerson: person}
	imports, err := api.NewImports(deps, db, implementations)
	if err != nil {
		return err
	}
	router := chi.NewRouter()
	router.Use(middleware.Logger(logger, api.ContextWithLogger), authenticate)
	if err := api.RegisterRoutes(router, api.Config{DB: db, Imports: imports, Implementations: implementations, Logger: logger}); err != nil {
		return err
	}
	queue, err := api.RunImportsQueue(db, imports)
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.Handle("/", router)
	post := func(path string, run func(ctx context.Context, body request) (any, error)) {
		mux.HandleFunc("POST /test/"+path, func(w http.ResponseWriter, r *http.Request) {
			var body request
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				answer(w, nil, err)
				return
			}
			out, err := run(r.Context(), body)
			answer(w, out, err)
		})
	}
	post("sql", func(ctx context.Context, body request) (any, error) { return query(ctx, raw, body.Text) })
	post("person", func(_ context.Context, body request) (any, error) {
		var permissions []string
		var code string
		switch {
		case body.Now == nil:
			people.Delete(body.Subject)
		case string(body.Now) == "null":
			people.Store(body.Subject, false)
		case json.Unmarshal(body.Now, &code) == nil:
			people.Store(body.Subject, code)
		case json.Unmarshal(body.Now, &permissions) == nil:
			people.Store(body.Subject, permissions)
		default:
			return nil, fmt.Errorf("now is %s", body.Now)
		}
		return object{}, nil
	})
	post("objects", func(ctx context.Context, _ request) (any, error) {
		names := []string{}
		page, err := files.List(ctx, bucket.ListOptions{})
		for _, held := range page.Objects {
			names = append(names, held.Name)
		}
		return names, err
	})
	post("prune", func(ctx context.Context, _ request) (any, error) {
		pruned, err := imports.Prune(ctx, 100)
		return object{"pruned": pruned}, err
	})
	post("handle", func(ctx context.Context, body request) (any, error) {
		if err := imports.Handle(ctx, uuid.UUID(body.Message.ImportID), int(body.Message.Part), body.Last); err != nil {
			return object{"error": err.Error()}, nil
		}
		return object{}, nil
	})
	// Settles every message that is due, workers of them at a time, and says
	// what those that failed were logged with. A claim that fails, as one does
	// that waited too long for another worker's write on SQLite, is made
	// again, as a worker makes it.
	post("drain", func(ctx context.Context, body request) (any, error) {
		var each sync.WaitGroup
		var held sync.Mutex
		failed := []string{}
		var broken error
		for range max(body.Workers, 1) {
			each.Go(func() {
				for refused := 0; ; {
					claims, err := queue.Claim(ctx, 1, queue.Lease)
					if err != nil && refused < 5 {
						refused++
						time.Sleep(100 * time.Millisecond)
						continue
					}
					refused = 0
					if err != nil || len(claims) == 0 {
						held.Lock()
						broken = errors.Join(broken, err)
						held.Unlock()
						return
					}
					claim := claims[0]
					if err = claim.Handle(ctx); err == nil {
						err = queue.Complete(ctx, claim.ID, claim.Token)
					} else {
						held.Lock()
						failed = append(failed, err.Error())
						held.Unlock()
						_, err = queue.Fail(ctx, claim.ID, claim.Token, err.Error())
					}
					held.Lock()
					broken = errors.Join(broken, err)
					held.Unlock()
				}
			})
		}
		each.Wait()
		return object{"errors": failed}, broken
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	server := &http.Server{Handler: mux}
	go func() {
		<-ctx.Done()
		ending, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ending)
	}()
	fmt.Printf("LISTENING %d\n", listener.Addr().(*net.TCPAddr).Port)
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}
