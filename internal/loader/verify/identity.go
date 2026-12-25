package verify

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/identity"
	ir "github.com/parable-work/superschematic/ir"
)

var identitySQLIdent = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// identityNamedTable is a table the user model adds, as an override of its
// names reads it (#661): the fields it may rename, and those of them that
// are to-one relations, whose column is the field's name with _id.
type identityNamedTable struct {
	fields    []string
	relations []string
}

// identityNamedTables are the tables the User and UserRole traits add, by
// name, each with the fields the expansion gives it.
var identityNamedTables = map[string]identityNamedTable{
	ir.IdentitySessionTable: {
		fields: []string{
			"id", ir.IdentitySessionUserField, ir.IdentitySessionTokenHashField,
			ir.IdentitySessionCreatedAtField, ir.IdentitySessionExpiresAtField,
			ir.IdentitySessionLastSeenAtField, ir.IdentitySessionRevokedAtField,
		},
		relations: []string{ir.IdentitySessionUserField},
	},
	ir.IdentityCredentialTable: {
		fields: []string{
			"id", ir.IdentityCredentialUserField, ir.IdentityCredentialPasswordHashField,
			ir.IdentityCredentialPasswordChangedAtField, ir.IdentityCredentialDisabledAtField,
			ir.IdentityCredentialPendingAtField,
		},
		relations: []string{ir.IdentityCredentialUserField},
	},
	ir.IdentityAPIKeyTable: {
		fields: []string{
			"id", ir.IdentityAPIKeyUserField, ir.IdentityAPIKeyNameField, ir.IdentityAPIKeyTokenHashField,
			ir.IdentityAPIKeyTokenHintField, ir.IdentityAPIKeyPermissionsField, ir.IdentityAPIKeyAllowedOriginsField,
			ir.IdentityAPIKeyAllowedAddressesField, ir.IdentityAPIKeyCreatedAtField, ir.IdentityAPIKeyExpiresAtField,
			ir.IdentityAPIKeyLastUsedAtField, ir.IdentityAPIKeyRevokedAtField,
		},
		relations: []string{ir.IdentityAPIKeyUserField},
	},
	ir.IdentityOAuthClientTable: {
		fields: []string{
			"id", ir.IdentityOAuthClientIDField, ir.IdentityOAuthClientKindField, ir.IdentityOAuthClientNameField,
			ir.IdentityOAuthClientURIField, ir.IdentityOAuthClientRedirectURIsField, ir.IdentityOAuthClientCreatedAtField,
			ir.IdentityOAuthClientRefreshedAtField, ir.IdentityOAuthClientFreshUntilField, ir.IdentityOAuthClientLastUsedAtField,
		},
	},
	ir.IdentityOAuthGrantTable: {
		fields: []string{
			"id", ir.IdentityOAuthGrantUserField, ir.IdentityOAuthGrantClientField, ir.IdentityOAuthGrantPermissionsField,
			ir.IdentityOAuthGrantResourceField, ir.IdentityOAuthGrantCreatedAtField, ir.IdentityOAuthGrantExpiresAtField,
			ir.IdentityOAuthGrantLastUsedAtField, ir.IdentityOAuthGrantRevokedAtField,
		},
		relations: []string{ir.IdentityOAuthGrantUserField, ir.IdentityOAuthGrantClientField},
	},
	ir.IdentityOAuthCodeTable: {
		fields: []string{
			"id", ir.IdentityOAuthCodeClientField, ir.IdentityOAuthCodeUserField, ir.IdentityOAuthCodeGrantField,
			ir.IdentityOAuthCodeRedirectURIField, ir.IdentityOAuthCodeChallengeField, ir.IdentityOAuthCodeStateField,
			ir.IdentityOAuthCodeScopeField, ir.IdentityOAuthCodeResourceField, ir.IdentityOAuthCodeNonceField,
			ir.IdentityOAuthCodeCodeHashField, ir.IdentityOAuthCodeCreatedAtField, ir.IdentityOAuthCodeExpiresAtField,
			ir.IdentityOAuthCodeUsedAtField,
		},
		relations: []string{ir.IdentityOAuthCodeClientField, ir.IdentityOAuthCodeUserField, ir.IdentityOAuthCodeGrantField},
	},
	ir.IdentityOAuthTokenTable: {
		fields: []string{
			"id", ir.IdentityOAuthTokenGrantField, ir.IdentityOAuthTokenKindField, ir.IdentityOAuthTokenTokenHashField,
			ir.IdentityOAuthTokenCreatedAtField, ir.IdentityOAuthTokenExpiresAtField, ir.IdentityOAuthTokenUsedAtField,
			ir.IdentityOAuthTokenRevokedAtField,
		},
		relations: []string{ir.IdentityOAuthTokenGrantField},
	},
	ir.IdentityExternalIdentityTable: {
		fields: []string{
			"id", ir.IdentityExternalIdentityUserField, ir.IdentityExternalIdentityIssuerField,
			ir.IdentityExternalIdentitySubjectField, ir.IdentityExternalIdentityCreatedAtField,
			ir.IdentityExternalIdentityLastSeenAtField, ir.IdentityExternalIdentityDeactivatedAtField,
			ir.IdentityExternalIdentityRemovedAtField,
		},
		relations: []string{ir.IdentityExternalIdentityUserField},
	},
	ir.IdentityRoleGrantTable: {
		fields: []string{
			"id", ir.IdentityRoleGrantUserField, ir.IdentityRoleGrantRoleField,
			ir.IdentityRoleGrantGrantedAtField,
		},
		relations: []string{ir.IdentityRoleGrantUserField, ir.IdentityRoleGrantRoleField},
	},
	ir.IdentityRoleProposalTable: {
		fields: []string{
			"id", ir.IdentityRoleProposalKindField, ir.IdentityRoleProposalStatusField, ir.IdentityRoleProposalRoleField,
			ir.IdentityRoleProposalUserField, ir.IdentityRoleProposalRoleNameField, ir.IdentityRoleProposalPermissionsField,
			ir.IdentityRoleProposalProposedByField, ir.IdentityRoleProposalProposedAtField, ir.IdentityRoleProposalDecidedByField,
			ir.IdentityRoleProposalDecidedAtField,
		},
		relations: []string{
			ir.IdentityRoleProposalRoleField, ir.IdentityRoleProposalUserField,
			ir.IdentityRoleProposalProposedByField, ir.IdentityRoleProposalDecidedByField,
		},
	},
}

