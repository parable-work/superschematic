package migrate_test

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/postgres"
)

// refusedSchemas are names CheckSchema refuses, each with a word of its
// reason. The CLI's tests and the Postgres tests refuse the same names.
var refusedSchemas = map[string]string{
	"":                         "is empty",
	"App":                      "lowercase letters",
	"app-one":                  "lowercase letters",
	"app one":                  "lowercase letters",
	"1app":                     "lowercase letters",
	"app.one":                  "lowercase letters",
	`"app"`:                    "lowercase letters",
	"app;DROP SCHEMA app":      "lowercase letters",
	"app\x00":                  "lowercase letters",
	"app\n":                    "lowercase letters",
	"caf" + string(rune(0xe9)): "lowercase letters",
	"pg_catalog":               "starts with pg_",
	"pg_temp":                  "starts with pg_",
	"pg_app":                   "starts with pg_",
	"information_schema":       "Postgres's own",
	strings.Repeat("a", 64):    "at most 63",
}

// TestCheckSchema: a target schema's name is lowercase letters, digits and
// _, starting with a letter or _, at most 63 bytes, not pg_... and not
// information_schema. public is valid. A refused name is a *SchemaError
// and a refusal.
func TestCheckSchema(t *testing.T) {
	for _, name := range []string{"public", "app", "app_one", "_app", "a", "a1", "pgapp", "p_g_", strings.Repeat("a", 63)} {
		if err := migrate.CheckSchema(name); err != nil {
			t.Errorf("CheckSchema(%q) = %v, want it valid", name, err)
		}
	}
	for name, why := range refusedSchemas {
		err := migrate.CheckSchema(name)
		var schemaErr *migrate.SchemaError
		if !errors.As(err, &schemaErr) || !errors.Is(err, migrate.ErrRefused) || schemaErr.Name != name || schemaErr.Missing {
			t.Errorf("CheckSchema(%q) = %v, want a SchemaError that is a refusal", name, err)
			continue
		}
		if !strings.Contains(err.Error(), why) {
			t.Errorf("CheckSchema(%q) = %q, which does not say %q", name, err, why)
		}
	}
}

// TestSchemaLockKey: the advisory lock key of a target schema's runs is
// the first eight bytes, big-endian, of the SHA-256 of
// superschematic_migrate_schema:<n>:<schema>:<service>, read as a signed
// 64-bit integer (computed with shasum). The schema's length keeps two
// pairs whose names join to the same text apart, and no key is the key of
// the service without a schema.
func TestSchemaLockKey(t *testing.T) {
	for _, c := range []struct {
		schema, service string
		want            int64
	}{
		{"app_one", "shop", -8985982428132354985}, // 834b60976544d457...
		{"a", "b_c", -3096605018760667034},        // d506a62457142066...
		{"a_b", "c", 2889949257763972533},         // 281b2989cfece5b5...
		{"public", "shop", -2789933826842229432},  // d94829f758390548...
	} {
		if got := migrate.SchemaLockKey(c.schema, c.service); got != c.want {
			t.Errorf("SchemaLockKey(%q, %q) = %d, want %d", c.schema, c.service, got, c.want)
		}
	}
	keys := map[int64]string{migrate.LockKey("shop"): "shop alone", migrate.LockKey("a_b_c"): "a_b_c alone", migrate.LockKey("a:b_c"): "a:b_c alone"}
	for _, pair := range [][2]string{{"a", "b_c"}, {"a_b", "c"}, {"a", "b:c"}, {"a:b", "c"}, {"public", "shop"}, {"shop", "public"}, {"app_one", "shop"}, {"app_two", "shop"}} {
		key := migrate.SchemaLockKey(pair[0], pair[1])
		if other, ok := keys[key]; ok {
			t.Errorf("SchemaLockKey(%q, %q) is the key of %s", pair[0], pair[1], other)
		}
		keys[key] = pair[0] + " and " + pair[1]
	}
}

// TestOpenChecksTheSchemaBeforeItConnects: the Postgres driver refuses a
// target schema's name before it dials, so no statement reaches a database
// for it.
func TestOpenChecksTheSchemaBeforeItConnects(t *testing.T) {
	for name := range refusedSchemas {
		if name == "" {
			// The empty Options.Schema is no target schema; the command line
			// and a job document refuse a schema given empty.
			continue
		}
		dialed := false
		_, err := postgres.Open(context.Background(), "postgres://nobody@migrate.invalid/none?sslmode=disable", postgres.Options{
			Schema: name,
			Dial: func(context.Context, string, string) (net.Conn, error) {
				dialed = true
				return nil, errors.New("the test dials nothing")
			},
		})
		var schemaErr *migrate.SchemaError
		if !errors.As(err, &schemaErr) || !errors.Is(err, migrate.ErrRefused) || schemaErr.Name != name {
			t.Errorf("Open with schema %q = %v, want a SchemaError", name, err)
		}
		if dialed {
			t.Errorf("Open with schema %q dialed the database", name)
		}
	}
}
