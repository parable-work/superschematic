package local

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
)

// ProgramFile is the file Render writes into the program directory: what
// the provisioner runs for the environment, where a person can read it.
const ProgramFile = "local.json"

// ProgramVersion is the version of the program file's format.
const ProgramVersion = 1

// ModelsDir is the directory, under the program directory, the deploy
// writes each hosted DB schema's model into before it applies,
// `<service>.json` in canonical JSON, as `superschematic migrate plan
// --print-model` prints it. The provisioner plans each migration to it.
const ModelsDir = "models"

// MigrationsDir is the directory, under the program directory, the
// provisioner writes each migration plan it applies into,
// `<service>.plan.json`.
const MigrationsDir = "migrations"

// binDir is the directory, under the program directory, each Go server's
// binary is built into.
const binDir = "bin"

// RustTargetDir is the Cargo target directory, under the program
// directory, every Rust server, job and worker of the environment builds
// into (D57, D65): cargo keeps its compiled dependencies there between
// runs, where the deployable's own directory, which each build of the
// stack empties, would lose them.
// The binary runs from `target/release/<binary>`, the binary the crate's
// Cargo.toml names. The output root a project ignores holds it, and a
// Dockerfile's ignore file leaves out every `target` directory.
const RustTargetDir = "target"

// RustCraneliftTargetDir is the separate Cargo target directory used when
// local Rust builds opt into rustc_codegen_cranelift (--rust-codegen=cranelift),
// so dev-profile Cranelift builds never invalidate cached LLVM release builds.
const RustCraneliftTargetDir = "target-cranelift"

// Program is what the local provisioner runs for one environment: the
// environment's resource graph read into the containers, databases,
// buckets and processes it starts, in deploy order. Render writes it as
// ProgramFile.
type Program struct {
	Version     int    `json:"version"`
	Stack       string `json:"stack"`
	Environment string `json:"environment"`

	// Containers are the Docker containers, sorted by ID.
	Containers []*Container `json:"containers,omitempty"`

	// Databases are the databases on the containers, sorted by ID.
	Databases []*Database `json:"databases,omitempty"`

	// SQLiteDatabases are the SQLite files of the sqlite-first databases,
	// under the environment's state directory, sorted by ID (D64).
	SQLiteDatabases []*SQLiteDatabase `json:"sqliteDatabases,omitempty"`

	// Buckets are the buckets on the storage emulator's container, sorted
	// by ID (D54).
	Buckets []*Bucket `json:"buckets,omitempty"`

	// Directories are the directories of the buckets on DirectoryPlatform,
	// under the environment's state directory, sorted by ID (#1088).
	Directories []*Directory `json:"directories,omitempty"`

	// KeyPairs are the http edges' key pairs, sorted by ID.
	KeyPairs []*KeyPair `json:"keyPairs,omitempty"`

	// Migrations are the DB schemas each migrate step migrates, expand and
	// contract back to back, in deploy order.
	Migrations []*Migration `json:"migrations,omitempty"`

	// Servers are the processes, in deploy order: callees first.
	Servers []*Server `json:"servers,omitempty"`

	// Jobs are the jobs, in deploy order: each after its callees (D52).
	Jobs []*Job `json:"jobs,omitempty"`

	// Sites are the sites, in deploy order: each after the servers it
	// calls (D55).
	Sites []*Site `json:"sites,omitempty"`
}