// The options of the User and UserRole traits that name an added table's
// table and columns (#661), in the order a message lists them.
var (
	userTableNamingOptions = []struct{ option, table string }{
		{"session", ir.IdentitySessionTable},
		{"credential", ir.IdentityCredentialTable},
		{"apiKey", ir.IdentityAPIKeyTable},
		{"oauthClient", ir.IdentityOAuthClientTable},
		{"oauthGrant", ir.IdentityOAuthGrantTable},
		{"oauthCode", ir.IdentityOAuthCodeTable},
		{"oauthToken", ir.IdentityOAuthTokenTable},
		{"externalIdentity", ir.IdentityExternalIdentityTable},
	}
	userRoleTableNamingOptions = []struct{ option, table string }{
		{"grant", ir.IdentityRoleGrantTable},
		{"proposal", ir.IdentityRoleProposalTable},
	}
)

func checkIdentityTableNaming(td *ir.TypeDef, trait, option, targetTable string, naming *ir.IdentityTableNaming, r *Result) {
	if naming == nil {
		return
	}
	if naming.Table != "" && !identitySQLIdent.MatchString(naming.Table) {
		r.errorf(td.Owner, "%s: the %s trait's %s.table %q is not a SQL identifier", td.Name, trait, option, naming.Table)
	}
	table := identityNamedTables[targetTable]
	seen := map[string]string{}
	for _, field := range table.fields {
		col := sqlutil.ColumnNameOf(field)
		if slices.Contains(table.relations, field) {
			col += "_id"
		}
		if override, ok := naming.Columns[field]; ok {
			if !identitySQLIdent.MatchString(override) {
				r.errorf(td.Owner, "%s: the %s trait's %s.columns.%s %q is not a SQL identifier", td.Name, trait, option, field, override)
				continue
			}
			col = override
		}
		if prev, dup := seen[col]; dup {
			r.errorf(td.Owner, "%s: the %s trait's %s maps both %s and %s to column %s", td.Name, trait, option, prev, field, col)
		} else {
			seen[col] = field
		}
	}
	for _, field := range slices.Sorted(maps.Keys(naming.Columns)) {
		if !slices.Contains(table.fields, field) {
			r.errorf(td.Owner, "%s: the %s trait's %s.columns names unknown field %q of %s", td.Name, trait, option, field, targetTable)
		}
	}
}

