package sqlmigrate

import (
	"strings"
	"testing"
)

func TestAnalyzeSQLAdditiveIsSafe(t *testing.T) {
	sql := `
-- Add a new table and nullable column
CREATE TABLE households (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL
);
ALTER TABLE households ADD COLUMN notes TEXT;
ALTER TABLE households ADD COLUMN active BOOLEAN NOT NULL DEFAULT TRUE;
CREATE INDEX CONCURRENTLY idx_households_name ON households (name);
`
	report := AnalyzeSQL(sql, SafetyOptions{})
	if report.Verdict != SafetySafe {
		t.Fatalf("expected verdict safe, got %q (findings=%+v)", report.Verdict, report.Findings)
	}
	if !report.AdditiveOnly {
		t.Fatalf("expected AdditiveOnly=true")
	}
	if report.HasDestructive {
		t.Fatalf("expected HasDestructive=false")
	}
	if report.StatementCount != 4 {
		t.Fatalf("expected 4 statements, got %d", report.StatementCount)
	}
	if !strings.HasPrefix(report.MigrationHash, "sha256:") || len(report.MigrationHash) != len("sha256:")+64 {
		t.Fatalf("unexpected migrationHash %q", report.MigrationHash)
	}

	// Comments and trailing whitespace must not change the canonical hash.
	report2 := AnalyzeSQL(`
/* Leading comment */
CREATE TABLE households (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL
);
ALTER TABLE households ADD COLUMN notes TEXT;
ALTER TABLE households ADD COLUMN active BOOLEAN NOT NULL DEFAULT TRUE;
CREATE INDEX CONCURRENTLY idx_households_name ON households (name)
`, SafetyOptions{})
	if report.MigrationHash != report2.MigrationHash {
		t.Fatalf("expected deterministic hash across comments/semicolons: %s != %s", report.MigrationHash, report2.MigrationHash)
	}
}

func TestAnalyzeSQLDestructiveBlockedAndOverridable(t *testing.T) {
	sql := `
ALTER TABLE accounts DROP COLUMN legacy_code, ADD COLUMN sync_tag TEXT;
DROP TABLE old_snapshots;
TRUNCATE TABLE audit_scratch;
DELETE FROM temp_tokens;
`
	report := AnalyzeSQL(sql, SafetyOptions{})
	if report.Verdict != SafetyBlocked {
		t.Fatalf("expected verdict blocked, got %q", report.Verdict)
	}
	if report.AdditiveOnly {
		t.Fatalf("expected AdditiveOnly=false")
	}
	if !report.HasDestructive {
		t.Fatalf("expected HasDestructive=true")
	}
	if len(report.Blocked) != 4 {
		t.Fatalf("expected 4 blocked findings, got %d: %+v", len(report.Blocked), report.Blocked)
	}

	// Explicit per-ID override unblocks only the allowed IDs.
	partial := AnalyzeSQL(sql, SafetyOptions{Allow: report.Blocked[:2]})
	if partial.Verdict != SafetyBlocked {
		t.Fatalf("expected verdict blocked when only some destructive IDs are allowed, got %q", partial.Verdict)
	}
	if len(partial.Blocked) != 2 {
		t.Fatalf("expected 2 remaining blocked findings, got %d", len(partial.Blocked))
	}

	// Allowing all IDs transitions verdict from blocked to warn, preserving HasDestructive.
	allAllowed := AnalyzeSQL(sql, SafetyOptions{Allow: report.Blocked})
	if allAllowed.Verdict != SafetyWarn {
		t.Fatalf("expected verdict warn when all destructive IDs are explicitly allowed, got %q", allAllowed.Verdict)
	}
	if !allAllowed.HasDestructive {
		t.Fatalf("expected HasDestructive=true even when allowed")
	}
	if len(allAllowed.Blocked) != 0 {
		t.Fatalf("expected 0 blocked findings, got %d", len(allAllowed.Blocked))
	}

	// AllowDestructive behaves identically for explicit operator overrides.
	override := AnalyzeSQL(sql, SafetyOptions{AllowDestructive: true})
	if override.Verdict != SafetyWarn || !override.HasDestructive {
		t.Fatalf("expected warn + HasDestructive=true under AllowDestructive, got %+v", override)
	}
}

