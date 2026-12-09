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
	url, err := runningDatabaseURL(req, service)
	if err != nil {
		return nil, err
	}
	return p.runDocumentAt(ctx, req.Environment, service, url, command, document)
}

// runDocumentAt runs the migration runner's command, queue or read, on the
// document, written to a file of its own, against the database of the DB
// service of env at url, and returns what the runner printed.
func (p *Provisioner) runDocumentAt(ctx context.Context, env *ir.ResolvedEnvironment, service, url, command string, document []byte) ([]byte, error) {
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
	if d1Path, ok := workerdD1Path(dir, service); ok {
		return SQLiteURL(d1Path), nil
	}
	return existingSQLiteURL(env, service, file)
}

// existingSQLiteURL is the sqlite: URL of the DB service's file, which
// must be there: the runner would create a file that is not, an empty
// database with no table.
func existingSQLiteURL(env *ir.ResolvedEnvironment, service, file string) (string, error) {
	if _, err := os.Stat(file); err != nil {
		return "", fmt.Errorf("local: the SQLite database of %s, %s, is not there (%w); run the environment with superschematic stack dev --environment %s, which creates and migrates it, then run this again",
			service, file, err, env.Environment)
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
	return p.migrationStatusAt(ctx, req.Environment, service, url)
}

// migrationStatusAt reads the migration status of the DB service of env
// on its database at url.
func (p *Provisioner) migrationStatusAt(ctx context.Context, env *ir.ResolvedEnvironment, service, url string) ([]byte, error) {
	runner, err := p.migrateBinary()
	if err != nil {
		return nil, err
	}
	out, err := p.runner().Run(ctx, Command{Path: runner, Args: []string{"status", "--service", service, "--json", "--database-url", url}})
	if err == nil {
		return out, nil
	}
	return nil, runnerError(err, env, service, url)
}

// SQLiteFiles reads and changes the SQLite files of a running environment
// that builds as one binary (D116), which stack dev keeps under the
// environment's state directory as this target lays its files out, for
// the stack's console (#700). Its MigrationStatus, Read and Queue are the
// provisioner's, which run the migration runner, at each DB service's
// file in place of the one a local environment resolves: the runner reads
// a file the binary holds open, as it reads one a local server does.
type SQLiteFiles struct {
	// Provisioner runs the migration runner; nil finds it as stack dev
	// does.
	Provisioner *Provisioner

	// Environment is the environment the binary runs.
	Environment *ir.ResolvedEnvironment

	// Files are each DB service's file, by service.
	Files map[string]string
}

// url is the sqlite: URL of the DB service's file, which must be there.
func (f SQLiteFiles) url(service string) (string, error) {
	file, ok := f.Files[service]
	if !ok {
		return "", fmt.Errorf("local: environment %s hosts no database of %s", f.Environment.Environment, service)
	}
	return existingSQLiteURL(f.Environment, service, file)
}

func (f SQLiteFiles) provisioner() *Provisioner {
	if f.Provisioner == nil {
		return &Provisioner{}
	}
	return f.Provisioner
}

// MigrationStatus reads the migration status of the DB service's file, as
// the provisioner's MigrationStatus reads a local database's.
func (f SQLiteFiles) MigrationStatus(ctx context.Context, service string) ([]byte, error) {
	url, err := f.url(service)
	if err != nil {
		return nil, err
	}
	return f.provisioner().migrationStatusAt(ctx, f.Environment, service, url)
}

// Read runs a read document on the DB service's file, as the
// provisioner's Read does, in a transaction that cannot write.
func (f SQLiteFiles) Read(ctx context.Context, service string, document []byte) ([]byte, error) {
	url, err := f.url(service)
	if err != nil {
		return nil, err
	}
	return f.provisioner().runDocumentAt(ctx, f.Environment, service, url, "read", document)
}

// Queue runs a queue document (internal/queueops) on the DB service's
// file, as the provisioner's Queue does.
func (f SQLiteFiles) Queue(ctx context.Context, service string, document []byte) ([]byte, error) {
	url, err := f.url(service)
	if err != nil {
		return nil, err
	}
	return f.provisioner().runDocumentAt(ctx, f.Environment, service, url, "queue", document)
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