// checkIdentity validates the User and UserRole traits of the core user
// model (D50) before the loader adds the tables they own
// (identity.Expand). Everything the expansion and the identity runtimes
// rely on is checked here, so the expansion itself cannot fail.
func checkIdentity(schema *ir.Schema, in Input, r *Result) {
	bases := codegen.BaseTypeNames(schema)
	var users, roles []*ir.TypeDef
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td.User == nil && td.UserRole == nil {
			continue
		}
		if td.User != nil && td.UserRole != nil {
			r.errorf(td.Owner, "%s: a table implements User or UserRole, not both", td.Name)
			continue
		}
		trait := "User"
		if td.UserRole != nil {
			trait = "UserRole"
		}
		if !checkIdentityPlacement(schema, td, trait, bases, r) {
			continue
		}
		if td.User != nil {
			users = append(users, td)
		} else {
			roles = append(roles, td)
		}
	}
	for i := 1; i < len(users); i++ {
		r.errorf(users[i].Owner, "%s: a schema has at most one User table, and %s is one", users[i].Name, users[0].Name)
	}
	for i := 1; i < len(roles); i++ {
		r.errorf(roles[i].Owner, "%s: a schema has at most one UserRole table, and %s is one", roles[i].Name, roles[0].Name)
	}
	if len(roles) > 0 && schema.UserTable() == nil {
		r.errorf(roles[0].Owner, "%s: the UserRole trait needs a User table in the same schema", roles[0].Name)
	}
	for _, td := range users {
		checkUserTable(schema, td, r)
	}
	for _, td := range roles {
		checkUserRoleTable(schema, td, r)
	}
	if len(users) > 0 {
		opts := identity.Options{ExternalUsers: in.Registry.ExternalUsers(), DirectoryUsers: in.Registry.DirectoryUsers()}
		checkIdentityNames(schema, users[0], opts, r)
		checkExternalUsers(schema, users[0], in, opts, r)
	}
}

// checkExternalUsers checks the User table user against the project's auth
// provider (#1323). One that signs users in creates a user's row at their
// first sign-in from the token's claims alone, so the login must hold an
// email address and every other required field must have a value of its
// own, as register needs; one that does not adds no UserExternalIdentity
// for the trait's externalIdentity to name.
func checkExternalUsers(schema *ir.Schema, user *ir.TypeDef, in Input, opts identity.Options, r *Result) {
	if !opts.ExternalUsers {
		if user.User.ExternalIdentity != nil {
			r.errorf(user.Owner, "%s: the User trait's externalIdentity names the table of %s, which only an auth provider that signs users in adds, such as oidc with users = \"login\" in [extension.oidc]; set it, or drop externalIdentity", user.Name, ir.IdentityExternalIdentityTable)
		}
		return
	}
	if schema.Kind != ir.SchemaKindDB || user.User.Login == "" {
		return
	}
	names := in.Naming.OrDefault()
	if naming := user.User.ExternalIdentity; naming != nil && !opts.DirectoryUsers {
		for _, field := range []string{ir.IdentityExternalIdentityDeactivatedAtField, ir.IdentityExternalIdentityRemovedAtField} {
			if _, named := naming.Columns[field]; named {
				r.errorf(user.Owner, "%s: the User trait's externalIdentity.columns names %s, a column %s has only when the issuer's directory creates the users, such as oidc with users = \"directory\" in [extension.oidc]", user.Name, field, ir.IdentityExternalIdentityTable)
			}
		}
	}
	if login := fieldNamed(user, user.User.Login); login != nil && !ir.IsEmailScalar(login.TypeRef.Name) {
		r.errorf(user.Owner, "%s.%s: the auth provider %s signs users in with their token's email claim as their login, so the User trait's login must be a %s, and it is %s", user.Name, login.Name, names.AuthProvider, ir.EmailScalar, login.TypeRef.Name)
	}
	checkUserCreatable(schema, user, "First sign-ins through the auth provider "+names.AuthProvider, schema.Name, sqlutil.DDLPolicyOf(names), r)
	if opts.DirectoryUsers {
		checkDirectoryUsers(schema, user, names, r)
	}
}

