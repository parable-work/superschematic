// Package workerdconfig locates standalone workerd and builds its Cap'n
// Proto and wrangler.json / wrangler.jsonc configurations (#1084).
//
// Only fields accepted by `workerd serve` and `workerd test` are modeled;
// Cloudflare-account-only keys (account_id, routes, workers_dev,
// observability) are intentionally omitted because standalone workerd rejects
// them.
package workerdconfig

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// DefaultCompatibilityDate is the date for application Workers, including
// local dev, matching extensions/cloudflare.CompatibilityDate.
const DefaultCompatibilityDate = "2026-09-15"

// InternalCompatibilityDate pins workerd's backing services independently
// of the application Workers they serve.
const InternalCompatibilityDate = "2026-01-01"

// CompatibilityDate preserves an explicit application date or supplies the
// same default for a local Worker, a deployed bundle and a managed host.
func CompatibilityDate(configured string) string {
	if configured != "" {
		return configured
	}
	return DefaultCompatibilityDate
}

// DefaultFilename is the canonical filename read by `workerd serve` and
// `workerd test`.
const DefaultFilename = "wrangler.jsonc"

// The Bearer token of a self-hosted bundle's D1 admin hook,
// `POST /__superschematic/admin/d1-migrate`, which refuses every request
// while its process has none.
const (
	// MigrateTokenBinding is the binding the hook reads the token from. A
	// workerd.capnp binds it from the environment variable of the same name.
	MigrateTokenBinding = "WORKERD_MIGRATE_TOKEN"

	// MigrateTokenSecret is the secret_name a wrangler.jsonc, which binds
	// no environment variable, gives that binding: workerd reads its value
	// from SecretEnvVar(MigrateTokenSecret).
	MigrateTokenSecret = "Workerd.MIGRATE_TOKEN"
)

// Where the image of a self-hosted bundle, which its generated Dockerfile
// builds, keeps the state of its databases, buckets, memory stores and
// workflows, and the user it runs as, which has to be able to write there.
const (
	// ImageUser is the user and the group of docker.io/cloudflare/workerd.
	ImageUser = 65532

	// ImageDataDir is the --data-dir of an image that runs a
	// wrangler.jsonc.
	ImageDataDir = "/data"

	// ImageIsolateDataDir is the directory an image that runs a
	// workerd.capnp keeps its IsolateDataDirs in, or its ComposedDataDirs:
	// data/, beside the configuration.
	ImageIsolateDataDir = "/app/data"
)

// PostgresNetworkBinding is the service binding through which a Worker of a
// workerd.capnp opens its sockets to Postgres. The network service it names
// admits private addresses, which a Worker's own network does not: the
// environment's bundle.ts gives node-postgres this one, and leaves the
// Worker's fetch and its other sockets the public internet alone.
const PostgresNetworkBinding = "WORKERD_POSTGRES_NETWORK"

// The service keys of a self-hosted bundle: the process makes, in memory,
// the key each of its servers, jobs and workers signs its calls to the
// bundle's other servers with (ServiceKeysScript, D37).
const (
	// ServiceKeysBinding is the binding a Worker of the bundle asks for a
	// token, or for a caller's public key, through. The HTTP runtime's
	// ./workers entry holds the same name.
	ServiceKeysBinding = "WORKERD_SERVICE_KEYS"

	// ServiceKeysOrigin is the origin of the URLs that binding answers. The
	// runtime sends a request for one through the binding alone, so none
	// leaves the process.
	ServiceKeysOrigin = "http://service-keys.workerd.internal"
)

// ServiceKeysURL is the jwksUrl of a caller in the bundle: where the servers
// it calls read its public key.
func ServiceKeysURL(caller string) string {
	return ServiceKeysOrigin + "/keys/" + url.PathEscape(caller)
}

// IsolateDataDirs are the directories a multi-isolate workerd.capnp's disk
// services name under data/. workerd makes none of them, and refuses to
// start without one its configuration names.
func IsolateDataDirs() []string { return []string{"d1", "do", "r2"} }

// Disk is a disk service of a workerd.capnp, and its directory under the
// environment's data directory, slashed; "" is the data directory itself.
type Disk struct{ Service, Dir string }

// IsolateDisks are the disk services a multi-isolate workerd.capnp may
// define. workerd makes r2/ in the last one's directory itself.
func IsolateDisks() []Disk {
	return []Disk{
		{Service: "d1-storage", Dir: "d1"},
		{Service: "do-storage", Dir: "do"},
		{Service: "r2-storage", Dir: ""},
	}
}

// ComposedDisks are the disk services a composed workerd.capnp may define:
// the ones workerd defines for a wrangler.jsonc, in the directories it keeps
// under --data-dir, so that an environment whose configuration changes from
// the one to the other keeps its data. A memory store's objects have a
// directory of their own in the data directory, or in a cluster in do/.
func ComposedDisks(cluster bool) []Disk {
	objects := ""
	if cluster {
		objects = "do"
	}
	return []Disk{
		{Service: "cache", Dir: "cache"},
		{Service: "cron-storage", Dir: "cron"},
		{Service: "d1-storage", Dir: "d1"},
		{Service: "do-storage", Dir: objects},
		{Service: "r2-storage", Dir: ""},
		{Service: "workflows-storage", Dir: "workflows"},
	}
}

