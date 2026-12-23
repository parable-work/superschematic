package sqlgen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The guards on the teams an issuer's directory keeps (#1323). A row of the
// @team or the @teamMembers table whose directorySyncedAt is set is the
// directory's, and so is every membership of such a team. A guard refuses
// an insert, an update or a delete of one, and any write that sets the mark,
// unless the DirectorySync table holds a row. The sync writes that row
// first in its transaction and deletes it last, so no other transaction
// ever sees one: Postgres shows it to its own transaction alone, and SQLite
// lets one transaction write at a time. A table serves where Postgres has a
// setting of the transaction, since SQLite and D1 have none.
//
// Two writes pass the membership's guard beside the sync's: the cascade of
// a deleted team, and TeamMemberClear's delete of the memberships of a
// deleted user or team, each of which finds the row it follows gone.
//
// A refusal is check_violation (23514) under the guard's name on Postgres
// and an abort that says the table "is the directory's:" on SQLite, which a
// table operation answers 409.

const directoryGuardSuffix = "_directory_guard"

// DirectoryGuard is the guard on the @team or on the @teamMembers table.
type DirectoryGuard struct {
	// Origin is the table's type.
	Origin string

	Table, QuotedTable string
	// SyncedAt is the mark's column, quoted.
	SyncedAt string
	// ExternalID is the @team table's column of the group's id at the
	// issuer, quoted, which a write of the app's may not set either: the id
	// is unique, and one an app took would keep the group out. Empty on the
	// @teamMembers table's guard.
	ExternalID string
	// SyncTable is the DirectorySync table, quoted.
	SyncTable string

	// Team and Member are the @teamMembers table's columns, quoted, and
	// TeamTable, TeamKey, TeamSyncedAt, UserTable and UserKey what they
	// name. All are empty on the @team table's guard.
	Team, Member                     string
	TeamTable, TeamKey, TeamSyncedAt string
	UserTable, UserKey               string

	FunctionName, TriggerName string
}

// buildDirectoryGuards builds the guards of a schema whose teams a
// directory keeps some of: one with the DirectorySync table.
func buildDirectoryGuards(schema *ir.Schema, tableTypes []*ir.TypeDef, tables []Table) ([]DirectoryGuard, error) {
	syncTD := schema.Types[ir.IdentityDirectorySyncTable]
	if syncTD == nil || syncTD.Origin != ir.OriginIdentity {
		return nil, nil
	}
	table := func(td *ir.TypeDef) *Table {
		if td == nil {
			return nil
		}
		for i := range tables {
			if tables[i].OriginalName == td.Name && typeNamed(tableTypes, td.Name) != nil && tables[i].Name == sqlutil.TableName(td) {
				return &tables[i]
			}
		}
		return nil
	}
	column := func(t *Table, td *ir.TypeDef, field string) string {
		for i := range t.Columns {
			if t.Columns[i].Origin == td.Name+"."+field {
				return t.Columns[i].QuotedName
			}
		}
		return ""
	}
	teamTD, membersTD, userTD := schema.TeamTable(), schema.TeamMembersTable(), schema.UserTable()
	sync, team, members, user := table(syncTD), table(teamTD), table(membersTD), table(userTD)
	if sync == nil || team == nil || members == nil || user == nil {
		return nil, fmt.Errorf("sqlgen: %s: missing the table of teams, their members, the users or the sync (#1323)", ir.IdentityDirectorySyncTable)
	}
	onTeam := DirectoryGuard{
		Origin:      teamTD.Name,
		Table:       team.Name,
		QuotedTable: team.QuotedName,
		SyncedAt:    column(team, teamTD, ir.TeamDirectorySyncedAtField),
		ExternalID:  column(team, teamTD, ir.TeamDirectoryExternalIDField),
		SyncTable:   sync.QuotedName,
	}
	onMembers := DirectoryGuard{
		Origin:       membersTD.Name,
		Table:        members.Name,
		QuotedTable:  members.QuotedName,
		SyncedAt:     column(members, membersTD, ir.TeamDirectorySyncedAtField),
		SyncTable:    sync.QuotedName,
		Team:         column(members, membersTD, ir.TeamMemberTeamField),
		Member:       column(members, membersTD, ir.TeamMemberMemberField),
		TeamTable:    team.QuotedName,
		TeamKey:      team.PrimaryKey,
		TeamSyncedAt: onTeam.SyncedAt,
		UserTable:    user.QuotedName,
		UserKey:      user.PrimaryKey,
	}
	if onTeam.SyncedAt == "" || onTeam.ExternalID == "" || onMembers.SyncedAt == "" || onMembers.Team == "" || onMembers.Member == "" {
		return nil, fmt.Errorf("sqlgen: %s: the table of teams or of their members lacks a column the directory sync writes (#1323)", ir.IdentityDirectorySyncTable)
	}
	guards := []DirectoryGuard{onTeam, onMembers}
	for i := range guards {
		guards[i].FunctionName = guards[i].Table + directoryGuardSuffix
		guards[i].TriggerName = "trg_" + guards[i].FunctionName
		if len(guards[i].TriggerName) > sqlutil.PostgresIdentifierLimit {
			return nil, fmt.Errorf("sqlgen: %s: the guard of the directory's rows is %s, %d bytes, over PostgreSQL's %d-byte limit; give the table a shorter name (#1323)",
				guards[i].Origin, guards[i].TriggerName, len(guards[i].TriggerName), sqlutil.PostgresIdentifierLimit)
		}
	}
	return guards, nil
}

