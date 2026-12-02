package ir

import (
	"sort"
	"testing"
)

// TestIdentityOperationErrors: every operation of the user model has its
// error responses, in status order, each with a code and a meaning, and a
// caller's copy does not change the table.
func TestIdentityOperationErrors(t *testing.T) {
	ops := []string{
		IdentityOpLogin, IdentityOpLogout, IdentityOpMe, IdentityOpCapabilities, IdentityOpChangePassword, IdentityOpListSessions, IdentityOpRevokeSession, IdentityOpRegister,
		IdentityOpCreateUser, IdentityOpListUsers, IdentityOpGetUser, IdentityOpDisableUser, IdentityOpEnableUser, IdentityOpApproveUser,
		IdentityOpSetUserPassword,
		IdentityOpListRoles, IdentityOpCreateRole, IdentityOpUpdateRole, IdentityOpDeleteRole, IdentityOpGrantRole, IdentityOpRevokeRole,
		IdentityOpCreateAPIKey, IdentityOpListAPIKeys, IdentityOpRotateAPIKey, IdentityOpRevokeAPIKey, IdentityOpListUserAPIKeys, IdentityOpRevokeUserAPIKey,
		IdentityOpGetOAuthRequest, IdentityOpApproveOAuthRequest, IdentityOpDenyOAuthRequest, IdentityOpListOAuthGrants,
		IdentityOpRevokeOAuthGrant, IdentityOpListUserOAuthGrants, IdentityOpRevokeUserOAuthGrant,
		IdentityOpListRoleProposals, IdentityOpApproveRoleProposal, IdentityOpDenyRoleProposal,
	}
	if len(identityOperationErrors) != len(ops) {
		t.Errorf("the table has %d operations, want %d", len(identityOperationErrors), len(ops))
	}
	for _, op := range ops {
		errs := IdentityOperationErrors(op)
		if len(errs) == 0 {
			t.Errorf("%s has no error responses", op)
		}
		if !sort.SliceIsSorted(errs, func(i, j int) bool { return errs[i].Status < errs[j].Status }) {
			t.Errorf("%s's errors are not in status order: %+v", op, errs)
		}
		for _, e := range errs {
			if e.Code == "" || e.Meaning == "" || e.Status < 400 {
				t.Errorf("%s: %+v", op, e)
			}
		}
	}
	errs := IdentityOperationErrors(IdentityOpLogin)
	errs[0].Code = "changed"
	if IdentityOperationErrors(IdentityOpLogin)[0].Code != IdentityCodeInvalidCredentials {
		t.Error("a caller's copy changed the table")
	}
	// A pending user's login has a code of its own (D81).
	if login := IdentityOperationErrors(IdentityOpLogin); login[len(login)-1].Code != IdentityCodePendingApproval {
		t.Errorf("login's last error = %+v, want pending_approval", login[len(login)-1])
	}
	// An operation of a caller's own account refuses an API key (D114).
	for _, op := range []string{
		IdentityOpLogout, IdentityOpChangePassword, IdentityOpListSessions, IdentityOpRevokeSession, IdentityOpCreateAPIKey, IdentityOpListAPIKeys, IdentityOpRotateAPIKey, IdentityOpRevokeAPIKey,
		// And the consent and connected-app routes an API key or an OAuth
		// token (#695).
		IdentityOpGetOAuthRequest, IdentityOpApproveOAuthRequest, IdentityOpDenyOAuthRequest, IdentityOpListOAuthGrants, IdentityOpRevokeOAuthGrant,
	} {
		if !hasStatus(IdentityOperationErrors(op), 403) {
			t.Errorf("%s has no 403 for a caller an API key authenticated", op)
		}
	}
	if IdentityOperationErrors("greet") != nil {
		t.Error("an operation of the project has the user model's errors")
	}
}

func hasStatus(errs []IdentityRouteError, status int) bool {
	for _, e := range errs {
		if e.Status == status {
			return true
		}
	}
	return false
}
