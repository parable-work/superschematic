// Package tenantsql scopes the statements emitted by the Go rules adapter.
package tenantsql

import (
	"context"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
)

// TenantResolver extracts the active tenant from ctx for a tenant-scoped rules
// store. It returns (tenantID, true, false, nil) when a tenant is active,
// ("", false, true, nil) when system bypass is active without a tenant, or a
// non-nil error (such as ErrNoTenantInContext) when tenant context is missing.
type TenantResolver func(ctx context.Context) (tenantID string, hasTenant bool, bypass bool, err error)

// Store applies a dialect's tenant predicates to reads, writes and checks.
// The wrapped store retains its own locks and change-set semantics.
type Store struct {
	rules.Store
	Tables  map[string]bool
	Resolve TenantResolver
	Options Options
}

func (s *Store) Query(ctx context.Context, text string, values ...any) ([][]any, error) {
	rewritten, bound, err := Rewrite(ctx, text, values, s.Tables, s.Resolve, s.Options)
	if err != nil {
		return nil, err
	}
	return s.Store.Query(ctx, rewritten, bound...)
}

func (s *Store) Apply(ctx context.Context, statements []rules.Statement) (bool, error) {
	if len(statements) == 0 {
		return true, nil
	}
	rewritten := make([]rules.Statement, len(statements))
	for i, st := range statements {
		text, values, err := Rewrite(ctx, st.Text, st.Values, s.Tables, s.Resolve, s.Options)
		if err != nil {
			return false, err
		}
		st.Text = text
		st.Values = values
		rewritten[i] = st
	}
	return s.Store.Apply(ctx, rewritten)
}
