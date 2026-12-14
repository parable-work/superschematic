package agents

import (
	"errors"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

// Administering agents asks the project's matcher, not the dotted rule
// (D103, #587), as TypeScript's agents do: without a matcher of the
// project's own, agents covers agents.pause and a root permission covers
// nothing; with a matcher that admits root to everything and holds every
// other permission to its own name, root administers and agents does not,
// as a route the matcher decides would answer. An agent run never
// administers, whatever the matcher says.
func TestAdministeringAgentsAsksTheProjectsMatcher(t *testing.T) {
	admin := func(permissions ...string) orchestration.Principal {
		return orchestration.Principal{Principal: access.Principal{Subject: "ops-1", Kind: "user"}, Permissions: permissions}
	}
	rootOrExact := func(granted, required []string) bool {
		if slices.Contains(granted, "root") {
			return true
		}
		for _, r := range required {
			if slices.Contains(granted, r) {
				return true
			}
		}
		return false
	}
	plain := &Agents{}
	matched := &Agents{opts: Options{PermissionMatcher: rootOrExact}}
	for _, tc := range []struct {
		name  string
		a     *Agents
		as    orchestration.Principal
		holds bool
	}{
		{"the dotted rule: agents covers agents.pause", plain, admin("agents"), true},
		{"the dotted rule: root covers nothing", plain, admin("root"), false},
		{"the dotted rule: agents.pause itself", plain, admin("agents.pause"), true},
		{"the matcher: root covers everything", matched, admin("root"), true},
		{"the matcher: agents does not cover agents.pause", matched, admin("agents"), false},
		{"the matcher: agents.pause itself", matched, admin("agents.pause"), true},
		{"an agent run, whatever the matcher says", matched, orchestration.Principal{Principal: access.Principal{Subject: "run-1", Kind: access.KindAgent}, Permissions: []string{"root"}}, false},
	} {
		err := tc.a.need(tc.as, PermissionPause)
		if got := err == nil; got != tc.holds {
			t.Errorf("%s: need(%v, %s) = %v, want held %v", tc.name, tc.as.Permissions, PermissionPause, err, tc.holds)
		}
		var refusal *Error
		if err != nil && (!errors.As(err, &refusal) || refusal.Status != 403 || refusal.Code != "forbidden") {
			t.Errorf("%s: need refuses with %v, want a 403 forbidden", tc.name, err)
		}
	}
	// The approval's own permission and the IFC administrator's are held
	// to the same matcher.
	if !matched.holdsPermission([]string{"root"}, PermissionIFCAdmin) || matched.holdsPermission([]string{"agents"}, PermissionApprove) {
		t.Errorf("holdsPermission does not ask the matcher")
	}
	if plain.holdsPermission([]string{"root"}, PermissionIFCAdmin) || !plain.holdsPermission([]string{"agents"}, PermissionApprove) {
		t.Errorf("holdsPermission without a matcher does not follow the dotted rule")
	}
}

// The implementation's matcher a generated server hands over after its New
// (SetPermissionMatcher, #587) decides the administration's checks as
// Options.PermissionMatcher does, its roles one role holding the caller's
// permissions; a matcher the project gave in Options wins over it.
func TestTheImplementationsMatcherDecidesUnlessTheProjectGaveOne(t *testing.T) {
	rootOnly := func(roles []session.Role, _ []string) bool {
		return slices.ContainsFunc(roles, func(role session.Role) bool { return slices.Contains(role.Permissions, "root") })
	}
	handed := &Agents{}
	handed.SetPermissionMatcher(rootOnly)
	if !handed.holdsPermission([]string{"root"}, PermissionPause) || handed.holdsPermission([]string{"agents"}, PermissionPause) {
		t.Errorf("the implementation's matcher does not decide: root holds %v, agents holds %v",
			handed.holdsPermission([]string{"root"}, PermissionPause), handed.holdsPermission([]string{"agents"}, PermissionPause))
	}
	exact := func(granted, required []string) bool { return slices.Contains(granted, required[0]) }
	own := &Agents{opts: Options{PermissionMatcher: exact}}
	own.SetPermissionMatcher(rootOnly)
	if own.holdsPermission([]string{"root"}, PermissionPause) || !own.holdsPermission([]string{"agents.pause"}, PermissionPause) {
		t.Errorf("the implementation's matcher wins over Options.PermissionMatcher")
	}
	handed.SetPermissionMatcher(nil)
	if !handed.holdsPermission([]string{"agents"}, PermissionPause) {
		t.Errorf("a nil matcher does not leave the dotted rule")
	}
}