// ComposedDataDirs are the directories a composed workerd.capnp names under
// data/, beside data/ itself: as with IsolateDataDirs, workerd makes none.
func ComposedDataDirs() []string { return []string{"cache", "cron", "d1", "do", "workflows"} }

// RoutePrefix is the path a server's routePrefix setting mounts it at in its
// bundle, with no slash at its end: "" for a server at the root.
func RoutePrefix(setting string) string { return strings.TrimRight(setting, "/") }

var compatDateRe = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)

// Config is a wrangler.json / wrangler.jsonc configuration consumed natively
// by workerd.
type Config struct {
	Schema              string               `json:"$schema,omitempty"`
	Name                string               `json:"name,omitempty"`
	Main                string               `json:"main,omitempty"`
	CompatibilityDate   string               `json:"compatibility_date,omitempty"`
	CompatibilityFlags  []string             `json:"compatibility_flags,omitempty"`
	NoBundle            bool                 `json:"no_bundle,omitempty"`
	Vars                map[string]string    `json:"vars,omitempty"`
	Exports             map[string]Export    `json:"exports,omitempty"`
	DurableObjects      *DurableObjects      `json:"durable_objects,omitempty"`
	Migrations          []Migration          `json:"migrations,omitempty"`
	D1Databases         []D1Database         `json:"d1_databases,omitempty"`
	R2Buckets           []R2Bucket           `json:"r2_buckets,omitempty"`
	KVNamespaces        []KVNamespace        `json:"kv_namespaces,omitempty"`
	Workflows           []Workflow           `json:"workflows,omitempty"`
	Triggers            *Triggers            `json:"triggers,omitempty"`
	Assets              *Assets              `json:"assets,omitempty"`
	SecretsStoreSecrets []SecretsStoreSecret `json:"secrets_store_secrets,omitempty"`
}

// Export declares an exported Durable Object or Worker entrypoint class.
type Export struct {
	Type    string `json:"type"`
	Storage string `json:"storage,omitempty"`
}

// DurableObjects holds Durable Object namespace bindings.
type DurableObjects struct {
	Bindings []DurableObjectBinding `json:"bindings,omitempty"`
}

// DurableObjectBinding binds a Durable Object class into `env`.
type DurableObjectBinding struct {
	Name       string `json:"name"`
	ClassName  string `json:"class_name"`
	ScriptName string `json:"script_name,omitempty"`
}

// Migration declares a Durable Object storage migration tag.
type Migration struct {
	Tag              string   `json:"tag"`
	NewSqliteClasses []string `json:"new_sqlite_classes,omitempty"`
	NewClasses       []string `json:"new_classes,omitempty"`
}

// D1Database declares a built-in SQLite-backed D1 database binding
// (requires `--experimental`).
type D1Database struct {
	Binding      string `json:"binding"`
	DatabaseName string `json:"database_name"`
	DatabaseID   string `json:"database_id,omitempty"`
}

// R2Bucket declares a built-in R2 object store binding
// (requires `--experimental`).
type R2Bucket struct {
	Binding    string `json:"binding"`
	BucketName string `json:"bucket_name"`
}

// KVNamespace declares a built-in KV namespace binding
// (requires `--experimental`).
type KVNamespace struct {
	Binding string `json:"binding"`
	ID      string `json:"id,omitempty"`
}

// Workflow declares a built-in Workflow binding backed by a WorkflowEntrypoint
// class (requires `--experimental`).
type Workflow struct {
	Name       string `json:"name"`
	Binding    string `json:"binding"`
	ClassName  string `json:"class_name"`
	ScriptName string `json:"script_name,omitempty"`
}

// Triggers declares Cron Triggers (requires `--experimental`).
type Triggers struct {
	Crons []string `json:"crons,omitempty"`
}

// Assets declares static asset serving (requires `--experimental`).
type Assets struct {
	Directory        string `json:"directory"`
	Binding          string `json:"binding,omitempty"`
	HTMLHandling     string `json:"html_handling,omitempty"`
	NotFoundHandling string `json:"not_found_handling,omitempty"`
	RunWorkerFirst   any    `json:"run_worker_first,omitempty"`
}

// SecretsStoreSecret declares a Secrets Store secret binding read from
// `WORKERD_SECRET_<NAME>` at startup (requires `--experimental`).
type SecretsStoreSecret struct {
	Binding    string `json:"binding"`
	StoreID    string `json:"store_id,omitempty"`
	SecretName string `json:"secret_name"`
}

