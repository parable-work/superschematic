package sqlmigrate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
)

// SafetyVerdict is the aggregate migration safety outcome produced by
// [AnalyzePlan] and [AnalyzeSQL].
type SafetyVerdict string

const (
	// SafetySafe indicates purely additive or non-hazardous statements.
	SafetySafe SafetyVerdict = "safe"
	// SafetyWarn indicates non-blocking hazards (such as locks, compatibility
	// concerns, or explicitly overridden destructive changes) that require
	// reviewer awareness.
	SafetyWarn SafetyVerdict = "warn"
	// SafetyBlocked indicates at least one unallowed destructive statement
	// that blocks automated rollout until explicitly overridden and approved.
	SafetyBlocked SafetyVerdict = "blocked"
)

// SafetySeverity classifies an individual migration finding.
type SafetySeverity string

const (
	// SeveritySafe marks an informational additive observation.
	SeveritySafe SafetySeverity = "safe"
	// SeverityWarn marks a non-destructive hazard or lock/compatibility risk.
	SeverityWarn SafetySeverity = "warn"
	// SeverityDestructive marks a data-dropping or table-truncating change.
	SeverityDestructive SafetySeverity = "destructive"
)

// SafetyFinding is a single classified hazard or destructive DDL finding.
type SafetyFinding struct {
	ID        string         `json:"id"`
	Severity  SafetySeverity `json:"severity"`
	Class     string         `json:"class"`
	Rule      string         `json:"rule,omitempty"`
	Subject   string         `json:"subject"`
	Reason    string         `json:"reason"`
	Statement string         `json:"statement,omitempty"`
	Allowed   bool           `json:"allowed,omitempty"`
}

// SafetyOptions controls how destructive findings are gated during analysis.
type SafetyOptions struct {
	// Allow lists specific finding or hazard IDs that have been explicitly
	// reviewed and permitted to bypass the blocked verdict.
	Allow []string
	// AllowDestructive downgrades all destructive findings from blocked to
	// warn (keeping HasDestructive true) when an explicit operator override
	// has been granted.
	AllowDestructive bool
}

// SafetyReport summarizes the safety analysis of a migration plan or raw SQL
// script and carries the deterministic sha256 digest used to pin deploy
// approvals.
type SafetyReport struct {
	Verdict        SafetyVerdict   `json:"verdict"`
	AdditiveOnly   bool            `json:"additiveOnly"`
	HasDestructive bool            `json:"hasDestructive"`
	MigrationHash  string          `json:"migrationHash"`
	StatementCount int             `json:"statementCount"`
	Summary        string          `json:"summary"`
	Markdown       string          `json:"markdown"`
	Findings       []SafetyFinding `json:"findings"`
	Blocked        []string        `json:"blocked,omitempty"`
}

