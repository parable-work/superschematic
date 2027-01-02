package servergen

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apideps"
	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
)

// DeployablePlan owns the decisions shared by the three entrypoint planners.
// D and C are the target's database and client. A plan lasts one entrypoint,
// so independent entrypoints never share a handle or a name allocator.
type DeployablePlan[D, C any] struct {
	Stack, Kind, Server string
	GraceSeconds        int
	Clients             []*C
	Buckets             []*Bucket
	MemoryStores        []*MemoryStore

	databases   map[string]*D
	clients     map[string]*C
	buckets     map[string]*Bucket
	stores      map[string]*MemoryStore
	subscribers []subscriptionStore[D]
}

// Validate cardinality before looking at the first API. Keep the same
// precedence when a caller supplies more than one kind of input.
func newDeployablePlan[D, C any](stack, server string, count int, job *JobInput, worker *WorkerInput, deriver *DeriverInput, app bool) (*DeployablePlan[D, C], error) {
	p := &DeployablePlan[D, C]{
		Stack: stack, Server: server, Kind: "server",
		databases: map[string]*D{}, clients: map[string]*C{},
		buckets: map[string]*Bucket{}, stores: map[string]*MemoryStore{},
	}
	article := "a"
	switch {
	case job != nil:
		p.Kind = "job"
	case worker != nil:
		p.Kind = "worker"
		p.GraceSeconds = worker.GraceSeconds
		if p.GraceSeconds <= 0 {
			p.GraceSeconds = ir.DefaultWorkerGraceSeconds
		}
	case deriver != nil:
		p.Kind = "deriver"
	case app:
		p.Kind, article = "app", "an"
	case count == 0:
		return nil, fmt.Errorf("stack %s: server %s serves no API", stack, server)
	default:
		return p, nil
	}
	if count != 1 {
		return nil, fmt.Errorf("stack %s: %s %s runs %s %s of %d APIs; %s %s belongs to one", stack, p.Kind, server, article, p.Kind, count, article, p.Kind)
	}
	return p, nil
}

func (p *DeployablePlan[D, C]) missing(name, schema, what string) error {
	return fmt.Errorf("stack %s: %s %s runs %s of %s, which declares no such %s", p.Stack, p.Kind, p.Server, name, schema, what)
}

func (p *DeployablePlan[D, C]) job(name, schema string, jobs []apideps.Job) (*Job, error) {
	for _, j := range jobs {
		if j.Name == name {
			return &Job{Name: j.Name, Method: j.Method}, nil
		}
	}
	return nil, p.missing(name, schema, "job")
}

// Rust keeps its authored, runtime and behavior workers in separate lists.
// Resolve a name before checking the queue, in the target's list order.
func planWorker[D, C, W any](p *DeployablePlan[D, C], name, schema, database string, fields func(W) (string, string), groups ...[]W) (W, error) {
	var zero W
	for _, group := range groups {
		for _, worker := range group {
			candidate, queue := fields(worker)
			if candidate != name {
				continue
			}
			if database == "" {
				return zero, fmt.Errorf("stack %s: worker %s of %s claims queue %s, and %s connects to no database", p.Stack, p.Server, schema, queue, schema)
			}
			return worker, nil
		}
	}
	return zero, p.missing(name, schema, "worker")
}

func checkAPIRoutes[A any](stack, server string, apis []A, routes func(A) *apigen.APIOutput) error {
	in := Input{Stack: stack, Server: server}
	for _, a := range apis {
		in.APIs = append(in.APIs, APIInput{Output: routes(a)})
	}
	return checkRoutes(in)
}

// database opens the primary database only on first use. Subsequent APIs
// share the original configuration and consume no further names.
func (p *DeployablePlan[D, C]) database(site handleSite, service string, all *[]*D, open func(handleField) *D) (*D, error) {
	return shareHandle(p.databases, all, service, func() (*D, error) {
		field, ok := site.field(ir.EdgeSQL, service)
		if !ok {
			return nil, fmt.Errorf("stack %s: %s %s serves %s, whose config has no field for its database %s", p.Stack, site.databaseKind, p.Server, site.schema, service)
		}
		return open(field), nil
	})
}

// extraDatabase opens an auth, graph or search database when it was not
// already opened for a served API. These also support environment fallback.
func (p *DeployablePlan[D, C]) extraDatabase(service string, all *[]*D, open func() *D) *D {
	if db := p.databases[service]; db != nil {
		return db
	}
	db := open()
	p.databases[service] = db
	*all = append(*all, db)
	return db
}

func includeCloudSQL(all *[]string, enabled []string, db string) {
	if slices.Contains(enabled, db) && !slices.Contains(*all, db) {
		*all = append(*all, db)
	}
}

// dockerContext is the absolute root of an image build. Files outside it
// cannot be copied into the image.
type dockerContext string

func (root dockerContext) rel(p string) (string, bool) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	r, err := filepath.Rel(string(root), abs)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(r), true
}

func (root dockerContext) outside(what, p string) string {
	return fmt.Sprintf("%s %s lies outside the repository root %s, the build context", what, p, root)
}
