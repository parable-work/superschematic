package identity

import (
	ir "github.com/parable-work/superschematic/ir"
)

// The route expansion fills an API's @userSessions and @userAdministration
// sets with the user model's operations and adds the types they take and
// return (D50), as Expand adds a DB schema's tables. ir/identity_routes.go
// names every operation, route, rule and type. Each added operation, type,
// field and enum carries ir.OriginIdentity, so the schema writer writes the
// decorators instead, and each operation carries FieldDef.IdentityOperation,
// so the servers route it to their identity runtime.

// RouteTypes are the types and the enum the route expansion can add, in
// the order it adds them. An API with a route set reserves every name. The
// types of a set with apiKeys (ir.IdentityAPIKeyTypes, D114) and those of
// one with oauth (ir.IdentityOAuthTypes, #695) are reserved only in an API
// one of whose sets has it.
var RouteTypes = []string{
	ir.IdentitySessionTransportEnum,
	ir.IdentityLoginInputType,
	ir.IdentityRegisterInputType,
	ir.IdentityLoginResultType,
	ir.IdentityRegisterResultType,
	ir.IdentitySessionUserType,
	ir.IdentityRoleRefType,
	ir.IdentityCurrentUserType,
	ir.IdentityCapabilitiesType,
	ir.IdentityChangePasswordInputType,
	ir.IdentitySessionType,
	ir.IdentityCreateUserInputType,
	ir.IdentitySetPasswordInputType,
	ir.IdentityUserType,
	ir.IdentityRoleInputType,
	ir.IdentityRoleType,
}

// Scalars the added types use beside the User and UserRole tables' own.
const passwordScalar = "Auth.Password"

// ExpandRoutes fills each route set of api with its operations and adds the
// types they use, reading the users' and roles' shapes from authDB, the
// schema api's authDb names. permissionPrefix is the naming key
// identity_permission_prefix. It assumes the sets and authDB passed
// verification, and does nothing for an API without a route set. It returns
// the scalar names the added types use, so the caller can hydrate any api
// did not already hold; one only authDB declared is copied from it.
func ExpandRoutes(api, authDB *ir.Schema, permissionPrefix string) []string {
	var sets []*ir.OperationSet
	for _, set := range api.OperationSets {
		if set.IsIdentityRoutes() {
			sets = append(sets, set)
		}
	}
	if len(sets) == 0 || authDB == nil || authDB.UserTable() == nil {
		return nil
	}
	e := newRouteExpansion(api, authDB, permissionPrefix)
	e.noPasswords = api.NoPasswords()
	for _, set := range sets {
		switch {
		case set.UserSessions != nil:
			set.Operations = e.sessionOperations(set.UserSessions)
		case set.UserAdministration != nil:
			set.Operations = e.administrationOperations(set.UserAdministration)
		}
	}
	return e.finish()
}

// routeExpansion holds what the expansion reads from the authDb and what
// it has added.
type routeExpansion struct {
	api, db *ir.Schema
	prefix  string

	// The User table's key, login and name types, and whether its name is
	// a field of its own and required.
	userKey, login, name  string
	ownName, nameRequired bool

	// The UserRole table's key and name types: string without one.
	roleKey, roleName string

	// noPasswords is @userSessions({ passwords: false }), which holds for
	// the API's @userAdministration set too.
	noPasswords bool

	added   map[string]bool
	scalars []string
}

func newRouteExpansion(api, db *ir.Schema, prefix string) *routeExpansion {
	user := db.UserTable()
	e := &routeExpansion{api: api, db: db, prefix: prefix, roleKey: "string", roleName: "string", added: map[string]bool{}}
	e.userKey = keyOf(user)
	loginField := fieldOf(user, user.User.Login)
	e.login = loginField.TypeRef.Name
	e.name, e.nameRequired = e.login, true
	if user.User.Name != "" && user.User.Name != user.User.Login {
		nameField := fieldOf(user, user.User.Name)
		e.name, e.nameRequired, e.ownName = nameField.TypeRef.Name, nameField.Required, true
	}
	if role := db.UserRoleTable(); role != nil {
		e.roleKey = keyOf(role)
		e.roleName = fieldOf(role, ir.IdentityRoleNameField).TypeRef.Name
	}
	return e
}