// AnalyzePlan classifies a [Plan] into additive, warning, and destructive
// findings and computes its pinned "sha256:<hex>" migration hash.
func AnalyzePlan(plan *Plan, opts SafetyOptions) (*SafetyReport, error) {
	if plan == nil {
		return nil, errors.New("sqlmigrate: cannot analyze nil plan")
	}
	hash := plan.Hash
	if hash == "" {
		copyPlan := *plan
		if err := copyPlan.Seal(); err != nil {
			return nil, fmt.Errorf("sqlmigrate: sealing plan: %w", err)
		}
		hash = copyPlan.Hash
	}

	report := &SafetyReport{
		MigrationHash: "sha256:" + hash,
		Findings:      []SafetyFinding{},
	}

	seen := map[string]struct{}{}
	for _, step := range plan.Steps {
		if step == nil {
			continue
		}
		report.StatementCount += len(step.Statements)
		stmtPreview := ""
		if len(step.Statements) > 0 {
			stmtPreview = step.Statements[0]
		}
		hasRawSQL := false
		for _, hazard := range step.Hazards {
			if hazard == nil {
				continue
			}
			if hazard.Class == HazardRawSQL {
				hasRawSQL = true
			}
			severity := SeverityWarn
			allowed := false
			if hazard.Class == HazardDestructive {
				severity = SeverityDestructive
				report.HasDestructive = true
				allowed = opts.AllowDestructive || slices.Contains(opts.Allow, hazard.ID)
				if !allowed {
					report.Blocked = append(report.Blocked, hazard.ID)
				}
			}
			if _, ok := seen[hazard.ID]; !ok {
				seen[hazard.ID] = struct{}{}
				report.Findings = append(report.Findings, SafetyFinding{
					ID:        hazard.ID,
					Severity:  severity,
					Class:     string(hazard.Class),
					Rule:      "plan_hazard",
					Subject:   hazard.Subject,
					Reason:    hazard.Reason,
					Statement: stmtPreview,
					Allowed:   allowed,
				})
			}
		}
		// Inspect raw SQL statements inside raw-sql steps so destructive DDL
		// embedded in custom SQL cannot slip past the destructive gate.
		// Compiler-managed SQLite FTS5 virtual tables hold derived index
		// entries rebuilt from their source tables and are not destructive.
		if hasRawSQL {
			for _, rawStmt := range step.Statements {
				for _, sub := range splitSQLStatements(rawStmt) {
					for _, finding := range classifySQLStatement(sub) {
						if finding.Severity != SeverityDestructive {
							continue
						}
						if plan.Dialect == SQLite && isCompilerManagedFTSDrop(finding) {
							continue
						}
						report.HasDestructive = true
						allowed := opts.AllowDestructive || slices.Contains(opts.Allow, finding.ID)
						finding.Allowed = allowed
						if !allowed {
							report.Blocked = append(report.Blocked, finding.ID)
						}
						if _, ok := seen[finding.ID]; !ok {
							seen[finding.ID] = struct{}{}
							report.Findings = append(report.Findings, finding)
						}
					}
				}
			}
		}
	}

	finalizeSafetyReport(report)
	return report, nil
}

// AnalyzeSQL inspects raw SQL migration text (one or more semicolon-delimited
// statements), classifies additive vs. warning vs. destructive DDL, and returns
// a deterministic [SafetyReport] with a canonical "sha256:<hex>" hash.
func AnalyzeSQL(sqlText string, opts SafetyOptions) *SafetyReport {
	stmts := splitSQLStatements(sqlText)
	normalized := strings.Join(stmts, ";\n")
	sum := sha256.Sum256([]byte(normalized))

	report := &SafetyReport{
		MigrationHash:  "sha256:" + hex.EncodeToString(sum[:]),
		StatementCount: len(stmts),
		Findings:       []SafetyFinding{},
	}

	for _, stmt := range stmts {
		for _, finding := range classifySQLStatement(stmt) {
			if finding.Severity == SeverityDestructive {
				report.HasDestructive = true
				allowed := opts.AllowDestructive || slices.Contains(opts.Allow, finding.ID)
				finding.Allowed = allowed
				if !allowed {
					report.Blocked = append(report.Blocked, finding.ID)
				}
			}
			report.Findings = append(report.Findings, finding)
		}
	}

	finalizeSafetyReport(report)
	return report
}

func finalizeSafetyReport(report *SafetyReport) {
	warnCount := 0
	destructiveCount := 0
	for _, f := range report.Findings {
		switch f.Severity {
		case SeverityDestructive:
			destructiveCount++
		case SeverityWarn:
			warnCount++
		}
	}
	report.AdditiveOnly = warnCount == 0 && destructiveCount == 0
	switch {
	case len(report.Blocked) > 0:
		report.Verdict = SafetyBlocked
	case !report.AdditiveOnly:
		report.Verdict = SafetyWarn
	default:
		report.Verdict = SafetySafe
	}

	switch report.Verdict {
	case SafetySafe:
		report.Summary = fmt.Sprintf("Safe additive migration (%d statement(s), no hazards)", report.StatementCount)
	case SafetyWarn:
		report.Summary = fmt.Sprintf("Migration requires review (%d warning(s), %d destructive finding(s) overridden)", warnCount, destructiveCount)
	case SafetyBlocked:
		report.Summary = fmt.Sprintf("Migration blocked (%d unallowed destructive finding(s), %d warning(s))", len(report.Blocked), warnCount)
	}

	var md strings.Builder
	fmt.Fprintf(&md, "### Migration Safety Analysis: %s\n\n", strings.ToUpper(string(report.Verdict)))
	fmt.Fprintf(&md, "- **Migration Hash:** `%s`\n", report.MigrationHash)
	fmt.Fprintf(&md, "- **Statements:** %d\n", report.StatementCount)
	fmt.Fprintf(&md, "- **Additive Only:** %t\n", report.AdditiveOnly)
	fmt.Fprintf(&md, "- **Summary:** %s\n", report.Summary)
	if len(report.Findings) > 0 {
		md.WriteString("\n| Severity | ID | Subject | Reason |\n")
		md.WriteString("| --- | --- | --- | --- |\n")
		for _, f := range report.Findings {
			sev := string(f.Severity)
			if f.Allowed {
				sev += " (allowed)"
			}
			fmt.Fprintf(&md, "| %s | `%s` | `%s` | %s |\n",
				sev,
				escapeMDCell(f.ID),
				escapeMDCell(f.Subject),
				escapeMDCell(f.Reason),
			)
		}
	}
	report.Markdown = md.String()
}

