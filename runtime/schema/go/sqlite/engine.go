// Package sqlite runs generated Go repositories and queues on database/sql.
// The caller supplies the SQLite driver and the generated package supplies
// the statements, column descriptors, tenant context and error sentinels.
// Like the generated types, this package uses the superscalar Go bindings
// and requires CGO and a matching superscalar archive.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
)

// Engine binds a generated module's error identities, tenancy policy
// and SQL dialect constants. One immutable binding serves all its tables.
type Engine struct {
	ErrNotFound, ErrPageKey                    error
	VersionConflict                            func(string) error
	Tenant                                     func(ctx context.Context, forInsert bool) (string, bool, error)
	SetExcluded, Excluded                      string
	MaxParameters                              int
	VectorCosine, VectorL2, VectorInnerProduct string
}

// Querier is the pool or transaction a repository runs on.
type Querier interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// Column is a column of a table on SQLite: the member of the row's
// JSON it is, and how its column holds it.
type Column struct {
	// Name is the column, quoted as a statement lists it, and member the
	// member of the row's JSON; relationKey is the member of the target's
	// key a to-one relation's column holds, under member.
	Name, Quoted, Member, RelationKey string
	// How the column, or each element of a list, holds its value.
	UUID, Timestamp, Boolean, Interval, Numeric, Binary, JSON, JSONNull, List bool
	// Key is the primary key, written only when set; auto a column the
	// database fills on a create; zeroUnset one a create leaves to its
	// default when it holds its zero value; enumDefault the schema
	// default a required enum takes when unset.
	Key, Auto, ZeroUnset bool
	NullZero             bool // optional with no default, NULL leaves the field zero
	EnumDefault          string
	// Empty is the JSON of an empty list or map, [] or {}, for a column that
	// holds that kind of JSON alone, which stores a nil one so; required is
	// one that a create stores so when it is unset.
	Empty    string
	Required bool
	// References is the table a to-one relation's column points at, and
	// probe the read of whether a row of it holds a key.
	References, Probe string
	// Pairs are the columns of the fields that the link holds equal on both
	// rows (within), whose values probe takes after the key.
	Pairs           []string
	RefTenantScoped bool
	// document checks what a RichText column is written (#1348).
	Document func([]byte) error
	// Encrypted is an Encrypted<T> field's column, which holds its
	// envelope's text (D85): typeTag is its v2 type tag, "" for a
	// string's v1 one, and bidx its @blindIndex companion column, quoted,
	// or "" (#661).
	Encrypted           bool
	TypeTag, BlindIndex string
}

// Statements are a table's statements on SQLite (sqlutil). updatedAt
// is filled already: the database's clock, it takes no argument.
type Statements struct {
	Columns, QualifiedColumns, GetOne, GetMany, LiveWhere, Live, LiveCondition            string
	Deleted, DeletedCondition                                                             string
	FindOne, FindMany, Count, Page, PageAfterKey, PageAfter, PageAfterNulls               string
	PageOrder, PageOrderNulls, PageTiebreak, PageKeyExists                                string
	Insert, InsertMany, Update, VersionFence, Returning, UpdateMany, UpdatedAt, UpdatedBy string
	Upsert, SoftDelete, SoftDeleteIfVersion, SoftDeleteMany, Delete, DeleteIfVersion      string
	DeleteMany, Version, Stale, Reseal                                                    string
	Nearest                                                                               string
	TenantColumn, TenantCondition, TenantAnd                                              string
}

// UniqueKey is a key an upsert is keyed by on SQLite.
type UniqueKey struct {
	Conflict, Keep, Rows, Held string
	Columns                    []string
	Expression                 bool
	ExprSQL, EvalSQL, RowsSQL  string
}

// Table is a table on SQLite: its columns, its statements, and the
// audit columns its writes stamp.
type Table struct {
	Engine       *Engine
	TypeName     string
	Plan         *Plan
	Quoted       string
	Columns      []Column
	Key          int
	SoftDelete   bool
	DeletedBy    bool
	HasVersion   bool
	TenantScoped bool
	Statements   Statements
}

// RequireTenant gets the active tenant ID for a scoped table. A system
// caller may bypass the predicate for reads and non-insert operations.
func (t *Table) RequireTenant(ctx context.Context, forInsert bool) (string, bool, error) {
	if !t.TenantScoped {
		return "", false, nil
	}
	return t.Engine.tenant(ctx, forInsert)
}

func (e *Engine) tenant(ctx context.Context, forInsert bool) (string, bool, error) {
	if e == nil || e.Tenant == nil {
		return "", false, errors.New("orm: no SQLite tenant resolver")
	}
	return e.Tenant(ctx, forInsert)
}