// sessionOperations returns the operations of @userSessions under its
// path: login, logout, me, capabilities, changePassword, listSessions and
// revokeSession, me and capabilities alone without the login, register with
// Register, createApiKey, listApiKeys and revokeApiKey with APIKeys (D114),
// and sendEmailConfirmation and confirmEmail with EmailConfirmation (#815).
// With NoPasswords it has no login, register or changePassword.
func (e *routeExpansion) sessionOperations(cfg *ir.UserSessionsConfig) []*ir.FieldDef {
	path := cfg.UserSessionsPath()
	var ops []*ir.FieldDef
	if !cfg.NoLogin && !cfg.NoPasswords {
		login := e.operation(ir.IdentityOpLogin, "POST", path+"/login", ir.IdentityLoginResultType,
			"Signs a user in with their login and password and starts a session. A bearer session answers its token; a cookie session sets the session cookie and answers none.")
		e.input(login, ir.IdentityLoginInputType)
		public(login)
		rateLimited(login, ir.IdentityLoginRateLimit)
		hiddenTool(login)
		ops = append(ops, login)
	}
	if !cfg.NoLogin {
		logout := e.operation(ir.IdentityOpLogout, "POST", path+"/logout", "boolean",
			"Ends the caller's session and clears the session cookie. It answers true.")
		logout.Auth = true
		ops = append(ops, logout)
	}
	me := e.operation(ir.IdentityOpMe, "GET", path+"/me", ir.IdentityCurrentUserType,
		"The caller's user, the roles they hold and the permissions those roles grant.")
	me.Auth = true
	capabilities := e.operation(ir.IdentityOpCapabilities, "GET", path+"/capabilities", ir.IdentityCapabilitiesType,
		"For each operation of the API an end user may call, keyed by its OpenAPI operation id, whether its route admits the caller.")
	capabilities.Auth = true
	ops = append(ops, me, capabilities)
	if !cfg.NoLogin && !cfg.NoPasswords {
		change := e.operation(ir.IdentityOpChangePassword, "POST", path+"/password", "boolean",
			"Changes the caller's password, given their current one, and ends their other sessions. It answers true.")
		e.input(change, ir.IdentityChangePasswordInputType)
		change.Auth = true
		rateLimited(change, ir.IdentityChangePasswordRateLimit)
		hiddenTool(change)
		ops = append(ops, change)
	}
	if !cfg.NoLogin {
		sessions := path + "/sessions"
		listSessions := e.operation(ir.IdentityOpListSessions, "GET", sessions, ir.IdentitySessionType,
			"Lists the caller's active sessions, newest first, never a token or hash.")
		listSessions.TypeRef.IsArray = true
		listSessions.Auth = true
		revokeSession := e.operation(ir.IdentityOpRevokeSession, "DELETE", sessions+"/{id}", "boolean",
			"Revokes a session of the caller's, which authenticates no request after. It answers true.")
		e.pathArgument(revokeSession, ir.IdentityIDArgument, ir.IdentityAPIKeyKeyScalar)
		revokeSession.Auth = true
		ops = append(ops, listSessions, revokeSession)
	}
	if cfg.Register && !cfg.NoLogin && !cfg.NoPasswords {
		result, comment := ir.IdentityLoginResultType, "Creates a user with the login, name and password given and signs them in, as login does."
		if cfg.Approval() {
			// Under approval the user waits for an administrator, with no
			// session, unless they are the first administrator (D81).
			result, comment = ir.IdentityRegisterResultType, "Creates a user with the login, name and password given, who waits for an administrator's approval: it answers 202 with pending true and starts no session. The first administrator, when the set names one, is signed in as login does."
		}
		register := e.operation(ir.IdentityOpRegister, "POST", path+"/register", result, comment)
		e.input(register, ir.IdentityRegisterInputType)
		public(register)
		rateLimited(register, ir.IdentityRegisterRateLimit)
		hiddenTool(register)
		ops = append(ops, register)
	}
	if cfg.APIKeys && !cfg.NoLogin {
		keys := path + "/keys"
		create := e.operation(ir.IdentityOpCreateAPIKey, "POST", keys, ir.IdentityCreatedAPIKeyType,
			"Makes an API key of the caller's: a named token a program calls as them with, sent as Authorization: Bearer. It answers the key and its token, this once. The caller is signed in with a session; a key makes no key.")
		e.input(create, ir.IdentityCreateAPIKeyInputType)
		create.Auth = true
		rateLimited(create, ir.IdentityCreateAPIKeyRateLimit)
		create.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: ir.IdentityAPIKeyToolReason}
		list := e.operation(ir.IdentityOpListAPIKeys, "GET", keys, ir.IdentityAPIKeyType,
			"Lists the caller's API keys that are not revoked, newest first, each without its token.")
		list.TypeRef.IsArray = true
		list.Auth = true
		rotate := e.operation(ir.IdentityOpRotateAPIKey, "POST", keys+"/{id}/rotate", ir.IdentityCreatedAPIKeyType,
			"Replaces a live API key's token in place and answers the new token, this once. The caller is signed in with a session; a key rotates no key.")
		e.pathArgument(rotate, ir.IdentityIDArgument, ir.IdentityAPIKeyKeyScalar)
		rotate.Auth = true
		rateLimited(rotate, ir.IdentityRotateAPIKeyRateLimit)
		rotate.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: ir.IdentityAPIKeyToolReason}
		revoke := e.operation(ir.IdentityOpRevokeAPIKey, "DELETE", keys+"/{id}", "boolean",
			"Revokes an API key of the caller's, which authenticates no request after. It answers true.")
		e.pathArgument(revoke, ir.IdentityIDArgument, ir.IdentityAPIKeyKeyScalar)
		revoke.Auth = true
		ops = append(ops, create, list, rotate, revoke)
	}
	if cfg.OAuth != nil && !cfg.NoLogin {
		ops = append(ops, e.oauthOperations(path)...)
	}
	if cfg.EmailConfirmation != "" && !cfg.NoLogin {
		ops = append(ops, e.emailConfirmationOperations(path)...)
	}
	return ops
}