func escapeMDCell(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

var (
	reDropTable      = regexp.MustCompile(`(?is)^DROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?([A-Za-z0-9_".]+)`)
	reDropSchema     = regexp.MustCompile(`(?is)^DROP\s+SCHEMA\s+(?:IF\s+EXISTS\s+)?([A-Za-z0-9_".]+)`)
	reDropDatabase   = regexp.MustCompile(`(?is)^DROP\s+DATABASE\s+(?:IF\s+EXISTS\s+)?([A-Za-z0-9_".]+)`)
	reTruncate       = regexp.MustCompile(`(?is)^TRUNCATE\s+(?:TABLE\s+)?(?:ONLY\s+)?([A-Za-z0-9_".]+)`)
	reAlterTable     = regexp.MustCompile(`(?is)^ALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:ONLY\s+)?([A-Za-z0-9_".]+)\s+(.+)$`)
	reDropColumn     = regexp.MustCompile(`(?is)\bDROP\s+(?:COLUMN\s+)?(?:IF\s+EXISTS\s+)?([A-Za-z0-9_"]+)`)
	reAlterColType   = regexp.MustCompile(`(?is)\bALTER\s+(?:COLUMN\s+)?([A-Za-z0-9_"]+)\s+(?:SET\s+DATA\s+)?TYPE\s+([^\s,;]+)`)
	reSetNotNull     = regexp.MustCompile(`(?is)\bALTER\s+(?:COLUMN\s+)?([A-Za-z0-9_"]+)\s+SET\s+NOT\s+NULL\b`)
	reAddColumn      = regexp.MustCompile(`(?is)\bADD\s+(?:COLUMN\s+)?(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z0-9_"]+)\s+(.+)$`)
	reRenameColumn   = regexp.MustCompile(`(?is)\bRENAME\s+(?:COLUMN\s+)?([A-Za-z0-9_"]+)\s+TO\s+([A-Za-z0-9_"]+)`)
	reRenameTable    = regexp.MustCompile(`(?is)\bRENAME\s+TO\s+([A-Za-z0-9_"]+)`)
	reDropConstraint = regexp.MustCompile(`(?is)\bDROP\s+CONSTRAINT\s+(?:IF\s+EXISTS\s+)?([A-Za-z0-9_"]+)`)
	reDeleteFrom     = regexp.MustCompile(`(?is)^DELETE\s+FROM\s+(?:ONLY\s+)?([A-Za-z0-9_".]+)(?:\s+.*)?$`)
	reUpdateTable    = regexp.MustCompile(`(?is)^UPDATE\s+(?:ONLY\s+)?([A-Za-z0-9_".]+)\s+SET\s+.+$`)
	reWhereKeyword   = regexp.MustCompile(`(?is)\bWHERE\b`)
	reCreateIndex    = regexp.MustCompile(`(?is)^CREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:(CONCURRENTLY)\s+)?(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z0-9_".]+)?`)
	reDropOtherObj   = regexp.MustCompile(`(?is)^DROP\s+(INDEX|VIEW|MATERIALIZED\s+VIEW|TRIGGER|FUNCTION)\s+(?:CONCURRENTLY\s+)?(?:IF\s+EXISTS\s+)?([A-Za-z0-9_".]+)`)
	reDropPolicy     = regexp.MustCompile(`(?is)^DROP\s+POLICY\s+(?:IF\s+EXISTS\s+)?([A-Za-z0-9_"]+)\s+ON\s+([A-Za-z0-9_".]+)`)
	reDisableRLS     = regexp.MustCompile(`(?is)\bDISABLE\s+ROW\s+LEVEL\s+SECURITY\b`)
	reNoForceRLS     = regexp.MustCompile(`(?is)\bNO\s+FORCE\s+ROW\s+LEVEL\s+SECURITY\b`)
	reNotNullClause  = regexp.MustCompile(`(?is)\bNOT\s+NULL\b`)
	reDefaultClause  = regexp.MustCompile(`(?is)\bDEFAULT\b`)
)

func isCompilerManagedFTSDrop(f SafetyFinding) bool {
	if f.Rule != "drop_table" {
		return false
	}
	table := strings.TrimPrefix(f.Subject, "table/")
	_, words := sqlutil.SearchIndexOfFTS(table)
	return words || strings.HasSuffix(table, sqlutil.SearchTextFTSSuffix)
}

func unquoteSQLIdent(raw string) string {
	return strings.Trim(strings.TrimSpace(raw), `"`)
}

func classifySQLStatement(stmt string) []SafetyFinding {
	trimmed := strings.TrimSpace(stmt)
	if trimmed == "" {
		return nil
	}

	if m := reDropTable.FindStringSubmatch(trimmed); m != nil {
		subject := "table/" + unquoteSQLIdent(m[1])
		return []SafetyFinding{{
			ID:        "destructive:drop_table:" + subject,
			Severity:  SeverityDestructive,
			Class:     string(HazardDestructive),
			Rule:      "drop_table",
			Subject:   subject,
			Reason:    fmt.Sprintf("DROP TABLE permanently removes %s and all its rows", unquoteSQLIdent(m[1])),
			Statement: trimmed,
		}}
	}
	if m := reDropSchema.FindStringSubmatch(trimmed); m != nil {
		subject := "schema/" + unquoteSQLIdent(m[1])
		return []SafetyFinding{{
			ID:        "destructive:drop_schema:" + subject,
			Severity:  SeverityDestructive,
			Class:     string(HazardDestructive),
			Rule:      "drop_schema",
			Subject:   subject,
			Reason:    fmt.Sprintf("DROP SCHEMA permanently removes schema %s and its objects", unquoteSQLIdent(m[1])),
			Statement: trimmed,
		}}
	}
	if m := reDropDatabase.FindStringSubmatch(trimmed); m != nil {
		subject := "database/" + unquoteSQLIdent(m[1])
		return []SafetyFinding{{
			ID:        "destructive:drop_database:" + subject,
			Severity:  SeverityDestructive,
			Class:     string(HazardDestructive),
			Rule:      "drop_database",
			Subject:   subject,
			Reason:    fmt.Sprintf("DROP DATABASE permanently removes database %s", unquoteSQLIdent(m[1])),
			Statement: trimmed,
		}}
	}
	if m := reTruncate.FindStringSubmatch(trimmed); m != nil {
		subject := "table/" + unquoteSQLIdent(m[1])
		return []SafetyFinding{{
			ID:        "destructive:truncate_table:" + subject,
			Severity:  SeverityDestructive,
			Class:     string(HazardDestructive),
			Rule:      "truncate_table",
			Subject:   subject,
			Reason:    fmt.Sprintf("TRUNCATE permanently deletes all rows from %s", unquoteSQLIdent(m[1])),
			Statement: trimmed,
		}}
	}

	if m := reAlterTable.FindStringSubmatch(trimmed); m != nil {
		table := unquoteSQLIdent(m[1])
		clauses := splitTopLevelCommas(m[2])
		var findings []SafetyFinding
		for _, clause := range clauses {
			c := strings.TrimSpace(clause)
			if c == "" {
				continue
			}
			// Check DROP CONSTRAINT before DROP COLUMN so "DROP CONSTRAINT foo"
			// is classified as a warning rather than a dropped column.
			if dc := reDropConstraint.FindStringSubmatch(c); dc != nil {
				con := unquoteSQLIdent(dc[1])
				subject := fmt.Sprintf("table/%s/constraint/%s", table, con)
				findings = append(findings, SafetyFinding{
					ID:        "compat:drop_constraint:" + subject,
					Severity:  SeverityWarn,
					Class:     string(HazardCompat),
					Rule:      "drop_constraint",
					Subject:   subject,
					Reason:    fmt.Sprintf("Dropping constraint %s on %s may relax data integrity invariants", con, table),
					Statement: trimmed,
				})
				continue
			}
			if reDisableRLS.MatchString(c) {
				subject := "rls:" + table
				findings = append(findings, SafetyFinding{
					ID:        "destructive:disable_rls:" + subject,
					Severity:  SeverityDestructive,
					Class:     string(HazardDestructive),
					Rule:      "disable_rls",
					Subject:   subject,
					Reason:    fmt.Sprintf("DISABLE ROW LEVEL SECURITY removes database-enforced tenant isolation on %s", table),
					Statement: trimmed,
				})
				continue
			}
			if reNoForceRLS.MatchString(c) {
				subject := "rls:" + table
				findings = append(findings, SafetyFinding{
					ID:        "destructive:no_force_rls:" + subject,
					Severity:  SeverityDestructive,
					Class:     string(HazardDestructive),
					Rule:      "no_force_rls",
					Subject:   subject,
					Reason:    fmt.Sprintf("NO FORCE ROW LEVEL SECURITY allows table owners to bypass tenant isolation on %s", table),
					Statement: trimmed,
				})
				continue
			}
			if dm := reDropColumn.FindStringSubmatch(c); dm != nil {
				col := unquoteSQLIdent(dm[1])
				subject := fmt.Sprintf("table/%s/column/%s", table, col)
				findings = append(findings, SafetyFinding{
					ID:        "destructive:drop_column:" + subject,
					Severity:  SeverityDestructive,
					Class:     string(HazardDestructive),
					Rule:      "drop_column",
					Subject:   subject,
					Reason:    fmt.Sprintf("DROP COLUMN permanently removes %s.%s and breaks older readers", table, col),
					Statement: trimmed,
				})
				continue
			}
			if tm := reAlterColType.FindStringSubmatch(c); tm != nil {
				col := unquoteSQLIdent(tm[1])
				subject := fmt.Sprintf("table/%s/column/%s", table, col)
				findings = append(findings, SafetyFinding{
					ID:        "blocking:alter_column_type:" + subject,
					Severity:  SeverityWarn,
					Class:     string(HazardBlocking),
					Rule:      "alter_column_type",
					Subject:   subject,
					Reason:    fmt.Sprintf("Changing type of %s.%s to %s can rewrite the table and fail on incompatible values", table, col, tm[2]),
					Statement: trimmed,
				})
				continue
			}
			if nn := reSetNotNull.FindStringSubmatch(c); nn != nil {
				col := unquoteSQLIdent(nn[1])
				subject := fmt.Sprintf("table/%s/column/%s", table, col)
				findings = append(findings, SafetyFinding{
					ID:        "data-dependent:set_not_null:" + subject,
					Severity:  SeverityWarn,
					Class:     string(HazardDataDependent),
					Rule:      "set_not_null",
					Subject:   subject,
					Reason:    fmt.Sprintf("SET NOT NULL on %s.%s locks the table and fails if existing rows contain NULL", table, col),
					Statement: trimmed,
				})
				continue
			}
			if ac := reAddColumn.FindStringSubmatch(c); ac != nil {
				col := unquoteSQLIdent(ac[1])
				// Ignore ADD CONSTRAINT / ADD PRIMARY KEY / ADD FOREIGN KEY / ADD UNIQUE / ADD CHECK.
				upperCol := strings.ToUpper(col)
				if upperCol == "CONSTRAINT" || upperCol == "PRIMARY" || upperCol == "FOREIGN" || upperCol == "UNIQUE" || upperCol == "CHECK" {
					continue
				}
				rest := ac[2]
				if reNotNullClause.MatchString(rest) && !reDefaultClause.MatchString(rest) {
					subject := fmt.Sprintf("table/%s/column/%s", table, col)
					findings = append(findings, SafetyFinding{
						ID:        "data-dependent:add_not_null_without_default:" + subject,
						Severity:  SeverityWarn,
						Class:     string(HazardDataDependent),
						Rule:      "add_not_null_without_default",
						Subject:   subject,
						Reason:    fmt.Sprintf("ADD COLUMN %s.%s NOT NULL without DEFAULT fails on non-empty tables", table, col),
						Statement: trimmed,
					})
				}
				continue
			}
			if rc := reRenameColumn.FindStringSubmatch(c); rc != nil {
				oldCol := unquoteSQLIdent(rc[1])
				subject := fmt.Sprintf("table/%s/column/%s", table, oldCol)
				findings = append(findings, SafetyFinding{
					ID:        "compat:rename_object:" + subject,
					Severity:  SeverityWarn,
					Class:     string(HazardCompat),
					Rule:      "rename_object",
					Subject:   subject,
					Reason:    fmt.Sprintf("Renaming column %s.%s to %s breaks running code expecting the old name", table, oldCol, unquoteSQLIdent(rc[2])),
					Statement: trimmed,
				})
				continue
			}
			if rt := reRenameTable.FindStringSubmatch(c); rt != nil {
				subject := "table/" + table
				findings = append(findings, SafetyFinding{
					ID:        "compat:rename_object:" + subject,
					Severity:  SeverityWarn,
					Class:     string(HazardCompat),
					Rule:      "rename_object",
					Subject:   subject,
					Reason:    fmt.Sprintf("Renaming table %s to %s breaks running code expecting the old name", table, unquoteSQLIdent(rt[1])),
					Statement: trimmed,
				})
			}
		}
		return findings
	}

	if m := reDeleteFrom.FindStringSubmatch(trimmed); m != nil && !reWhereKeyword.MatchString(trimmed) {
		subject := "table/" + unquoteSQLIdent(m[1])
		return []SafetyFinding{{
			ID:        "destructive:unguarded_delete:" + subject,
			Severity:  SeverityDestructive,
			Class:     string(HazardDestructive),
			Rule:      "unguarded_delete",
			Subject:   subject,
			Reason:    fmt.Sprintf("DELETE FROM %s without a WHERE clause deletes every row", unquoteSQLIdent(m[1])),
			Statement: trimmed,
		}}
	}

	if m := reUpdateTable.FindStringSubmatch(trimmed); m != nil && !reWhereKeyword.MatchString(trimmed) {
		subject := "table/" + unquoteSQLIdent(m[1])
		return []SafetyFinding{{
			ID:        "destructive:unguarded_update:" + subject,
			Severity:  SeverityDestructive,
			Class:     string(HazardDestructive),
			Rule:      "unguarded_update",
			Subject:   subject,
			Reason:    fmt.Sprintf("UPDATE %s without a WHERE clause overwrites every row", unquoteSQLIdent(m[1])),
			Statement: trimmed,
		}}
	}

	if m := reCreateIndex.FindStringSubmatch(trimmed); m != nil && m[1] == "" {
		idx := unquoteSQLIdent(m[2])
		if idx == "" {
			idx = "unnamed"
		}
		subject := "index/" + idx
		return []SafetyFinding{{
			ID:        "blocking:non_concurrent_index:" + subject,
			Severity:  SeverityWarn,
			Class:     string(HazardBlocking),
			Rule:      "non_concurrent_index",
			Subject:   subject,
			Reason:    fmt.Sprintf("CREATE INDEX %s without CONCURRENTLY takes a write lock on the table", idx),
			Statement: trimmed,
		}}
	}

	if m := reDropPolicy.FindStringSubmatch(trimmed); m != nil {
		policy := unquoteSQLIdent(m[1])
		table := unquoteSQLIdent(m[2])
		subject := fmt.Sprintf("table/%s/policy/%s", table, policy)
		return []SafetyFinding{{
			ID:        "destructive:drop_policy:" + subject,
			Severity:  SeverityDestructive,
			Class:     string(HazardDestructive),
			Rule:      "drop_policy",
			Subject:   subject,
			Reason:    fmt.Sprintf("DROP POLICY permanently removes Row-Level Security policy %s on %s", policy, table),
			Statement: trimmed,
		}}
	}

	if m := reDropOtherObj.FindStringSubmatch(trimmed); m != nil {
		kind := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(m[1]), " ", "_"))
		name := unquoteSQLIdent(m[2])
		subject := kind + "/" + name
		return []SafetyFinding{{
			ID:        "compat:drop_object:" + subject,
			Severity:  SeverityWarn,
			Class:     string(HazardCompat),
			Rule:      "drop_object",
			Subject:   subject,
			Reason:    fmt.Sprintf("Dropping %s %s may break running queries or code relying on it", kind, name),
			Statement: trimmed,
		}}
	}

	return nil
}

