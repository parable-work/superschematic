package migrate

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

const testTenantIsolationExpr = `current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid`

func parseDriftModelJSON(t *testing.T, raw string) driftModel {
	t.Helper()
	var m driftModel
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("unmarshal driftModel: %v", err)
	}
	return m
}

func testRLSModel(t *testing.T) driftModel {
	t.Helper()
	return parseDriftModelJSON(t, `{
  "dialect": "postgres",
  "tables": [
    {
      "name": "workspace",
      "columns": [
        {"name": "id", "type": "UUID", "nullable": false}
      ],
      "primaryKey": {"name": "workspace_pkey"}
    },
    {
      "name": "project",
      "columns": [
        {"name": "tenant_id", "type": "UUID", "nullable": false},
        {"name": "id", "type": "UUID", "nullable": false}
      ],
      "primaryKey": {"name": "project_pkey"},
      "rls": true,
      "forceRls": true,
      "policies": [
        {
          "name": "project_tenant_isolation",
          "using": "current_setting('app.tenant_bypass', true) = 'on' OR \"tenant_id\" = NULLIF(current_setting('app.tenant_id', true), '')::uuid",
          "withCheck": "current_setting('app.tenant_bypass', true) = 'on' OR \"tenant_id\" = NULLIF(current_setting('app.tenant_id', true), '')::uuid"
        }
      ]
    }
  ]
}`)
}

func matchingLiveRLS() *liveSchema {
	// Simulate Postgres pg_get_expr output: extra parens, ::text casts, unquoted identifiers.
	pgExpr := `((current_setting('app.tenant_bypass'::text, true) = 'on'::text) OR (tenant_id = (NULLIF(current_setting('app.tenant_id'::text, true), ''::text))::uuid))`
	return &liveSchema{
		tables: map[string]map[string]liveColumn{
			"workspace": {
				"id": {typ: "uuid", nullable: false},
			},
			"project": {
				"tenant_id": {typ: "uuid", nullable: false},
				"id":        {typ: "uuid", nullable: false},
			},
		},
		constraints: map[string]map[string]bool{
			"workspace": {"workspace_pkey": true},
			"project":   {"project_pkey": true},
		},
		indexes:    map[string]bool{},
		functions:  map[string]bool{},
		triggers:   map[string]bool{},
		views:      map[string]bool{},
		extensions: map[string]bool{},
		rls: map[string]liveRLS{
			"workspace": {enabled: false, forced: false},
			"project":   {enabled: true, forced: true},
		},
		policies: map[string]map[string]livePolicy{
			"project": {
				"project_tenant_isolation": {using: pgExpr, withCheck: pgExpr},
			},
		},
	}
}

func TestNormalPolicyExpr(t *testing.T) {
	pgFormatted := `((current_setting('app.tenant_bypass'::text, true) = 'on'::text) OR (tenant_id = (NULLIF(current_setting('app.tenant_id'::text, true), ''::text))::uuid))`
	if gotModel, gotPG := normalPolicyExpr(testTenantIsolationExpr), normalPolicyExpr(pgFormatted); gotModel != gotPG {
		t.Fatalf("normalPolicyExpr mismatch:\nmodel: %q\npg:    %q", gotModel, gotPG)
	}

	pgVarchar := `((current_setting('app.tenant_bypass'::character varying, true) = 'on'::text) OR ("tenant_id" = NULLIF(current_setting('app.tenant_id'::text, true), ''::text)::uuid))`
	if gotModel, gotPG := normalPolicyExpr(testTenantIsolationExpr), normalPolicyExpr(pgVarchar); gotModel != gotPG {
		t.Fatalf("normalPolicyExpr varchar mismatch:\nmodel: %q\npg:    %q", gotModel, gotPG)
	}

	different := `current_setting('app.tenant_bypass', true) = 'yes' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid`
	if normalPolicyExpr(testTenantIsolationExpr) == normalPolicyExpr(different) {
		t.Fatal("normalPolicyExpr collapsed distinct literal 'on' vs 'yes'")
	}

	onlyTenant := `"tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid`
	if normalPolicyExpr(testTenantIsolationExpr) == normalPolicyExpr(onlyTenant) {
		t.Fatal("normalPolicyExpr collapsed distinct policy expressions")
	}
}

