package rustrestgen

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/apigen"
)

// ErasureFile is the generated module file serving @erasureOperations routes (#926).
const ErasureFile = "erasure.rs"

// ErasureInfo describes one @erasureOperations(Root) route served by src/erasure.rs.
type ErasureInfo struct {
	Database string
	Op       string
	Root     string
}

func erasureInfo(endpoint apigen.EndpointInfo, info EndpointInfo) (*ErasureInfo, error) {
	op := endpoint.ErasureOperation()
	if op == nil {
		return nil, nil
	}
	if op.Database == "" || op.Root == "" || op.Op == "" {
		return nil, fmt.Errorf("rustrestgen: %s.%s serves erasure (#926) with incomplete marker", info.Namespace, info.Name)
	}
	return &ErasureInfo{
		Database: op.Database,
		Op:       op.Op,
		Root:     op.Root,
	}, nil
}

// HasErasureOperations reports whether the Rust API serves any @erasureOperations routes.
func (o *APIOutput) HasErasureOperations() bool {
	return len(o.ErasureEndpoints()) > 0
}

// ErasureEndpoints returns all erasure endpoints in route order.
func (o *APIOutput) ErasureEndpoints() []EndpointInfo {
	var out []EndpointInfo
	for _, ep := range o.Endpoints {
		if ep.Erasure != nil {
			out = append(out, ep)
		}
	}
	return out
}

// ErasureInterfacesUse renders the `use crate::interfaces::{...};` statement for src/erasure.rs.
func (o *APIOutput) ErasureInterfacesUse() string {
	var names []string
	for _, ep := range o.ErasureEndpoints() {
		names = append(names, ep.ArgsName)
	}
	return "use crate::interfaces::{" + joinNames(names) + "};"
}
