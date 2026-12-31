package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/stack/workerdconfig"
)

const workerdPostgresImplementation = `import type { Constructor } from '@schemas/notes-api-api';

export const create: Constructor = deps => ({
  notes: {
    async getNoteSummary() {
      const { rows } = await deps.db.query<{ n: number }>('SELECT count(*)::int AS n FROM note');
      return { notes: rows[0]?.n ?? -1 };
    },
  },
});
`

// postgresQuery runs SQL from a package that has node-postgres.
const postgresQuery = `import pg from 'pg';
const client = new pg.Client({ connectionString: process.env.QUERY_URL });
await client.connect();
await client.query(process.env.QUERY_SQL);
await client.end();
`

// TestWorkerdServesPostgres runs an API whose database lists postgres first
// on the workerd target, under the runtime's pinned workerd, in each
// isolateMode: node-postgres starts in the environment's bundle, the
// connection string reaches the config as a secret of the process, and the
// API reads a row of a real Postgres, on a private address. `stack dev` runs
// the bundle, and then its image does, with the variables and the volume of
// its generated Deployment. A second API of the stack has a D1 database,
// which both keep. No generated file holds the connection string, and
// `stack dev` says which variable wants it when it has none.
func TestWorkerdServesPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: it runs Bun, workerd and Postgres")
	}
	server := os.Getenv("SUPERSCHEMATIC_MIGRATE_TEST_DATABASE_URL")
	if server == "" {
		t.Skip("set SUPERSCHEMATIC_MIGRATE_TEST_DATABASE_URL to a Postgres whose role may create a database")
	}
	const token = "workerd-postgres-token"
	ports := map[string]int{"Composed": freePort(t), "Isolated": freePort(t)}
	values := func(environment string) string {
		return fmt.Sprintf("port: %d, kubernetes: { namespace: notes, imageRepository: registry.example.com/notes }", ports[environment])
	}
	schemasRoot, workerd := workerdNotes{
		apis: []workerdNotesAPI{
			{name: "note", dialects: "postgres, sqlite", implementation: workerdPostgresImplementation, exposed: true},
			workerdD1API("tag", false),
		},
		composed: values("Composed"), isolated: values("Isolated"),
	}.project(t)
	dist := filepath.Join(schemasRoot, "dist")
	t.Setenv("SUPERSCHEMATIC_WORKERD", workerd)
	t.Setenv(workerdconfig.MigrateTokenBinding, token)

	install := exec.Command("bun", "install")
	install.Dir = dist
	if out, err := install.CombinedOutput(); err != nil {
		t.Fatalf("bun install: %v\n%s", err, out)
	}
	query := func(at, sql string) error {
		command := exec.Command("bun", "-e", postgresQuery)
		command.Dir = filepath.Join(dist, "server", "notes-stack", "notes-api")
		command.Env = append(os.Environ(), "QUERY_URL="+at, "QUERY_SQL="+sql)
		if out, err := command.CombinedOutput(); err != nil {
			return fmt.Errorf("%w\n%s", err, out)
		}
		return nil
	}
	database := fmt.Sprintf("workerd_notes_%d", time.Now().UnixNano())
	if err := query(server, "CREATE DATABASE "+database); err != nil {
		t.Fatalf("create the database: %v", err)
	}
	t.Cleanup(func() {
		if err := query(server, "DROP DATABASE "+database+" WITH (FORCE)"); err != nil {
			t.Errorf("drop the database: %v", err)
		}
	})
	at, err := url.Parse(server)
	if err != nil {
		t.Fatal(err)
	}
	at.Path = "/" + database
	tables, err := os.ReadFile(filepath.Join(dist, "sql", "notes-db", "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := query(at.String(), string(tables)+"\nINSERT INTO note (id, title) VALUES (gen_random_uuid(), 'tea');"); err != nil {
		t.Fatalf("make the tables: %v", err)
	}

	const variable = "WORKERD_SECRET_DATABASE_NOTES_DB_URL"
	log := new(syncBuffer)
	if err := stackDev(context.Background(), log, "Composed"); err == nil || !strings.Contains(err.Error(), variable) {
		t.Errorf("stack dev with no connection string stopped with %v, which does not name %s\n%s", err, variable, log)
	}
	t.Setenv(variable, at.String())

	for _, environment := range []string{"Composed", "Isolated"} {
		origin := fmt.Sprintf("http://127.0.0.1:%d", ports[environment])
		readsTheRow := func(t *testing.T, logged fmt.Stringer) {
			t.Helper()
			if status, _, body := request(t, http.MethodGet, origin+"/api/notes", "", nil); status != http.StatusOK || !strings.Contains(string(body), `"notes":1`) {
				t.Errorf("GET /api/notes = %d %s\n%s", status, body, logged)
			}
		}
		t.Run(environment, func(t *testing.T) {
			log, stop := startStackDevOnWorkerd(t, environment)
			if !strings.Contains(log.String(), "migrated D1 tags-db") {
				t.Errorf("stack dev migrated no D1 database:\n%s", log)
			}
			readsTheRow(t, log)
			stop()
			for _, dir := range []string{"workerd", "stack", "server"} {
				noFileHolds(t, filepath.Join(dist, dir), database)
			}

			bundle := filepath.Join(dist, "workerd", "notes-stack", environment)
			pod := workerdPod(t, dist, environment)
			variables := pod.variables(t, map[string]string{
				"notes-stack-workerd-migrate-token": token,
				"notes-stack-database-notes-db-url": at.String(),
			})
			migrate := func(statement string) {
				t.Helper()
				body := fmt.Sprintf(`{"binding":"TAGS_DB_DATABASE","statements":[%q]}`, statement)
				if status, _, answer := request(t, http.MethodPost, origin+"/__superschematic/admin/d1-migrate", body, map[string]string{"Authorization": "Bearer " + token}); status != http.StatusOK {
					t.Fatalf("the admin hook answered %d %s to %s", status, answer, statement)
				}
			}
			volume, probe := t.TempDir(), pod.ReadinessProbe.HTTPGet
			start := func() func() {
				image := layOutWorkerdImage(t, bundle)
				image.mount(t, volume, pod)
				return image.start(t, workerd, pod.Args, variables, probe.Port, probe.Path)
			}
			stop = start()
			readsTheRow(t, log)
			migrate("CREATE TABLE tag (id TEXT PRIMARY KEY, title TEXT NOT NULL)")
			stop()
			// The next pod has the volume, and the table on it.
			stop = start()
			readsTheRow(t, log)
			migrate("INSERT INTO tag VALUES ('a', 'kept')")
			stop()
		})
	}
}