// emailConfirmationOperations returns the routes of @userSessions({
// emailConfirmation }) (#815): one sends a code to the caller's login
// address through the email channel, one confirms it. Both are the
// caller's own, rate limited as login is, and hidden from the tools.
func (e *routeExpansion) emailConfirmationOperations(path string) []*ir.FieldDef {
	send := e.operation(ir.IdentityOpSendEmailConfirmation, "POST", path+"/email/code", "boolean",
		"Sends a six-digit code to the email address that is the caller's login, through the email channel, unless the address is confirmed already. It answers true.")
	confirm := e.operation(ir.IdentityOpConfirmEmail, "POST", path+"/email/confirm", "boolean",
		"Confirms the email address that is the caller's login with the code sendEmailConfirmation sent, so the notifier may mail it. It answers true; a code that does not verify is 400.")
	e.input(confirm, ir.IdentityConfirmEmailInputType)
	ops := []*ir.FieldDef{send, confirm}
	for _, op := range ops {
		op.Auth = true
		rateLimited(op, ir.IdentityEmailConfirmationRateLimit)
		op.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: ir.IdentityEmailConfirmationToolReason}
	}
	return ops
}

// oauthOperations returns the consent and connected-app routes of
// @userSessions({ oauth }) (#695), each hidden from the tools: the consent
// page drives the first three, and a person sees and revokes their grants
// with the last two. The protocol endpoints (ir.IdentityOAuthTokenPath and
// the rest) are the runtime's and no operation.
func (e *routeExpansion) oauthOperations(path string) []*ir.FieldDef {
	requests, grants := path+"/oauth/requests/{id}", path+"/oauth/grants"
	get := e.operation(ir.IdentityOpGetOAuthRequest, "GET", requests, ir.IdentityOAuthRequestType,
		"What a pending OAuth authorization request asks for: the client, its redirect's host, the permissions it asks for and those of them the caller holds. The consent page reads it.")
	approve := e.operation(ir.IdentityOpApproveOAuthRequest, "POST", requests+"/approve", ir.IdentityOAuthDecisionType,
		"Approves a pending OAuth authorization request with the permissions given, or every one it asks for that the caller holds: it makes the grant and the code, and answers the client's redirect with them. The caller is signed in with a session.")
	e.input(approve, ir.IdentityApproveOAuthRequestInputType)
	deny := e.operation(ir.IdentityOpDenyOAuthRequest, "POST", requests+"/deny", ir.IdentityOAuthDecisionType,
		"Denies a pending OAuth authorization request, and answers the client's redirect with access_denied.")
	e.input(deny, ir.IdentityDenyOAuthRequestInputType)
	for _, op := range []*ir.FieldDef{get, approve, deny} {
		e.pathArgument(op, ir.IdentityIDArgument, ir.IdentityAPIKeyKeyScalar)
	}
	list := e.operation(ir.IdentityOpListOAuthGrants, "GET", grants, ir.IdentityConnectedAppType,
		"Lists the OAuth grants the caller gave that are neither revoked nor ended, newest first.")
	list.TypeRef.IsArray = true
	revoke := e.operation(ir.IdentityOpRevokeOAuthGrant, "DELETE", grants+"/{id}", "boolean",
		"Revokes an OAuth grant of the caller's and every token it issued. It answers true.")
	e.pathArgument(revoke, ir.IdentityIDArgument, ir.IdentityAPIKeyKeyScalar)
	ops := []*ir.FieldDef{get, approve, deny, list, revoke}
	for _, op := range ops {
		op.Auth = true
		op.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: ir.IdentityOAuthToolReason}
	}
	return ops
}

// effectiveRoleReview returns the active role-review config for a
// @userAdministration set: cfg.Review when explicitly set, else the authDb's
// UserRole table's Review config (#625).
func effectiveRoleReview(cfg *ir.UserAdministrationConfig, db *ir.Schema) *ir.RoleReviewConfig {
	if cfg != nil && cfg.Review != nil {
		return cfg.Review
	}
	if db != nil {
		if role := db.UserRoleTable(); role != nil && role.UserRole != nil && role.UserRole.Review != nil {
			return role.UserRole.Review
		}
	}
	return nil
}