// owned is the condition that row, NEW or OLD, is the directory's.
func (g DirectoryGuard) owned(row string) string {
	if g.TeamTable == "" {
		return fmt.Sprintf("(%[1]s.%[2]s IS NOT NULL OR %[1]s.%[3]s IS NOT NULL)", row, g.SyncedAt, g.ExternalID)
	}
	return fmt.Sprintf("(%s.%s IS NOT NULL OR EXISTS (SELECT 1 FROM %s AS t WHERE t.%s = %s.%s AND t.%s IS NOT NULL))",
		row, g.SyncedAt, g.TeamTable, g.TeamKey, row, g.Team, g.TeamSyncedAt)
}

// deleted is the condition that a delete of OLD is refused: on a
// membership, while the team and the member it names are both there.
func (g DirectoryGuard) deleted() string {
	if g.TeamTable == "" {
		return g.owned("OLD")
	}
	return fmt.Sprintf("%s\n    AND EXISTS (SELECT 1 FROM %s AS t WHERE t.%s = OLD.%s)\n    AND (EXISTS (SELECT 1 FROM %s AS u WHERE u.%s = OLD.%s) OR EXISTS (SELECT 1 FROM %s AS t WHERE t.%s = OLD.%s))",
		g.owned("OLD"), g.TeamTable, g.TeamKey, g.Team, g.UserTable, g.UserKey, g.Member, g.TeamTable, g.TeamKey, g.Member)
}

// syncing is the condition that the transaction is the sync's.
func (g DirectoryGuard) syncing() string {
	return fmt.Sprintf("EXISTS (SELECT 1 FROM %s)", g.SyncTable)
}

// refusal is what a refused write is told.
func (g DirectoryGuard) refusal() string {
	return g.Table + " is the directory's: only the directory sync writes the row"
}

func (g DirectoryGuard) comment() string {
	return fmt.Sprintf("  -- A row of %s the issuer's directory keeps (#1323) is written by the\n  -- directory sync alone.\n", g.Origin)
}

// Trigger is the Postgres row trigger that runs the guard.
func (g DirectoryGuard) Trigger() Trigger {
	return Trigger{
		Name:        g.TriggerName,
		Timing:      "BEFORE INSERT OR UPDATE OR DELETE",
		Table:       g.Table,
		QuotedTable: g.QuotedTable,
		Function:    g.FunctionName,
		Refuses:     true,
	}
}

// FunctionSQL renders the guard's Postgres function.
func (g DirectoryGuard) FunctionSQL() string {
	var b strings.Builder
	b.WriteString("DECLARE\n  refused BOOLEAN;\nBEGIN\n")
	b.WriteString(g.comment())
	fmt.Fprintf(&b, "  IF TG_OP = 'DELETE' THEN\n    refused := %s;\n", g.deleted())
	fmt.Fprintf(&b, "  ELSIF TG_OP = 'UPDATE' THEN\n    refused := %s OR %s;\n", g.owned("OLD"), g.owned("NEW"))
	fmt.Fprintf(&b, "  ELSE\n    refused := %s;\n  END IF;\n", g.owned("NEW"))
	fmt.Fprintf(&b, "  IF refused AND NOT %s THEN\n", g.syncing())
	fmt.Fprintf(&b, "    RAISE EXCEPTION '%s'\n      USING ERRCODE = 'check_violation', CONSTRAINT = %s;\n  END IF;\n",
		raiseFormat(g.refusal()), sqlutil.QuoteLiteral(g.FunctionName))
	b.WriteString("  IF TG_OP = 'DELETE' THEN\n    RETURN OLD;\n  END IF;\n  RETURN NEW;\nEND;\n")
	body := b.String()
	tag := dollarQuote(body)
	return fmt.Sprintf("CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS %s\n%s%s LANGUAGE plpgsql", sqlutil.QuoteIdentifier(g.FunctionName), tag, body, tag)
}

// SQLiteTriggers renders the guard as SQLite's three row triggers.
func (g DirectoryGuard) SQLiteTriggers(quote func(string) string) []SQLiteTrigger {
	for _, name := range []*string{&g.QuotedTable, &g.SyncedAt, &g.ExternalID, &g.SyncTable, &g.Team, &g.Member, &g.TeamTable, &g.TeamKey, &g.TeamSyncedAt, &g.UserTable, &g.UserKey} {
		if *name != "" {
			*name = quote(sqlutil.Unquote(*name))
		}
	}
	message := sqlutil.QuoteLiteral(g.refusal())
	trigger := func(event, condition string) SQLiteTrigger {
		name := g.TriggerName + "_" + strings.ToLower(event)
		return SQLiteTrigger{
			Name:    name,
			Table:   g.Table,
			Refuses: true,
			Definition: fmt.Sprintf("CREATE TRIGGER %s BEFORE %s ON %s FOR EACH ROW\nBEGIN\n%s  SELECT RAISE(ABORT, %s)\n    WHERE (%s)\n    AND NOT %s;\nEND",
				quote(name), event, g.QuotedTable, g.comment(), message, condition, g.syncing()),
		}
	}
	return []SQLiteTrigger{
		trigger("INSERT", g.owned("NEW")),
		trigger("UPDATE", g.owned("OLD")+" OR "+g.owned("NEW")),
		trigger("DELETE", g.deleted()),
	}
}
