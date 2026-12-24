package verify

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// routesAPI returns an API schema whose authDb is "users", with a
// @userSessions set that lets anyone register and a @userAdministration
// set, neither with operations yet.
func routesAPI() *ir.Schema {
	schema := ir.NewSchema("users-api", ir.SchemaKindAPI)
	schema.AuthDB = "users"
	schema.OperationSets = []*ir.OperationSet{
		{Name: "Account", Operations: []*ir.FieldDef{}, UserSessions: &ir.UserSessionsConfig{Register: true}},
		{Name: "AccountAdmin", Operations: []*ir.FieldDef{}, UserAdministration: &ir.UserAdministrationConfig{}},
	}
	return schema
}

// withChannelIdentities declares a @channelIdentities table in db (#815).
func withChannelIdentities(db *ir.Schema) {
	db.Types["ChannelIdentity"] = &ir.TypeDef{Name: "ChannelIdentity", Role: ir.RoleDBTable, Owner: "src/users.schema.ts", ChannelIdentities: &ir.ChannelIdentitiesDef{}}
}

// TestUserModelRoutes runs every rule of the route sets once where it
// holds and once where it breaks, against userModel as the authDb. A case
// with no want must verify clean.
func TestUserModelRoutes(t *testing.T) {
	sessions := func(s *ir.Schema) *ir.OperationSet { return s.OperationSets[0] }
	admin := func(s *ir.Schema) *ir.OperationSet { return s.OperationSets[1] }
	account := func(db *ir.Schema) *ir.TypeDef { return db.Types["Account"] }
	addAccountField := func(db *ir.Schema, fd *ir.FieldDef) { account(db).Fields = append(account(db).Fields, fd) }
	dateTime := &ir.ScalarDef{Name: "Temporal.DateTime", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "TIMESTAMPTZ", "json_schema": "string"}}
	cases := []struct {
		name string
		api  func(s *ir.Schema)
		db   func(db *ir.Schema)
		noDB bool
		in   func(in *Input)
		want string
	}{
		{name: "the valid routes"},

		// @userSessions({ oauth }) (#695).
		{
			name: "oauth in a TypeScript server that serves MCP",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.OAuth = &ir.IdentityOAuthConfig{} },
			in:   func(in *Input) { in.TypeScriptServer, in.MCPServer = true, true },
		},
		{
			name: "oauth with no server output",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.OAuth = &ir.IdentityOAuthConfig{} },
		},
		{
			name: "oauth without the login",
			api: func(s *ir.Schema) {
				cfg := sessions(s).UserSessions
				cfg.NoLogin, cfg.Register, cfg.OAuth = true, false, &ir.IdentityOAuthConfig{}
			},
			want: "Account: @userSessions: oauth needs the login, since a person signs in to consent; drop oauth or login: false",
		},
		{
			name: "oauth in a TypeScript server without MCP",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.OAuth = &ir.IdentityOAuthConfig{} },
			in:   func(in *Input) { in.TypeScriptServer = true },
			want: "Account: @userSessions oauth signs clients in to the API's MCP endpoint, which this API does not serve; set outputs.api.mcp: true, or drop oauth",
		},
		{
			name: "oauth in a Go server",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.OAuth = &ir.IdentityOAuthConfig{} },
			in:   func(in *Input) { in.GoServer = true },
			want: "Account: @userSessions oauth: the Go server does not serve an OAuth authorization server yet (#695)",
		},
		{
			name: "oauth in a Rust server that serves MCP",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.OAuth = &ir.IdentityOAuthConfig{} },
			in:   func(in *Input) { in.RustOutput, in.MCPServer = "outputs.api.language: rust", true },
		},
		{
			name: "oauth in a Rust server without MCP",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.OAuth = &ir.IdentityOAuthConfig{} },
			in:   func(in *Input) { in.RustOutput = "outputs.api.language: rust" },
			want: "Account: @userSessions oauth signs clients in to the API's MCP endpoint, which this API does not serve; set outputs.api.mcp: true, or drop oauth",
		},
		{
			name: "oauth with an access token that outlives its refresh token",
			api: func(s *ir.Schema) {
				sessions(s).UserSessions.OAuth = &ir.IdentityOAuthConfig{AccessTokenTTLSeconds: 7200, RefreshTokenTTLSeconds: 3600, GrantMaxTTLSeconds: 86400}
			},
			want: "Account: @userSessions oauth: an access token's lifetime (7200 s) must be shorter than a refresh token's (3600 s)",
		},
		{
			name: "oauth with no kind of client",
			api: func(s *ir.Schema) {
				off := false
				sessions(s).UserSessions.OAuth = &ir.IdentityOAuthConfig{Clients: &ir.IdentityOAuthClients{MetadataDocuments: &off, Registration: &off}}
			},
			want: "Account: @userSessions oauth.clients turns off both kinds of client, so no client could connect; keep metadataDocuments or registration",
		},
		// @userSessions({ emailConfirmation }) (#815).
		{
			name: "emailConfirmation over a @channelIdentities table",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.EmailConfirmation = ir.IdentityEmailConfirmationCode },
			db:   withChannelIdentities,
		},
		{
			name: "emailConfirmation trusted",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.EmailConfirmation = ir.IdentityEmailConfirmationTrusted },
			db:   withChannelIdentities,
		},
		{
			name: "emailConfirmation without a @channelIdentities table",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.EmailConfirmation = ir.IdentityEmailConfirmationCode },
			want: "Account: @userSessions emailConfirmation holds the code on the login's channel identity, and the authDb users declares no @channelIdentities table; declare one, or drop emailConfirmation",
		},
		{
			name: "emailConfirmation with a login that is no email",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.EmailConfirmation = ir.IdentityEmailConfirmationCode },
			db: func(db *ir.Schema) {
				withChannelIdentities(db)
				account(db).Fields[1].TypeRef.Name = "Identity.Name"
			},
			want: "Account: @userSessions emailConfirmation confirms the email address that is a user's login, and Account.email in the authDb users is Identity.Name; make the login a Contact.Email, or drop emailConfirmation",
		},
		{
			name: "emailConfirmation with a key that is no UUID",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.EmailConfirmation = ir.IdentityEmailConfirmationCode },
			db: func(db *ir.Schema) {
				withChannelIdentities(db)
				account(db).Fields[0].TypeRef.Name = "Generic.Int64"
			},
			want: "Account: @userSessions emailConfirmation writes the login's channel identity, whose principal is an Identity.UUID, and Account's key in the authDb users is Generic.Int64",
		},
		{
			name: "emailConfirmation without the login",
			api: func(s *ir.Schema) {
				cfg := sessions(s).UserSessions
				cfg.NoLogin, cfg.Register, cfg.EmailConfirmation = true, false, ir.IdentityEmailConfirmationCode
			},
			db:   withChannelIdentities,
			want: "Account: @userSessions: emailConfirmation needs the login, since a caller confirms the address that is their login; drop emailConfirmation or login: false",
		},
		{name: "sessions alone, without a UserRole table", api: func(s *ir.Schema) { s.OperationSets = s.OperationSets[:1] }, db: func(db *ir.Schema) { delete(db.Types, "Role") }},
		{name: "a path of segments", api: func(s *ir.Schema) {
			sessions(s).UserSessions.Path = "v1/account"
			admin(s).UserAdministration.Path = "v1/account/admin"
		}},
		{name: "an API without a route set needs no authDb", api: func(s *ir.Schema) {
			s.AuthDB = ""
			s.OperationSets = nil
		}, noDB: true},

		// The set's own form.
		{
			name: "a route set in a General schema",
			api:  func(s *ir.Schema) { s.Kind = ir.SchemaKindGeneral },
			want: "Account: @userSessions is only allowed in an API schema (this schema has kind General)",
		},
		{
			name: "both decorators on one set",
			api: func(s *ir.Schema) {
				sessions(s).UserAdministration = &ir.UserAdministrationConfig{}
				s.OperationSets = s.OperationSets[:1]
			},
			want: "Account: a class takes @userSessions or @userAdministration, not both",
		},
		// @userSessions({ passwords: false }).
		{
			name: "sessions without passwords, with API keys and OAuth",
			api: func(s *ir.Schema) {
				sessions(s).UserSessions = &ir.UserSessionsConfig{NoPasswords: true, APIKeys: true, OAuth: &ir.IdentityOAuthConfig{SignInPath: "/auth/start"}}
			},
			in: func(in *Input) { in.TypeScriptServer, in.MCPServer = true, true },
		},
		{
			name: "passwords: false in a Go server",
			api:  func(s *ir.Schema) { sessions(s).UserSessions = &ir.UserSessionsConfig{NoPasswords: true} },
			in:   func(in *Input) { in.GoServer = true },
		},
		{
			name: "passwords: false beside login: false",
			api: func(s *ir.Schema) {
				sessions(s).UserSessions = &ir.UserSessionsConfig{NoPasswords: true, NoLogin: true}
			},
			want: "Account: @userSessions: passwords: false serves the API's own sessions, and login: false serves none; use passwords: false alone to issue sessions here with issueSession, or login: false alone for an API whose users sign in through another API of its authDb",
		},
		{
			name: "passwords: false beside register",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.NoPasswords = true },
			want: "Account: @userSessions: register sets the new user's password; drop register: true or passwords: false",
		},
		{
			name: "passwords: false beside registration",
			api: func(s *ir.Schema) {
				sessions(s).UserSessions = &ir.UserSessionsConfig{NoPasswords: true, Registration: ir.IdentityRegistrationApproval, DefaultRoles: []string{"member"}}
			},
			want: "Account: @userSessions: registration and defaultRoles configure register, which passwords: false does not serve; drop registration and defaultRoles or passwords: false",
		},
		{
			name: "oauth.signInPath on an API with passwords",
			api: func(s *ir.Schema) {
				sessions(s).UserSessions.OAuth = &ir.IdentityOAuthConfig{SignInPath: "/auth/start"}
			},
			want: "Account: @userSessions: oauth.signInPath is where the consent page sends a person to sign in, and the page has a sign-in form of its own unless passwords is false; set passwords: false or drop signInPath",
		},
		{
			name: "oauth.signInPath beside consentPath",
			api: func(s *ir.Schema) {
				sessions(s).UserSessions = &ir.UserSessionsConfig{NoPasswords: true, OAuth: &ir.IdentityOAuthConfig{SignInPath: "/auth/start", ConsentPath: "/connect"}}
			},
			want: "Account: @userSessions: oauth.signInPath is the runtime's own consent page's, which consentPath replaces; drop signInPath or consentPath",
		},
		{
			name: "oauth.signInPath on another host",
			api: func(s *ir.Schema) {
				sessions(s).UserSessions = &ir.UserSessionsConfig{NoPasswords: true, OAuth: &ir.IdentityOAuthConfig{SignInPath: "//example.com/start"}}
			},
			want: `Account: @userSessions oauth.signInPath "//example.com/start" must be a path on the API's own origin: one leading /, then path characters, such as /auth/start`,
		},
		{
			name: "register without the login",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.NoLogin = true },
			want: "Account: @userSessions: register needs the login; drop register: true or login: false",
		},
		{
			name: "apiKeys without the login",
			api: func(s *ir.Schema) {
				cfg := sessions(s).UserSessions
				cfg.NoLogin, cfg.Register, cfg.APIKeys = true, false, true
			},
			want: "Account: @userSessions: apiKeys needs the login, since a key is made by a caller signed in with a session; drop apiKeys: true or login: false",
		},
		{
			name: "an authored operation",
			api: func(s *ir.Schema) {
				admin(s).Operations = []*ir.FieldDef{{Name: "audit", TypeRef: ir.TypeRef{Name: "string"}, HTTPMethod: "GET"}}
			},
			want: "AccountAdmin: a @userAdministration class has no members: the loader adds its operations, and the identity runtime serves them",
		},
		{
			name: "operations the expansion added",
			api: func(s *ir.Schema) {
				sessions(s).Operations = []*ir.FieldDef{{Name: ir.IdentityOpMe, IdentityOperation: ir.IdentityOpMe}}
			},
		},
		{
			name: "an Encrypted set",
			api:  func(s *ir.Schema) { sessions(s).Encrypted = true },
			want: "Account: a @userSessions class is not Encrypted: the identity runtime reads its routes' bodies as plain JSON",
		},
		{
			name: "a service clause",
			api: func(s *ir.Schema) {
				admin(s).ServiceCallers = &ir.ServiceCallers{Mode: ir.ServiceCallersRequire}
			},
			want: "AccountAdmin: a @userAdministration class takes no service clause: each of its routes takes the user model's rule",
		},
		{
			name: "a second @userSessions set",
			api: func(s *ir.Schema) {
				s.OperationSets = append(s.OperationSets, &ir.OperationSet{Name: "Me", UserSessions: &ir.UserSessionsConfig{NoLogin: true}})
			},
			want: "Me: an API takes one @userSessions class, and Account is one",
		},
		{
			name: "a second @userAdministration set",
			api: func(s *ir.Schema) {
				s.OperationSets = append(s.OperationSets, &ir.OperationSet{Name: "Staff", UserAdministration: &ir.UserAdministrationConfig{Path: "staff"}})
			},
			want: "Staff: an API takes one @userAdministration class, and AccountAdmin is one",
		},
		{
			name: "a path with a leading slash",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.Path = "/auth" },
			want: `Account: @userSessions path "/auth" must be route segments joined by /, with no leading or trailing / and no {parameter}`,
		},
		{
			name: "a path with a parameter",
			api:  func(s *ir.Schema) { admin(s).UserAdministration.Path = "tenants/{tenant}/admin" },
			want: `AccountAdmin: @userAdministration path "tenants/{tenant}/admin" must be route segments joined by /, with no leading or trailing / and no {parameter}`,
		},

		// How register admits users (D81).
		{name: "approval with default roles and a first administrator", api: func(s *ir.Schema) {
			sessions(s).UserSessions.Registration = ir.IdentityRegistrationApproval
			sessions(s).UserSessions.DefaultRoles = []string{"member", "viewer"}
			sessions(s).UserSessions.FirstUser = &ir.IdentityFirstUser{Role: "admin", Permissions: []string{"identity", "orders.read"}}
		}},
		{name: "open registration, written out", api: func(s *ir.Schema) { sessions(s).UserSessions.Registration = ir.IdentityRegistrationOpen }},
		{
			name: "an unknown registration",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.Registration = "invite" },
			want: `Account: @userSessions registration "invite" must be "open" or "approval"`,
		},
		{
			name: "registration without register",
			api: func(s *ir.Schema) {
				sessions(s).UserSessions.Register = false
				sessions(s).UserSessions.Registration = ir.IdentityRegistrationApproval
				sessions(s).UserSessions.DefaultRoles = []string{"member"}
			},
			want: "Account: @userSessions registration and defaultRoles configure register, which needs register: true and the login",
		},
		{
			name: "a default role named twice",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.DefaultRoles = []string{"member", "member"} },
			want: `Account: @userSessions defaultRoles names "member" twice`,
		},
		{
			name: "an empty default role",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.DefaultRoles = []string{""} },
			want: "Account: @userSessions defaultRoles holds an empty role name",
		},
		{
			name: "a first administrator without a role",
			api: func(s *ir.Schema) {
				sessions(s).UserSessions.FirstUser = &ir.IdentityFirstUser{Permissions: []string{"identity"}}
			},
			want: "Account: @userSessions firstUser needs role, the name of the administrator's role",
		},
		{
			name: "a first administrator without permissions",
			api:  func(s *ir.Schema) { sessions(s).UserSessions.FirstUser = &ir.IdentityFirstUser{Role: "admin"} },
			want: "Account: @userSessions firstUser needs permissions, at least one, which the role carries when register creates it",
		},
		{
			name: "a first administrator with a malformed permission",
			api: func(s *ir.Schema) {
				sessions(s).UserSessions.FirstUser = &ir.IdentityFirstUser{Role: "admin", Permissions: []string{"orders..read"}}
			},
			want: `Account: @userSessions firstUser permission "orders..read" is not dotted segments of letters, digits, _ and -, such as orders.read`,
		},
		{
			name: "default roles without a UserRole table",
			api: func(s *ir.Schema) {
				s.OperationSets = s.OperationSets[:1]
				sessions(s).UserSessions.DefaultRoles = []string{"member"}
			},
			db:   func(db *ir.Schema) { delete(db.Types, "Role") },
			want: "Account: @userSessions defaultRoles and firstUser grant roles, which need a UserRole table in the authDb users, a table that implements UserRole from @superschematic/db, and it has none",
		},

		// The reserved type names.
		{
			name: "an authored type named as an added one",
			api: func(s *ir.Schema) {
				s.Types["LoginInput"] = &ir.TypeDef{Name: "LoginInput", Owner: "src/account.schema.ts", Role: ir.RoleAPIInput}
			},
			want: "src/account.schema.ts: LoginInput: the user model's routes add a type named LoginInput, which the schema already defines; rename it",
		},
		{
			name: "an authored type named as one the sets do not use",
			api: func(s *ir.Schema) {
				s.OperationSets = s.OperationSets[:1]
				s.Types["IdentityRole"] = &ir.TypeDef{Name: "IdentityRole", Role: ir.RoleEmbeddedStruct}
			},
			want: "IdentityRole: the user model's routes add a type named IdentityRole, which the schema already defines; rename it",
		},
		{
			name: "an authored enum named as the added one",
			api:  func(s *ir.Schema) { s.Enums["SessionTransport"] = &ir.EnumDef{Name: "SessionTransport"} },
			want: "SessionTransport: the user model's routes add a type named SessionTransport, which the schema already defines; rename it",
		},
		{
			name: "a type the expansion added",
			api: func(s *ir.Schema) {
				s.Types["LoginInput"] = &ir.TypeDef{Name: "LoginInput", Role: ir.RoleAPIInput, Origin: ir.OriginIdentity}
			},
		},

		// The API key routes' types (D114) are reserved only in an API one
		// of whose sets has apiKeys, and then all three, whichever set has
		// it.
		{
			name: "an authored type named ApiKey, without apiKeys",
			api: func(s *ir.Schema) {
				for _, name := range ir.IdentityAPIKeyTypes {
					s.Types[name] = &ir.TypeDef{Name: name, Owner: "src/keys.schema.ts", Role: ir.RoleEmbeddedStruct}
				}
			},
		},
		{
			name: "an authored type named ApiKey, with the sessions' apiKeys",
			api: func(s *ir.Schema) {
				sessions(s).UserSessions.APIKeys = true
				s.Types["ApiKey"] = &ir.TypeDef{Name: "ApiKey", Owner: "src/keys.schema.ts", Role: ir.RoleEmbeddedStruct}
			},
			want: "src/keys.schema.ts: ApiKey: the user model's routes add a type named ApiKey, which the schema already defines; rename it",
		},
		{
			name: "an authored type named ApiKey, with the administration's apiKeys",
			api: func(s *ir.Schema) {
				admin(s).UserAdministration.APIKeys = true
				s.Types["ApiKey"] = &ir.TypeDef{Name: "ApiKey", Role: ir.RoleEmbeddedStruct}
			},
			want: "ApiKey: the user model's routes add a type named ApiKey, which the schema already defines; rename it",
		},
		{
			name: "an authored type named as a key type the administration's apiKeys does not use",
			api: func(s *ir.Schema) {
				admin(s).UserAdministration.APIKeys = true
				s.Types["CreatedApiKey"] = &ir.TypeDef{Name: "CreatedApiKey", Role: ir.RoleEmbeddedStruct}
			},
			want: "CreatedApiKey: the user model's routes add a type named CreatedApiKey, which the schema already defines; rename it",
		},
		{
			name: "an authored enum named as a key type, with apiKeys",
			api: func(s *ir.Schema) {
				sessions(s).UserSessions.APIKeys = true
				s.Enums["CreateApiKeyInput"] = &ir.EnumDef{Name: "CreateApiKeyInput"}
			},
			want: "CreateApiKeyInput: the user model's routes add a type named CreateApiKeyInput, which the schema already defines; rename it",
		},
		{
			name: "the key types the expansion added",
			api: func(s *ir.Schema) {
				sessions(s).UserSessions.APIKeys = true
				admin(s).UserAdministration.APIKeys = true
				for _, name := range ir.IdentityAPIKeyTypes {
					s.Types[name] = &ir.TypeDef{Name: name, Role: ir.RoleEmbeddedStruct, Origin: ir.OriginIdentity}
				}
			},
		},

		// The authDb.
		{
			name: "no authDb",
			api:  func(s *ir.Schema) { s.AuthDB = "" },
			noDB: true,
			want: "Account: @userSessions needs the API's config to name its authDb, the DB schema whose User table holds its users",
		},
		{
			name: "an authDb the load did not read",
			noDB: true,
			want: "Account: @userSessions reads the User table of the authDb users, which this load did not read",
		},
		{
			name: "an authDb that is not a DB schema",
			db:   func(db *ir.Schema) { db.Kind = ir.SchemaKindGeneral },
			want: "Account: @userSessions needs the authDb users to be a DB schema, and it has kind General",
		},
		{
			name: "an authDb without a User table",
			db: func(db *ir.Schema) {
				account(db).User = nil
				delete(db.Types, "Role")
			},
			want: "Account: @userSessions needs a User table in the authDb users, a table that implements User from @superschematic/db, and it has none",
		},
		{
			name: "administration without a UserRole table",
			db:   func(db *ir.Schema) { delete(db.Types, "Role") },
			want: "AccountAdmin: @userAdministration needs a UserRole table in the authDb users, a table that implements UserRole from @superschematic/db, and it has none",
		},
		{
			name: "administration alone names it first",
			api:  func(s *ir.Schema) { s.OperationSets = s.OperationSets[1:]; s.AuthDB = "" },
			noDB: true,
			want: "AccountAdmin: @userAdministration needs the API's config to name its authDb",
		},

		// The v1 rule: register and the administration routes write a
		// user's key, login and name alone.
		{
			name: "a required field without a default",
			db: func(db *ir.Schema) {
				addAccountField(db, &ir.FieldDef{Name: "plan", TypeRef: ir.TypeRef{Name: "string"}, Required: true})
			},
			want: "Account's @userSessions({ register: true }) and AccountAdmin's @userAdministration create users with their key, login and name alone, and Account.plan in the authDb users is required and has no default its column carries; make it optional or give it a Default<T, V> whose V is text, a number, a boolean or an enum member",
		},
		{
			name: "a required field and administration alone",
			api:  func(s *ir.Schema) { s.OperationSets = s.OperationSets[1:] },
			db: func(db *ir.Schema) {
				addAccountField(db, &ir.FieldDef{Name: "plan", TypeRef: ir.TypeRef{Name: "string"}, Required: true})
			},
			want: "AccountAdmin's @userAdministration create users with their key, login and name alone, and Account.plan in the authDb users is required",
		},
		{
			name: "a required relation",
			db: func(db *ir.Schema) {
				addAccountField(db, &ir.FieldDef{Name: "team", TypeRef: ir.TypeRef{Name: "Role"}, Required: true, Relation: &ir.RelationDef{Type: "Role"}})
			},
			want: "Account.team in the authDb users is required and has no default",
		},
		{
			name: "a required list",
			db: func(db *ir.Schema) {
				addAccountField(db, &ir.FieldDef{Name: "tags", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true})
			},
			want: "Account.tags in the authDb users is required and has no default",
		},
		{
			name: "a required field and sessions without register",
			api: func(s *ir.Schema) {
				sessions(s).UserSessions.Register = false
				s.OperationSets = s.OperationSets[:1]
			},
			db: func(db *ir.Schema) {
				addAccountField(db, &ir.FieldDef{Name: "plan", TypeRef: ir.TypeRef{Name: "string"}, Required: true})
			},
		},
		{
			name: "a required field with a default",
			db: func(db *ir.Schema) {
				plan := "free"
				addAccountField(db, &ir.FieldDef{Name: "plan", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Default: &plan})
			},
		},
		// A default the column cannot carry leaves the decoders to fill
		// it, which the routes' insert does not run (D83).
		{
			name: "a required field with a default its column cannot carry",
			db: func(db *ir.Schema) {
				db.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
				owner := "00000000-0000-4000-8000-000000000001"
				addAccountField(db, &ir.FieldDef{Name: "owner", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Default: &owner})
			},
			want: "Account.owner in the authDb users is required and has no default its column carries",
		},
		{
			name: "a generated field",
			db: func(db *ir.Schema) {
				addAccountField(db, &ir.FieldDef{Name: "serial", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, AutoGenerated: true})
			},
		},
		{
			name: "an audit timestamp sqlgen defaults",
			db: func(db *ir.Schema) {
				db.Scalars[dateTime.Name] = dateTime
				addAccountField(db, &ir.FieldDef{Name: "createdAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}, Required: true})
			},
		},
		{
			name: "a list of timestamps, which sqlgen does not default",
			db: func(db *ir.Schema) {
				db.Scalars[dateTime.Name] = dateTime
				addAccountField(db, &ir.FieldDef{Name: "seenAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime", IsArray: true}, Required: true})
			},
			want: "Account.seenAt in the authDb users is required and has no default",
		},
		{
			name: "a has-many relation",
			db: func(db *ir.Schema) {
				addAccountField(db, &ir.FieldDef{Name: "notes", TypeRef: ir.TypeRef{Name: "Role", IsArray: true}, Required: true, HasMany: true})
			},
		},
		{
			name: "a required field the trait does not name",
			db: func(db *ir.Schema) {
				account(db).User = &ir.UserTrait{Login: "email"}
			},
			want: "Account.displayName in the authDb users is required and has no default",
		},
		{
			name: "invalid review permission on @userAdministration",
			api: func(s *ir.Schema) {
				s.OperationSets[1].UserAdministration.Review = &ir.RoleReviewConfig{Permission: "bad perm"}
			},
			db: func(db *ir.Schema) {
				db.Types["Role"].UserRole = &ir.UserRoleTrait{Review: &ir.RoleReviewConfig{Permission: "bad perm"}}
			},
			want: `AccountAdmin: @userAdministration review.permission "bad perm" is not dotted segments`,
		},
		{
			name: "review on @userAdministration without authDb UserRole review",
			api: func(s *ir.Schema) {
				s.OperationSets[1].UserAdministration.Review = &ir.RoleReviewConfig{Permission: "identity.roles.review"}
			},
			want: `AccountAdmin: @userAdministration review needs the UserRole table Role in authDb users to declare review`,
		},
		{
			name: "review permission mismatch between @userAdministration and authDb UserRole",
			api: func(s *ir.Schema) {
				s.OperationSets[1].UserAdministration.Review = &ir.RoleReviewConfig{Permission: "identity.roles.review"}
			},
			db: func(db *ir.Schema) {
				db.Types["Role"].UserRole = &ir.UserRoleTrait{Review: &ir.RoleReviewConfig{Permission: "other.review"}}
			},
			want: `AccountAdmin: @userAdministration review.permission "identity.roles.review" does not match Role's UserRole review.permission "other.review"`,
		},
		{
			name: "matching review permission on @userAdministration and authDb UserRole",
			api: func(s *ir.Schema) {
				s.OperationSets[1].UserAdministration.Review = &ir.RoleReviewConfig{Permission: "identity.roles.review"}
			},
			db: func(db *ir.Schema) {
				db.Types["Role"].UserRole = &ir.UserRoleTrait{Review: &ir.RoleReviewConfig{Permission: "identity.roles.review"}}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := routesAPI()
			if tc.api != nil {
				tc.api(api)
			}
			var in Input
			if tc.in != nil {
				tc.in(&in)
			}
			if !tc.noDB {
				in.AuthDB = userModel()
				if tc.db != nil {
					tc.db(in.AuthDB)
				}
			}
			r := Run(api, in)
			if tc.want == "" {
				if len(r.Errors) > 0 {
					t.Fatalf("want a clean verification, got %v", errorStrings(r))
				}
				return
			}
			if !hasError(r, tc.want) {
				t.Fatalf("want an error containing %q, got %v", tc.want, errorStrings(r))
			}
		})
	}
}
