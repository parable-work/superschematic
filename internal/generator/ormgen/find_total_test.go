package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
)

// findTotalFixtures are the fixtures the go.orm_find_total text tests
// render: fixture-db's versioned tables and their to-one relation,
// fixture-ledger-db's repositories on SQLite, and fixture-queries-db's
// projections.
var findTotalFixtures = []string{"fixture-db", tableParityFixture, queriesFixture}

// renderFindTotal writes the ORM of fixture under n into a temporary
// directory and returns its files by name.
func renderFindTotal(t *testing.T, fixture string, n naming.Naming) map[string]string {
	t.Helper()
	output := generateFixture(t, fixture, func(o *Options) { o.Naming = n })
	if fixture == tableParityFixture && !output.HasSQLiteRepositories() {
		t.Fatalf("%s has no repositories on SQLite", fixture)
	}
	dir := t.TempDir()
	if err := WriteORM(output, dir); err != nil {
		t.Fatalf("write %s: %v", fixture, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[entry.Name()] = string(data)
	}
	return files
}

// TestFindTotalUnlessSkippedIsTheCoresOutput: go.orm_find_total written out
// at its default, "unless_skipped", renders every file of each fixture
// byte for byte as a naming file without the key does, and no file names
// WithTotal, DefaultFindLimit or ErrDefaultLimitExceeded. The goldens hold
// the files a naming file without the key renders.
func TestFindTotalUnlessSkippedIsTheCoresOutput(t *testing.T) {
	for _, fixture := range findTotalFixtures {
		t.Run(fixture, func(t *testing.T) {
			without := renderFindTotal(t, fixture, naming.Naming{})
			written := renderFindTotal(t, fixture, naming.Naming{Go: naming.GoConfig{ORMFindTotal: naming.GoFindTotalUnlessSkipped}})
			if len(without) != len(written) {
				t.Fatalf("the key at its default writes %d files, without it %d", len(written), len(without))
			}
			for name, want := range without {
				if written[name] != want {
					t.Errorf("%s differs with go.orm_find_total = %q", name, naming.GoFindTotalUnlessSkipped)
				}
				for _, word := range []string{"WithTotal", "DefaultFindLimit", "ErrDefaultLimitExceeded", "historyReadLimit"} {
					if strings.Contains(want, word) {
						t.Errorf("%s names %s under the default", name, word)
					}
				}
			}
		})
	}
}

// TestFindTotalWithTotalBuilds builds and vets the ORM module of each
// fixture under go.orm_find_total = "with_total": the Postgres
// repositories, the repositories on SQLite and the projections,
// fixture-vectors-db's Nearest, which reads through findRows as FindMany
// does, and fixture-audience-queries-db's per-record access, whose reads
// through FindMany set SkipCount.
func TestFindTotalWithTotalBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	for _, fixture := range append(findTotalFixtures, "fixture-vectors-db", "fixture-audience-queries-db") {
		t.Run(fixture, func(t *testing.T) {
			ormDir := generateORMModuleAt(t, filepath.Join(fixturesDir, fixture), fixture, func(o *Options) {
				o.Naming = naming.Naming{Go: naming.GoConfig{ORMFindTotal: naming.GoFindTotalWithTotal}}
				o.SQLite = fixture == tableParityFixture
			})
			runORMModule(t, ormDir)
		})
	}
}