// Container is a Docker container node. Command, when set, replaces the
// image's entrypoint, and Args follow the image as its command's
// arguments. Readiness says how the provisioner knows the container is
// ready, beside the published port taking connections.
type Container struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Image         string            `json:"image"`
	Host          string            `json:"host"`
	HostPort      int               `json:"hostPort"`
	ContainerPort int               `json:"containerPort"`
	Command       []string          `json:"command,omitempty"`
	Args          []string          `json:"args,omitempty"`
	Env           []EnvVar          `json:"env,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Readiness     *Readiness        `json:"readiness,omitempty"`
}

// Readiness is how the provisioner knows a container is ready: Exec, a
// command `docker exec` runs inside it, succeeds; or HTTP, a path the
// container answers 200 on its published port. Exactly one is set.
type Readiness struct {
	Exec []string `json:"exec,omitempty"`
	HTTP string   `json:"http,omitempty"`
}

// Bucket is a bucket node: a bucket on the storage emulator's container,
// reached at Endpoint (D54).
type Bucket struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Service   string `json:"service"`
	Container string `json:"container"`
	Endpoint  string `json:"endpoint"`
}

// Database is a database node: a database on a container.
type Database struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Service   string `json:"service"`
	Container string `json:"container"`
	URL       string `json:"url"`
}

// SQLiteDatabase is a SQLite database node: the file of a hosted DB schema
// whose DB service lists sqlite first, at File under the environment's
// state directory (D64). Its URL is that file's sqlite: URL, which the
// provisioner derives from the state directory.
type SQLiteDatabase struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Service string `json:"service"`
	File    string `json:"file"`
}

// path is the file's absolute path under the state directory dir.
func (db *SQLiteDatabase) path(dir string) string {
	return filepath.Join(dir, filepath.FromSlash(db.File))
}

// KeyPair is a key pair node: one of an edge's two key slots, an Ed25519
// key the caller signs its service credential with while it is the
// younger, and whose public half the callee accepts (section 9.2).
type KeyPair struct {
	ID     string `json:"id"`
	Caller string `json:"caller"`
	Callee string `json:"callee"`

	// Slot is the key slot, a or b.
	Slot string `json:"slot"`

	// RotationDays is how often the slot's key is replaced, and
	// FirstRotationDays, when set, when its first key is: b's, half a
	// period, so the two slots rotate apart.
	RotationDays      int `json:"rotationDays"`
	FirstRotationDays int `json:"firstRotationDays,omitempty"`
}

// Migration is one DB schema's migration: the plan from the model its
// database recorded to the model the deploy wrote into ModelsDir.
type Migration struct {
	// Database is the database deployable the migrate step names; Service
	// is the DB schema; Resource is its database node.
	Database string `json:"database"`
	Service  string `json:"service"`
	Resource string `json:"resource"`
	// URL is a Postgres database's connection string. A SQLite database's
	// is its file's under the state directory, File, which the provisioner
	// resolves, and Dialect is sqlite (D64).
	URL     string `json:"url,omitempty"`
	Dialect string `json:"dialect,omitempty"`
	File    string `json:"file,omitempty"`
	Model   string `json:"model"`
	Plan    string `json:"plan"`
}

// dialect is the migration's dialect: postgres unless it says sqlite.
func (m *Migration) dialect() sqlmigrate.Dialect {
	if m.Dialect != "" {
		return sqlmigrate.Dialect(m.Dialect)
	}
	return sqlmigrate.Postgres
}

// Server is a process node: the server's entrypoint, started with its
// environment, then probed until it is ready. A Go server's module is
// built into Binary first; a TypeScript server's main.ts runs on Bun, with
// no binary; a Rust server's crate is built into RustTargetDir, and the
// binary its Cargo.toml names, which the provisioner reads as it builds,
// runs from there, so Binary is empty (D57). A worker's process (Kind
// "worker", D53) has no port and no URL, and is ready once it starts
// (ReadinessStarted); it is built and run as a server in its language is,
// a Rust one's crate included (D65). So is a deriver's (Kind "deriver",
// D74). An app's process
// (Kind "app", D78) is a server's, with a port and a URL, and is ready
// once the readiness path its `@app` declares answers 200 (#654), or,
// when it declares none, once it listens on its port (ReadinessListening).
type Server struct {
	ID         string   `json:"id"`
	Deployable string   `json:"deployable"`
	Name       string   `json:"name"`
	Kind       string   `json:"kind,omitempty"`
	Wave       int      `json:"wave"`
	Language   string   `json:"language"`
	Module     string   `json:"module"`
	Binary     string   `json:"binary,omitempty"`
	Port       int      `json:"port,omitempty"`
	URL        string   `json:"url,omitempty"`
	Readiness  string   `json:"readiness"`
	Env        []EnvVar `json:"env,omitempty"`
}

// what names the process's kind in messages: a server or a worker.
func (s *Server) what() string {
	if s.Kind == "" {
		return "server"
	}
	return s.Kind
}

// Job is a job node (D52): the job's entrypoint module, built with the
// servers and run with its environment on its schedule, in its time zone,
// while the environment runs, or once by `stack run`. A Go job's module is
// built into Binary; a TypeScript job's main.ts runs on Bun, with no
// binary; a Rust job's crate is built into RustTargetDir, as a Rust
// server's is, and the binary its Cargo.toml names runs from there, so
// Binary is empty (D65). A run that outlives TimeoutSeconds is stopped,
// and a failed run is run again up to Retries times.
type Job struct {
	ID             string   `json:"id"`
	Deployable     string   `json:"deployable"`
	Name           string   `json:"name"`
	Wave           int      `json:"wave"`
	Language       string   `json:"language"`
	Module         string   `json:"module"`
	Binary         string   `json:"binary,omitempty"`
	API            string   `json:"api"`
	Job            string   `json:"job"`
	Schedule       string   `json:"schedule,omitempty"`
	TimeZone       string   `json:"timeZone"`
	TimeoutSeconds int      `json:"timeoutSeconds"`
	Retries        int      `json:"retries,omitempty"`
	Env            []EnvVar `json:"env,omitempty"`
}

// EnvVar is one environment variable of a process or a container: a value,
// which may reference a parameter or an output, or the ID of a secret the
// provisioner reads from the environment's secrets file.
type EnvVar struct {
	Name   string `json:"name"`
	Value  any    `json:"value,omitempty"`
	Secret string `json:"secret,omitempty"`
}

// MarshalJSON writes a secret's name and ID, or a value's name and value,
// an empty string included.
func (v EnvVar) MarshalJSON() ([]byte, error) {
	if v.Secret != "" {
		return json.Marshal(struct {
			Name   string `json:"name"`
			Secret string `json:"secret"`
		}{v.Name, v.Secret})
	}
	return json.Marshal(struct {
		Name  string `json:"name"`
		Value any    `json:"value"`
	}{v.Name, v.Value})
}

// ProgramOf reads the program out of a resolved environment. It is pure.
// It refuses a node of a type the local provider does not have, and a node
// whose properties the program cannot read: what a registered schema let
// through but this provisioner cannot run.
func ProgramOf(env *ir.ResolvedEnvironment) (*Program, error) {
	if env == nil || env.Resources == nil {
		return nil, fmt.Errorf("local: no environment to run")
	}
	prog := &Program{Version: ProgramVersion, Stack: env.Stack, Environment: env.Environment}
	servers := map[string]*Server{}
	jobs := map[string]*Job{}
	sites := map[string]*Site{}
	containers := map[string]*Container{}
	for _, res := range env.Resources.Resources {
		if res.Inherited {
			return nil, fmt.Errorf("local: resource %s is inherited from another environment, which the local provisioner does not run", res.ID)
		}
		var err error
		switch res.Type {
		case TypeContainer:
			var c *Container
			if c, err = containerOf(res); err == nil {
				containers[c.ID] = c
				prog.Containers = append(prog.Containers, c)
			}
		case TypeDatabase:
			var d *Database
			if d, err = databaseOf(res); err == nil {
				prog.Databases = append(prog.Databases, d)
			}
		case TypeSQLiteDatabase:
			var d *SQLiteDatabase
			if d, err = sqliteDatabaseOf(res); err == nil {
				prog.SQLiteDatabases = append(prog.SQLiteDatabases, d)
			}
		case TypeBucket:
			var b *Bucket
			if b, err = bucketOf(res); err == nil {
				prog.Buckets = append(prog.Buckets, b)
			}
		case TypeDirectory:
			var b *Directory
			if b, err = directoryOf(res); err == nil {
				prog.Directories = append(prog.Directories, b)
			}
		case TypeKeyPair:
			var k *KeyPair
			if k, err = keyPairOf(res); err == nil {
				prog.KeyPairs = append(prog.KeyPairs, k)
			}
		case TypeProcess:
			var s *Server
			if s, err = serverOf(res); err == nil {
				servers[s.ID] = s
			}
		case TypeJob:
			var j *Job
			if j, err = jobOf(res); err == nil {
				jobs[j.ID] = j
			}
		case TypeSite:
			var s *Site
			if s, err = siteOf(res); err == nil {
				sites[s.ID] = s
			}
		default:
			err = fmt.Errorf("it has type %s, which is not the local provider's", res.Type)
		}
		if err != nil {
			return nil, fmt.Errorf("local: resource %s: %w", res.ID, err)
		}
	}
	for _, db := range prog.Databases {
		c, ok := containers[db.Container]
		if !ok {
			return nil, fmt.Errorf("local: database %s is on container %s, which the environment does not hold", db.ID, db.Container)
		}
		db.Container = c.ID
	}
	for _, b := range prog.Buckets {
		if _, ok := containers[b.Container]; !ok {
			return nil, fmt.Errorf("local: bucket %s is on container %s, which the environment does not hold", b.ID, b.Container)
		}
	}
	for _, step := range env.DeployOrder {
		switch step.Step {
		case ir.StepMigrate:
			if step.Migration != ir.MigrationExpand {
				continue
			}
			for _, name := range step.Deployables {
				d := env.Deployable(name)
				if d == nil {
					return nil, fmt.Errorf("local: a migrate step names %s, which the environment does not hold", name)
				}
				for _, svc := range d.Services {
					if lite := prog.sqliteDatabase(databaseID(name, svc.Name)); lite != nil {
						prog.Migrations = append(prog.Migrations, &Migration{
							Database: name,
							Service:  svc.Name,
							Resource: lite.ID,
							Dialect:  string(sqlmigrate.SQLite),
							File:     lite.File,
							Model:    filepath.ToSlash(filepath.Join(ModelsDir, svc.Name+".json")),
							Plan:     filepath.ToSlash(filepath.Join(MigrationsDir, svc.Name+".plan.json")),
						})
						continue
					}
					db := prog.database(databaseID(name, svc.Name))
					if db == nil {
						return nil, fmt.Errorf("local: database %s hosts %s, but the environment holds no node %s", name, svc.Name, databaseID(name, svc.Name))
					}
					prog.Migrations = append(prog.Migrations, &Migration{
						Database: name,
						Service:  svc.Name,
						Resource: db.ID,
						URL:      db.URL,
						Model:    filepath.ToSlash(filepath.Join(ModelsDir, svc.Name+".json")),
						Plan:     filepath.ToSlash(filepath.Join(MigrationsDir, svc.Name+".plan.json")),
					})
				}
			}
		case ir.StepRollout:
			for _, id := range step.Resources {
				if s, ok := servers[id]; ok {
					s.Wave = step.Wave
					prog.Servers = append(prog.Servers, s)
				}
				if j, ok := jobs[id]; ok {
					j.Wave = step.Wave
					prog.Jobs = append(prog.Jobs, j)
				}
				if s, ok := sites[id]; ok {
					s.Wave = step.Wave
					prog.Sites = append(prog.Sites, s)
				}
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(sites)) {
		if !slices.ContainsFunc(prog.Sites, func(s *Site) bool { return s.ID == id }) {
			return nil, fmt.Errorf("local: site %s is in no rollout step", id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(servers)) {
		if !slices.ContainsFunc(prog.Servers, func(s *Server) bool { return s.ID == id }) {
			return nil, fmt.Errorf("local: process %s is in no rollout step", id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(jobs)) {
		if !slices.ContainsFunc(prog.Jobs, func(j *Job) bool { return j.ID == id }) {
			return nil, fmt.Errorf("local: job %s is in no rollout step", id)
		}
	}
	return prog, nil
}

// job returns the job node id, or nil.
func (p *Program) job(id string) *Job {
	for _, j := range p.Jobs {
		if j.ID == id {
			return j
		}
	}
	return nil
}

// JobOf returns the job whose deployable is name, or nil.
func (p *Program) JobOf(name string) *Job {
	for _, j := range p.Jobs {
		if j.Deployable == name {
			return j
		}
	}
	return nil
}

func (p *Program) bucket(id string) *Bucket {
	for _, b := range p.Buckets {
		if b.ID == id {
			return b
		}
	}
	return nil
}

func (p *Program) sqliteDatabase(id string) *SQLiteDatabase {
	for _, db := range p.SQLiteDatabases {
		if db.ID == id {
			return db
		}
	}
	return nil
}

func (p *Program) database(id string) *Database {
	for _, db := range p.Databases {
		if db.ID == id {
			return db
		}
	}
	return nil
}

func (p *Program) container(id string) *Container {
	for _, c := range p.Containers {
		if c.ID == id {
			return c
		}
	}
	return nil
}

func (p *Program) keyPair(id string) *KeyPair {
	for _, k := range p.KeyPairs {
		if k.ID == id {
			return k
		}
	}
	return nil
}

func (p *Program) server(id string) *Server {
	for _, s := range p.Servers {
		if s.ID == id {
			return s
		}
	}
	return nil
}

// Marshal encodes the program as Render writes it: two-space indentation,
// no HTML escaping, and a final newline.
func (p *Program) Marshal() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(p); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// readProgram reads the program Render wrote into dir and checks it is the
// one env renders.
func readProgram(env *ir.ResolvedEnvironment, dir string) (*Program, error) {
	prog, err := ProgramOf(env)
	if err != nil {
		return nil, err
	}
	want, err := prog.Marshal()
	if err != nil {
		return nil, err
	}
	if dir == "" {
		return nil, fmt.Errorf("local: the request names no program directory; render environment %s first", env.Environment)
	}
	got, err := os.ReadFile(filepath.Join(dir, ProgramFile))
	if err != nil {
		return nil, fmt.Errorf("local: render environment %s first: %w", env.Environment, err)
	}
	if !bytes.Equal(got, want) {
		return nil, fmt.Errorf("local: %s is not the program of environment %s as it resolves now; render it again", filepath.Join(dir, ProgramFile), env.Environment)
	}
	return prog, nil
}

func containerOf(res *ir.Resource) (*Container, error) {
	c := &Container{ID: res.ID}
	var ok bool
	if c.Name, ok = res.Properties["name"].(string); !ok || c.Name == "" {
		return nil, fmt.Errorf("its name is not a string")
	}
	if c.Image, ok = res.Properties["image"].(string); !ok || c.Image == "" {
		return nil, fmt.Errorf("its image is not a string")
	}
	ports, _ := res.Properties["ports"].([]any)
	if len(ports) != 1 {
		return nil, fmt.Errorf("it publishes %d ports; the local provisioner runs a container that publishes one", len(ports))
	}
	port, _ := ports[0].(map[string]any)
	c.Host, _ = port["host"].(string)
	if c.HostPort, ok = intValue(port["hostPort"]); !ok {
		return nil, fmt.Errorf("its hostPort is not a number")
	}
	if c.ContainerPort, ok = intValue(port["containerPort"]); !ok {
		return nil, fmt.Errorf("its containerPort is not a number")
	}
	if c.Host == "" {
		c.Host = Loopback
	}
	env, err := envOf(res.Properties["env"])
	if err != nil {
		return nil, err
	}
	for _, v := range env {
		if _, literal := v.Value.(string); !literal || v.Secret != "" {
			return nil, fmt.Errorf("container env %s is not a literal string", v.Name)
		}
	}
	c.Env = env
	if c.Command, err = stringsOf(res.Properties["command"]); err != nil {
		return nil, fmt.Errorf("its command: %w", err)
	}
	if c.Args, err = stringsOf(res.Properties["args"]); err != nil {
		return nil, fmt.Errorf("its args: %w", err)
	}
	if readiness, ok := res.Properties["readiness"].(map[string]any); ok {
		c.Readiness = &Readiness{}
		if c.Readiness.Exec, err = stringsOf(readiness["exec"]); err != nil {
			return nil, fmt.Errorf("its readiness command: %w", err)
		}
		c.Readiness.HTTP, _ = readiness["http"].(string)
		if (len(c.Readiness.Exec) == 0) == (c.Readiness.HTTP == "") {
			return nil, fmt.Errorf("its readiness is a command or a path, not both or neither")
		}
	}
	if labels, ok := res.Properties["labels"].(map[string]any); ok && len(labels) > 0 {
		c.Labels = map[string]string{}
		for _, key := range slices.Sorted(maps.Keys(labels)) {
			s, ok := labels[key].(string)
			if !ok {
				return nil, fmt.Errorf("label %s is not a string", key)
			}
			c.Labels[key] = s
		}
	}
	return c, nil
}

func databaseOf(res *ir.Resource) (*Database, error) {
	d := &Database{ID: res.ID}
	var ok bool
	if d.Name, ok = res.Properties["name"].(string); !ok || d.Name == "" {
		return nil, fmt.Errorf("its name is not a string")
	}
	if d.Service, ok = res.Properties["service"].(string); !ok || d.Service == "" {
		return nil, fmt.Errorf("its service is not a string")
	}
	if d.URL, ok = res.Properties["url"].(string); !ok || d.URL == "" {
		return nil, fmt.Errorf("its url is not a string")
	}
	container, ok := res.Properties["container"].(ir.Output)
	if !ok {
		return nil, fmt.Errorf("its container is not a container's output")
	}
	d.Container = container.Resource
	return d, nil
}

func sqliteDatabaseOf(res *ir.Resource) (*SQLiteDatabase, error) {
	d := &SQLiteDatabase{ID: res.ID}
	var ok bool
	if d.Name, ok = res.Properties["name"].(string); !ok || d.Name == "" {
		return nil, fmt.Errorf("its name is not a string")
	}
	if d.Service, ok = res.Properties["service"].(string); !ok || d.Service == "" {
		return nil, fmt.Errorf("its service is not a string")
	}
	// The file stays under the state directory: a relative path that
	// climbs out of it would reach the rest of the machine.
	if d.File, ok = res.Properties["file"].(string); !ok || d.File == "" || path.IsAbs(d.File) || path.Clean(d.File) != d.File || strings.HasPrefix(d.File, "../") {
		return nil, fmt.Errorf("its file is not a path under the state directory")
	}
	return d, nil
}

func bucketOf(res *ir.Resource) (*Bucket, error) {
	b := &Bucket{ID: res.ID}
	var ok bool
	if b.Name, ok = res.Properties["name"].(string); !ok || !bucketNamePattern.MatchString(b.Name) {
		return nil, fmt.Errorf("its name is not a bucket's name")
	}
	if b.Service, ok = res.Properties["service"].(string); !ok || b.Service == "" {
		return nil, fmt.Errorf("its service is not a string")
	}
	if b.Endpoint, ok = res.Properties["endpoint"].(string); !ok || b.Endpoint == "" {
		return nil, fmt.Errorf("its endpoint is not a string")
	}
	container, ok := res.Properties["container"].(ir.Output)
	if !ok {
		return nil, fmt.Errorf("its container is not a container's output")
	}
	b.Container = container.Resource
	return b, nil
}

// stringsOf reads a list of strings from a node's properties; nil is none.
func stringsOf(v any) ([]string, error) {
	if v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("not a list")
	}
	out := make([]string, len(list))
	for i, item := range list {
		if out[i], ok = item.(string); !ok {
			return nil, fmt.Errorf("[%d] is not a string", i)
		}
	}
	return out, nil
}

func keyPairOf(res *ir.Resource) (*KeyPair, error) {
	k := &KeyPair{ID: res.ID}
	var ok bool
	if k.Caller, ok = res.Properties["caller"].(string); !ok || k.Caller == "" {
		return nil, fmt.Errorf("its caller is not a string")
	}
	if k.Callee, ok = res.Properties["callee"].(string); !ok || k.Callee == "" {
		return nil, fmt.Errorf("its callee is not a string")
	}
	if algorithm, _ := res.Properties["algorithm"].(string); algorithm != KeyAlgorithm {
		return nil, fmt.Errorf("its algorithm is %q, not %s", algorithm, KeyAlgorithm)
	}
	if k.Slot, ok = res.Properties["slot"].(string); !ok || k.Slot == "" {
		return nil, fmt.Errorf("its slot is not a string")
	}
	if k.RotationDays, ok = intValue(res.Properties["rotationDays"]); !ok || k.RotationDays < 1 {
		return nil, fmt.Errorf("its rotationDays is not a whole number of days above 0")
	}
	if first, set := res.Properties["firstRotationDays"]; set {
		if k.FirstRotationDays, ok = intValue(first); !ok || k.FirstRotationDays < 1 {
			return nil, fmt.Errorf("its firstRotationDays is not a whole number of days above 0")
		}
	}
	return k, nil
}

func serverOf(res *ir.Resource) (*Server, error) {
	s := &Server{ID: res.ID, Deployable: strings.TrimSuffix(res.ID, ".process")}
	if len(res.Owners) == 1 {
		s.Deployable = res.Owners[0]
	}
	var ok bool
	if s.Name, ok = res.Properties["name"].(string); !ok || s.Name == "" {
		return nil, fmt.Errorf("its name is not a string; a process is named with no parameter")
	}
	if s.Module, ok = res.Properties["module"].(string); !ok || s.Module == "" {
		return nil, fmt.Errorf("its module is not a string")
	}
	switch s.Language, _ = res.Properties["language"].(string); s.Language {
	case LanguageGo:
		s.Binary = filepath.ToSlash(filepath.Join(binDir, s.Name))
	case LanguageTypeScript, LanguageRust:
	default:
		return nil, fmt.Errorf("its language is %q; the local provisioner runs %s, %s and %s servers", s.Language, LanguageGo, LanguageTypeScript, LanguageRust)
	}
	if kind, set := res.Properties["kind"]; set {
		if s.Kind, ok = kind.(string); !ok || (s.Kind != "worker" && s.Kind != "deriver" && s.Kind != "app") {
			return nil, fmt.Errorf("its kind is %v; a process is a server's, a worker's, a deriver's or an app's", kind)
		}
	}
	s.Readiness, _ = res.Properties["readiness"].(string)
	switch port, set := res.Properties["port"]; {
	case !set:
		// A process with no port, a worker's, is ready once it starts.
		if s.Readiness != ReadinessStarted {
			return nil, fmt.Errorf("it has no port, and its readiness is %q; a process with no port is ready once %s", s.Readiness, ReadinessStarted)
		}
	default:
		if s.Port, ok = intValue(port); !ok {
			return nil, fmt.Errorf("its port is not a number")
		}
		if !strings.HasPrefix(s.Readiness, "/") && s.Readiness != ReadinessListening {
			return nil, fmt.Errorf("its readiness path is not a path, nor %s", ReadinessListening)
		}
		s.URL = ServerURL(s.Port)
	}
	env, err := envOf(res.Properties["env"])
	if err != nil {
		return nil, err
	}
	s.Env = env
	return s, nil
}

func jobOf(res *ir.Resource) (*Job, error) {
	j := &Job{ID: res.ID, Deployable: strings.TrimSuffix(res.ID, ".job")}
	if len(res.Owners) == 1 {
		j.Deployable = res.Owners[0]
	}
	var ok bool
	if j.Name, ok = res.Properties["name"].(string); !ok || j.Name == "" {
		return nil, fmt.Errorf("its name is not a string; a job is named with no parameter")
	}
	if j.Module, ok = res.Properties["module"].(string); !ok || j.Module == "" {
		return nil, fmt.Errorf("its module is not a string")
	}
	if j.API, ok = res.Properties["api"].(string); !ok || j.API == "" {
		return nil, fmt.Errorf("its api is not a string")
	}
	if j.Job, ok = res.Properties["job"].(string); !ok || j.Job == "" {
		return nil, fmt.Errorf("its job is not a string")
	}
	if schedule, set := res.Properties["schedule"]; set {
		if j.Schedule, ok = schedule.(string); !ok {
			return nil, fmt.Errorf("its schedule is not a string")
		}
	}
	if j.TimeZone, ok = res.Properties["timeZone"].(string); !ok || j.TimeZone == "" {
		return nil, fmt.Errorf("its timeZone is not a string")
	}
	if j.TimeoutSeconds, ok = intValue(res.Properties["timeoutSeconds"]); !ok || j.TimeoutSeconds <= 0 {
		return nil, fmt.Errorf("its timeoutSeconds is not a positive number")
	}
	if j.Retries, ok = intValue(res.Properties["retries"]); !ok || j.Retries < 0 {
		return nil, fmt.Errorf("its retries is not a number of zero or more")
	}
	switch j.Language, _ = res.Properties["language"].(string); j.Language {
	case LanguageGo:
		j.Binary = filepath.ToSlash(filepath.Join(binDir, j.Name))
	case LanguageTypeScript, LanguageRust:
	default:
		return nil, fmt.Errorf("its language is %q; the local provisioner runs %s, %s and %s jobs", j.Language, LanguageGo, LanguageTypeScript, LanguageRust)
	}
	env, err := envOf(res.Properties["env"])
	if err != nil {
		return nil, err
	}
	j.Env = env
	return j, nil
}

// envOf reads a node's env list.
func envOf(v any) ([]EnvVar, error) {
	if v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("its env is not a list")
	}
	out := make([]EnvVar, 0, len(list))
	for i, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("env[%d] is not an object", i)
		}
		name, _ := m["name"].(string)
		if name == "" {
			return nil, fmt.Errorf("env[%d] has no name", i)
		}
		secret, _ := m["secret"].(string)
		value, hasValue := m["value"]
		if (secret == "") == !hasValue {
			return nil, fmt.Errorf("env %s holds a value or a secret, not both or neither", name)
		}
		out = append(out, EnvVar{Name: name, Value: value, Secret: secret})
	}
	return out, nil
}
