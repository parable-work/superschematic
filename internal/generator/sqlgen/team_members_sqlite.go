package sqlgen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The triggers of a @teamMembers table on SQLite (#809), which has no trigger
// functions and no statement transition tables:
//
//   - TeamMemberCheck emits two BEFORE row triggers (_insert and _update) on
//     the @teamMembers table that call RAISE(ABORT, ...) with a message naming
//     the table and member column so Go, TypeScript and Rust SQLite runtimes
//     map the refusal to HTTP 400 at member, matching Postgres's 23503.
//   - TeamMemberClear emits an AFTER DELETE row trigger on the User table
//     (when present) and on the @team table that deletes memberships whose
//     member matches OLD.<pk>.

// SQLiteTriggers renders the insert and update validation triggers on SQLite.
func (c TeamMemberCheck) SQLiteTriggers(quote func(string) string) []SQLiteTrigger {
	q := func(s string) string { return quote(sqlutil.Unquote(s)) }
	table := quote(c.Table)
	teamCol, memberCol := q(c.Team), q(c.Member)
	teamTable, teamKey := quote(c.TeamTable), q(c.TeamKey)
	tenantCol := quote(ir.TenantIDColumn)
	teamCheck := fmt.Sprintf("SELECT 1 FROM %s WHERE %s = NEW.%s", teamTable, teamKey, memberCol)
	if c.TenantScoped && c.TeamTenantScoped {
		teamCheck = fmt.Sprintf("SELECT 1 FROM %s WHERE %s = NEW.%s AND %s = NEW.%s", teamTable, tenantCol, tenantCol, teamKey, memberCol)
	}
	selfMsg := sqlutil.QuoteLiteral(fmt.Sprintf("FOREIGN KEY constraint failed: %s.%s (team cannot be a member of itself)", c.Table, c.MemberColumn))
	var comment, missingCond, missingMsg string
	if c.UserTable != "" {
		userTable, userKey := quote(c.UserTable), q(c.UserKey)
		userCheck := fmt.Sprintf("SELECT 1 FROM %s WHERE %s = NEW.%s", userTable, userKey, memberCol)
		if c.TenantScoped && c.UserTenantScoped {
			userCheck = fmt.Sprintf("SELECT 1 FROM %s WHERE %s = NEW.%s AND %s = NEW.%s", userTable, tenantCol, tenantCol, userKey, memberCol)
		}
		comment = fmt.Sprintf("  -- The member of %s (#809): a team cannot be a member of itself,\n  -- and every member names a row of %s or of %s.\n",
			c.Origin, c.UserOrigin, c.TeamOrigin)
		missingMsg = sqlutil.QuoteLiteral(fmt.Sprintf("FOREIGN KEY constraint failed: %s.%s (names no user or team)", c.Table, c.MemberColumn))
		missingCond = fmt.Sprintf("NOT EXISTS (%s)\n      AND NOT EXISTS (%s)", userCheck, teamCheck)
	} else {
		comment = fmt.Sprintf("  -- The member of %s (#809): a team cannot be a member of itself,\n  -- and every member names a row of %s.\n",
			c.Origin, c.TeamOrigin)
		missingMsg = sqlutil.QuoteLiteral(fmt.Sprintf("FOREIGN KEY constraint failed: %s.%s (names no team)", c.Table, c.MemberColumn))
		missingCond = fmt.Sprintf("NOT EXISTS (%s)", teamCheck)
	}
	body := fmt.Sprintf("%s  SELECT RAISE(ABORT, %s)\n    WHERE NEW.%s = NEW.%s;\n  SELECT RAISE(ABORT, %s)\n    WHERE %s;\n",
		comment, selfMsg, memberCol, teamCol, missingMsg, missingCond)
	insertName := c.TriggerName + "_insert"
	updateName := c.TriggerName + "_update"
	insert := fmt.Sprintf("CREATE TRIGGER %s BEFORE INSERT ON %s FOR EACH ROW\nBEGIN\n%sEND", quote(insertName), table, body)
	update := fmt.Sprintf("CREATE TRIGGER %s BEFORE UPDATE ON %s FOR EACH ROW\nBEGIN\n%sEND", quote(updateName), table, body)
	return []SQLiteTrigger{
		{Name: insertName, Table: c.Table, Definition: insert, Refuses: true},
		{Name: updateName, Table: c.Table, Definition: update, Refuses: true},
	}
}

// SQLiteTrigger renders the delete cleanup trigger on SQLite.
func (c TeamMemberClear) SQLiteTrigger(quote func(string) string) SQLiteTrigger {
	q := func(s string) string { return quote(sqlutil.Unquote(s)) }
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TRIGGER %s AFTER DELETE ON %s FOR EACH ROW\nBEGIN\n", quote(c.TriggerName), quote(c.Table))
	fmt.Fprintf(&b, "  -- The team memberships of the row of %s deleted (#809).\n", c.Origin)
	where := fmt.Sprintf("%s = OLD.%s", q(c.MembersColumn), q(c.Key))
	if c.TenantScoped && c.MembersTenantScoped {
		tenantCol := quote(ir.TenantIDColumn)
		where = fmt.Sprintf("%s = OLD.%s AND %s", tenantCol, tenantCol, where)
	}
	fmt.Fprintf(&b, "  DELETE FROM %s WHERE %s;\n", q(c.MembersTable), where)
	b.WriteString("END")
	return SQLiteTrigger{Name: c.TriggerName, Table: c.Table, Definition: b.String()}
}
