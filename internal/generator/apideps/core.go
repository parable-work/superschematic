// Package apideps describes the resources shared by the API generators
// and their server plans. Names are already in the target's spelling.
package apideps

import (
	"fmt"
	"strings"
)

// Core is the common part of the dependencies an API receives at startup.
// The generators keep their own wiring, configuration and database types.
type Core struct {
	Database       string
	FormulaSource  string
	Calls          []Call
	Buckets        []Bucket
	MemoryStores   []MemoryStore
	RateLimitStore string
}

// Call is the SDK client of another API. Only the selected target's
// import coordinates are filled.
type Call struct {
	Service       string
	Field         string
	Client        string
	Module, Alias string // Go module and import alias
	Package       string // TypeScript package
	Crate, Path   string // Rust crate and path relative to the API crate
}

// CrateIdent is the SDK crate as Rust source spells it.
func (c Call) CrateIdent() string {
	return strings.ReplaceAll(c.Crate, "-", "_")
}

// Bucket is a provider-neutral bucket handle. A content-addressed bucket
// puts at most MaxBytes (D142).
type Bucket struct {
	Service          string
	Field            string
	ContentAddressed bool
	MaxBytes         int64
}

// MemoryStore is a provider-neutral memory store (D75). Definitions is
// the module, package or crate that names its channels and keys, or empty
// when the store writes none.
type MemoryStore struct {
	Service         string
	Field           string
	Definitions     string
	Modules         []string // Go types modules reached by the definitions
	DefinitionsPath string   // Rust path relative to the API crate
}

// Job is a method of the generated Jobs interface (D52). A job with
// an empty schedule runs only on demand.
type Job struct {
	Name     string
	Method   string
	Schedule string
	// The Rust server also reads the execution policy here (D65).
	TimeZone       string
	TimeoutSeconds int
	Retries        int
}

// CheckFields checks each kind of dependency in declaration order, after
// reserving the generator's built-in fields. It returns the owners for
// targets that also add runtime fields.
func (d Core) CheckFields(generator, schema, member string, reserved []string) (map[string]string, error) {
	seen := map[string]string{}
	for _, name := range reserved {
		seen[name] = "Deps." + name
	}
	for _, call := range d.Calls {
		if prev, clash := seen[call.Field]; clash {
			return nil, fmt.Errorf("%s: %s calls %s, whose client would be Deps.%s, the %s of %s", generator, schema, call.Service, call.Field, member, prev)
		}
		seen[call.Field] = call.Service
	}
	for _, b := range d.Buckets {
		if prev, clash := seen[b.Field]; clash {
			return nil, fmt.Errorf("%s: %s lists bucket %s, which would be Deps.%s, the %s of %s", generator, schema, b.Service, b.Field, member, prev)
		}
		seen[b.Field] = b.Service
	}
	for _, m := range d.MemoryStores {
		if prev, clash := seen[m.Field]; clash {
			return nil, fmt.Errorf("%s: %s lists memory store %s, which would be Deps.%s, the %s of %s", generator, schema, m.Service, m.Field, member, prev)
		}
		seen[m.Field] = m.Service
	}
	return seen, nil
}
