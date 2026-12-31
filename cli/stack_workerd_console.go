package cli

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/parable-work/superschematic/internal/console"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// `stack dev` over an environment on the workerd target serves the console
// too (#700), over the SQLite files workerd keeps for each D1 database.
// workerd runs a D1 database as one SQLite-backed Durable Object of the
// class D1Database, whose uniqueKey is "D1Database", by idFromName: with
// the composed wrangler.jsonc, of the database's database_id (its binding
// when it has none), and with the composed workerd.capnp of a bundle that
// reaches Postgres of the same; with the multi-isolate workerd.capnp, of
// its database_name, the DB service's name. Each object's file is
// <data dir>/d1/D1Database/<object ID>.sqlite, the ID in hex.
//
// The migration runner cannot read a D1 database (`superschematic-migrate
// read` refuses a d1:// URL, since D1 has no transaction that cannot
// write), so the console opens each object's file as a SQLite file, read
// alone, while workerd holds it, as it reads one binary's. stack dev
// migrates a D1 database through workerd's admin hook, not with the runner,
// and records the model it applied under the state directory
// (workerd-models), so the migration status the console shows is that
// record's. The console changes nothing here: a queue's retry and drop
// would write the file behind workerd's back, and workerd runs the jobs.

const (
	// workerdD1UniqueKey is the uniqueKey of workerd's D1Database class,
	// and the directory its objects' files are in.
	workerdD1UniqueKey = "D1Database"

	// workerdD1Disk is the directory under stack dev's data directory
	// that holds the bundle's D1 databases.
	workerdD1Disk = "d1"

	// workerdModelsDir is the directory under the state directory where
	// stack dev records the model it applied to each D1 database
	// (workerdModels).
	workerdModelsDir = "workerd-models"
)

// workerdModels is the directory where stack dev records the model it
// applied to each D1 database of a bundle, <service>.model.json. The two
// isolate modes keep one DB service's database in two files
// (workerdD1Files), so each mode has a record of its own: with the other's,
// an environment whose isolateMode changes would be left without tables.
func workerdModels(stateDir string, multiIsolate bool) string {
	dir := filepath.Join(stateDir, workerdModelsDir)
	if multiIsolate {
		dir = filepath.Join(dir, "multi-isolate")
	}
	return dir
}

// workerdActorID is the ID, in hex, that workerd gives the Durable Object
// idFromName(name) names in the namespace whose uniqueKey is uniqueKey:
// the key is the SHA-256 of uniqueKey; the ID's first 16 bytes are the
// HMAC-SHA-256 of name under the key, and its last 16 the HMAC-SHA-256 of
// those 16 under the key.
func workerdActorID(uniqueKey, name string) string {
	key := sha256.Sum256([]byte(uniqueKey))
	mac := hmac.New(sha256.New, key[:])
	mac.Write([]byte(name))
	base := mac.Sum(nil)[:16]
	mac = hmac.New(sha256.New, key[:])
	mac.Write(base)
	return hex.EncodeToString(append(base, mac.Sum(nil)[:16]...))
}

// workerdD1File is the file of the D1 database idFromName(name) names
// under disk, the directory of workerd's D1 storage.
func workerdD1File(disk, name string) string {
	return filepath.Join(disk, workerdD1UniqueKey, workerdActorID(workerdD1UniqueKey, name)+".sqlite")
}

