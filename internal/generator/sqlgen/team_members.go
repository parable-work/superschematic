package sqlgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The triggers of a @teamMembers table (#809). A membership row holds its team
// as a foreign key (ON DELETE CASCADE) and its member as a UUID that names
// either a user (when the schema has a User table) or another team. Since a
// foreign key targets one table alone, two triggers stand in for one:
//
//   - TeamMemberCheck, on the @teamMembers table before each insert and
//     update, refuses self-membership (NEW.member = NEW.team) and refuses a
//     member that names neither a user nor a team, raising
//     foreign_key_violation (23503) naming the member column so every server
//     maps it to HTTP 400 at member. Indirect cycles between teams stay
//     allowed: the recursive UNION read terminates on cycles.
//   - TeamMemberClear, on the User table (when present) and on the @team
//     table after each delete statement (REFERENCING OLD TABLE), deletes every
//     membership row whose member is a deleted row's key, mirroring
//     ReferencesClear (D154).
//
// SQLite's forms, row triggers, are in team_members_sqlite.go.

const (
	teamMemberCheckSuffix = "_member_check"
	teamMemberClearSuffix = "_team_members_clear"
)

// TeamMemberCheck is the validation trigger on a @teamMembers table.
type TeamMemberCheck struct {
	// Origin is the @teamMembers table's type.
	Origin string

	Table, QuotedTable string
	// Team and Member are the quoted column names on the @teamMembers table;
	// MemberColumn is Member unquoted, and ConstraintName is the constraint
	// name reported in Postgres foreign_key_violation errors.
	Team, Member, MemberColumn string
	ConstraintName             string

	// TeamOrigin, TeamTable, QuotedTeamTable, and TeamKey name the @team table
	// and its quoted primary key column.
	TeamOrigin, TeamTable, QuotedTeamTable, TeamKey string

	// UserOrigin, UserTable, QuotedUserTable, and UserKey name the User table
	// and its quoted primary key column; empty when the schema has none.
	UserOrigin, UserTable, QuotedUserTable, UserKey string

	// TenantScoped, TeamTenantScoped, and UserTenantScoped record whether the
	// corresponding tables carry tenant_id (#923).
	TenantScoped     bool
	TeamTenantScoped bool
	UserTenantScoped bool

	FunctionName, TriggerName string
}

// TeamMemberClear is the delete cleanup trigger on a table whose rows may be
// team members (the User table when present, and the @team table).
type TeamMemberClear struct {
	// Origin is the target table's type.
	Origin string

	Table, QuotedTable string
	// Key is the target table's primary key column, quoted.
	Key string

	// MembersTable and MembersColumn are the @teamMembers table and its
	// member column, each quoted.
	MembersTable, MembersColumn string

	// TenantScoped and MembersTenantScoped record whether the deleted table
	// and @teamMembers carry tenant_id (#923).
	TenantScoped        bool
	MembersTenantScoped bool

	FunctionName, TriggerName string
}

// buildTeamMembers builds the validation and delete cleanup triggers of the
// schema's @teamMembers and @team tables, sorted by table.
func buildTeamMembers(schema *ir.Schema, tableTypes []*ir.TypeDef, tables []Table) ([]TeamMemberCheck, []TeamMemberClear, error) {
	membersTD := schema.TeamMembersTable()
	teamTD := schema.TeamTable()
	if membersTD == nil || teamTD == nil {
		return nil, nil, nil
	}
	byType := map[string]*Table{}
	for i := range tables {
		if td := typeNamed(tableTypes, tables[i].OriginalName); td != nil && tables[i].Name == sqlutil.TableName(td) {
			byType[tables[i].OriginalName] = &tables[i]
		}
	}
	membersTable := byType[membersTD.Name]
	teamTable := byType[teamTD.Name]
	if membersTable == nil || teamTable == nil || teamTable.PrimaryKey == "" {
		return nil, nil, fmt.Errorf("sqlgen: @teamMembers on %s: missing table for %s or %s", membersTD.Name, membersTD.Name, teamTD.Name)
	}
	var teamCol, memberCol, memberColName string
	for i := range membersTable.Columns {
		c := &membersTable.Columns[i]
		switch c.Origin {
		case membersTD.Name + "." + ir.TeamMemberTeamField:
			teamCol = c.QuotedName
		case membersTD.Name + "." + ir.TeamMemberMemberField:
			memberCol = c.QuotedName
			memberColName = c.Name
		}
	}
	if teamCol == "" || memberCol == "" {
		return nil, nil, fmt.Errorf("sqlgen: @teamMembers on %s: table %s has no %s or no %s column",
			membersTD.Name, membersTable.Name, ir.TeamMemberTeamField, ir.TeamMemberMemberField)
	}

	check := TeamMemberCheck{
		Origin:           membersTD.Name,
		Table:            membersTable.Name,
		QuotedTable:      membersTable.QuotedName,
		Team:             teamCol,
		Member:           memberCol,
		MemberColumn:     memberColName,
		ConstraintName:   serverConstraintName("fk_" + membersTable.Name + "_" + memberColName),
		TeamOrigin:       teamTD.Name,
		TeamTable:        teamTable.Name,
		QuotedTeamTable:  teamTable.QuotedName,
		TeamKey:          teamTable.PrimaryKey,
		TenantScoped:     membersTable.TenantScoped,
		TeamTenantScoped: teamTable.TenantScoped,
		FunctionName:     membersTable.Name + teamMemberCheckSuffix,
		TriggerName:      "trg_" + membersTable.Name + teamMemberCheckSuffix,
	}
	if len(check.TriggerName) > sqlutil.PostgresIdentifierLimit {
		return nil, nil, fmt.Errorf("sqlgen: @teamMembers on %s: its member check trigger is %s, %d bytes, over PostgreSQL's %d-byte limit; give the table a shorter name (#809)",
			membersTD.Name, check.TriggerName, len(check.TriggerName), sqlutil.PostgresIdentifierLimit)
	}

	var targets []*ir.TypeDef
	if userTD := schema.UserTable(); userTD != nil {
		if userTable := byType[userTD.Name]; userTable != nil && userTable.PrimaryKey != "" {
			check.UserOrigin = userTD.Name
			check.UserTable = userTable.Name
			check.QuotedUserTable = userTable.QuotedName
			check.UserKey = userTable.PrimaryKey
			check.UserTenantScoped = userTable.TenantScoped
			if userTD.Name != teamTD.Name {
				targets = append(targets, userTD)
			}
		}
	}
	targets = append(targets, teamTD)

	clears := make([]TeamMemberClear, 0, len(targets))
	for _, targetTD := range targets {
		targetTable := byType[targetTD.Name]
		clear := TeamMemberClear{
			Origin:              targetTD.Name,
			Table:               targetTable.Name,
			QuotedTable:         targetTable.QuotedName,
			Key:                 targetTable.PrimaryKey,
			MembersTable:        membersTable.QuotedName,
			MembersColumn:       memberCol,
			TenantScoped:        targetTable.TenantScoped,
			MembersTenantScoped: membersTable.TenantScoped,
			FunctionName:        targetTable.Name + teamMemberClearSuffix,
			TriggerName:         "trg_" + targetTable.Name + teamMemberClearSuffix,
		}
		if len(clear.TriggerName) > sqlutil.PostgresIdentifierLimit {
			return nil, nil, fmt.Errorf("sqlgen: @teamMembers on %s: the delete trigger on %s is %s, %d bytes, over PostgreSQL's %d-byte limit; give the table a shorter name (#809)",
				membersTD.Name, targetTD.Name, clear.TriggerName, len(clear.TriggerName), sqlutil.PostgresIdentifierLimit)
		}
		clears = append(clears, clear)
	}
	slices.SortStableFunc(clears, func(a, b TeamMemberClear) int { return strings.Compare(a.Table, b.Table) })
	return []TeamMemberCheck{check}, clears, nil
}

// Trigger is the Postgres row trigger that checks a membership's member before
// each insert and update.
func (c TeamMemberCheck) Trigger() Trigger {
	return Trigger{
		Name:        c.TriggerName,
		Timing:      "BEFORE INSERT OR UPDATE",
		Table:       c.Table,
		QuotedTable: c.QuotedTable,
		Function:    c.FunctionName,
		Refuses:     true,
	}
}

// FunctionSQL renders the Postgres validation function.
func (c TeamMemberCheck) FunctionSQL() string {
	var b strings.Builder
	if c.UserTable != "" {
		fmt.Fprintf(&b, "BEGIN\n  -- The member of %s (#809): a team cannot be a member of itself,\n  -- and every member names a row of %s or of %s.\n",
			c.Origin, c.UserOrigin, c.TeamOrigin)
	} else {
		fmt.Fprintf(&b, "BEGIN\n  -- The member of %s (#809): a team cannot be a member of itself,\n  -- and every member names a row of %s.\n",
			c.Origin, c.TeamOrigin)
	}
	colLiteral := sqlutil.QuoteLiteral(c.MemberColumn)
	constraintLiteral := sqlutil.QuoteLiteral(c.ConstraintName)
	detailKey := raiseFormat(c.MemberColumn)
	quoteTable := func(name string) string {
		return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
	}
	fmt.Fprintf(&b, "  IF NEW.%s = NEW.%s THEN\n", c.Member, c.Team)
	fmt.Fprintf(&b, "    RAISE EXCEPTION '%s.%s %% cannot be its own team', NEW.%s\n",
		raiseFormat(c.Table), raiseFormat(c.MemberColumn), c.Member)
	fmt.Fprintf(&b, "      USING ERRCODE = 'foreign_key_violation',\n        COLUMN = %s,\n        CONSTRAINT = %s,\n        DETAIL = format('Key (%s)=(%%s) cannot reference its own team.', NEW.%s);\n",
		colLiteral, constraintLiteral, detailKey, c.Member)
	b.WriteString("  END IF;\n")
	teamCheck := fmt.Sprintf("SELECT 1 FROM %s WHERE %s = NEW.%s", c.QuotedTeamTable, c.TeamKey, c.Member)
	if c.TenantScoped && c.TeamTenantScoped {
		teamCheck = fmt.Sprintf("SELECT 1 FROM %s WHERE %s = NEW.%s AND %s = NEW.%s", c.QuotedTeamTable, tenantIDQuoted, tenantIDQuoted, c.TeamKey, c.Member)
	}
	if c.UserTable != "" {
		userCheck := fmt.Sprintf("SELECT 1 FROM %s WHERE %s = NEW.%s", c.QuotedUserTable, c.UserKey, c.Member)
		if c.TenantScoped && c.UserTenantScoped {
			userCheck = fmt.Sprintf("SELECT 1 FROM %s WHERE %s = NEW.%s AND %s = NEW.%s", c.QuotedUserTable, tenantIDQuoted, tenantIDQuoted, c.UserKey, c.Member)
		}
		fmt.Fprintf(&b, "  IF NOT EXISTS (%s)\n    AND NOT EXISTS (%s)\n  THEN\n",
			userCheck, teamCheck)
		fmt.Fprintf(&b, "    RAISE EXCEPTION '%s.%s %% names no user or team', NEW.%s\n",
			raiseFormat(c.Table), raiseFormat(c.MemberColumn), c.Member)
		fmt.Fprintf(&b, "      USING ERRCODE = 'foreign_key_violation',\n        COLUMN = %s,\n        CONSTRAINT = %s,\n        DETAIL = format('Key (%s)=(%%s) is not present in table %s or %s.', NEW.%s);\n",
			colLiteral, constraintLiteral, detailKey, raiseFormat(quoteTable(c.UserTable)), raiseFormat(quoteTable(c.TeamTable)), c.Member)
		b.WriteString("  END IF;\n")
	} else {
		fmt.Fprintf(&b, "  IF NOT EXISTS (%s) THEN\n", teamCheck)
		fmt.Fprintf(&b, "    RAISE EXCEPTION '%s.%s %% names no team', NEW.%s\n",
			raiseFormat(c.Table), raiseFormat(c.MemberColumn), c.Member)
		fmt.Fprintf(&b, "      USING ERRCODE = 'foreign_key_violation',\n        COLUMN = %s,\n        CONSTRAINT = %s,\n        DETAIL = format('Key (%s)=(%%s) is not present in table %s.', NEW.%s);\n",
			colLiteral, constraintLiteral, detailKey, raiseFormat(quoteTable(c.TeamTable)), c.Member)
		b.WriteString("  END IF;\n")
	}
	b.WriteString("  RETURN NEW;\nEND;\n")
	body := b.String()
	tag := dollarQuote(body)
	return fmt.Sprintf("CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS %s\n%s%s LANGUAGE plpgsql", sqlutil.QuoteIdentifier(c.FunctionName), tag, body, tag)
}

// Trigger is the Postgres statement trigger that deletes memberships of
// deleted users or teams.
func (c TeamMemberClear) Trigger() Trigger {
	return Trigger{
		Name:        c.TriggerName,
		Timing:      "AFTER DELETE",
		Table:       c.Table,
		QuotedTable: c.QuotedTable,
		Function:    c.FunctionName,
		Transition:  transitionOld,
	}
}

// FunctionSQL renders the Postgres clearing function.
func (c TeamMemberClear) FunctionSQL() string {
	var b strings.Builder
	fmt.Fprintf(&b, "BEGIN\n  -- The team memberships of the rows of %s a statement deleted (#809).\n", c.Origin)
	where := fmt.Sprintf("m.%s = o.%s", c.MembersColumn, c.Key)
	if c.TenantScoped && c.MembersTenantScoped {
		where = fmt.Sprintf("m.%s = o.%s AND %s", tenantIDQuoted, tenantIDQuoted, where)
	}
	fmt.Fprintf(&b, "  DELETE FROM %s AS m USING old_rows AS o WHERE %s;\n", c.MembersTable, where)
	b.WriteString("  RETURN NULL;\nEND;\n")
	body := b.String()
	tag := dollarQuote(body)
	return fmt.Sprintf("CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS %s\n%s%s LANGUAGE plpgsql", sqlutil.QuoteIdentifier(c.FunctionName), tag, body, tag)
}