// checkDirectoryUsers checks a schema whose users and teams the issuer's
// directory keeps (#1323): the sync writes one directory's rows and no
// tenant's, it names users by a UUID, as a SCIM resource's id and a
// membership's member are, and it writes a team with its name alone.
func checkDirectoryUsers(schema *ir.Schema, user *ir.TypeDef, names naming.Naming, r *Result) {
	provider := names.AuthProvider
	if schema.HasTenancy() {
		r.errorf(user.Owner, "%s: the directory sync of the auth provider %s writes the users and teams of one directory, and names no tenant to write a tenant-scoped row in; it does not support a schema with tenancy (@tenant)", user.Name, provider)
	}
	if key := userKeyType(user); key != "Identity.UUID" && key != "Identity.UserID" {
		r.errorf(user.Owner, "%s: the directory sync of the auth provider %s names a user by a UUID, so the table's key must be an Identity.UUID, and it is %s", user.Name, provider, key)
	}
	team, members := schema.TeamTable(), schema.TeamMembersTable()
	if team == nil || members == nil {
		return
	}
	for _, td := range []*ir.TypeDef{team, members} {
		fields := []string{ir.TeamDirectorySyncedAtField}
		if td == team {
			fields = append(fields, ir.TeamDirectoryExternalIDField)
		}
		for _, name := range fields {
			for _, fd := range td.Fields {
				if fd != nil && (fd.Name == name || sqlutil.ColumnName(fd) == sqlutil.ColumnNameOf(name)) {
					r.errorf(td.Owner, "%s.%s: the directory sync of the auth provider %s adds a field named %s to the table; rename this one", td.Name, fd.Name, provider, name)
				}
			}
		}
	}
	switch name := fieldNamed(team, ir.TeamNameField); {
	case name == nil:
		r.errorf(team.Owner, "%s: the directory sync of the auth provider %s writes a group's display name to the @team table's %s field, and the table has none; add %s, a text field", team.Name, provider, ir.TeamNameField, ir.TeamNameField)
	case !isTextField(schema, name):
		r.errorf(team.Owner, "%s.%s: the directory sync of the auth provider %s writes a group's display name to the field, so it must be text (a string, or a scalar whose values are strings), and %s is not", team.Name, name.Name, provider, typeRefString(name.TypeRef))
	}
	policy, scalarTypes := sqlutil.DDLPolicyOf(names), sqlutil.ScalarSQLTypes(schema)
	for _, fd := range team.Fields {
		if fd.Key || fd.Name == ir.TeamNameField || !needsValueOnCreate(schema, team, fd, scalarTypes, policy) {
			continue
		}
		r.errorf(team.Owner, "%s.%s: the directory sync of the auth provider %s creates a team with its %s alone, and the field is required and has no default its column carries; make it optional or give it a default", team.Name, fd.Name, provider, ir.TeamNameField)
	}
}

// checkIdentityPlacement reports whether td, which carries trait, is a
// table of a DB schema, and refuses it when it is not.
func checkIdentityPlacement(schema *ir.Schema, td *ir.TypeDef, trait string, bases map[string]bool, r *Result) bool {
	switch {
	case schema.Kind != ir.SchemaKindDB:
		r.errorf(td.Owner, "%s: the %s trait is only allowed in a DB schema (this schema has kind %s)", td.Name, trait, schema.Kind)
	case td.Role != ir.RoleDBTable:
		r.errorf(td.Owner, "%s: the %s trait is only allowed on DB table types (this type has role %s)", td.Name, trait, td.Role)
	case td.JsonField:
		r.errorf(td.Owner, "%s: the %s trait is on a @jsonField type, which is stored as JSON and gets no table", td.Name, trait)
	case bases[td.Name]:
		on := ""
		if tables := extendingTables(schema, td.Name, bases); len(tables) > 0 {
			on = " (" + strings.Join(tables, ", ") + ")"
		}
		r.errorf(td.Owner, "%s: the %s trait is on a base class, which gets no table; implement it on the table that extends %s%s", td.Name, trait, td.Name, on)
	default:
		return true
	}
	return false
}

