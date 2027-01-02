package ormaccess

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

func TestConditionsPreserveAudienceAcrossWildcard(t *testing.T) {
	const subject = "12345678-90ab-cdef-1234-567890abcdef"
	d := Dialect{Placeholder: "$%d", ParseUUID: func(s string) (any, bool) { return s, true }, Tables: map[string]Table{
		"Task": {Key: "id", KeyKind: "int", Effective: "visible", Agents: "policy", Levels: []Level{{Name: Read, Effective: "visible"}, {Name: Edit, Effective: "editable"}}},
	}}
	caller := access.Principal{Kind: access.KindAgent, Subject: subject, Grants: []access.GrantReach{
		{TargetType: "Task", TargetID: "11"},
		{Reaches: map[string][]string{"Task": {"*"}}},
	}}
	args := []any{"bound"}
	offset := 6
	got := d.Conditions("Task", caller, &args, &offset, Edit)
	if len(got) != 1 || !strings.Contains(got[0], "visible && ARRAY[$7]") || !strings.Contains(got[0], "editable && ARRAY[$7]") || !strings.Contains(got[0], "policy = 'followRole'") || offset != 7 || !slices.Equal(args, []any{"bound", subject}) {
		t.Fatalf("conditions %v, args %v, offset %d", got, args, offset)
	}
	caller.Grants = []access.GrantReach{}
	if got := d.Conditions("Task", caller, &args, &offset, Edit); len(got) != 2 || got[1] != "FALSE" {
		t.Fatalf("empty grants: %v", got)
	}
}

func TestConditionsFollowOnlyDeclaredPaths(t *testing.T) {
	d := Dialect{Placeholder: "?%d", Contains: "json_each(%s) IN (%s)", Tables: map[string]Table{
		"Task": {Steps: map[string]Step{"owner": {Target: "User", Probe: "EXISTS (SELECT 1 FROM owner%s)", Live: "live"}}},
		"User": {Key: "user_id", KeyKind: "int"},
	}}
	caller := access.Principal{Grants: []access.GrantReach{
		{TargetType: "User", TargetID: "12", Reaches: map[string][]string{"Task": {"missing", "owner"}}},
		{TargetType: "User", TargetID: "invalid", Reaches: map[string][]string{"Task": {"owner"}}},
	}}
	args := []any{"bound"}
	got := d.Conditions("Task", caller, &args, nil, Read)
	if !slices.Equal(got, []string{"(EXISTS (SELECT 1 FROM owner WHERE user_id = ?2 AND live))"}) || !slices.Equal(args, []any{"bound", int64(12)}) {
		t.Fatalf("%v %v", got, args)
	}
	caller.Kind = access.KindLink
	if got := d.Conditions("Task", caller, &args, nil, Read); !slices.Equal(got, []string{"FALSE"}) {
		t.Fatalf("link reached a closed table: %v", got)
	}
}

func TestConditionalGrantsAreBatchedAndCalendarTokensRefused(t *testing.T) {
	rows := []map[string]any{
		{"id": "active", "targetType": "Task", "targetId": "a", "endsWhenField": "state", "endsWhenState": "done"},
		{"id": "ended", "targetType": "Task", "targetId": "b", "endsWhenField": "state", "endsWhenState": "done"},
		{"id": "gone", "targetType": "Task", "targetId": "c", "endsWhenField": "state", "endsWhenState": "done"},
		{"id": "unconditional", "targetType": "Other", "targetId": "d"},
	}
	reads := 0
	grants, err := ActiveGrants(rows, time.Now(), func(name string, ids []string) (map[string]map[string]any, error) {
		reads++
		if name != "Task" || !slices.Equal(ids, []string{"a", "b", "c"}) {
			t.Fatalf("read %s %v", name, ids)
		}
		return map[string]map[string]any{"a": {"state": "open"}, "b": {"state": "done"}}, nil
	})
	if err != nil || reads != 1 || len(grants) != 2 || grants[0].ID != "active" || grants[1].ID != "unconditional" {
		t.Fatalf("reads %d grants %v err %v", reads, grants, err)
	}
	_, err = AuthenticateGrant(access.Grant{TargetType: "CalendarFeed;one"}, time.Now(), nil, nil)
	if !errors.Is(err, access.ErrGrantRefused) {
		t.Fatalf("calendar token: %v", err)
	}
}
