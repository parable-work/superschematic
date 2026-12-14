package tsuigen

import (
	ir "github.com/parable-work/superschematic/ir"
)

// IdentityEntry is one operation of the user model (D50) the identity
// pages take: Key is what it does, the user model's name of it (login,
// listUsers), and Operation its operation model.
type IdentityEntry struct {
	Key       string
	Operation string
}

// identityKeys are the user model's operations the identity pages take,
// in the order the identity model lists them: @userSessions' (sign-in,
// sign-out, sign-up, the account page, OAuth's consent page and connected
// apps (#695), the email confirmation page (#815)) and
// @userAdministration's (the users and roles pages, and the role
// proposals a reviewer decides (#625)), as Topcoat's pages take the ones
// it serves (D44, amended). capabilities has no page: a view asks GET
// auth/me for the caller's permissions instead.
var identityKeys = []string{
	ir.IdentityOpLogin,
	ir.IdentityOpLogout,
	ir.IdentityOpMe,
	ir.IdentityOpRegister,
	ir.IdentityOpChangePassword,
	ir.IdentityOpListSessions,
	ir.IdentityOpRevokeSession,
	ir.IdentityOpCreateAPIKey,
	ir.IdentityOpListAPIKeys,
	ir.IdentityOpRotateAPIKey,
	ir.IdentityOpRevokeAPIKey,
	ir.IdentityOpGetOAuthRequest,
	ir.IdentityOpApproveOAuthRequest,
	ir.IdentityOpDenyOAuthRequest,
	ir.IdentityOpListOAuthGrants,
	ir.IdentityOpRevokeOAuthGrant,
	ir.IdentityOpSendEmailConfirmation,
	ir.IdentityOpConfirmEmail,
	ir.IdentityOpListUsers,
	ir.IdentityOpGetUser,
	ir.IdentityOpCreateUser,
	ir.IdentityOpDisableUser,
	ir.IdentityOpEnableUser,
	ir.IdentityOpApproveUser,
	ir.IdentityOpSetUserPassword,
	ir.IdentityOpListUserAPIKeys,
	ir.IdentityOpRevokeUserAPIKey,
	ir.IdentityOpListUserOAuthGrants,
	ir.IdentityOpRevokeUserOAuthGrant,
	ir.IdentityOpListRoles,
	ir.IdentityOpCreateRole,
	ir.IdentityOpUpdateRole,
	ir.IdentityOpDeleteRole,
	ir.IdentityOpGrantRole,
	ir.IdentityOpRevokeRole,
	ir.IdentityOpListRoleProposals,
	ir.IdentityOpApproveRoleProposal,
	ir.IdentityOpDenyRoleProposal,
}

// identity builds the identity model: each operation of the user model
// the API serves and the pages take, by what it does, when it has an
// operation model. An API that serves the operations twice, under two
// sets, gives the pages the first.
func (g *generator) identity() {
	byKey := map[string]string{}
	for _, set := range g.opts.Schema.OperationSets {
		if !set.IsIdentityRoutes() {
			continue
		}
		for _, op := range set.Operations {
			if op == nil || op.IdentityOperation == "" {
				continue
			}
			if m, ok := g.modeled[op]; ok && byKey[op.IdentityOperation] == "" {
				byKey[op.IdentityOperation] = m.op.Const
			}
		}
	}
	for _, key := range identityKeys {
		if c := byKey[key]; c != "" {
			g.pkg.Identity = append(g.pkg.Identity, IdentityEntry{Key: key, Operation: c})
		}
	}
}
