package queryverify

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

func tenantVerifySchema(sql string) *ir.Schema {
	s := ir.NewSchema("tenant-db", ir.SchemaKindDB)
	s.Scalars["Identity.UUID"] = &ir.ScalarDef{
		Name:              "Identity.UUID",
		LanguagePrimitive: ir.LanguageString,
		TypeMappings:      map[string]string{"sql": "UUID"},
	}
	s.Types["Workspace"] = &ir.TypeDef{
		Name:   "Workspace",
		Role:   ir.RoleDBTable,
		Tenant: &ir.TenantDef{},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
		},
	}
	s.Types["Project"] = &ir.TypeDef{
		Name:         "Project",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	s.Types["FindProjectsParams"] = &ir.TypeDef{
		Name: "FindProjectsParams",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	s.Types["FindProjectsRow"] = &ir.TypeDef{
		Name: "FindProjectsRow",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	s.Types["FindProjects"] = &ir.TypeDef{
		Name: "FindProjects",
		Role: ir.RoleQuery,
		Query: &ir.QueryDef{
			Name:   "findProjects",
			Params: "FindProjectsParams",
			Row:    "FindProjectsRow",
			SQL:    sql,
		},
	}
	return s
}

func TestTenantProblemAndJudge(t *testing.T) {
	unmarkedSchema := tenantVerifySchema("SELECT p.id, p.name FROM project p WHERE p.name = :name")
	unmarkedQueries, err := sqlutil.QueriesOf(unmarkedSchema, nil)
	if err != nil {
		t.Fatal(err)
	}
	if problem := TenantProblem(unmarkedQueries[0]); !strings.Contains(problem, "reads the @tenantScoped rows of project (as p) with no :tenant mark") {
		t.Fatalf("TenantProblem(unmarked) = %q", problem)
	}

	described := &Result{
		Version: DescribeVersion,
		Statements: []Description{{
			ID:     "findProjects/0",
			Params: []Type{{Type: "text", Name: "text"}},
			Columns: []Column{
				{Name: "id", Type: Type{Type: "uuid", Name: "uuid"}, Table: "project", Column: "id", NotNull: true},
				{Name: "name", Type: Type{Type: "text", Name: "text"}, Table: "project", Column: "name", NotNull: true},
			},
		}},
	}

	if _, problems := Judge(unmarkedQueries, described); len(problems) != 1 || !strings.Contains(problems[0], ":tenant") {
		t.Fatalf("Judge(unmarked) problems = %v, want :tenant problem", problems)
	}
	if _, problems := JudgeSQLite(unmarkedQueries, described); len(problems) != 1 || !strings.Contains(problems[0], ":tenant") {
		t.Fatalf("JudgeSQLite(unmarked) problems = %v, want :tenant problem", problems)
	}

	markedSchema := tenantVerifySchema("SELECT p.id, p.name FROM project p WHERE :tenant(p) AND p.name = :name")
	markedQueries, err := sqlutil.QueriesOf(markedSchema, nil)
	if err != nil {
		t.Fatal(err)
	}
	if problem := TenantProblem(markedQueries[0]); problem != "" {
		t.Fatalf("TenantProblem(marked) = %q, want empty", problem)
	}
	if lock, problems := Judge(markedQueries, described); len(problems) != 0 || len(lock.Queries) != 1 {
		t.Fatalf("Judge(marked) lock=%+v problems=%v", lock, problems)
	}
	if lock, problems := JudgeSQLite(markedQueries, described); len(problems) != 0 || len(lock.Queries) != 1 {
		t.Fatalf("JudgeSQLite(marked) lock=%+v problems=%v", lock, problems)
	}
}

func TestCheckLockEnforcesTenantMark(t *testing.T) {
	dir := t.TempDir()
	unmarkedSchema := tenantVerifySchema("SELECT p.id, p.name FROM project p WHERE p.name = :name")
	unmarkedQueries, err := sqlutil.QueriesOf(unmarkedSchema, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Even if a lock entry matches the hash, CheckLock refuses unmarked @tenantScoped reads.
	if err := WriteLock(filepath.Join(dir, LockFile), &Lock{
		Version: LockVersion,
		Queries: []LockedQuery{{Name: "findProjects", Hash: Hash(unmarkedQueries[0])}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := CheckLock(dir, unmarkedSchema); err == nil || !strings.Contains(err.Error(), ":tenant") {
		t.Fatalf("CheckLock(unmarked) = %v, want :tenant error", err)
	}

	markedSchema := tenantVerifySchema("SELECT p.id, p.name FROM project p WHERE :tenant(p) AND p.name = :name")
	markedQueries, err := sqlutil.QueriesOf(markedSchema, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteLock(filepath.Join(dir, LockFile), &Lock{
		Version: LockVersion,
		Queries: []LockedQuery{{Name: "findProjects", Hash: Hash(markedQueries[0])}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := CheckLock(dir, markedSchema); err != nil {
		t.Fatalf("CheckLock(marked) = %v, want nil", err)
	}
}
