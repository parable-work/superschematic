package servergen

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/apideps"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/envgen"

	ir "github.com/parable-work/superschematic/ir"
)

// shareHandle returns the handle of service an earlier API of the
// entrypoint planned, or plans it with plan and records it: the APIs of one
// entrypoint that call a service, or list a bucket or memory store, share
// one client, bucket or store.
func shareHandle[H any](byService map[string]H, all *[]H, service string, plan func() (H, error)) (H, error) {
	if h, ok := byService[service]; ok {
		return h, nil
	}
	h, err := plan()
	if err != nil {
		return h, err
	}
	byService[service] = h
	*all = append(*all, h)
	return h, nil
}

// handleSite resolves edges with the config of the first API to open each
// service. The config key and the expression that reads it need not match.
type handleSite struct {
	schema       string
	databaseKind string
	fields       map[handleEdge]handleField
}

type handleEdge struct {
	kind    ir.EdgeKind
	service string
}

type handleField struct {
	key, from string
}

func (p *DeployablePlan[D, C]) site(schema string, config *envgen.ConfigOutput, variable string, property func(envgen.DerivedField) string) handleSite {
	h := handleSite{schema: schema, databaseKind: p.Kind}
	if config != nil && variable != "" {
		h.fields = make(map[handleEdge]handleField, len(config.Derived))
		for _, f := range config.Derived {
			h.fields[handleEdge{f.Kind, f.Service}] = handleField{f.Key, variable + "." + property(f)}
		}
	}
	return h
}

func (h handleSite) field(kind ir.EdgeKind, service string) (handleField, bool) {
	field, ok := h.fields[handleEdge{kind, service}]
	return field, ok
}

func (p *DeployablePlan[D, C]) binding(site handleSite, edge ir.EdgeKind, service string) (handleField, error) {
	if field, ok := site.field(edge, service); ok {
		return field, nil
	}
	what := service + ", which it calls"
	switch edge {
	case ir.EdgeBucket:
		what = "bucket " + service + ", which it lists"
	case ir.EdgeMemoryStore:
		what = "memory store " + service + ", which it lists"
	}
	return handleField{}, fmt.Errorf("stack %s: %s %s serves %s, whose config has no field for %s", p.Stack, p.Kind, p.Server, site.schema, what)
}

type clientCall[C any] struct {
	Field  string
	Client *C
}

type apiHandles[C any] struct {
	calls     []clientCall[C]
	buckets   []BucketUse
	stores    []MemoryStoreUse
	rateLimit *MemoryStore
}

// preferredStore is used for both confirmations and subscription fanout.
func (h apiHandles[C]) preferredStore() *MemoryStore {
	if h.rateLimit != nil || len(h.stores) == 0 {
		return h.rateLimit
	}
	return h.stores[0].Store
}

type handleTarget[C any] struct {
	client        func(apideps.Call, handleField) *C
	bucket, store func(string) string
	useRateLimit  bool
	// Rust checks file storage before opening any memory store and allocates
	// its router options when the rate-limit store is encountered.
	afterBuckets func([]BucketUse) error
	onRateLimit  func()
}

// handles visits calls, buckets and stores in declaration order. The
// allocator runs only for a new handle, while each API keeps its own uses.
func (p *DeployablePlan[D, C]) handles(site handleSite, deps apideps.Core, taken *codegen.NameAllocator, target handleTarget[C]) (apiHandles[C], error) {
	var h apiHandles[C]
	for _, call := range deps.Calls {
		c, err := shareHandle(p.clients, &p.Clients, call.Service, func() (*C, error) {
			field, err := p.binding(site, ir.EdgeHTTP, call.Service)
			if err != nil {
				return nil, err
			}
			return target.client(call, field), nil
		})
		if err != nil {
			return h, err
		}
		h.calls = append(h.calls, clientCall[C]{Field: call.Field, Client: c})
	}
	for _, b := range deps.Buckets {
		bucket, err := shareHandle(p.buckets, &p.Buckets, b.Service, func() (*Bucket, error) {
			field, err := p.binding(site, ir.EdgeBucket, b.Service)
			if err != nil {
				return nil, err
			}
			return &Bucket{Service: b.Service, Var: taken.Take(target.bucket(b.Service)), Field: field.key, From: field.from}, nil
		})
		if err != nil {
			return h, err
		}
		h.buckets = append(h.buckets, BucketUse{Field: b.Field, Bucket: bucket, ContentAddressed: b.ContentAddressed, MaxBytes: b.MaxBytes})
	}
	if target.afterBuckets != nil {
		if err := target.afterBuckets(h.buckets); err != nil {
			return h, err
		}
	}
	for _, m := range deps.MemoryStores {
		store, err := shareHandle(p.stores, &p.MemoryStores, m.Service, func() (*MemoryStore, error) {
			field, err := p.binding(site, ir.EdgeMemoryStore, m.Service)
			if err != nil {
				return nil, err
			}
			return &MemoryStore{Service: m.Service, Var: taken.Take(target.store(m.Service)), Field: field.key, From: field.from}, nil
		})
		if err != nil {
			return h, err
		}
		h.stores = append(h.stores, MemoryStoreUse{Field: m.Field, Store: store})
		if target.useRateLimit && m.Service == deps.RateLimitStore {
			h.rateLimit = store
			if target.onRateLimit != nil {
				target.onRateLimit()
			}
		}
	}
	return h, nil
}

type subscriptionStore[D any] struct {
	database *D
	store    *MemoryStore
}

// A hub shares notices through the first subscribing API that lists a store.
// Delay bridge name allocation until all APIs have allocated their handles.
func (p *DeployablePlan[D, C]) subscribe(db *D, h apiHandles[C]) {
	if store := h.preferredStore(); db != nil && store != nil {
		p.subscribers = append(p.subscribers, subscriptionStore[D]{db, store})
	}
}

func (p *DeployablePlan[D, C]) attachStores(attach func(*D, *MemoryStore)) {
	seen := map[*D]bool{}
	for _, sub := range p.subscribers {
		if !seen[sub.database] {
			attach(sub.database, sub.store)
			seen[sub.database] = true
		}
	}
}
