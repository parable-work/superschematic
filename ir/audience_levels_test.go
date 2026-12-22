package ir

import (
	"slices"
	"strings"
	"testing"
)

// TestAudienceLevelsAreDeclaredInOrder: an @audience lists levels from
// read, in order and more than one, and takes sharePermission and
// operationLevels only beside them (#1324).
func TestAudienceLevelsAreDeclaredInOrder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		audience AudienceDef
		want     string
	}{
		{"every level", AudienceDef{Levels: AudienceLevels, SharePermission: "docs.share", OperationLevels: map[string]string{"Comments.pin": LevelEdit}}, ""},
		{"read and edit", AudienceDef{Levels: []string{LevelRead, LevelEdit}}, ""},
		{"no levels", AudienceDef{}, ""},
		{"a level that is none", AudienceDef{Levels: []string{LevelRead, "manage"}}, `@audience level "manage" is none of [read comment edit]`},
		{"not from read", AudienceDef{Levels: []string{LevelComment, LevelEdit}}, "@audience levels start with read, not comment"},
		{"out of order", AudienceDef{Levels: []string{LevelRead, LevelEdit, LevelComment}}, "@audience levels are listed once each, from the least"},
		{"a level twice", AudienceDef{Levels: []string{LevelRead, LevelEdit, LevelEdit}}, "@audience levels are listed once each, from the least"},
		{"read alone", AudienceDef{Levels: []string{LevelRead}}, "@audience lists the one level read"},
		{"a share permission with no levels", AudienceDef{SharePermission: "docs.share"}, "@audience sharePermission says who beside its owner shares a row of a table with levels"},
		{"operation levels with no levels", AudienceDef{OperationLevels: map[string]string{"Comments.pin": LevelEdit}}, "@audience operationLevels names levels, and Doc lists none"},
		{"an operation level the table does not list", AudienceDef{Levels: []string{LevelRead, LevelEdit}, OperationLevels: map[string]string{"Comments.pin": LevelComment}}, `operationLevels gives Comments.pin the level "comment", which is none of the table's`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateLevels("Doc", &tc.audience)
			if tc.want == "" {
				if len(errs) != 0 {
					t.Fatalf("a sound audience has findings: %v", errs)
				}
				return
			}
			if !slices.ContainsFunc(errs, func(err error) bool { return strings.Contains(err.Error(), tc.want) }) {
				t.Errorf("findings %v hold no %q", errs, tc.want)
			}
		})
	}
}

// TestAudienceLevelAt: a table asks for the level named, or for the next
// one it lists, and with no levels for none.
func TestAudienceLevelAt(t *testing.T) {
	every, two, none := &AudienceDef{Levels: AudienceLevels}, &AudienceDef{Levels: []string{LevelRead, LevelEdit}}, &AudienceDef{}
	for _, tc := range []struct {
		audience    *AudienceDef
		level, want string
	}{
		{every, LevelRead, LevelRead}, {every, LevelComment, LevelComment}, {every, LevelEdit, LevelEdit},
		{two, LevelRead, LevelRead}, {two, LevelComment, LevelEdit}, {two, LevelEdit, LevelEdit},
		{none, LevelComment, ""},
	} {
		if got := tc.audience.LevelAt(tc.level); got != tc.want {
			t.Errorf("%v at %s is %q, want %q", tc.audience.Levels, tc.level, got, tc.want)
		}
	}
	if got := strings.Join(two.Fields(), ","); got != "audience,audienceNamed,agentAccess,effectiveAudience,effectiveAgents,audienceEveryone,audienceEdit,effectiveEdit" {
		t.Errorf("read and edit add %s", got)
	}
	if got := strings.Join(every.SharingFields(), ","); got != "audience,audienceEveryone,audienceNamed,audienceComment,audienceEdit" {
		t.Errorf("every level's sharing fields are %s", got)
	}
	if none.SharingFields() != nil {
		t.Errorf("no levels have sharing fields %v", none.SharingFields())
	}
}