// NeedsExperimental reports whether the config uses any field that standalone
// workerd gates behind `--experimental`.
func (c Config) NeedsExperimental() bool {
	return len(c.D1Databases) > 0 ||
		len(c.R2Buckets) > 0 ||
		len(c.KVNamespaces) > 0 ||
		len(c.Workflows) > 0 ||
		(c.Triggers != nil && len(c.Triggers.Crons) > 0) ||
		c.Assets != nil ||
		len(c.SecretsStoreSecrets) > 0
}

// Validate checks that c is structurally valid for standalone workerd.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Main) == "" && (c.Assets == nil || strings.TrimSpace(c.Assets.Directory) == "") {
		return fmt.Errorf("workerdconfig: either main or assets.directory must be set")
	}
	if c.CompatibilityDate != "" && !compatDateRe.MatchString(c.CompatibilityDate) {
		return fmt.Errorf("workerdconfig: invalid compatibility_date %q (want YYYY-MM-DD)", c.CompatibilityDate)
	}
	seen := map[string]string{}
	claim := func(name, kind string) error {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("workerdconfig: %s binding name must not be empty", kind)
		}
		if prev, dup := seen[name]; dup {
			return fmt.Errorf("workerdconfig: duplicate binding %q (declared as %s and %s)", name, prev, kind)
		}
		seen[name] = kind
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(c.Vars)) {
		if err := claim(name, "var"); err != nil {
			return err
		}
	}
	if c.DurableObjects != nil {
		for _, b := range c.DurableObjects.Bindings {
			if err := claim(b.Name, "durable_object"); err != nil {
				return err
			}
			if strings.TrimSpace(b.ClassName) == "" {
				return fmt.Errorf("workerdconfig: durable_object binding %q has empty class_name", b.Name)
			}
		}
	}
	for _, className := range slices.Sorted(maps.Keys(c.Exports)) {
		exp := c.Exports[className]
		if strings.TrimSpace(className) == "" {
			return fmt.Errorf("workerdconfig: export class name must not be empty")
		}
		if strings.TrimSpace(exp.Type) == "" {
			return fmt.Errorf("workerdconfig: export %q has empty type", className)
		}
		if exp.Storage != "" && exp.Storage != "sqlite" {
			return fmt.Errorf("workerdconfig: export %q has unsupported storage %q", className, exp.Storage)
		}
	}
	for _, db := range c.D1Databases {
		if err := claim(db.Binding, "d1"); err != nil {
			return err
		}
		if strings.TrimSpace(db.DatabaseName) == "" {
			return fmt.Errorf("workerdconfig: d1 binding %q has empty database_name", db.Binding)
		}
	}
	for _, b := range c.R2Buckets {
		if err := claim(b.Binding, "r2"); err != nil {
			return err
		}
		if strings.TrimSpace(b.BucketName) == "" {
			return fmt.Errorf("workerdconfig: r2 binding %q has empty bucket_name", b.Binding)
		}
	}
	for _, kv := range c.KVNamespaces {
		if err := claim(kv.Binding, "kv"); err != nil {
			return err
		}
	}
	for _, wf := range c.Workflows {
		if err := claim(wf.Binding, "workflow"); err != nil {
			return err
		}
		if strings.TrimSpace(wf.Name) == "" || strings.TrimSpace(wf.ClassName) == "" {
			return fmt.Errorf("workerdconfig: workflow binding %q must set name and class_name", wf.Binding)
		}
	}
	if c.Assets != nil {
		if strings.TrimSpace(c.Assets.Directory) == "" {
			return fmt.Errorf("workerdconfig: assets.directory must not be empty")
		}
		if c.Assets.Binding != "" {
			if err := claim(c.Assets.Binding, "assets"); err != nil {
				return err
			}
		}
	}
	for _, s := range c.SecretsStoreSecrets {
		if err := claim(s.Binding, "secrets_store_secret"); err != nil {
			return err
		}
		if strings.TrimSpace(s.SecretName) == "" {
			return fmt.Errorf("workerdconfig: secrets_store_secret binding %q has empty secret_name", s.Binding)
		}
	}
	return nil
}

// Marshal validates and encodes c as deterministic indented JSON with a trailing
// newline.
func (c Config) Marshal() ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("workerdconfig: marshal: %w", err)
	}
	return append(data, '\n'), nil
}

// WriteFile validates, marshals, and writes c to path, creating parent
// directories if needed.
func (c Config) WriteFile(path string) error {
	data, err := c.Marshal()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("workerdconfig: mkdir %s: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("workerdconfig: write %s: %w", path, err)
	}
	return nil
}

// SecretEnvVar returns the environment variable name workerd reads for a
// secrets_store_secrets entry's secret_name: WORKERD_SECRET_<NAME>, with
// letters upper-cased and non-alphanumerics replaced by underscores.
func SecretEnvVar(secretName string) string {
	var b strings.Builder
	b.WriteString("WORKERD_SECRET_")
	for i := 0; i < len(secretName); i++ {
		ch := secretName[i]
		switch {
		case ch >= 'a' && ch <= 'z':
			b.WriteByte(ch - 'a' + 'A')
		case (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9'):
			b.WriteByte(ch)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}