// administrationOperations returns the operations of @userAdministration
// under its path, each needing one of the four permissions, with
// listUserApiKeys and revokeUserApiKey when the set has APIKeys (D114),
// listUserOAuthGrants and revokeUserOAuthGrant when it has OAuth (#695),
// and reviewed role-proposal routes when review is enabled (#625). In an
// API with passwords: false createUser takes no password, and there is no
// setUserPassword.
func (e *routeExpansion) administrationOperations(cfg *ir.UserAdministrationConfig) []*ir.FieldDef {
	path := cfg.UserAdministrationPath()
	users, user, roles, role := path+"/users", path+"/users/{id}", path+"/roles", path+"/roles/{id}"
	grant := user + "/roles/{roleId}"
	review := effectiveRoleReview(cfg, e.db)

	createComment := "Creates a user with the login, name and password given."
	if e.noPasswords {
		createComment = "Creates a user with the login and name given, who has no password."
	}
	createUser := e.operation(ir.IdentityOpCreateUser, "POST", users, ir.IdentityUserType, createComment)
	e.input(createUser, ir.IdentityCreateUserInputType)
	if !e.noPasswords {
		hiddenTool(createUser)
	}
	listUsers := e.operation(ir.IdentityOpListUsers, "GET", users, ir.IdentityUserType,
		"Lists the users and the roles each holds.")
	listUsers.TypeRef.IsArray = true
	listUsers.Arguments = append(listUsers.Arguments, &ir.ArgumentDef{
		Name:    ir.IdentityPendingArgument,
		Comment: "true lists the users waiting for approval alone, false the others; every user when absent.",
		TypeRef: ir.TypeRef{Name: "boolean"},
	})
	getUser := e.operation(ir.IdentityOpGetUser, "GET", user, ir.IdentityUserType,
		"One user and the roles they hold.")
	disableUser := e.operation(ir.IdentityOpDisableUser, "POST", user+"/disable", ir.IdentityUserType,
		"Disables a user, who can no longer sign in, and ends their sessions.")
	enableUser := e.operation(ir.IdentityOpEnableUser, "POST", user+"/enable", ir.IdentityUserType,
		"Enables a disabled user.")
	approveUser := e.operation(ir.IdentityOpApproveUser, "POST", user+"/approve", ir.IdentityUserType,
		"Approves a user who registered to wait for approval, who can then sign in with the roles register granted them. The caller's own permissions must cover those roles'.")
	userOps := []*ir.FieldDef{getUser, disableUser, enableUser, approveUser}
	for _, op := range userOps {
		e.pathArgument(op, ir.IdentityIDArgument, e.userKey)
	}
	if !e.noPasswords {
		setPassword := e.operation(ir.IdentityOpSetUserPassword, "PUT", user+"/password", "boolean",
			"Sets a user's password and ends their sessions. It answers true.")
		hiddenTool(setPassword)
		e.pathArgument(setPassword, ir.IdentityIDArgument, e.userKey)
		e.input(setPassword, ir.IdentitySetPasswordInputType)
		userOps = append(userOps, setPassword)
	}

	listRoles := e.operation(ir.IdentityOpListRoles, "GET", roles, ir.IdentityRoleType,
		"Lists the roles and the permissions each grants.")
	listRoles.TypeRef.IsArray = true
	createRole := e.operation(ir.IdentityOpCreateRole, "POST", roles, ir.IdentityRoleType,
		"Creates a role. The caller's own permissions must cover each permission it grants.")
	e.input(createRole, ir.IdentityRoleInputType)
	updateResult, updateComment := ir.IdentityRoleType, "Renames a role or replaces its permissions. The caller's own permissions must cover each permission given."
	grantResult, grantComment := ir.IdentityUserType, "Grants a user a role. The caller's own permissions must cover the role's."
	if review != nil {
		updateResult = ir.IdentityRoleProposalType
		updateComment = "Proposes renaming a role or replacing its permissions; a reviewer holding the configured review permission approves or denies the proposal. The caller's own permissions must cover each permission given."
		grantResult = ir.IdentityRoleProposalType
		grantComment = "Proposes granting a user a role; a reviewer holding the configured review permission approves or denies the proposal. The caller's own permissions must cover the role's."
	}
	updateRole := e.operation(ir.IdentityOpUpdateRole, "PUT", role, updateResult, updateComment)
	e.pathArgument(updateRole, ir.IdentityIDArgument, e.roleKey)
	e.input(updateRole, ir.IdentityRoleInputType)
	deleteRole := e.operation(ir.IdentityOpDeleteRole, "DELETE", role, "boolean",
		"Deletes a role and every grant of it. It answers true.")
	e.pathArgument(deleteRole, ir.IdentityIDArgument, e.roleKey)
	grantRole := e.operation(ir.IdentityOpGrantRole, "PUT", grant, grantResult, grantComment)
	revokeRole := e.operation(ir.IdentityOpRevokeRole, "DELETE", grant, ir.IdentityUserType,
		"Revokes a role from a user.")
	for _, op := range []*ir.FieldDef{grantRole, revokeRole} {
		e.pathArgument(op, ir.IdentityIDArgument, e.userKey)
		e.pathArgument(op, ir.IdentityRoleIDArgument, e.roleKey)
	}

	e.permission(ir.IdentityPermissionUsersRead, listUsers, getUser)
	e.permission(ir.IdentityPermissionUsersWrite, createUser)
	e.permission(ir.IdentityPermissionUsersWrite, userOps[1:]...)
	e.permission(ir.IdentityPermissionRolesRead, listRoles)
	e.permission(ir.IdentityPermissionRolesWrite, createRole, updateRole, deleteRole, grantRole, revokeRole)
	ops := append([]*ir.FieldDef{createUser, listUsers}, userOps...)
	ops = append(ops, listRoles, createRole, updateRole, deleteRole, grantRole, revokeRole)
	if cfg.APIKeys {
		keys := user + "/keys"
		listKeys := e.operation(ir.IdentityOpListUserAPIKeys, "GET", keys, ir.IdentityAPIKeyType,
			"Lists a user's API keys that are not revoked, newest first, each without its token.")
		listKeys.TypeRef.IsArray = true
		e.pathArgument(listKeys, ir.IdentityIDArgument, e.userKey)
		revokeKey := e.operation(ir.IdentityOpRevokeUserAPIKey, "DELETE", keys+"/{keyId}", "boolean",
			"Revokes an API key of a user's, which authenticates no request after. It answers true.")
		e.pathArgument(revokeKey, ir.IdentityIDArgument, e.userKey)
		e.pathArgument(revokeKey, ir.IdentityKeyIDArgument, ir.IdentityAPIKeyKeyScalar)
		e.permission(ir.IdentityPermissionUsersRead, listKeys)
		e.permission(ir.IdentityPermissionUsersWrite, revokeKey)
		ops = append(ops, listKeys, revokeKey)
	}
	if cfg.OAuth {
		grants := user + "/oauth/grants"
		listGrants := e.operation(ir.IdentityOpListUserOAuthGrants, "GET", grants, ir.IdentityConnectedAppType,
			"Lists the OAuth grants a user gave that are neither revoked nor ended, newest first.")
		listGrants.TypeRef.IsArray = true
		e.pathArgument(listGrants, ir.IdentityIDArgument, e.userKey)
		revokeGrant := e.operation(ir.IdentityOpRevokeUserOAuthGrant, "DELETE", grants+"/{grantId}", "boolean",
			"Revokes an OAuth grant of a user's and every token it issued. It answers true.")
		e.pathArgument(revokeGrant, ir.IdentityIDArgument, e.userKey)
		e.pathArgument(revokeGrant, ir.IdentityGrantIDArgument, ir.IdentityAPIKeyKeyScalar)
		e.permission(ir.IdentityPermissionUsersRead, listGrants)
		e.permission(ir.IdentityPermissionUsersWrite, revokeGrant)
		for _, op := range []*ir.FieldDef{listGrants, revokeGrant} {
			op.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: ir.IdentityOAuthToolReason}
		}
		ops = append(ops, listGrants, revokeGrant)
	}
	if review != nil {
		proposals := path + "/role-proposals"
		listProposals := e.operation(ir.IdentityOpListRoleProposals, "GET", proposals, ir.IdentityRoleProposalType,
			"Lists role edit and grant proposals, newest first; status filters to pending, approved or denied.")
		listProposals.TypeRef.IsArray = true
		listProposals.Arguments = append(listProposals.Arguments, &ir.ArgumentDef{
			Name:    ir.IdentityStatusArgument,
			Comment: "pending, approved or denied; every proposal when absent.",
			TypeRef: ir.TypeRef{Name: "string"},
		})
		approveProposal := e.operation(ir.IdentityOpApproveRoleProposal, "POST", proposals+"/{id}/approve", ir.IdentityRoleProposalType,
			"Approves a pending role edit or grant proposal and applies it atomically. The proposer may not approve their own proposal.")
		e.pathArgument(approveProposal, ir.IdentityIDArgument, ir.IdentityAPIKeyKeyScalar)
		denyProposal := e.operation(ir.IdentityOpDenyRoleProposal, "POST", proposals+"/{id}/deny", ir.IdentityRoleProposalType,
			"Denies a pending role edit or grant proposal.")
		e.pathArgument(denyProposal, ir.IdentityIDArgument, ir.IdentityAPIKeyKeyScalar)
		for _, op := range []*ir.FieldDef{listProposals, approveProposal, denyProposal} {
			op.Permissions = []string{review.Permission}
		}
		ops = append(ops, listProposals, approveProposal, denyProposal)
	}
	return ops
}