// TestFindTotalWithTotalCountsOnRequest: under go.orm_find_total =
// "with_total" each FindOptions has WithTotal and keeps SkipCount, FindMany
// counts only when WithTotal is set and reads one row past
// DefaultFindLimit with no Limit, refusing more rows before it hydrates a
// relation, the history list reads refuse the same way, and database.go
// exports the limit and the error. It holds for the Postgres repositories,
// the repositories on SQLite and the projections.
func TestFindTotalWithTotalCountsOnRequest(t *testing.T) {
	withTotal := naming.Naming{Go: naming.GoConfig{ORMFindTotal: naming.GoFindTotalWithTotal}}
	contains := func(t *testing.T, files map[string]string, name string, wants ...string) {
		t.Helper()
		got, ok := files[name]
		if !ok {
			t.Fatalf("no %s", name)
		}
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s does not hold %q", name, want)
			}
		}
	}
	lacks := func(t *testing.T, files map[string]string, name string, unwanted ...string) {
		t.Helper()
		for _, word := range unwanted {
			if strings.Contains(files[name], word) {
				t.Errorf("%s holds %q", name, word)
			}
		}
	}

	t.Run("postgres", func(t *testing.T) {
		files := renderFindTotal(t, "fixture-db", withTotal)
		contains(t, files, "database.go",
			"const DefaultFindLimit = 100",
			`ErrDefaultLimitExceeded = fmt.Errorf("more than %d rows match a read with no Limit", DefaultFindLimit)`,
			"func historyReadLimit(limit int) (int, int) {",
		)
		contains(t, files, "query.go",
			"type TenantUserFindOptions struct {",
			"\tWithTotal bool\n\t// SkipCount has no effect: FindMany counts only when WithTotal is set.",
			"\tSkipCount bool\n",
		)
		if got := strings.Count(files["query.go"], "\tWithTotal bool\n"); got != 2 {
			t.Errorf("query.go declares WithTotal %d times, want once in each of Tenant's and TenantUser's FindOptions", got)
		}
		contains(t, files, "repository_tenant_user.go",
			"refuseOverDefault := limit <= 0 && !opts.WithTotal",
			"queryLimit = limit + 1",
			"\tif opts.WithTotal {\n\t\tcountQuery := ",
			"\tif !opts.WithTotal {\n\t\ttotalCount = len(results)\n\t}",
			`return nil, fmt.Errorf("TenantUser.%s: %w: set Limit and page, or set WithTotal", method, ErrDefaultLimitExceeded)`,
			`return nil, fmt.Errorf("TenantUser.ListVersions: %w: set Limit and page", ErrDefaultLimitExceeded)`,
			`return nil, fmt.Errorf("TenantUser.ListAsOfByTenantID: %w: set Limit and page", ErrDefaultLimitExceeded)`,
			"limit, queryLimit := historyReadLimit(opts.Limit)",
		)
		lacks(t, files, "repository_tenant_user.go", "!opts.SkipCount", "totalCount := -1")
		// The refusal comes before the relation reads.
		repo := files["repository_tenant_user.go"]
		refusal := strings.Index(repo, "if refuseOver > 0 && len(results) > refuseOver {")
		hydration := strings.Index(repo, "// Batch hydrate relationships")
		if refusal < 0 || hydration < 0 || refusal > hydration {
			t.Errorf("findRows refuses at %d and hydrates at %d, want the refusal first", refusal, hydration)
		}
	})

	t.Run("sqlite", func(t *testing.T) {
		files := renderFindTotal(t, tableParityFixture, withTotal)
		contains(t, files, "sqlite_entry.go",
			"refuseOverDefault := limit <= 0 && !opts.WithTotal",
			"queryLimit, opts.Offset, !opts.WithTotal)",
			`return nil, 0, fmt.Errorf("Entry.FindMany: %w: set Limit and page, or set WithTotal", ErrDefaultLimitExceeded)`,
			"related.WithTotal = false",
		)
		lacks(t, files, "sqlite_entry.go", "opts.SkipCount)", "skip.SkipCount = true")
		decode := strings.Index(files["sqlite_entry.go"], "rows, err := r.decode(ctx, records, opts.Fields, true)")
		refusal := strings.Index(files["sqlite_entry.go"], `"Entry.FindMany: %w`)
		if refusal < 0 || decode < refusal {
			t.Errorf("FindMany on SQLite refuses at %d and decodes at %d, want the refusal first", refusal, decode)
		}
	})

	t.Run("projections", func(t *testing.T) {
		files := renderFindTotal(t, queriesFixture, withTotal)
		contains(t, files, "projections.go",
			"\tWithTotal bool\n",
			"refuseOverDefault := limit <= 0 && !opts.WithTotal",
			"\tif opts.WithTotal {\n",
			"buildLimitOffsetClauseTyped(queryLimit, opts.Offset)",
			"set Limit and page, or set WithTotal\", ErrDefaultLimitExceeded)",
		)
		lacks(t, files, "projections.go", "!opts.SkipCount", "total := -1")
	})
}
