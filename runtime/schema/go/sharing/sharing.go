// Package sharing is how a database's rows are shared with people it does
// not know yet (#1360, #1348): by links, by invitations sent to addresses,
// and by the people its documents mention. It runs through a Host, the
// generated ORM's database or a transaction of it, on Postgres and SQLite.
//
// A share link's row and an invitation's are read and written as the system,
// since nobody reads them but through here; whom a row itself is shared with
// is changed through the row's own repository, as the caller, so a link is
// made with every guard, the version and the audit entry of any other change
// of the row, and one that is refused leaves no link.
package sharing

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/share"
)

// DialectSQLite is what Host.Dialect answers on SQLite; any other is
// Postgres's.
const DialectSQLite = "sqlite"

// Row is one row a statement returned, by its columns' names.
type Row map[string]any

// Host is the database as a Store runs through it: the generated ORM's
// database, or a transaction of it. A statement reads every row of the
// context's tenant; Reads, Level, MayEdit, MayShare and Change keep to the
// context's caller.
type Host interface {
	Dialect() string
	Query(ctx context.Context, sql string, args ...any) ([]Row, error)
	Exec(ctx context.Context, sql string, args ...any) (int64, error)
	// Transaction runs fn in a transaction, or a savepoint of the host's own,
	// through a host over it.
	Transaction(ctx context.Context, fn func(Host) error) error
	// As is ctx as principal, System every row's reader, and Granted ctx's
	// caller past the check that it may share a row: what the holder of an
	// edit link writes as, once, when they accept it.
	As(ctx context.Context, principal access.Principal) context.Context
	System(ctx context.Context) context.Context
	Granted(ctx context.Context) context.Context
	// Caller is ctx's, and false outside any operation and for the system.
	Caller(ctx context.Context) (access.Principal, bool)
	// Tenant is ctx's tenant, "" for none.
	Tenant(ctx context.Context) string
	// NotFound is the ORM's error of a row that is not there.
	NotFound(message string) error
	IsNotFound(err error) bool
	// Reads is nil when ctx's caller reads the row, and NotFound's error when
	// it does not. MayEdit asks for the level edit too, and MayShare what a
	// change of whom the row is shared with asks: each answers a caller who
	// reads the row and may not with the ORM's refusal. With deleted, MayShare
	// asks it of a row in the trash too, whose links and invitations are
	// listed and revoked.
	Reads(ctx context.Context, typeName, key string) error
	// Level is the last level ctx's caller holds on the row, and NotFound's
	// error for one it does not see.
	Level(ctx context.Context, typeName, key string) (string, error)
	MayEdit(ctx context.Context, typeName, key string) error
	MayShare(ctx context.Context, typeName, key string, deleted bool) error
	// Change writes change to the row through its repository.
	Change(ctx context.Context, typeName, key string, change Change) error
	// Teams are the teams ids are members of, none for a database with none.
	Teams(ctx context.Context, ids []string) ([]string, error)
}

// Change is a change of whom a row is shared with: Add and Remove are ids of
// the list of the level Field names. Opens is of a private row, whose lists
// named nobody while it was: the audience becomes named and every level's
// list holds what Add gives it and no more, so that nobody the row was shared
// with before comes back. Field may be "" then.
type Change struct {
	Field       string
	Add, Remove []string
	Opens       bool
}

// Store shares the rows of a database.
type Store struct {
	host   Host
	def    *share.Definition
	people *People
	now    func() time.Time
}

// NewStore is the store of def over host; people is where the database keeps
// who its people are, nil when it keeps none.
func NewStore(host Host, def *share.Definition, people *People) *Store {
	if host == nil || def == nil {
		return nil
	}
	return &Store{host: inDialect(host), def: def, people: people, now: time.Now}
}

var (
	// ErrNoDatabase is every operation's error on a nil Store: a no-op
	// database's, or that of one that shares nothing.
	ErrNoDatabase = errors.New("sharing: no database, or one with no share links, invitations and mentions")
	// ErrLinkEnded is the one refusal of a token that opens nothing: unknown,
	// malformed, revoked, past its end, another tenant's, or of a row links
	// no longer open. Nothing tells them apart.
	ErrLinkEnded = errors.New("the share link has ended")
	// ErrNoLink is the refusal to say what the link of a request opens that
	// carries none.
	ErrNoLink = errors.New("the request carries no share link")
	// ErrSignInRequired is the refusal of an operation that takes a person to
	// a caller who is nobody or a link alone.
	ErrSignInRequired = errors.New("sign in to share a row")
	// ErrNotAPerson is the refusal of a link's acceptance to a caller who is
	// no user: an agent's run, a service or a party.
	ErrNotAPerson = errors.New("only a person accepts a share link")
	// ErrAccepted is the refusal to revoke an invitation somebody accepted:
	// they are among whom the row names by then.
	ErrAccepted = errors.New("the invitation was accepted; take the person out of the row's audience instead")
)

// InvalidError is a bad value of Field in what an operation was given.
type InvalidError struct {
	Field, Message string
}

func (e *InvalidError) Error() string { return e.Field + ": " + e.Message }

// person is ctx's caller where an operation takes one: signed in, and no
// share link alone.
func (s *Store) person(ctx context.Context) (access.Principal, error) {
	caller, ok := s.host.Caller(ctx)
	if !ok || caller.Subject == "" || caller.Kind == access.KindLink || access.UUIDText(caller.Subject) == "" {
		return access.Principal{}, ErrSignInRequired
	}
	return caller, nil
}

// sharer is ctx's caller, held to be one who may share the live row.
func (s *Store) sharer(ctx context.Context, h Host, typeName, key string) (access.Principal, error) {
	caller, err := s.person(ctx)
	if err != nil {
		return caller, err
	}
	return caller, h.MayShare(ctx, typeName, key, false)
}