// operation returns the operation named name, at method and route, with
// result, and adds the result's type.
func (e *routeExpansion) operation(name, method, route, result, comment string) *ir.FieldDef {
	e.use(result)
	return &ir.FieldDef{
		Name:              name,
		Comment:           comment,
		TypeRef:           ir.TypeRef{Name: result},
		Required:          true,
		HTTPMethod:        method,
		RestPath:          route,
		IdentityOperation: name,
		Origin:            ir.OriginIdentity,
	}
}

// input gives op its request body, the input type named typeName.
func (e *routeExpansion) input(op *ir.FieldDef, typeName string) {
	e.use(typeName)
	op.Arguments = append(op.Arguments, &ir.ArgumentDef{Name: ir.IdentityInputArgument, TypeRef: ir.TypeRef{Name: typeName}, Required: true})
}

// pathArgument gives op the {name} of its route, of the type typeName.
func (e *routeExpansion) pathArgument(op *ir.FieldDef, name, typeName string) {
	e.useScalar(typeName)
	op.Arguments = append(op.Arguments, &ir.ArgumentDef{Name: name, TypeRef: ir.TypeRef{Name: typeName}, Required: true})
}

// permission makes each op need the prefixed permission.
func (e *routeExpansion) permission(permission string, ops ...*ir.FieldDef) {
	for _, op := range ops {
		op.Permissions = []string{ir.IdentityPermission(e.prefix, permission)}
	}
}

func public(op *ir.FieldDef) { op.Public = true }

func rateLimited(op *ir.FieldDef, perMinute int) {
	op.Middleware = &ir.MiddlewareConfig{RateLimit: &perMinute}
}

// hiddenTool keeps an operation that carries a password out of the
// published tools.
func hiddenTool(op *ir.FieldDef) {
	op.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: ir.IdentityPasswordToolReason}
}

// use adds the type or enum named name, and every one its fields use, once.
// A primitive or a scalar is recorded as a scalar the types use.
func (e *routeExpansion) use(name string) {
	if e.added[name] {
		return
	}
	if name == ir.IdentitySessionTransportEnum {
		e.added[name] = true
		e.api.Enums[name] = &ir.EnumDef{
			Name:    name,
			Owner:   e.api.Name,
			Comment: "How a session travels: bearer answers its token for the Authorization header; cookie sets the session cookie and answers no token.",
			Values: []ir.EnumValueDef{
				{Name: "Bearer", SerializedAs: ir.IdentitySessionBearer},
				{Name: "Cookie", SerializedAs: ir.IdentitySessionCookie},
			},
			Origin: ir.OriginIdentity,
		}
		return
	}
	td := e.typeDef(name)
	if td == nil {
		e.useScalar(name)
		return
	}
	e.added[name] = true
	td.Owner = e.api.Name
	td.Origin = ir.OriginIdentity
	for _, fd := range td.Fields {
		fd.Origin = ir.OriginIdentity
		e.use(fd.TypeRef.Name)
	}
	e.api.Types[name] = td
}

