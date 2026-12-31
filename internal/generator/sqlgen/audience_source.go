package sqlgen

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// AudienceSource is where an @audience table's trigger finds whom a row is
// for, beside the row's own audience and lists: the column of its owner, and
// the table and the foreign key of its inheritFrom, both empty for a table
// that inherits from none. The names are unquoted.
//
// A plan that changes it resolves the table's rows again, since each holds
// what the previous source gave it. The model records none: a plan reads it
// back out of both models' triggers (ReadAudienceSource), so one from a model
// of an older compiler tells a changed owner or parent as well, and one to
// the same schema with a newer compiler finds nothing changed.
type AudienceSource struct {
	Owner                string
	Parent, ParentColumn string
}

// Source is the trigger's AudienceSource.
func (t AudienceTrigger) Source() AudienceSource {
	return AudienceSource{Owner: sqlutil.Unquote(t.Owner), Parent: sqlutil.Unquote(t.Parent), ParentColumn: sqlutil.Unquote(t.ParentColumn)}
}

// phrase is the source as a table's LevelsKey says it.
func (s AudienceSource) phrase() string {
	return " of " + sqlutil.QuoteIdentifier(s.Owner) + " in " + sqlutil.QuoteIdentifier(s.Parent) + "." + sqlutil.QuoteIdentifier(s.ParentColumn)
}

// LevelsKeyFrom is key, the LevelsKey of a table whose source is from, as it
// is for one whose source is to: equal to that table's own key when the
// source is all that sets the two apart. Any other text is returned as it is.
func LevelsKeyFrom(key string, from, to AudienceSource) string {
	if !strings.HasPrefix(key, levelsKeyPrefix) {
		return key
	}
	return strings.Replace(key, from.phrase(), to.phrase(), 1)
}

// audienceMark and cascadeMark are in the comment that opens an audience's
// trigger and a cascade's, on both dialects.
const (
	audienceMark = "-- The @audience of "
	cascadeMark  = "-- The children that inherit the audience of "
)

// The lines of an audience's trigger that name its owner and its parent, as
// AudienceTrigger.FunctionSQL and sqliteAudience write them, and as each
// release since D156 did: TestAudienceSourceIsReadBack holds them to it.
var (
	audienceIdentifier = `("(?:[^"]|"")*"|\w+)`
	audienceOwners     = regexp.MustCompile(`own := array_remove\(ARRAY\[NEW\.` + audienceIdentifier + `\]::UUID\[\], NULL\);|ELSE json_array\(` + audienceIdentifier + `\.` + audienceIdentifier + `\) END`)
	audienceParents    = regexp.MustCompile(`FROM ` + audienceIdentifier + ` (?:p|AS audience_parent) WHERE (?:[^;()]+ AND )?\w+\.` + audienceIdentifier + ` = ` + audienceIdentifier + `\.` + audienceIdentifier + `[;)]`)
)

// ReadAudienceSource reads the source back out of definition, the function of
// an @audience table on Postgres or its insert's or update's trigger on
// SQLite, and reports whether definition is one. A source it cannot find is
// empty, which is no table's own, so a plan resolves the rows again rather
// than take them for right.
func ReadAudienceSource(definition string) (AudienceSource, bool) {
	if !strings.Contains(definition, audienceMark) {
		return AudienceSource{}, false
	}
	var s AudienceSource
	if m := audienceOwners.FindStringSubmatch(definition); m != nil {
		s.Owner = sqlutil.Unquote(m[1] + m[3])
	}
	if m := audienceParents.FindStringSubmatch(definition); m != nil {
		s.Parent, s.ParentColumn = sqlutil.Unquote(m[1]), sqlutil.Unquote(m[4])
	}
	return s, true
}

// IsAudienceCascade reports whether definition, a function on Postgres or a
// trigger on SQLite, is that of an AudienceCascade.
func IsAudienceCascade(definition string) bool {
	return strings.Contains(definition, cascadeMark)
}

// AudienceWithoutParentSQL is the BackfillSQL of a table whose inheritFrom a
// plan takes off. The trigger refuses inherit from then on, and a row that
// inherits and has no parent is its owner's alone, with links also theirs
// whom its own lists name (#1360): private says the one and named the other,
// so each such row becomes that. table and audience are quoted.
func AudienceWithoutParentSQL(table, audience string, links bool) string {
	return fmt.Sprintf("UPDATE %s SET %s = CASE %s WHEN %s THEN %s ELSE %s END",
		table, audience, audience, sqlutil.QuoteLiteral(ir.AudienceInherit), sqlutil.QuoteLiteral(AudienceWithoutParent(links)), audience)
}

// AudienceWithoutParent is the audience that means what inherit does on a
// row with no parent.
func AudienceWithoutParent(links bool) string {
	if links {
		return ir.AudienceNamed
	}
	return ir.AudiencePrivate
}
