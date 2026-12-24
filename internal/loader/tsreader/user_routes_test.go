package tsreader

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestUserRoutesAreRecorded: the route classes of fixture-user-routes-api
// are operation sets with their decorators' configs and no operations,
// which the loader adds; the API's other set is read as before.
func TestUserRoutesAreRecorded(t *testing.T) {
	schema, _, err := LoadService(filepath.Join("testdata", "services", "fixture-user-routes-api"))
	if err != nil {
		t.Fatalf("LoadService: %v", err)
	}
	sets := map[string]*ir.OperationSet{}
	for _, set := range schema.OperationSets {
		sets[set.Name] = set
	}
	account, admin, greeting := sets["Account"], sets["AccountAdmin"], sets["GreetingQueries"]
	if account == nil || admin == nil || greeting == nil {
		t.Fatalf("operation sets = %v", sets)
	}
	want := &ir.UserSessionsConfig{
		Register: true, Registration: ir.IdentityRegistrationApproval, DefaultRoles: []string{"member"},
		FirstUser: &ir.IdentityFirstUser{Role: "admin", Permissions: []string{"identity"}},
		APIKeys:   true,
	}
	if !reflect.DeepEqual(account.UserSessions, want) || account.UserAdministration != nil {
		t.Errorf("Account = %+v, want UserSessions %+v", account, want)
	}
	if want := (&ir.UserAdministrationConfig{APIKeys: true}); !reflect.DeepEqual(admin.UserAdministration, want) || admin.UserSessions != nil {
		t.Errorf("AccountAdmin = %+v, want UserAdministration %+v", admin, want)
	}
	if len(account.Operations) != 0 || len(admin.Operations) != 0 {
		t.Errorf("the reader added operations: %v, %v", account.Operations, admin.Operations)
	}
	if account.Comment != "Signs users in and out, and lets anyone register: a new user waits for\nan administrator's approval as a member, and the first is the\nadministrator (D81). A signed-in user makes API keys (D114)." {
		t.Errorf("Account.Comment = %q", account.Comment)
	}
	if admin.Comment != "Manages users, roles and the grants between them, and lists and revokes\nany user's API keys." {
		t.Errorf("AccountAdmin.Comment = %q", admin.Comment)
	}
	if greeting.IsIdentityRoutes() || len(greeting.Operations) != 1 {
		t.Errorf("GreetingQueries = %+v", greeting)
	}
	for name := range schema.Types {
		if strings.HasSuffix(name, "Input") || name == ir.IdentityLoginResultType || slices.Contains(ir.IdentityAPIKeyTypes, name) {
			t.Errorf("the reader added the type %s", name)
		}
	}
}