// useScalar records a scalar the added types use; a primitive is none.
func (e *routeExpansion) useScalar(name string) {
	switch name {
	case "string", "number", "boolean":
		return
	}
	for _, seen := range e.scalars {
		if seen == name {
			return
		}
	}
	e.scalars = append(e.scalars, name)
}

// finish adds each scalar the types use that api does not hold, copied
// from the authDb when it declares it, and returns their names.
func (e *routeExpansion) finish() []string {
	for _, name := range e.scalars {
		if e.api.Scalars[name] != nil {
			continue
		}
		def := &ir.ScalarDef{Name: name}
		if declared := e.db.Scalars[name]; declared != nil {
			def = cloneScalar(declared)
		}
		e.api.Scalars[name] = def
	}
	return e.scalars
}

// typeDef returns the definition of the type named name, or nil when it
// names none of the expansion's.
func (e *routeExpansion) typeDef(name string) *ir.TypeDef {
	login := func() *ir.FieldDef {
		return field("login", e.login, true, "The user's login, as their User row holds it.")
	}
	password := func(name, comment string) *ir.FieldDef {
		fd := field(name, passwordScalar, true, comment)
		fd.Secret = true
		return fd
	}
	session := func() *ir.FieldDef {
		return field("session", ir.IdentitySessionTransportEnum, false, "How the session travels; bearer when absent.")
	}
	inputName := func() []*ir.FieldDef {
		if !e.ownName {
			return nil
		}
		return []*ir.FieldDef{field("name", e.name, false, "The user's display name; the login when absent.")}
	}
	roleRefs := func(comment string) *ir.FieldDef {
		fd := field("roles", ir.IdentityRoleRefType, true, comment)
		fd.TypeRef.IsArray = true
		return fd
	}
	permissions := func(comment string) *ir.FieldDef {
		fd := field("permissions", "string", true, comment)
		fd.TypeRef.IsArray = true
		return fd
	}
	id := func(typeName string) *ir.FieldDef {
		return field("id", typeName, true, "")
	}

	var td *ir.TypeDef
	switch name {
	case ir.IdentityLoginInputType:
		td = input(name, "What login takes: the user's login and password, and how the session travels.",
			login(), password("password", "The user's password."), session())
	case ir.IdentityRegisterInputType:
		fields := append([]*ir.FieldDef{login()}, inputName()...)
		fields = append(fields, password("password", "The new user's password."), session())
		td = input(name, "What register takes: the new user's login, name and password, and how the session travels.", fields...)
	case ir.IdentityLoginResultType:
		token := field("token", "string", false, "The session's bearer token; absent for a cookie session.")
		token.Secret = true
		td = output(name, "A session login or register started.",
			field("user", ir.IdentitySessionUserType, true, "The signed-in user."),
			field("expiresAt", "Temporal.DateTime", true, "When the session ends."),
			token)
	case ir.IdentityRegisterResultType:
		expires := field("expiresAt", "Temporal.DateTime", false, "When the session ends; absent while the user waits for approval.")
		token := field("token", "string", false, "The session's bearer token; absent for a cookie session and while the user waits for approval.")
		token.Secret = true
		td = output(name, "What register answers under registration approval: whether the user waits for an administrator's approval, and the session of one who does not.",
			field("pending", "boolean", true, "Whether the user waits for an administrator's approval, with no session."),
			field("user", ir.IdentitySessionUserType, true, "The registered user."),
			expires, token)
	case ir.IdentitySessionUserType:
		td = output(name, "A signed-in user: their key, login and display name.",
			id(e.userKey), login(), field("name", e.name, e.nameRequired, "The user's display name."))
	case ir.IdentityRoleRefType:
		td = output(name, "A role a user holds.",
			id(e.roleKey), field("name", e.roleName, true, ""))
	case ir.IdentityCurrentUserType:
		td = output(name, "The caller: their user, the roles they hold and the permissions those roles grant.",
			field("user", ir.IdentitySessionUserType, true, ""),
			roleRefs("The roles the user holds."),
			permissions("The permissions the roles grant, each once."))
	case ir.IdentityCapabilitiesType:
		operations := field("operations", "boolean", true, "Whether each operation's route admits the caller, keyed by its OpenAPI operation id.")
		operations.TypeRef.IsMap = true
		td = output(name, "What the caller may call.", operations)
	case ir.IdentityChangePasswordInputType:
		td = input(name, "What changePassword takes: the caller's current password and the new one.",
			password("current", "The caller's current password."), password("password", "The new password."))
	case ir.IdentitySessionType:
		td = output(name, "An active session of the caller's as listSessions shows it: never its token or its hash.",
			id(ir.IdentityAPIKeyKeyScalar),
			field("createdAt", "Temporal.DateTime", true, "When the session started."),
			field("expiresAt", "Temporal.DateTime", true, "When the session ends."),
			field("lastSeenAt", "Temporal.DateTime", false, "When the session last authenticated a request; absent until it has."),
			field("current", "boolean", true, "Whether this session authenticated the request."))
	case ir.IdentityCreateUserInputType:
		fields := append([]*ir.FieldDef{login()}, inputName()...)
		takes := "What createUser takes: the new user's login and name."
		if !e.noPasswords {
			fields = append(fields, password("password", "The new user's password."))
			takes = "What createUser takes: the new user's login, name and password."
		}
		td = input(name, takes, fields...)
	case ir.IdentitySetPasswordInputType:
		td = input(name, "What setUserPassword takes: the user's new password.", password("password", "The new password."))
	case ir.IdentityUserType:
		td = output(name, "A user as the administration routes show it.",
			id(e.userKey), login(), field("name", e.name, e.nameRequired, "The user's display name."),
			field("disabled", "boolean", true, "Whether the user is disabled, and so cannot sign in."),
			field("pending", "boolean", true, "Whether the user waits for an administrator's approval, and so cannot sign in."),
			roleRefs("The roles the user holds."))
	case ir.IdentityRoleInputType:
		td = input(name, "What createRole and updateRole take: the role's name and the permissions it grants.",
			field("name", e.roleName, true, ""), permissions("The permissions the role grants."))
	case ir.IdentityRoleType:
		td = output(name, "A role and the permissions it grants.",
			id(e.roleKey), field("name", e.roleName, true, ""), permissions("The permissions the role grants."))
	case ir.IdentityCreateAPIKeyInputType:
		keyName := field("name", "string", true, "What the caller calls the key, 1 to 100 characters.")
		minLength, maxLength := 1, ir.IdentityAPIKeyNameMaxLength
		keyName.ValidateMinLength, keyName.ValidateMaxLength = &minLength, &maxLength
		expires := field("expiresInSeconds", "Generic.Int64", false, "How long the key lives, in seconds, from 1 to the longest the API's identity config allows; that longest when absent.")
		subset := field("permissions", "string", false, "The permissions the key holds, each of which the caller holds; every permission the caller holds, as their roles change, when absent.")
		subset.TypeRef.IsArray = true
		origins := field("allowedOrigins", "string", false, "HTTP origins (scheme://host[:port]) allowed to use the key; any origin when absent.")
		origins.TypeRef.IsArray = true
		addresses := field("allowedAddresses", "string", false, "Client IP addresses or CIDRs allowed to use the key; any address when absent.")
		addresses.TypeRef.IsArray = true
		td = input(name, "What createApiKey takes: the key's name, how long it lives, the subset of the caller's permissions it holds, and optional origin and address bindings.",
			keyName, expires, subset, origins, addresses)
	case ir.IdentityAPIKeyType:
		td = output(name, "An API key as its user and an administrator see it: never its token.",
			apiKeyFields()...)
	case ir.IdentityCreatedAPIKeyType:
		token := field("token", "string", true, "The key's token, sent as Authorization: Bearer. It is answered this once; the database keeps its hash.")
		token.Secret = true
		fields := apiKeyFields()
		// A key just made has authenticated nothing: no lastUsedAt.
		fields = append(fields[:len(fields)-1], token)
		td = output(name, "An API key just made, with its token, which is answered once.", fields...)
	case ir.IdentityConfirmEmailInputType:
		td = input(name, "What confirmEmail takes: the code sendEmailConfirmation sent to the caller's login address.",
			field("code", "string", true, "The code, as the message gave it."))
	case ir.IdentityOAuthClientInfoType:
		td = output(name, "An OAuth client as the consent page and the connected apps show it.",
			field("id", "string", true, "The client_id: its metadata document's URL, or the id registration made."),
			field("name", "string", true, "What the client calls itself."),
			field("uri", "string", false, "The client's home page."),
			field("redirectHost", "string", true, "The host of the redirect the browser goes back to: the request's on the consent page, the client's first among connected apps."),
			field("loopbackOnly", "boolean", true, "Whether that redirect, or among connected apps every redirect of the client's, is to the person's own machine, as a command-line client's is."),
			field("kind", "string", true, "metadataDocument, whose id's host vouches for the client, or registered."))
	case ir.IdentityOAuthRequestType:
		asked := permissions("The permissions the client asks for: its scope's permission names, or every one the API names when it named none.")
		held := field("held", "string", true, "The permissions asked for that the caller holds, which consent can give.")
		held.TypeRef.IsArray = true
		td = output(name, "A pending OAuth authorization request, as the consent page shows it.",
			id(ir.IdentityAPIKeyKeyScalar),
			field("client", ir.IdentityOAuthClientInfoType, true, ""),
			asked, held,
			field("offlineAccess", "boolean", true, "Whether the client asks for offline_access, to refresh its tokens while the person is away."),
			field("resource", "string", true, "The URL of the resource the client asks for."),
			field("expiresAt", "Temporal.DateTime", true, "When the request ends unanswered."),
			field("nonce", "string", true, "The value approve and deny send back."))
	case ir.IdentityApproveOAuthRequestInputType:
		subset := field("permissions", "string", false, "The permissions the grant holds, each of which the request asks for and the caller holds; every one of those when absent.")
		subset.TypeRef.IsArray = true
		td = input(name, "What approveOAuthRequest takes: the request's nonce and the permissions the person gives.",
			field("nonce", "string", true, "The request's nonce, as getOAuthRequest answered it."), subset)
	case ir.IdentityDenyOAuthRequestInputType:
		td = input(name, "What denyOAuthRequest takes: the request's nonce.",
			field("nonce", "string", true, "The request's nonce, as getOAuthRequest answered it."))
	case ir.IdentityOAuthDecisionType:
		td = output(name, "Where the browser goes after the person decides.",
			field("redirectTo", "string", true, "The client's redirect, with code, state and iss, or with error."))
	case ir.IdentityConnectedAppType:
		subset := field("permissions", "string", false, "The permissions the grant was given, each held while its user holds it; absent for a grant that holds every permission of its user.")
		subset.TypeRef.IsArray = true
		td = output(name, "An OAuth grant as its user and an administrator see it: the client that holds it and what it may do.",
			id(ir.IdentityAPIKeyKeyScalar),
			field("client", ir.IdentityOAuthClientInfoType, true, ""),
			subset,
			field("createdAt", "Temporal.DateTime", true, "When the grant was given."),
			field("expiresAt", "Temporal.DateTime", true, "When the grant ends."),
			field("lastUsedAt", "Temporal.DateTime", false, "When the grant last authenticated a request; absent until it has."))
	case ir.IdentityRoleProposalType:
		proposedPerms := field("permissions", "string", false, "The proposed permissions, for an updateRole proposal.")
		proposedPerms.TypeRef.IsArray = true
		td = output(name, "A pending or decided proposal for a role edit or role grant.",
			id(ir.IdentityAPIKeyKeyScalar),
			field("kind", "string", true, "updateRole or grantRole."),
			field("status", "string", true, "pending, approved or denied."),
			field("roleId", e.roleKey, true, "The role to edit or grant."),
			field("userId", e.userKey, false, "The user granted the role, for a grantRole proposal."),
			field("name", e.roleName, false, "The proposed role name, for an updateRole proposal."),
			proposedPerms,
			field("proposedBy", e.userKey, true, "The user who proposed the change."),
			field("proposedAt", "Temporal.DateTime", true, "When the change was proposed."),
			field("decidedBy", e.userKey, false, "The reviewer who approved or denied the proposal."),
			field("decidedAt", "Temporal.DateTime", false, "When the proposal was approved or denied."))
	}
	return td
}