func TestDriftRLS(t *testing.T) {
	m := testRLSModel(t)

	t.Run("clean_match_with_pg_formatted_expr", func(t *testing.T) {
		lines := drift(m, matchingLiveRLS(), Postgres)
		if len(lines) != 0 {
			t.Fatalf("expected zero drift lines, got:\n%s", strings.Join(lines, "\n"))
		}
	})

	t.Run("missing_rls_and_force_rls", func(t *testing.T) {
		live := matchingLiveRLS()
		live.rls["project"] = liveRLS{enabled: false, forced: false}
		got := strings.Join(drift(m, live, Postgres), "\n")
		for _, want := range []string{
			"rls on project: the model enables row-level security, and the database does not",
			"rls on project: the model forces row-level security, and the database does not",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing drift line %q in:\n%s", want, got)
			}
		}
	})

	t.Run("unexpected_rls_on_non_scoped_table", func(t *testing.T) {
		live := matchingLiveRLS()
		live.rls["workspace"] = liveRLS{enabled: true, forced: true}
		got := strings.Join(drift(m, live, Postgres), "\n")
		for _, want := range []string{
			"rls on workspace: the database enables row-level security, and the model does not",
			"rls on workspace: the database forces row-level security, and the model does not",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing drift line %q in:\n%s", want, got)
			}
		}
	})

	t.Run("missing_extra_and_modified_policies", func(t *testing.T) {
		// Missing policy
		liveMissing := matchingLiveRLS()
		delete(liveMissing.policies["project"], "project_tenant_isolation")
		gotMissing := strings.Join(drift(m, liveMissing, Postgres), "\n")
		if !strings.Contains(gotMissing, "policy project_tenant_isolation on project: the model holds it, and the database does not") {
			t.Errorf("missing policy not reported:\n%s", gotMissing)
		}

		// Extra policy
		liveExtra := matchingLiveRLS()
		liveExtra.policies["project"]["manual_bypass"] = livePolicy{using: "true", withCheck: "true"}
		gotExtra := strings.Join(drift(m, liveExtra, Postgres), "\n")
		if !strings.Contains(gotExtra, "policy manual_bypass on project: the database holds it, and the model does not") {
			t.Errorf("extra policy not reported:\n%s", gotExtra)
		}

		// Modified USING and WITH CHECK
		liveChanged := matchingLiveRLS()
		liveChanged.policies["project"]["project_tenant_isolation"] = livePolicy{
			using:     "true",
			withCheck: `(tenant_id = (NULLIF(current_setting('app.tenant_id'::text, true), ''::text))::uuid)`,
		}
		gotChanged := strings.Join(drift(m, liveChanged, Postgres), "\n")
		if !strings.Contains(gotChanged, "policy project_tenant_isolation on project: the model's USING is") {
			t.Errorf("modified USING not reported:\n%s", gotChanged)
		}
		if !strings.Contains(gotChanged, "policy project_tenant_isolation on project: the model's WITH CHECK is") {
			t.Errorf("modified WITH CHECK not reported:\n%s", gotChanged)
		}
	})

	t.Run("non_rls_model_emits_no_rls_drift", func(t *testing.T) {
		plain := parseDriftModelJSON(t, `{
  "dialect": "postgres",
  "tables": [
    {
      "name": "workspace",
      "columns": [{"name": "id", "type": "UUID", "nullable": false}],
      "primaryKey": {"name": "workspace_pkey"}
    }
  ]
}`)
		if plain.hasRLS() {
			t.Fatal("non-RLS model reported hasRLS() == true")
		}
		live := &liveSchema{
			tables:      map[string]map[string]liveColumn{"workspace": {"id": {typ: "uuid", nullable: false}}},
			constraints: map[string]map[string]bool{"workspace": {"workspace_pkey": true}},
			indexes:     map[string]bool{},
			functions:   map[string]bool{},
			triggers:    map[string]bool{},
			views:       map[string]bool{},
			extensions:  map[string]bool{},
		}
		if lines := drift(plain, live, Postgres); len(lines) != 0 {
			t.Fatalf("non-RLS model emitted drift lines:\n%s", strings.Join(lines, "\n"))
		}
	})
}