// TestUserRoutesConfigs: each config form reads into the set's config.
// apiKeys (D114) is each set's own, and false, its default, reads as the
// key left out.
func TestUserRoutesConfigs(t *testing.T) {
	dir := decoratorTestService(t, "API", map[string]string{"src/a.schema.ts": `import { userAdministration, userSessions } from "@superschematic/api";
@userSessions({ path: "account", login: false })
export class Me {}
@userAdministration({ path: "staff/admin" })
export class Admin {}
`})
	schema, _, err := LoadService(dir)
	if err != nil {
		t.Fatalf("LoadService: %v", err)
	}
	if got, want := schema.OperationSets[0].UserSessions, (&ir.UserSessionsConfig{Path: "account", NoLogin: true}); !reflect.DeepEqual(got, want) {
		t.Errorf("Me.UserSessions = %+v, want %+v", got, want)
	}
	if got, want := schema.OperationSets[1].UserAdministration, (&ir.UserAdministrationConfig{Path: "staff/admin"}); !reflect.DeepEqual(got, want) {
		t.Errorf("Admin.UserAdministration = %+v, want %+v", got, want)
	}

	for _, tc := range []struct {
		name, sessions, admin string
		wantSessions          *ir.UserSessionsConfig
		wantAdmin             *ir.UserAdministrationConfig
	}{
		{
			name:     "the sessions' keys alone",
			sessions: `{ path: "account", apiKeys: true }`, admin: `{ path: "staff/admin", apiKeys: false }`,
			wantSessions: &ir.UserSessionsConfig{Path: "account", APIKeys: true},
			wantAdmin:    &ir.UserAdministrationConfig{Path: "staff/admin"},
		},
		{
			name:     "passwords off",
			sessions: `{ passwords: false, oauth: { signInPath: "/auth/start" } }`, admin: `{}`,
			wantSessions: &ir.UserSessionsConfig{NoPasswords: true, OAuth: &ir.IdentityOAuthConfig{SignInPath: "/auth/start"}},
			wantAdmin:    &ir.UserAdministrationConfig{},
		},
		{
			name:     "the administration's keys alone",
			sessions: `{ apiKeys: false }`, admin: `{ apiKeys: true }`,
			wantSessions: &ir.UserSessionsConfig{},
			wantAdmin:    &ir.UserAdministrationConfig{APIKeys: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := decoratorTestService(t, "API", map[string]string{"src/a.schema.ts": `import { userAdministration, userSessions } from "@superschematic/api";
@userSessions(` + tc.sessions + `)
export class Account {}
@userAdministration(` + tc.admin + `)
export class Admin {}
`})
			schema, _, err := LoadService(dir)
			if err != nil {
				t.Fatalf("LoadService: %v", err)
			}
			if got := schema.OperationSets[0].UserSessions; !reflect.DeepEqual(got, tc.wantSessions) {
				t.Errorf("Account.UserSessions = %+v, want %+v", got, tc.wantSessions)
			}
			if got := schema.OperationSets[1].UserAdministration; !reflect.DeepEqual(got, tc.wantAdmin) {
				t.Errorf("Admin.UserAdministration = %+v, want %+v", got, tc.wantAdmin)
			}
		})
	}
}