// checkUserTable validates the User table: its key, the login field users
// sign in with and the field a principal's name comes from.
func checkUserTable(schema *ir.Schema, td *ir.TypeDef, r *Result) {
	checkIdentityKey(td, "User", r)
	cfg := td.User
	var login *ir.FieldDef
	switch {
	case cfg.Login == "":
		r.errorf(td.Owner, "%s: the User trait needs login, the field users sign in with", td.Name)
	case fieldNamed(td, cfg.Login) == nil:
		r.errorf(td.Owner, "%s: the User trait's login %q is not a field of %s", td.Name, cfg.Login, td.Name)
	default:
		login = fieldNamed(td, cfg.Login)
		checkLoginField(schema, td, login, r)
	}

	for _, o := range userTableNamingOptions {
		checkIdentityTableNaming(td, "User", o.option, o.table, cfg.TableNaming(o.table), r)
	}
	checkUserGuest(td, r)
	if cfg.Name != "" {
		switch name := fieldNamed(td, cfg.Name); {
		case name == nil:
			r.errorf(td.Owner, "%s: the User trait's name %q is not a field of %s", td.Name, cfg.Name, td.Name)
		case !isTextField(schema, name):
			r.errorf(td.Owner, "%s.%s: the User trait's name must be text (a string, or a scalar whose values are strings), and %s is not", td.Name, name.Name, typeRefString(name.TypeRef))
		}
		return
	}
	// Without a name, a principal's name is its login.
	if login != nil && isCaseInsensitiveScalar(schema, login) && !isTextField(schema, login) {
		r.errorf(td.Owner, "%s.%s: the User trait has no name, so a principal's name is the login, which must then be text (a string, or a scalar whose values are strings), and %s is not; set name", td.Name, login.Name, typeRefString(login.TypeRef))
	}
}

// checkLoginField validates the User table's login: one required, @unique
// value of a scalar declared case-insensitive. The scalar's normalize step
// and its column type carry the case rule; the model adds none.
func checkLoginField(schema *ir.Schema, td *ir.TypeDef, login *ir.FieldDef, r *Result) {
	if !login.Unique {
		r.errorf(td.Owner, "%s.%s: the User trait's login must be @unique", td.Name, login.Name)
	}
	if !login.Required {
		r.errorf(td.Owner, "%s.%s: the User trait's login must be required", td.Name, login.Name)
	}
	switch {
	case login.TypeRef.IsMap:
		r.errorf(td.Owner, "%s.%s: the User trait's login must be one value, not a map", td.Name, login.Name)
	case login.TypeRef.IsArray:
		r.errorf(td.Owner, "%s.%s: the User trait's login must be one value, not a list", td.Name, login.Name)
	case !isCaseInsensitiveScalar(schema, login):
		r.errorf(td.Owner, "%s.%s: the User trait's login must be typed by a scalar declared case-insensitive, and %s is not one", td.Name, login.Name, login.TypeRef.Name)
	}
}

// checkUserRoleTable validates the UserRole table: its key, its @unique
// text name and its list of permissions.
func checkUserRoleTable(schema *ir.Schema, td *ir.TypeDef, r *Result) {
	checkIdentityKey(td, "UserRole", r)
	if name := fieldNamed(td, ir.IdentityRoleNameField); name == nil {
		r.errorf(td.Owner, "%s: the UserRole trait needs a %s field, the role's @unique text name", td.Name, ir.IdentityRoleNameField)
	} else {
		if !name.Unique {
			r.errorf(td.Owner, "%s.%s: the UserRole trait's %s must be @unique", td.Name, name.Name, ir.IdentityRoleNameField)
		}
		if !isTextField(schema, name) {
			r.errorf(td.Owner, "%s.%s: the UserRole trait's %s must be text (a string, or a scalar whose values are strings), and %s is not", td.Name, name.Name, ir.IdentityRoleNameField, typeRefString(name.TypeRef))
		}
	}
	switch perms := fieldNamed(td, ir.IdentityRolePermissionsField); {
	case perms == nil:
		r.errorf(td.Owner, "%s: the UserRole trait needs a %s field, a list of strings", td.Name, ir.IdentityRolePermissionsField)
	case perms.TypeRef.Name != "string" || perms.TypeRef.IsMap || perms.TypeRef.ArrayDepth() != 1:
		r.errorf(td.Owner, "%s.%s: the UserRole trait's %s must be a list of strings, and it is %s", td.Name, perms.Name, ir.IdentityRolePermissionsField, typeRefString(perms.TypeRef))
	}
	if td.UserRole != nil && td.UserRole.Review != nil {
		perm := td.UserRole.Review.Permission
		switch {
		case perm == "":
			r.errorf(td.Owner, "%s: the UserRole trait's review needs permission, the permission reviewers must hold", td.Name)
		case !identityPermission.MatchString(perm):
			r.errorf(td.Owner, "%s: the UserRole trait's review.permission %q is not dotted segments of letters, digits, _ and -, such as identity.roles.review", td.Name, perm)
		}
	}
	for _, o := range userRoleTableNamingOptions {
		checkIdentityTableNaming(td, "UserRole", o.option, o.table, td.UserRole.TableNaming(o.table), r)
	}
	// UserRoleProposal is added only beside review.
	if td.UserRole != nil && td.UserRole.Proposal != nil && td.UserRole.Review == nil {
		r.errorf(td.Owner, "%s: the UserRole trait's proposal names the table of %s, which only review adds; set review, or drop proposal", td.Name, ir.IdentityRoleProposalTable)
	}
}

