package console

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
)

// Live reads what a running environment's databases hold now. Under stack
// dev it is the local provisioner's, which runs the migration runner
// against the databases stack dev runs.
type Live interface {
	// MigrationStatus returns what `superschematic-migrate status --json`
	// prints for the DB service on its database.
	MigrationStatus(ctx context.Context, service string) ([]byte, error)
}

// MigrationStatus is a DB service's migration status, as the migration
// runner reports it (runtime/migrate/README.md, "status").
type MigrationStatus struct {
	Version  int    `json:"version"`
	Service  string `json:"service"`
	Recorded bool   `json:"recorded"`
	Dialect  string `json:"dialect,omitempty"`

	// ModelHash is the applied model's hash; empty while none is applied.
	ModelHash string `json:"modelHash,omitempty"`

	// PlanHash is the plan in progress, and PlanPhase its phase once its
	// expand steps are done: "expand" or "expanded".
	PlanHash  string `json:"planHash,omitempty"`
	PlanPhase string `json:"planPhase,omitempty"`

	UpdatedAt string `json:"updatedAt,omitempty"`

	// Steps are the logged steps of the plan in progress.
	Steps []MigrationStep `json:"steps,omitempty"`
}

// MigrationStep is one logged step of a plan in progress.
type MigrationStep struct {
	Step       int    `json:"step"`
	Phase      string `json:"phase"`
	Subject    string `json:"subject"`
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt,omitempty"`
}

// Migrations is a database's migration status, each DB service's.
type Migrations struct {
	Version  int                `json:"version"`
	Database string             `json:"database"`
	Services []ServiceMigration `json:"services"`
}

// ServiceMigration is the migration status of one DB service on its
// database.
type ServiceMigration struct {
	Service string `json:"service"`

	// Model is the hash of the model the build migrates the database to.
	Model string `json:"model"`

	// Current is true when the applied model is Model and no plan is in
	// progress.
	Current bool `json:"current"`

	// Status is what the runner reports; Error says why it could not be
	// read, in its place.
	Status *MigrationStatus `json:"status,omitempty"`
	Error  string           `json:"error,omitempty"`
}

// Error is the body of every answer that is not a 200.
type Error struct {
	Error string `json:"error"`
}

// Handler serves the console's API over env, with live reading what its
// databases hold. It answers GET alone, since the API only reads, and
// only a request addressed to a loopback host, so a page of another
// origin cannot reach it through a name it rebinds to this machine.
//
//	GET /api/environment                   the Environment
//	GET /api/deployables                   its deployables
//	GET /api/deployables/{name}            one deployable
//	GET /api/databases                     its databases and their tables
//	GET /api/databases/{name}              one database
//	GET /api/databases/{name}/migrations   each DB service's migration status
//	GET /api/queues                        its queues
//	GET /api/jobs                          its jobs
func Handler(env *Environment, live Live) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/environment", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, env)
	})
	mux.HandleFunc("GET /api/deployables", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, env.Deployables)
	})
	mux.HandleFunc("GET /api/deployables/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		for _, d := range env.Deployables {
			if d.Name == name {
				writeJSON(w, http.StatusOK, d)
				return
			}
		}
		writeError(w, http.StatusNotFound, "environment %s has no deployable %s", env.Environment, name)
	})
	mux.HandleFunc("GET /api/databases", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, env.Databases)
	})
	mux.HandleFunc("GET /api/databases/{name}", func(w http.ResponseWriter, r *http.Request) {
		if db, ok := database(w, env, r.PathValue("name")); ok {
			writeJSON(w, http.StatusOK, db)
		}
	})
	mux.HandleFunc("GET /api/databases/{name}/migrations", func(w http.ResponseWriter, r *http.Request) {
		db, ok := database(w, env, r.PathValue("name"))
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, migrations(r.Context(), live, db))
	})
	mux.HandleFunc("GET /api/queues", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, env.Queues)
	})
	mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, env.Jobs)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "the console's API has no %s", r.URL.Path)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			writeError(w, http.StatusForbidden, "the console answers a request to a loopback host, not to %q", r.Host)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeError(w, http.StatusMethodNotAllowed, "the console's API only reads: %s %s is not one of its requests", r.Method, r.URL.Path)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

// database writes a 404 when env has no database named name.
func database(w http.ResponseWriter, env *Environment, name string) (Database, bool) {
	for _, db := range env.Databases {
		if db.Name == name {
			return db, true
		}
	}
	writeError(w, http.StatusNotFound, "environment %s has no database %s", env.Environment, name)
	return Database{}, false
}

// migrations reads the migration status of each DB service db hosts. A
// service whose status cannot be read says why, and the others are still
// read.
func migrations(ctx context.Context, live Live, db Database) Migrations {
	out := Migrations{Version: Version, Database: db.Name, Services: []ServiceMigration{}}
	for _, svc := range db.Services {
		m := ServiceMigration{Service: svc.Name, Model: svc.Model}
		status, err := readStatus(ctx, live, svc.Name)
		if err != nil {
			m.Error = err.Error()
		} else {
			m.Status = status
			m.Current = status.ModelHash == svc.Model && status.PlanHash == ""
		}
		out.Services = append(out.Services, m)
	}
	return out
}

// readStatus reads the runner's status of service.
func readStatus(ctx context.Context, live Live, service string) (*MigrationStatus, error) {
	if live == nil {
		return nil, fmt.Errorf("this console reads no running database")
	}
	data, err := live.MigrationStatus(ctx, service)
	if err != nil {
		return nil, err
	}
	var status MigrationStatus
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&status); err != nil {
		return nil, fmt.Errorf("the migration runner's status of %s: %w", service, err)
	}
	switch {
	case status.Version != Version:
		return nil, fmt.Errorf("the migration runner's status of %s is version %d; this console reads version %d (is the runner older than this superschematic?)", service, status.Version, Version)
	case status.Service != service:
		return nil, fmt.Errorf("the migration runner's status is of %s, not of %s", status.Service, service)
	}
	return &status, nil
}

// loopbackHost reports whether host, a request's Host, names this machine
// by its loopback address or as localhost.
func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		writeError(w, http.StatusInternalServerError, "encode the answer: %v", err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}

func writeError(w http.ResponseWriter, code int, format string, args ...any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(Error{Error: fmt.Sprintf(format, args...)})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}