func TestAnalyzeSQLWarningsAndQuotedSemicolons(t *testing.T) {
	sql := `
CREATE OR REPLACE FUNCTION touch_updated_at() RETURNS trigger AS $$
BEGIN
  -- DROP TABLE should not trigger inside dollar-quoted function body
  NEW.updated_at := now();
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;
ALTER TABLE accounts ALTER COLUMN balance TYPE NUMERIC(18, 2);
ALTER TABLE accounts ADD COLUMN owner_id TEXT NOT NULL;
CREATE INDEX idx_accounts_owner ON accounts (owner_id);
DELETE FROM accounts WHERE id = 'abc; DROP TABLE accounts;';
`
	report := AnalyzeSQL(sql, SafetyOptions{})
	if report.Verdict != SafetyWarn {
		t.Fatalf("expected verdict warn (no destructive), got %q (findings=%+v)", report.Verdict, report.Findings)
	}
	if report.HasDestructive {
		t.Fatalf("expected HasDestructive=false; dollar-quoted body and guarded DELETE must not trigger destructive: %+v", report.Findings)
	}
	if report.StatementCount != 5 {
		t.Fatalf("expected 5 statements, got %d", report.StatementCount)
	}
	if len(report.Findings) != 3 {
		t.Fatalf("expected 3 warning findings (alter_column_type, add_not_null_without_default, non_concurrent_index), got %d: %+v", len(report.Findings), report.Findings)
	}
}

func TestAnalyzePlanClassifiesHazardsAndRawSQL(t *testing.T) {
	plan := &Plan{
		Version: PlanVersion,
		Dialect: Postgres,
		Service: "finances-db",
		Steps: []*Step{
			{
				Index:      1,
				Phase:      Expand,
				Op:         "createTable",
				Subject:    "table/receipts",
				Statements: []string{"CREATE TABLE receipts (id TEXT PRIMARY KEY)"},
			},
			{
				Index:      2,
				Phase:      Contract,
				Op:         "dropColumn",
				Subject:    "table/accounts/column/legacy",
				Statements: []string{"ALTER TABLE accounts DROP COLUMN legacy"},
				Hazards: []*Hazard{
					{
						ID:      HazardID(HazardDestructive, "table/accounts/column/legacy", ""),
						Class:   HazardDestructive,
						Subject: "table/accounts/column/legacy",
						Reason:  "drops accounts.legacy",
					},
				},
			},
			{
				Index:      3,
				Phase:      Expand,
				Op:         "rawSql",
				Subject:    "rawSql/cleanup",
				Statements: []string{"TRUNCATE TABLE stale_cache"},
				Hazards: []*Hazard{
					{
						ID:      HazardID(HazardRawSQL, "rawSql/cleanup", ""),
						Class:   HazardRawSQL,
						Subject: "rawSql/cleanup",
						Reason:  "raw SQL block",
					},
				},
			},
		},
	}

	report, err := AnalyzePlan(plan, SafetyOptions{})
	if err != nil {
		t.Fatalf("AnalyzePlan returned error: %v", err)
	}
	if report.Verdict != SafetyBlocked {
		t.Fatalf("expected blocked verdict, got %q", report.Verdict)
	}
	if len(report.Blocked) != 2 {
		t.Fatalf("expected 2 blocked findings (plan destructive hazard + TRUNCATE inside rawSql), got %+v", report.Blocked)
	}
	if !strings.HasPrefix(report.MigrationHash, "sha256:") {
		t.Fatalf("expected sha256 migration hash, got %q", report.MigrationHash)
	}
	if !strings.Contains(report.Markdown, "Migration Safety Analysis: BLOCKED") {
		t.Fatalf("expected markdown heading, got:\n%s", report.Markdown)
	}

	allowed, err := AnalyzePlan(plan, SafetyOptions{AllowDestructive: true})
	if err != nil {
		t.Fatalf("AnalyzePlan with AllowDestructive returned error: %v", err)
	}
	if allowed.Verdict != SafetyWarn {
		t.Fatalf("expected warn verdict under AllowDestructive, got %q", allowed.Verdict)
	}
}