// splitSQLStatements splits sqlText on top-level semicolons while stripping
// line and block comments outside quotes and dollar-quoted bodies.
func splitSQLStatements(sqlText string) []string {
	var out []string
	var cur strings.Builder

	inSingle := false
	inDouble := false
	dollarTag := ""
	n := len(sqlText)

	for i := 0; i < n; {
		ch := sqlText[i]

		if dollarTag != "" {
			if strings.HasPrefix(sqlText[i:], dollarTag) {
				cur.WriteString(dollarTag)
				i += len(dollarTag)
				dollarTag = ""
				continue
			}
			cur.WriteByte(ch)
			i++
			continue
		}

		if inSingle {
			cur.WriteByte(ch)
			if ch == '\'' {
				if i+1 < n && sqlText[i+1] == '\'' {
					cur.WriteByte(sqlText[i+1])
					i += 2
					continue
				}
				inSingle = false
			}
			i++
			continue
		}

		if inDouble {
			cur.WriteByte(ch)
			if ch == '"' {
				if i+1 < n && sqlText[i+1] == '"' {
					cur.WriteByte(sqlText[i+1])
					i += 2
					continue
				}
				inDouble = false
			}
			i++
			continue
		}

		// Line comment: -- ...\n
		if ch == '-' && i+1 < n && sqlText[i+1] == '-' {
			i += 2
			for i < n && sqlText[i] != '\n' {
				i++
			}
			cur.WriteByte(' ')
			continue
		}

		// Block comment: /* ... */ (supports nesting)
		if ch == '/' && i+1 < n && sqlText[i+1] == '*' {
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if sqlText[i] == '/' && i+1 < n && sqlText[i+1] == '*' {
					depth++
					i += 2
				} else if sqlText[i] == '*' && i+1 < n && sqlText[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			cur.WriteByte(' ')
			continue
		}

		if ch == '\'' {
			inSingle = true
			cur.WriteByte(ch)
			i++
			continue
		}
		if ch == '"' {
			inDouble = true
			cur.WriteByte(ch)
			i++
			continue
		}

		// Dollar-quoted body: $tag$...$tag$
		if ch == '$' {
			if tag, ok := readDollarTag(sqlText[i:]); ok {
				dollarTag = tag
				cur.WriteString(tag)
				i += len(tag)
				continue
			}
		}

		if ch == ';' {
			if s := strings.TrimSpace(cur.String()); s != "" {
				out = append(out, s)
			}
			cur.Reset()
			i++
			continue
		}

		cur.WriteByte(ch)
		i++
	}

	if s := strings.TrimSpace(cur.String()); s != "" {
		out = append(out, s)
	}
	return out
}

func readDollarTag(s string) (string, bool) {
	if len(s) < 2 || s[0] != '$' {
		return "", false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == '$' {
			return s[:i+1], true
		}
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
		if !isAlphaNum {
			return "", false
		}
	}
	return "", false
}

func splitTopLevelCommas(s string) []string {
	var parts []string
	var cur strings.Builder
	depth := 0
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inSingle {
			cur.WriteByte(ch)
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					cur.WriteByte(s[i+1])
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		if inDouble {
			cur.WriteByte(ch)
			if ch == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					cur.WriteByte(s[i+1])
					i++
				} else {
					inDouble = false
				}
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
			cur.WriteByte(ch)
		case '"':
			inDouble = true
			cur.WriteByte(ch)
		case '(':
			depth++
			cur.WriteByte(ch)
		case ')':
			if depth > 0 {
				depth--
			}
			cur.WriteByte(ch)
		case ',':
			if depth == 0 {
				parts = append(parts, cur.String())
				cur.Reset()
			} else {
				cur.WriteByte(ch)
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if tail := strings.TrimSpace(cur.String()); tail != "" {
		parts = append(parts, tail)
	}
	return parts
}
