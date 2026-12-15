package servergen

import (
	"fmt"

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

// handleSite is the API of an entrypoint that plans a handle: the fields
// its config derives from the stack's edges, keyed by edge and service, and
// what a refusal names.
type handleSite struct {
	Stack, Kind, Server, Schema string
	Derived                     map[string]string
	Config                      bool
}

// key returns the key of the config field that holds the address of service
// along edge, and refuses an API whose config holds none.
func (h handleSite) key(edge ir.EdgeKind, service string) (string, error) {
	if key, ok := h.Derived[string(edge)+" "+service]; ok && h.Config {
		return key, nil
	}
	what := service + ", which it calls"
	switch edge {
	case ir.EdgeBucket:
		what = "bucket " + service + ", which it lists"
	case ir.EdgeMemoryStore:
		what = "memory store " + service + ", which it lists"
	}
	return "", fmt.Errorf("stack %s: %s %s serves %s, whose config has no field for %s", h.Stack, h.Kind, h.Server, h.Schema, what)
}