// TestUserRoutesRefusals pins each refusal of a route class's form, at
// the node that carries it. A config the decorator's type already refuses
// reaches the walk only past a @ts-expect-error.
func TestUserRoutesRefusals(t *testing.T) {
	const imports = `import { Authenticated, Encrypted, HttpMethod, requireService, rest, userAdministration, userSessions } from "@superschematic/api";
`
	cases := []struct {
		name   string
		kind   string
		source string
		want   []string
	}{
		{
			name: "a method",
			kind: "API",
			source: imports + `@userSessions()
export class Account {
  @rest(HttpMethod.GET, "auth/whoami")
  whoami(): string {
    throw new Error("schema declaration only");
  }
}
`,
			want: []string{`a.schema.ts:4:3: Account: a @userSessions class has no members: the loader adds its operations, and the identity runtime serves them`},
		},
		{
			name: "a property",
			kind: "API",
			source: imports + `@userAdministration()
export class Admin {
  note: string;
}
`,
			want: []string{`a.schema.ts:4:3: Admin: a @userAdministration class has no members: the loader adds its operations, and the identity runtime serves them`},
		},
		{
			name: "both decorators on one class",
			kind: "API",
			source: imports + `@userSessions()
@userAdministration()
export class Account {}
`,
			want: []string{`a.schema.ts:3:1: @userAdministration contradicts @userSessions on the same class: a class takes one of them`},
		},
		{
			name: "one decorator twice",
			kind: "API",
			source: imports + `@userSessions()
@userSessions({ register: true })
export class Account {}
`,
			want: []string{`a.schema.ts:3:1: @userSessions is declared twice on the same class`},
		},
		{
			name: "register without the login",
			kind: "API",
			source: imports + `// @ts-expect-error register needs the login
@userSessions({ login: false, register: true })
export class Account {}
`,
			want: []string{`a.schema.ts:3:15: @userSessions: register needs the login; drop register: true or login: false`},
		},
		{
			name: "an unknown key",
			kind: "API",
			source: imports + `// @ts-expect-error an unknown key
@userSessions({ roles: true })
export class Account {}
`,
			want: []string{`a.schema.ts:3:15: @userSessions config has unknown key "roles"; it takes apiKeys, defaultRoles, emailConfirmation, firstUser, login, oauth, passwords, path, register and registration`},
		},
		{
			name: "an unknown key of @userAdministration",
			kind: "API",
			source: imports + `// @ts-expect-error an unknown key
@userAdministration({ register: true })
export class Admin {}
`,
			want: []string{`a.schema.ts:3:21: @userAdministration config has unknown key "register"; it takes apiKeys, oauth, path and review`},
		},
		{
			name: "apiKeys without the login",
			kind: "API",
			source: imports + `// @ts-expect-error apiKeys needs the login
@userSessions({ login: false, apiKeys: true })
export class Account {}
`,
			want: []string{`a.schema.ts:3:15: @userSessions: apiKeys needs the login, since a key is made by a caller signed in with a session; drop apiKeys: true or login: false`},
		},
		{
			name: "apiKeys that is not a boolean",
			kind: "API",
			source: imports + `// @ts-expect-error apiKeys is true or false
@userAdministration({ apiKeys: "yes" })
export class Admin {}
`,
			want: []string{`a.schema.ts:3:21: @userAdministration apiKeys must be true or false`},
		},
		{
			name: "an Authenticated base",
			kind: "API",
			source: imports + `@userSessions()
export class Account extends Authenticated {}
`,
			want: []string{`a.schema.ts:3:30: Account: a @userSessions class does not extend Authenticated: each of its routes takes the user model's rule`},
		},
		{
			name: "an Encrypted base",
			kind: "API",
			source: imports + `@userAdministration()
export class Admin extends Encrypted {}
`,
			want: []string{`a.schema.ts:3:28: Admin: a @userAdministration class is not Encrypted: the identity runtime reads its routes' bodies as plain JSON`},
		},
		{
			name: "an @encrypted class",
			kind: "API",
			source: `import { encrypted, userSessions } from "@superschematic/api";
@userSessions()
// @ts-expect-error @encrypted is a method's decorator
@encrypted
export class Account {}
`,
			want: []string{`a.schema.ts:4:1: decorator @encrypted is not valid on an operation set`},
		},
		{
			name: "a service clause",
			kind: "API",
			source: imports + `@userSessions()
@requireService()
export class Account {}
`,
			want: []string{`a.schema.ts:3:1: Account: a @userSessions class takes no service clause: each of its routes takes the user model's rule`},
		},
		{
			name: "a second @userSessions class",
			kind: "API",
			source: imports + `@userSessions()
export class Account {}
@userSessions({ login: false })
export class Me {}
`,
			want: []string{`a.schema.ts:4:1: Me: an API takes one @userSessions class, and Account is one`},
		},
		{
			name: "a second @userAdministration class",
			kind: "API",
			source: imports + `@userAdministration()
export class Admin {}
@userAdministration({ path: "staff" })
export class Staff {}
`,
			want: []string{`a.schema.ts:4:1: Staff: an API takes one @userAdministration class, and Admin is one`},
		},
		{
			name: "a DB schema",
			kind: "DB",
			source: `import { userSessions } from "@superschematic/api";
@userSessions()
export class Account {}
`,
			want: []string{`a.schema.ts:2:1: @userSessions is only allowed in an API schema (this service is kind DB)`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := decoratorTestService(t, tc.kind, map[string]string{"src/a.schema.ts": tc.source})
			_, _, err := LoadService(dir)
			if err == nil {
				t.Fatal("expected schema errors")
			}
			msg := err.Error()
			for _, want := range tc.want {
				if !strings.Contains(msg, want) {
					t.Errorf("missing diagnostic %q in:\n%s", want, msg)
				}
			}
		})
	}
}