// checkIdentityKey checks the one @key a User or UserRole table needs: the
// tables the expansion adds relate to it.
func checkIdentityKey(td *ir.TypeDef, trait string, r *Result) {
	keys := 0
	for _, fd := range td.Fields {
		if fd.Key {
			keys++
		}
	}
	if keys != 1 {
		r.errorf(td.Owner, "%s: the %s trait requires exactly one @key field, found %d", td.Name, trait, keys)
	}
}

// identitySQLTableName is the SQL name of table, one the expansion adds
// beside user: the name the User or UserRole trait gives it (#661), or the
// table's name in snake case.
func identitySQLTableName(schema *ir.Schema, user *ir.TypeDef, table string) string {
	naming := user.User.TableNaming(table)
	if role := schema.UserRoleTable(); naming == nil && role != nil {
		naming = role.UserRole.TableNaming(table)
	}
	if naming != nil && naming.Table != "" {
		return naming.Table
	}
	return codegen.ToSnakeCase(table)
}

// checkIdentityNames refuses a definition or a table that takes a name of a
// table the expansion adds beside user, the schema's User table, and an
// authored index whose identifier equals one it adds.
func checkIdentityNames(schema *ir.Schema, user *ir.TypeDef, opts identity.Options, r *Result) {
	for _, table := range identity.TablesFor(opts) {
		if definedName(schema, table) {
			owner := user.Owner
			if td := schema.Types[table]; td != nil {
				owner = td.Owner
			}
			r.errorf(owner, "%s: the User trait of %s adds a table named %s, which the schema already defines; rename it", table, user.Name, table)
			continue
		}
		sqlTable := identitySQLTableName(schema, user, table)
		if td := dbTableNamed(schema, sqlTable); td != nil {
			r.errorf(td.Owner, "%s: its table %s is the table of %s, which the User trait of %s adds; rename it, or give it another with @table", td.Name, sqlTable, table, user.Name)
		}
	}
	generated := identity.Indexes(schema, opts)
	if len(generated) == 0 {
		return
	}
	authored := authoredIndexNames(schema)
	for _, gen := range generated {
		id, err := sqlutil.IndexName(identitySQLTableName(schema, user, gen.Type), gen.Index.Keys, gen.Index.Name, gen.Index.Unique)
		if td := schema.Types[gen.Type]; td != nil {
			id, err = sqlutil.IndexNameIn(td, gen.Index.Keys, gen.Index.Name, gen.Index.Unique)
		}
		if err != nil {
			continue
		}
		if owner, ok := authored[id]; ok {
			td := schema.Types[owner]
			r.errorf(td.Owner, "%s: index %s collides with the index the user model adds to %s; give it another name", td.Name, id, gen.Type)
		}
	}
}

// isCaseInsensitiveScalar reports whether fd is typed by a scalar whose
// definition declares it case-insensitive (ScalarDef.CaseInsensitive). A
// string is not one.
func isCaseInsensitiveScalar(schema *ir.Schema, fd *ir.FieldDef) bool {
	scalar := schema.Scalars[fd.TypeRef.Name]
	return scalar != nil && scalar.CaseInsensitive
}

// isTextField reports whether fd holds one text value: a string, or a
// scalar whose language primitive is string and whose values are strings,
// not any JSON value, an object or an array.
func isTextField(schema *ir.Schema, fd *ir.FieldDef) bool {
	if fd.TypeRef.IsArray || fd.TypeRef.IsMap || fd.JsonField {
		return false
	}
	if fd.TypeRef.Name == "string" {
		return true
	}
	scalar := schema.Scalars[fd.TypeRef.Name]
	if scalar == nil || scalar.LanguagePrimitive != ir.LanguageString {
		return false
	}
	switch scalar.TypeMappings["json_schema"] {
	case ir.JSONSchemaAnyType, ir.JSONSchemaObjectType, ir.JSONSchemaArrayType:
		return false
	}
	return true
}
