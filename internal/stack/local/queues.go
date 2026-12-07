package local

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// DatabaseURLOf returns the connection string of the database a local
// environment hosts the DB service on: the url of its database node
// (TypeDatabase), on the environment's Postgres container, which trusts
// every connection.
func DatabaseURLOf(env *ir.ResolvedEnvironment, service string) (string, error) {
	if env.Resources != nil {
		for _, res := range env.Resources.Resources {
			if res == nil || res.Type != TypeDatabase || res.Properties["service"] != service {
				continue
			}
			if url, ok := res.Properties["url"].(string); ok && url != "" {
				return url, nil
			}
		}
	}
	return "", fmt.Errorf("local: environment %s hosts no database of %s", env.Environment, service)
}

// sqliteFileOf returns the SQLite file a local environment hosts the DB
// service on, under the environment's state directory dir (D64), and
// whether it hosts it on one.
func sqliteFileOf(env *ir.ResolvedEnvironment, service, dir string) (string, bool) {
	if env.Resources != nil {
		for _, res := range env.Resources.Resources {
			if res == nil || res.Type != TypeSQLiteDatabase || res.Properties["service"] != service {
				continue
			}
			if file, ok := res.Properties["file"].(string); ok && file != "" {
				return filepath.Join(dir, filepath.FromSlash(file)), true
			}
		}
	}
	return "", false
}

// Queue runs a queue document (internal/queueops) on the database of the
// DB service that declares its queue, with the migration runner,
// `superschematic-migrate queue`, as stack dev's migrations run it: the
// runner holds the database drivers (D27). It needs only the environment's
// Postgres container, which stack dev runs, or, for a database on SQLite,
// its file under the state directory req.Backend names, which stack dev
// created (D68), and returns what the runner printed. A runner's refusal
// comes back as its own line.
func (p *Provisioner) Queue(ctx context.Context, req registry.ProvisionRequest, service string, document []byte) ([]byte, error) {
	return p.runDocument(ctx, req, service, "queue", document)
}

// Read runs a read document, which the stack's console writes (#700), on
// the database of the DB service, with the migration runner,
// `superschematic-migrate read`, and returns what it printed: a page of a
// table's rows or of a queue's messages. The runner reads in a transaction
// that cannot write, and it needs what Queue needs: the Postgres
// container, or the SQLite file.
func (p *Provisioner) Read(ctx context.Context, req registry.ProvisionRequest, service string, document []byte) ([]byte, error) {
	return p.runDocument(ctx, req, service, "read", document)
}

// runDocument runs the migration runner's command, queue or read, on the
// document, written to a file of its own, against the database of the DB
// service stack dev runs, and returns what the runner printed.
func (p *Provisioner) runDocument(ctx context.Context, req registry.ProvisionRequest, service, command string, document []byte) ([]byte, error) {
	env := req.Environment
	url, err := runningDatabaseURL(req, service)
	if err != nil {
		return nil, err
	}
	runner, err := p.migrateBinary()
	if err != nil {
		return nil, err
	}
	file, err := os.CreateTemp("", "superschematic-"+command+"-*.json")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if _, err := file.Write(document); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	out, err := p.runner().Run(ctx, Command{Path: runner, Args: []string{command, "--" + command, file.Name(), "--database-url", url}})
	if err == nil {
		return out, nil
	}
	return nil, runnerError(err, env, service, url)
}

// runningDatabaseURL is the URL the migration runner reaches the database
// of the DB service at, in the environment stack dev runs: the URL of its
// Postgres database, or the sqlite: URL of its file under the state
// directory req.Backend names. A file that is not there is refused, since
// the runner would create it, an empty database with no table.
func runningDatabaseURL(req registry.ProvisionRequest, service string) (string, error) {
	env := req.Environment
	url, err := DatabaseURLOf(env, service)
	if err == nil {
		return url, nil
	}
	dir, dirErr := stateDirOf(req.Backend)
	file, onSQLite := "", false
	if dirErr == nil {
		file, onSQLite = sqliteFileOf(env, service, dir)
	}
	if !onSQLite {
		return "", err
	}
	if _, statErr := os.Stat(file); statErr != nil {
		return "", fmt.Errorf("local: the SQLite database of %s, %s, is not there (%w); run the environment with superschematic stack dev --environment %s, which creates and migrates it, then run this again",
			service, file, statErr, env.Environment)
	}
	return SQLiteURL(file), nil
}

// runnerError is the error of a run of the migration runner on the
// database of service at url: the runner's own line, or, when the
// database does not answer, a word to run the environment first.
func runnerError(err error, env *ir.ResolvedEnvironment, service, url string) error {
	var runErr *RunError
	if !errors.As(err, &runErr) || runErr.Stderr == "" {
		return fmt.Errorf("local: %w", err)
	}
	line := runnerLine(runErr.Stderr)
	if strings.Contains(line, "postgres: connect:") {
		return fmt.Errorf("local: the database of %s at %s does not answer (%s); run the environment with superschematic stack dev --environment %s, then run this from another terminal",
			service, url, line, env.Environment)
	}
	return fmt.Errorf("local: %s", line)
}

// MigrationStatus reads the migration status of the DB service's database
// in the environment stack dev runs, with the migration runner,
// `superschematic-migrate status --json`, and returns what it printed: the
// stack's console shows it for each database (#700). It only reads, and
// it needs what Queue needs: the Postgres container, or the SQLite file.
func (p *Provisioner) MigrationStatus(ctx context.Context, req registry.ProvisionRequest, service string) ([]byte, error) {
	url, err := runningDatabaseURL(req, service)
	if err != nil {
		return nil, err
	}
	runner, err := p.migrateBinary()
	if err != nil {
		return nil, err
	}
	out, err := p.runner().Run(ctx, Command{Path: runner, Args: []string{"status", "--service", service, "--json", "--database-url", url}})
	if err == nil {
		return out, nil
	}
	return nil, runnerError(err, req.Environment, service, url)
}

// runnerLine is the error the migration runner wrote to stderr: the last
// line that begins with its name, without it, else all of stderr.
func runnerLine(stderr string) string {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if rest, ok := strings.CutPrefix(lines[i], MigrateBinary+": "); ok {
			return rest
		}
	}
	return strings.TrimSpace(stderr)
}