// recordingConn captures Postgres catalog queries issued by readPostgres and
// returns synthetic rows for RLS/policy catalog tables.
type recordingConn struct {
	queries []string
}

func (c *recordingConn) Exec(context.Context, string, ...any) error { return nil }
func (c *recordingConn) Query(_ context.Context, sql string, _ []any, row func(scan func(dest ...any) error) error) error {
	c.queries = append(c.queries, sql)
	emit := func(rows [][]string) error {
		for _, r := range rows {
			if err := row(func(dest ...any) error {
				for i := range dest {
					*(dest[i].(*string)) = r[i]
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}
	switch {
	case strings.HasPrefix(sql, "SELECT c.relname FROM pg_class c"):
		return emit([][]string{
			{"workspace"},
			{"project"},
		})
	case strings.Contains(sql, "pg_attribute"):
		return emit([][]string{
			{"workspace", "id", "uuid", "no", "", "no"},
			{"project", "tenant_id", "uuid", "no", "", "no"},
			{"project", "id", "uuid", "no", "", "no"},
		})
	case strings.HasPrefix(sql, "SELECT c.relname, con.conname"):
		return emit([][]string{
			{"workspace", "workspace_pkey"},
			{"project", "project_pkey"},
		})
	case strings.Contains(sql, "relrowsecurity"):
		return emit([][]string{
			{"workspace", "no", "no"},
			{"project", "yes", "yes"},
		})
	case strings.Contains(sql, "pg_policies"):
		pgExpr := `((current_setting('app.tenant_bypass'::text, true) = 'on'::text) OR (tenant_id = (NULLIF(current_setting('app.tenant_id'::text, true), ''::text))::uuid))`
		return emit([][]string{
			{"project", "project_tenant_isolation", pgExpr, pgExpr},
		})
	default:
		return nil
	}
}

func TestReadPostgresQueriesRLSOnlyWhenModelUsesRLS(t *testing.T) {
	ctx := context.Background()

	// Non-RLS model: readPostgres must NOT query pg_policies or relrowsecurity.
	plain := parseDriftModelJSON(t, `{"dialect":"postgres","tables":[{"name":"workspace","columns":[{"name":"id","type":"UUID","nullable":false}]}]}`)
	plainConn := &recordingConn{}
	if _, err := readPostgres(ctx, plainConn, plain); err != nil {
		t.Fatalf("readPostgres(plain) failed: %v", err)
	}
	for _, q := range plainConn.queries {
		if strings.Contains(q, "relrowsecurity") || strings.Contains(q, "pg_policies") {
			t.Errorf("readPostgres queried RLS catalog for non-RLS model: %s", q)
		}
	}

	// RLS model: readPostgres queries pg_class.relrowsecurity and pg_policies and populates liveSchema.
	rlsModel := testRLSModel(t)
	rlsConn := &recordingConn{}
	live, err := readPostgres(ctx, rlsConn, rlsModel)
	if err != nil {
		t.Fatalf("readPostgres(rls) failed: %v", err)
	}
	var sawClass, sawPolicies bool
	for _, q := range rlsConn.queries {
		if strings.Contains(q, "relrowsecurity") {
			sawClass = true
		}
		if strings.Contains(q, "pg_policies") {
			sawPolicies = true
		}
	}
	if !sawClass || !sawPolicies {
		t.Fatalf("readPostgres(rls) queries missing RLS lookups: class=%v policies=%v", sawClass, sawPolicies)
	}
	if !live.rls["project"].enabled || !live.rls["project"].forced {
		t.Errorf("live.rls[project] = %+v, want enabled+forced", live.rls["project"])
	}
	if live.rls["workspace"].enabled || live.rls["workspace"].forced {
		t.Errorf("live.rls[workspace] = %+v, want disabled", live.rls["workspace"])
	}
	if _, ok := live.policies["project"]["project_tenant_isolation"]; !ok {
		t.Errorf("live.policies[project] missing project_tenant_isolation: %+v", live.policies["project"])
	}
	if lines := drift(rlsModel, live, Postgres); len(lines) != 0 {
		t.Errorf("end-to-end readPostgres + drift reported unexpected drift:\n%s", strings.Join(lines, "\n"))
	}
}