// apiKeyFields are an ApiKey's fields (D114): its id, its name, its token
// hint, the permissions and bindings it was made with, and its times,
// lastUsedAt last.
func apiKeyFields() []*ir.FieldDef {
	subset := field("permissions", "string", false, "The permissions the key was made with, each held while its user holds it; absent for a key that holds every permission of its user.")
	subset.TypeRef.IsArray = true
	origins := field("allowedOrigins", "string", false, "HTTP origins allowed to use the key; absent for any origin.")
	origins.TypeRef.IsArray = true
	addresses := field("allowedAddresses", "string", false, "Client IP addresses or CIDRs allowed to use the key; absent for any address.")
	addresses.TypeRef.IsArray = true
	return []*ir.FieldDef{
		field("id", ir.IdentityAPIKeyKeyScalar, true, ""),
		field("name", "string", true, "What its user calls the key."),
		field("tokenHint", "string", false, "The trailing characters of the key's token, for display."),
		subset,
		origins,
		addresses,
		field("createdAt", "Temporal.DateTime", true, "When the key was made."),
		field("expiresAt", "Temporal.DateTime", true, "When the key ends."),
		field("lastUsedAt", "Temporal.DateTime", false, "When the key last authenticated a request; absent until it has."),
	}
}

func input(name, comment string, fields ...*ir.FieldDef) *ir.TypeDef {
	return &ir.TypeDef{Name: name, Comment: comment, Role: ir.RoleAPIInput, Fields: fields}
}