// workerdD1Files returns the file of each D1 database stack dev runs env's
// bundle in bundleDir with, by DB service, under dataDir: with multiIsolate
// as the DB service's name gives it; else as the bundle's wrangler.jsonc
// names each database, or its workerd.capnp.
func workerdD1Files(env *ir.ResolvedEnvironment, bundleDir, dataDir string, multiIsolate bool) (map[string]string, error) {
	files := map[string]string{}
	disk := filepath.Join(dataDir, workerdD1Disk)
	if multiIsolate {
		// Each server's binding wraps workerd's d1 service with props
		// {"database": <DB service>} (servergen.renderWorkerdCapnpConfig).
		for _, d := range workerdD1Databases(env) {
			for _, svc := range d.Services {
				files[svc.Name] = workerdD1File(disk, svc.Name)
			}
		}
		return files, nil
	}
	hasCapnp, err := workerdHasCapnp(bundleDir)
	if err != nil {
		return nil, err
	}
	if hasCapnp {
		for _, d := range workerdD1Databases(env) {
			for _, svc := range d.Services {
				files[svc.Name] = workerdD1File(disk, servergen.WorkerdD1ID(env.Stack, env.Environment, svc.Name))
			}
		}
		return files, nil
	}
	path := filepath.Join(bundleDir, "wrangler.jsonc")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg workerdconfig.Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, db := range cfg.D1Databases {
		name := db.DatabaseID
		if name == "" {
			name = db.Binding
		}
		// The bundle names each D1 database for its DB service
		// (generator.PlanWorkerd); the first binding of a service wins.
		if _, ok := files[db.DatabaseName]; !ok {
			files[db.DatabaseName] = workerdD1File(disk, name)
		}
	}
	return files, nil
}

// workerdD1Databases are env's D1 databases: its SQLite databases.
func workerdD1Databases(env *ir.ResolvedEnvironment) []*ir.ResolvedDeployable {
	var out []*ir.ResolvedDeployable
	for _, d := range env.Deployables {
		if d != nil && d.Kind == ir.DeployableDatabase && d.Dialect == "sqlite" {
			out = append(out, d)
		}
	}
	return out
}

// workerdConsoleEnvironment is env as the console shows it under workerd:
// without the databases that are not D1, a Postgres database the bundle
// reaches over its URL, which stack dev does not run.
func workerdConsoleEnvironment(env *ir.ResolvedEnvironment) *ir.ResolvedEnvironment {
	shown := *env
	shown.Deployables = nil
	for _, d := range env.Deployables {
		if d != nil && d.Kind == ir.DeployableDatabase && d.Dialect != "sqlite" {
			continue
		}
		shown.Deployables = append(shown.Deployables, d)
	}
	return &shown
}

// workerdConsoleLive reads the D1 databases of an environment stack dev
// runs under workerd, for the console: their rows with the migration
// runner, at each database's SQLite file, and their migration status from
// what stack dev recorded it applied. It is no console.QueueRunner and no
// console.JobRunner, so the console changes nothing.
type workerdConsoleLive struct {
	// files reads each DB service's file.
	files local.SQLiteFiles

	// models is the directory of the model stack dev applied to each DB
	// service's database, <service>.model.json.
	models string
}

// MigrationStatus answers as `superschematic-migrate status --json` does:
// the model stack dev applied to the DB service's database, which it
// records beside the state rather than in the database.
func (l workerdConsoleLive) MigrationStatus(_ context.Context, service string) ([]byte, error) {
	if _, ok := l.files.Files[service]; !ok {
		return nil, fmt.Errorf("environment %s hosts no D1 database of %s", l.files.Environment.Environment, service)
	}
	status := console.MigrationStatus{Version: console.Version, Service: service}
	data, err := os.ReadFile(filepath.Join(l.models, service+".model.json"))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return json.Marshal(status)
	case err != nil:
		return nil, err
	}
	var model sqlmigrate.Model
	if err := json.Unmarshal(data, &model); err != nil {
		return nil, fmt.Errorf("the model stack dev applied to %s: %w", service, err)
	}
	hash, err := model.Hash()
	if err != nil {
		return nil, fmt.Errorf("the model stack dev applied to %s: %w", service, err)
	}
	status.Recorded, status.Dialect, status.ModelHash = true, string(sqlmigrate.SQLite), hash
	return json.Marshal(status)
}

// Read runs a read document on the DB service's D1 file, as
// local.SQLiteFiles reads one binary's: the runner opens it to read alone.
func (l workerdConsoleLive) Read(ctx context.Context, service string, document []byte) ([]byte, error) {
	return l.files.Read(ctx, service, document)
}