// keeper holds ctx's caller to be one who may share the row, live or in the
// trash: who lists what was given to it, and takes it back. A link of a row
// in the trash opens nothing until the row is restored, and would again then.
func (s *Store) keeper(ctx context.Context, h Host, typeName, key string) error {
	if _, err := s.person(ctx); err != nil {
		return err
	}
	return h.MayShare(ctx, typeName, key, true)
}

// levelOf is the level of target, a type's, that name says.
func (s *Store) levelOf(typeName, name string) (share.Level, error) {
	for _, level := range s.def.Targets[typeName].Levels {
		if level.Level == name {
			return level, nil
		}
	}
	return share.Level{}, &InvalidError{Field: "level", Message: fmt.Sprintf("%s has no level %q", typeName, name)}
}

// ending is endsAt, held to come after now.
func (s *Store) ending(endsAt *time.Time) (any, error) {
	if endsAt == nil {
		return nil, nil
	}
	if !endsAt.After(s.now()) {
		return nil, &InvalidError{Field: "endsAt", Message: "is in the past"}
	}
	return endsAt.UTC(), nil
}

// lockTarget reads the audience of the row a link or an invitation opens, as
// the system, and holds the row for the transaction: false for one that is
// gone or deleted.
func (s *Store) lockTarget(ctx context.Context, h Host, typeName, key string) (audience string, there bool, err error) {
	return s.readTarget(ctx, h, typeName, key, words(h).forUpdate())
}

// readTarget is lockTarget with rest, the end of its statement, in place of
// the lock.
func (s *Store) readTarget(ctx context.Context, h Host, typeName, key, rest string) (audience string, there bool, err error) {
	target, ok := s.def.Targets[typeName]
	if !ok {
		return "", false, nil
	}
	w := words(h)
	q := &query{}
	where := quoted(target.Key) + " = " + q.arg(key)
	if target.UUID {
		where += w.uuid()
	}
	if target.Tenant != "" {
		where += " AND " + quoted(target.Tenant) + " = " + q.arg(h.Tenant(ctx)) + w.uuid()
	}
	if target.DeletedAt != "" {
		where += " AND " + quoted(target.DeletedAt) + " IS NULL"
	}
	rows, err := h.Query(h.System(ctx), "SELECT "+quoted(target.Audience)+" AS audience FROM "+quoted(target.Table)+" WHERE "+where+rest, q.args...)
	if err != nil || len(rows) == 0 {
		return "", false, err
	}
	return text(rows[0], "audience"), true, nil
}

// ---- statements ----

// query numbers a statement's arguments as it is written.
type query struct{ args []any }

func (q *query) arg(value any) string {
	q.args = append(q.args, value)
	return fmt.Sprintf("$%d", len(q.args))
}

func quoted(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

type sqlWords struct{ sqlite bool }

func words(h Host) sqlWords { return sqlWords{sqlite: h.Dialect() == DialectSQLite} }

// uuid makes a parameter a UUID on Postgres; SQLite holds one as text.
func (w sqlWords) uuid() string {
	if w.sqlite {
		return ""
	}
	return "::uuid"
}

func (w sqlWords) now() string {
	if w.sqlite {
		return "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')"
	}
	return "now()"
}

func (w sqlWords) text(expr string) string { return "CAST(" + expr + " AS TEXT)" }

// forUpdate locks the rows a read reads; a transaction on SQLite holds the
// database's write lock already.
func (w sqlWords) forUpdate() string {
	if w.sqlite {
		return ""
	}
	return " FOR UPDATE"
}

// sqliteHost runs a statement written for Postgres on SQLite: its parameters
// and its times in SQLite's form.
type sqliteHost struct{ Host }

var parameter = regexp.MustCompile(`\$(\d+)`)

func inDialect(h Host) Host {
	if _, ok := h.(sqliteHost); ok || h.Dialect() != DialectSQLite {
		return h
	}
	return sqliteHost{h}
}

func (h sqliteHost) Query(ctx context.Context, sql string, args ...any) ([]Row, error) {
	return h.Host.Query(ctx, parameter.ReplaceAllString(sql, "?$1"), sqliteArgs(args)...)
}

func (h sqliteHost) Exec(ctx context.Context, sql string, args ...any) (int64, error) {
	return h.Host.Exec(ctx, parameter.ReplaceAllString(sql, "?$1"), sqliteArgs(args)...)
}

func (h sqliteHost) Transaction(ctx context.Context, fn func(Host) error) error {
	return h.Host.Transaction(ctx, func(in Host) error { return fn(inDialect(in)) })
}

func sqliteArgs(args []any) []any {
	out := make([]any, len(args))
	for i, arg := range args {
		if at, ok := arg.(time.Time); ok {
			arg = at.UTC().Format("2006-01-02T15:04:05.000Z")
		}
		out[i] = arg
	}
	return out
}

func text(row Row, column string) string {
	switch v := row[column].(type) {
	case nil:
		return ""
	case string:
		return v
	case []byte:
		return string(v)
	default:
		return fmt.Sprint(v)
	}
}

func timeOf(row Row, column string) *time.Time {
	switch v := row[column].(type) {
	case time.Time:
		at := v.UTC()
		return &at
	case string, []byte:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999"} {
			if at, err := time.Parse(layout, text(row, column)); err == nil {
				at = at.UTC()
				return &at
			}
		}
	}
	return nil
}

func boolean(row Row, column string) bool {
	switch v := row[column].(type) {
	case bool:
		return v
	case int64:
		return v != 0
	}
	return false
}