func output(name, comment string, fields ...*ir.FieldDef) *ir.TypeDef {
	return &ir.TypeDef{Name: name, Comment: comment, Role: ir.RoleEmbeddedStruct, Fields: fields}
}

func field(name, typeName string, required bool, comment string) *ir.FieldDef {
	return &ir.FieldDef{Name: name, Comment: comment, TypeRef: ir.TypeRef{Name: typeName}, Required: required}
}

// keyOf returns the type of td's key.
func keyOf(td *ir.TypeDef) string {
	for _, fd := range td.Fields {
		if fd.Key {
			return fd.TypeRef.Name
		}
	}
	return "string"
}

func fieldOf(td *ir.TypeDef, name string) *ir.FieldDef {
	for _, fd := range td.Fields {
		if fd.Name == name {
			return fd
		}
	}
	return &ir.FieldDef{Name: name, TypeRef: ir.TypeRef{Name: "string"}, Required: true}
}

// cloneScalar copies def, whose maps and lists the API's hydration may
// write, so the authDb schema, which a build caches and shares, keeps its
// own.
func cloneScalar(def *ir.ScalarDef) *ir.ScalarDef {
	copied := *def
	if def.TypeMappings != nil {
		copied.TypeMappings = make(map[string]string, len(def.TypeMappings))
		for k, v := range def.TypeMappings {
			copied.TypeMappings[k] = v
		}
	}
	if def.ReservedWords != nil {
		copied.ReservedWords = append([]string(nil), def.ReservedWords...)
	}
	return &copied
}
