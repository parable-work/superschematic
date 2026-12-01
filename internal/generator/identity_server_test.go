package generator

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// identityServerDatabaseEnv names the Postgres the generated server's test
// also runs against, as the identity runtime's store tests do; it runs on
// SQLite alone without it.
const identityServerDatabaseEnv = "SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL"

// TestUserRoutesServerServesTheSDK builds fixture-user-model-db and
// fixture-user-routes-api as build-all does, then writes
// userRoutesServerTest into the generated API module and runs it, after go
// vet: the generated Go server, wired to the identity runtime (D50) over
// fixture-user-model-db's store, called through the generated Go SDK. It
// runs on SQLite, with the DDL the identity runtime's store tests read, and
// on the Postgres identityServerDatabaseEnv names when it is set, with the
// DDL the build wrote.
func TestUserRoutesServerServesTheSDK(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	paths := testpaths.Local(t)
	outputRoot := t.TempDir()
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	loadDependency := func(name string) (*ir.Schema, error) {
		return loader.LoadService(filepath.Join(tsFixtures, name))
	}
	for _, service := range []string{"fixture-user-model-db", "fixture-user-routes-api"} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		if _, err := Run(schema, cfg, Options{
			OutputRoot:     outputRoot,
			Paths:          paths,
			Naming:         naming.Default(),
			Clock:          clock,
			LoadDependency: loadDependency,
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}

	apiDir := APIDir(outputRoot, "fixture-user-routes-api")
	copyFile := func(from, to string) {
		t.Helper()
		data, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(filepath.Join(SQLDir(outputRoot, "fixture-user-model-db"), "create.sql"), filepath.Join(apiDir, "testdata", "create.sql"))
	// The SQLite DDL is the model's, as a build that lists sqlite writes it,
	// so both dialects hold the role @seedRoles declares (D88), which the
	// identity runtimes' own fixture leaves out.
	userModel, err := loader.LoadService(filepath.Join(tsFixtures, "fixture-user-model-db"))
	if err != nil {
		t.Fatal(err)
	}
	model, err := sqlmigrate.BuildModel(userModel, sqlgen.Options{SchemaName: "fixture-user-model-db"}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	sqliteSQL, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(apiDir, "testdata", SQLiteSubdir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "testdata", SQLiteSubdir, "create.sql"), []byte(sqliteSQL), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "identity_server_test.go"), []byte(userRoutesServerTest), 0o644); err != nil {
		t.Fatal(err)
	}

	// The test reaches the Go SDK and a SQLite driver beside what the API
	// module requires.
	sdkModule := "example.com/schemas/sdk/go/fixture-user-routes-api"
	var out []byte
	for _, args := range [][]string{
		{"mod", "edit", "-require=" + sdkModule + "@v0.0.0-00010101000000-000000000000", "-replace=" + sdkModule + "=../../sdk/go/fixture-user-routes-api", "-require=modernc.org/sqlite@v1.60.1"},
		{"mod", "tidy"},
		{"vet", "./..."},
		{"test", "-count=1", "-v", "./..."},
	} {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		var err error
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s in the generated API module: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	t.Logf("generated API tests:\n%s", out)
	for _, want := range []string{"--- PASS: TestServerOverTheUserModel/sqlite/sessions ", "--- PASS: TestServerOverTheUserModel/sqlite/administration ", "--- PASS: TestServerOverTheUserModel/sqlite/cookies ", "--- PASS: TestServerOverTheUserModel/sqlite/firstUser "} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("the generated API module did not run %q", strings.TrimSpace(strings.TrimPrefix(want, "--- PASS: ")))
		}
	}
	if os.Getenv(identityServerDatabaseEnv) != "" {
		for _, want := range []string{"--- PASS: TestServerOverTheUserModel/postgres/cookies ", "--- PASS: TestServerOverTheUserModel/postgres/firstUser "} {
			if !strings.Contains(string(out), want) {
				t.Fatalf("the generated API module did not run %q on Postgres", strings.TrimSpace(strings.TrimPrefix(want, "--- PASS: ")))
			}
		}
	}
}

// userRoutesServerTest runs in the generated module of
// fixture-user-routes-api. It serves the generated routes over the identity
// runtime's SQLStore, built from fixture-user-model-db's descriptor
// constant, and calls them through the generated Go SDK.
const userRoutesServerTest = `package fixtureuserroutesapi_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"go.uber.org/zap"
	_ "modernc.org/sqlite"

	api "example.com/schemas/api/fixture-user-routes-api"
	sdk "example.com/schemas/sdk/go/fixture-user-routes-api"
	"example.com/schemas/sdk/go/fixture-user-routes-api/namespaces"
	dbtypes "example.com/schemas/types/go/fixture-user-model-db"
	types "example.com/schemas/types/go/fixture-user-routes-api"
)

// config hashes at a low cost, trusts one origin, and writes a cookie
// without Secure, since httptest serves plain HTTP.
const config = ` + "`" + `{"password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}, "trustedOrigins": ["https://app.example.com"], "cookie": {"secure": false}}` + "`" + `

const (
	adminLogin    = "admin@example.com"
	adminPassword = "admin password"
)

// greeter is the project's implementation of greet, the one operation the
// identity runtime does not serve.
type greeter struct{}

func (greeter) Greet(ctx context.Context) (*types.Greeting, error) {
	return &types.Greeting{Message: "Hello, " + api.GetPrincipalName(ctx)}, nil
}

// server is the generated routes over a store on db, as an entrypoint
// mounts them, with an admin who holds the role admin (identity).
type server struct {
	url   string
	store *identity.SQLStore
}

func newServer(t *testing.T, dialect identity.Dialect, db *sql.DB) *server {
	t.Helper()
	s, cfg := newEmptyServer(t, dialect, db)
	ctx := context.Background()
	hash, err := identity.HashPassword(adminPassword, cfg.Argon2Params())
	if err != nil {
		t.Fatal(err)
	}
	admin, err := s.store.CreateUser(ctx, identity.NewUser{Login: adminLogin, Name: "Admin", PasswordHash: hash, At: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	role, err := s.store.CreateRole(ctx, "admin", []string{"identity"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.GrantRole(ctx, admin.ID, role.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	return s
}

// newEmptyServer is the generated routes over a store on db that holds no
// user, and only the roles create.sql seeds.
func newEmptyServer(t *testing.T, dialect identity.Dialect, db *sql.DB) (*server, identity.Config) {
	t.Helper()
	store, err := identity.NewSQLStore(db, dialect, []byte(dbtypes.IdentityDescriptor))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := identity.ParseConfig([]byte(config))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := api.NewIdentity(store, cfg)
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Use(chimiddleware.RequestID)
	if err := api.RegisterRoutes(router, api.Config{
		Logger:          zap.NewNop(),
		Identity:        svc,
		Implementations: api.Implementations{Greeting: greeter{}},
	}); err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(router)
	t.Cleanup(httpServer.Close)
	return &server{url: httpServer.URL, store: store}, cfg
}

func (s *server) client(t *testing.T) *sdk.FixtureUserRoutesApiSDK {
	t.Helper()
	client, err := sdk.New(sdk.SDKConfig{BaseURL: s.url})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// login signs in through the SDK with a bearer session and gives client
// the token.
func login(t *testing.T, client *sdk.FixtureUserRoutesApiSDK, login, password string) types.LoginResult {
	t.Helper()
	result, err := client.AccountNamespace.Login(context.Background(), types.LoginInput{Login: types.ContactEmail(login), Password: types.AuthPassword(password)})
	if err != nil {
		t.Fatalf("login %s: %v", login, err)
	}
	if result.Token == "" {
		t.Fatalf("a bearer login answered no token: %+v", result)
	}
	client.SetToken(result.Token)
	return result
}

func status(err error) int {
	var (
		apiErr          *sdk.APIError
		unauthenticated *sdk.AuthenticationError
		forbidden       *sdk.AuthorizationError
	)
	switch {
	case err == nil:
		return 200
	case errors.As(err, &unauthenticated):
		return unauthenticated.StatusCode
	case errors.As(err, &forbidden):
		return forbidden.StatusCode
	case errors.As(err, &apiErr):
		return apiErr.StatusCode
	}
	return -1
}

func code(err error) string {
	var (
		apiErr          *sdk.APIError
		unauthenticated *sdk.AuthenticationError
		forbidden       *sdk.AuthorizationError
	)
	switch {
	case errors.As(err, &unauthenticated):
		return unauthenticated.Code
	case errors.As(err, &forbidden):
		return forbidden.Code
	case errors.As(err, &apiErr):
		return apiErr.Code
	}
	return ""
}

func expect(t *testing.T, what string, err error, wantStatus int, wantCode string) {
	t.Helper()
	if got := status(err); got != wantStatus || (wantCode != "" && code(err) != wantCode) {
		t.Fatalf("%s: %v (status %d, code %q), want %d %s", what, err, got, code(err), wantStatus, wantCode)
	}
}

// databases open a database of their own holding fixture-user-model-db's
// tables: SQLite always, and the Postgres the environment names when it is
// set.
func databases() map[identity.Dialect]func(*testing.T) *sql.DB {
	open := map[identity.Dialect]func(*testing.T) *sql.DB{identity.SQLite: openSQLite}
	if url := os.Getenv("` + identityServerDatabaseEnv + `"); url != "" {
		open[identity.Postgres] = func(t *testing.T) *sql.DB { return openPostgres(t, url) }
	}
	return open
}

func openSQLite(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "users.sqlite")+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite", "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(ddl)); err != nil {
		t.Fatalf("apply sqlite/create.sql: %v", err)
	}
	return db
}

// openPostgres opens a pool whose search path is a schema of its own that
// holds the build's create.sql, and drops the schema when the test ends.
func openPostgres(t *testing.T, url string) *sql.DB {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	for _, ext := range []string{"pgcrypto", "citext"} {
		if _, err := admin.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS "+ext+" SCHEMA public"); err != nil && !strings.Contains(err.Error(), "23505") {
			t.Fatalf("create %s: %v", ext, err)
		}
	}
	schema := fmt.Sprintf("identity_server_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams["search_path"] = schema + ",public"
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	ddl, err := os.ReadFile(filepath.Join("testdata", "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(ddl)); err != nil {
		t.Fatalf("apply create.sql: %v", err)
	}
	return db
}

func TestServerOverTheUserModel(t *testing.T) {
	open := databases()
	for _, dialect := range []identity.Dialect{identity.SQLite, identity.Postgres} {
		db, ok := open[dialect]
		if !ok {
			continue
		}
		t.Run(string(dialect), func(t *testing.T) {
			t.Run("sessions", func(t *testing.T) { testSessions(t, newServer(t, dialect, db(t))) })
			t.Run("administration", func(t *testing.T) { testAdministration(t, newServer(t, dialect, db(t))) })
			t.Run("apiKeys", func(t *testing.T) { testAPIKeys(t, newServer(t, dialect, db(t))) })
			t.Run("cookies", func(t *testing.T) { testCookies(t, newServer(t, dialect, db(t))) })
			t.Run("firstUser", func(t *testing.T) {
				s, _ := newEmptyServer(t, dialect, db(t))
				testFirstUser(t, s)
			})
		})
	}
}

// testFirstUser: on an empty database, the first registrant is the
// administrator, firstUser's role, active and signed in (D81). The second
// waits until the administrator approves them, and then holds member,
// which create.sql seeded with identity.roles.read (@seedRoles, D88): they
// list the roles at once, a route that permission admits, with no
// administrator's step before.
func testFirstUser(t *testing.T, s *server) {
	ctx := context.Background()
	register := func(login, name string) types.RegisterResult {
		t.Helper()
		result, err := s.client(t).AccountNamespace.Register(ctx, types.RegisterInput{
			Login:    types.ContactEmail(login),
			Name:     types.InputField[types.IdentityName]{Set: true, Value: types.IdentityName(name)},
			Password: types.AuthPassword(login + " password"),
		})
		if err != nil {
			t.Fatalf("register %s: %v", login, err)
		}
		return result
	}
	first := register("first@example.com", "First")
	if first.Pending || first.Token == "" {
		t.Fatalf("the first registrant: %+v, want the administrator, signed in", first)
	}
	admin := s.client(t)
	admin.SetToken(first.Token)
	me, err := admin.AccountNamespace.Me(ctx)
	if err != nil || !slices.ContainsFunc(me.Roles, func(r types.RoleRef) bool { return r.Name == "admin" }) {
		t.Fatalf("the administrator's me: %+v, %v", me, err)
	}

	second := register("second@example.com", "Second")
	if !second.Pending || second.Token != "" {
		t.Fatalf("the second registrant: %+v, want them pending", second)
	}
	approved, err := admin.AccountAdminNamespace.ApproveUser(ctx, second.User.Id.String())
	if err != nil || approved.Pending || len(approved.Roles) != 1 || approved.Roles[0].Name != "member" {
		t.Fatalf("approveUser: %+v, %v", approved, err)
	}
	member := s.client(t)
	login(t, member, "second@example.com", "second@example.com password")
	roles, err := member.AccountAdminNamespace.ListRoles(ctx)
	if err != nil || !slices.ContainsFunc(roles, func(r types.IdentityRole) bool {
		return r.Name == "member" && slices.Equal(r.Permissions, []string{"identity.roles.read"})
	}) {
		t.Fatalf("listRoles as an approved member: %+v, %v (status %d)", roles, err, status(err))
	}
	_, err = member.AccountAdminNamespace.ListUsers(ctx, namespaces.AccountAdminListUsersInput{})
	expect(t, "listUsers, which member's permissions do not admit", err, 403, "forbidden")
}

// testSessions: a user registers and waits for approval, as the fixture's
// @userSessions registers under approval (D81): no token, and a login
// refused as pending until the admin approves them through the SDK. Then
// they sign in with a bearer session holding the default role, read me and
// capabilities, call the project's protected route, change their password
// and sign out, after which the session authenticates no one.
func testSessions(t *testing.T, s *server) {
	ctx := context.Background()
	anonymous := s.client(t)
	_, err := anonymous.GreetingNamespace.Greet(ctx)
	expect(t, "greet without a session", err, 401, "")

	registered, err := anonymous.AccountNamespace.Register(ctx, types.RegisterInput{
		Login:    "Ada@Example.com",
		Name:     types.InputField[types.IdentityName]{Set: true, Value: "Ada"},
		Password: "ada's password",
	})
	if err != nil || !registered.Pending || registered.Token != "" || registered.User.Login != "ada@example.com" || registered.User.Name != "Ada" {
		t.Fatalf("register: %+v, %v", registered, err)
	}
	_, err = s.client(t).AccountNamespace.Login(ctx, types.LoginInput{Login: "ada@example.com", Password: "ada's password"})
	expect(t, "a pending user's login", err, 403, "pending_approval")
	admin := s.client(t)
	login(t, admin, adminLogin, adminPassword)
	pendingOnly := true
	pending, err := admin.AccountAdminNamespace.ListUsers(ctx, namespaces.AccountAdminListUsersInput{Pending: &pendingOnly})
	if err != nil || len(pending) != 1 || pending[0].Id != registered.User.Id || !pending[0].Pending {
		t.Fatalf("listUsers ?pending=true: %+v, %v", pending, err)
	}
	approved, err := admin.AccountAdminNamespace.ApproveUser(ctx, registered.User.Id.String())
	if err != nil || approved.Pending || len(approved.Roles) != 1 || approved.Roles[0].Name != "member" {
		t.Fatalf("approveUser: %+v, %v", approved, err)
	}
	_, err = admin.AccountAdminNamespace.ApproveUser(ctx, registered.User.Id.String())
	expect(t, "approving an approved user", err, 409, "not_pending")

	ada := s.client(t)
	signedIn := login(t, ada, "ada@example.com", "ada's password")
	if signedIn.User.Id != registered.User.Id || time.Time(signedIn.ExpiresAt).Before(time.Now().Add(13*24*time.Hour)) {
		t.Fatalf("login answered %+v, want the registered user for 14 days", signedIn)
	}
	_, err = s.client(t).AccountNamespace.Login(ctx, types.LoginInput{Login: "ada@example.com", Password: "not her password"})
	expect(t, "login with a wrong password", err, 401, "invalid_credentials")

	// member carries identity.roles.read, which create.sql seeds (D88).
	me, err := ada.AccountNamespace.Me(ctx)
	if err != nil || me.User.Id != registered.User.Id || me.User.Name != "Ada" || len(me.Roles) != 1 || me.Roles[0].Name != "member" || !slices.Equal(me.Permissions, []string{"identity.roles.read"}) {
		t.Fatalf("me: %+v, %v", me, err)
	}
	capabilities, err := ada.AccountNamespace.Capabilities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for operation, want := range map[string]bool{
		"GreetingGreetHandler":         true,
		"AccountMeHandler":             true,
		"AccountLoginHandler":          true,
		"AccountAdminListUsersHandler": false,
		"AccountAdminListRolesHandler": true,
		"AccountAdminCreateRoleHandler": false,
		// Session management routes (#656).
		"AccountListSessionsHandler":  true,
		"AccountRevokeSessionHandler": true,
		// The API key routes (D114): her own need a caller alone, and an
		// administrator's need users.read and users.write, which member
		// lacks.
		"AccountCreateApiKeyHandler":          true,
		"AccountListApiKeysHandler":           true,
		"AccountRevokeApiKeyHandler":          true,
		"AccountAdminListUserApiKeysHandler":  false,
		"AccountAdminRevokeUserApiKeyHandler": false,
	} {
		if got, ok := capabilities.Operations[operation]; !ok || got != want {
			t.Errorf("capabilities[%s] = %v (listed %v), want %v", operation, got, ok, want)
		}
	}
	if len(capabilities.Operations) != 27 {
		t.Errorf("capabilities lists %d operations, want 27", len(capabilities.Operations))
	}

	greeting, err := ada.GreetingNamespace.Greet(ctx)
	if err != nil || greeting.Message != "Hello, Ada" {
		t.Fatalf("greet: %+v, %v", greeting, err)
	}

	// A second session of hers ends when she changes her password; the
	// session she changes it with lives on.
	other := s.client(t)
	login(t, other, "ada@example.com", "ada's password")
	changed, err := ada.AccountNamespace.ChangePassword(ctx, types.ChangePasswordInput{Current: "ada's password", Password: "a new password"})
	if err != nil || !changed {
		t.Fatalf("changePassword: %v, %v", changed, err)
	}
	_, err = other.AccountNamespace.Me(ctx)
	expect(t, "me on a session the password change ended", err, 401, "")
	_, err = s.client(t).AccountNamespace.Login(ctx, types.LoginInput{Login: "ada@example.com", Password: "ada's password"})
	expect(t, "login with the old password", err, 401, "invalid_credentials")
	login(t, s.client(t), "ada@example.com", "a new password")

	out, err := ada.AccountNamespace.Logout(ctx)
	if err != nil || !out {
		t.Fatalf("logout: %v, %v", out, err)
	}
	_, err = ada.AccountNamespace.Me(ctx)
	expect(t, "me after logout", err, 401, "")
	_, err = ada.GreetingNamespace.Greet(ctx)
	expect(t, "greet after logout", err, 401, "")
}

// testAdministration: an admin holding identity manages roles and grants;
// a user is admitted to a route by the role they are granted; and no one
// grants a permission they do not hold.
func testAdministration(t *testing.T, s *server) {
	ctx := context.Background()
	admin := s.client(t)
	login(t, admin, adminLogin, adminPassword)

	created, err := admin.AccountAdminNamespace.CreateUser(ctx, types.CreateUserInput{Login: "grace@example.com", Name: types.InputField[types.IdentityName]{Set: true, Value: "Grace"}, Password: "grace's password"})
	if err != nil || created.Login != "grace@example.com" || created.Disabled {
		t.Fatalf("createUser: %+v, %v", created, err)
	}
	grace := s.client(t)
	login(t, grace, "grace@example.com", "grace's password")
	_, err = grace.AccountAdminNamespace.ListUsers(ctx, namespaces.AccountAdminListUsersInput{})
	expect(t, "listUsers without identity.users.read", err, 403, "forbidden")

	reader, err := admin.AccountAdminNamespace.CreateRole(ctx, types.RoleInput{Name: "user reader", Permissions: []string{"identity.users.read"}})
	if err != nil || reader.Name != "user reader" {
		t.Fatalf("createRole: %+v, %v", reader, err)
	}
	granted, err := admin.AccountAdminNamespace.GrantRole(ctx, created.Id.String(), reader.Id.String())
	if err != nil || len(granted.Roles) != 1 || granted.Roles[0].Name != "user reader" {
		t.Fatalf("grantRole: %+v, %v", granted, err)
	}
	users, err := grace.AccountAdminNamespace.ListUsers(ctx, namespaces.AccountAdminListUsersInput{})
	if err != nil || len(users) != 2 {
		t.Fatalf("listUsers with identity.users.read: %+v, %v", users, err)
	}
	capabilities, err := grace.AccountNamespace.Capabilities(ctx)
	if err != nil || !capabilities.Operations["AccountAdminListUsersHandler"] || capabilities.Operations["AccountAdminCreateRoleHandler"] {
		t.Fatalf("capabilities with identity.users.read: %+v, %v", capabilities, err)
	}
	me, err := grace.AccountNamespace.Me(ctx)
	if err != nil || !slices.Equal(me.Permissions, []string{"identity.users.read"}) {
		t.Fatalf("me with the role: %+v, %v", me, err)
	}
	_, err = grace.AccountAdminNamespace.CreateRole(ctx, types.RoleInput{Name: "writer", Permissions: []string{"identity.users.read"}})
	expect(t, "createRole without identity.roles.write", err, 403, "forbidden")

	// The admin holds identity and nothing else, so cannot write a role
	// that grants orders.read.
	_, err = admin.AccountAdminNamespace.CreateRole(ctx, types.RoleInput{Name: "orders", Permissions: []string{"orders.read"}})
	expect(t, "createRole with a permission the admin does not hold", err, 403, "forbidden")
	_, err = admin.AccountAdminNamespace.CreateRole(ctx, types.RoleInput{Name: "bad", Permissions: []string{"not a permission"}})
	expect(t, "createRole with a malformed permission", err, 422, "invalid_permission")

	revoked, err := admin.AccountAdminNamespace.RevokeRole(ctx, created.Id.String(), reader.Id.String())
	if err != nil || len(revoked.Roles) != 0 {
		t.Fatalf("revokeRole: %+v, %v", revoked, err)
	}
	_, err = grace.AccountAdminNamespace.ListUsers(ctx, namespaces.AccountAdminListUsersInput{})
	expect(t, "listUsers once the role is revoked", err, 403, "forbidden")

	deleted, err := admin.AccountAdminNamespace.DeleteRole(ctx, reader.Id.String())
	if err != nil || !deleted {
		t.Fatalf("deleteRole: %v, %v", deleted, err)
	}
	set, err := admin.AccountAdminNamespace.SetUserPassword(ctx, created.Id.String(), types.SetPasswordInput{Password: "reset password"})
	if err != nil || !set {
		t.Fatalf("setUserPassword: %v, %v", set, err)
	}
	_, err = grace.AccountNamespace.Me(ctx)
	expect(t, "me on a session the reset ended", err, 401, "")
	disabled, err := admin.AccountAdminNamespace.DisableUser(ctx, created.Id.String())
	if err != nil || !disabled.Disabled {
		t.Fatalf("disableUser: %+v, %v", disabled, err)
	}
	_, err = s.client(t).AccountNamespace.Login(ctx, types.LoginInput{Login: "grace@example.com", Password: "reset password"})
	expect(t, "a disabled user's login", err, 401, "invalid_credentials")
}

// testAPIKeys: a session makes an API key (D114) with a subset of its
// user's permissions, and one with none. The key calls as its user, holding
// what it names, and acts on no account of its own; the list never holds a
// token; its user and an administrator revoke it, and a revoked key is the
// 401 of any unknown token.
func testAPIKeys(t *testing.T, s *server) {
	ctx := context.Background()
	admin := s.client(t)
	login(t, admin, adminLogin, adminPassword)
	adminUser, err := admin.AccountNamespace.Me(ctx)
	if err != nil {
		t.Fatal(err)
	}
	adminID := adminUser.User.Id.String()
	named := func(permissions ...string) types.InputField[[]string] {
		return types.InputField[[]string]{Set: true, Value: permissions}
	}

	// A key names only what its user holds: the admin holds identity and
	// not orders.read.
	_, err = admin.AccountNamespace.CreateApiKey(ctx, types.CreateApiKeyInput{Name: "orders", Permissions: named("orders.read")})
	expect(t, "createApiKey with a permission the admin does not hold", err, 403, "forbidden")
	_, err = admin.AccountNamespace.CreateApiKey(ctx, types.CreateApiKeyInput{Name: "bad", Permissions: named("not a permission")})
	expect(t, "createApiKey with a malformed permission", err, 422, "invalid_permission")
	made, err := admin.AccountNamespace.CreateApiKey(ctx, types.CreateApiKeyInput{
		Name:             "  triage agent ",
		ExpiresInSeconds: types.InputField[types.GenericInt64]{Set: true, Value: 3600},
		Permissions:      named("identity.users.read"),
	})
	if err != nil || !strings.HasPrefix(made.Token, "key_") || len(made.Token) != 47 || made.Name != "triage agent" ||
		!slices.Equal(made.Permissions, []string{"identity.users.read"}) || time.Time(made.ExpiresAt).Sub(time.Time(made.CreatedAt)) != time.Hour {
		t.Fatalf("createApiKey: %+v, %v", made, err)
	}
	whole, err := admin.AccountNamespace.CreateApiKey(ctx, types.CreateApiKeyInput{Name: "everything"})
	if err != nil || whole.Permissions != nil || time.Time(whole.ExpiresAt).Before(time.Now().Add(364*24*time.Hour)) {
		t.Fatalf("createApiKey without permissions: %+v, %v", whole, err)
	}

	// The key calls as its user, holding the permissions it names.
	agent := s.client(t)
	agent.SetToken(made.Token)
	greeting, err := agent.GreetingNamespace.Greet(ctx)
	if err != nil || greeting.Message != "Hello, Admin" {
		t.Fatalf("greet with a key: %+v, %v", greeting, err)
	}
	me, err := agent.AccountNamespace.Me(ctx)
	if err != nil || me.User.Login != adminLogin || !slices.Equal(me.Permissions, []string{"identity.users.read"}) {
		t.Fatalf("me with a key: %+v, %v", me, err)
	}
	users, err := agent.AccountAdminNamespace.ListUsers(ctx, namespaces.AccountAdminListUsersInput{})
	if err != nil || len(users) != 1 {
		t.Fatalf("listUsers with a key naming identity.users.read: %+v, %v", users, err)
	}
	_, err = agent.AccountAdminNamespace.CreateRole(ctx, types.RoleInput{Name: "reader", Permissions: []string{"identity.users.read"}})
	expect(t, "createRole with a key that does not name identity.roles.write", err, 403, "forbidden")
	capabilities, err := agent.AccountNamespace.Capabilities(ctx)
	if err != nil || !capabilities.Operations["AccountAdminListUserApiKeysHandler"] || capabilities.Operations["AccountAdminRevokeUserApiKeyHandler"] {
		t.Fatalf("capabilities with a key naming identity.users.read: %+v, %v", capabilities, err)
	}
	everything := s.client(t)
	everything.SetToken(whole.Token)
	me, err = everything.AccountNamespace.Me(ctx)
	if err != nil || !slices.Equal(me.Permissions, []string{"identity"}) {
		t.Fatalf("me with a key that names no permission: %+v, %v", me, err)
	}

	// A key does not act on its own account, so a leaked one makes no key,
	// revokes none, signs no one out and changes no password.
	_, err = agent.AccountNamespace.CreateApiKey(ctx, types.CreateApiKeyInput{Name: "another"})
	expect(t, "createApiKey with a key", err, 403, "forbidden")
	_, err = agent.AccountNamespace.ListApiKeys(ctx)
	expect(t, "listApiKeys with a key", err, 403, "forbidden")
	_, err = agent.AccountNamespace.RevokeApiKey(ctx, whole.Id.String())
	expect(t, "revokeApiKey with a key", err, 403, "forbidden")
	_, err = agent.AccountNamespace.Logout(ctx)
	expect(t, "logout with a key", err, 403, "forbidden")
	_, err = agent.AccountNamespace.ListSessions(ctx)
	expect(t, "listSessions with a key", err, 403, "forbidden")
	_, err = agent.AccountNamespace.RevokeSession(ctx, whole.Id.String())
	expect(t, "revokeSession with a key", err, 403, "forbidden")
	_, err = everything.AccountNamespace.ChangePassword(ctx, types.ChangePasswordInput{Current: adminPassword, Password: "a new password"})
	expect(t, "changePassword with a key", err, 403, "forbidden")

	// The list holds both keys, each used, and the SDK's type has no token.
	listed, err := admin.AccountNamespace.ListApiKeys(ctx)
	if err != nil || len(listed) != 2 {
		t.Fatalf("listApiKeys: %+v, %v", listed, err)
	}
	for _, key := range listed {
		if key.Id != made.Id && key.Id != whole.Id {
			t.Fatalf("listApiKeys holds a key no one made: %+v", key)
		}
	}
	ofUser, err := admin.AccountAdminNamespace.ListUserApiKeys(ctx, adminID)
	if err != nil || len(ofUser) != 2 {
		t.Fatalf("listUserApiKeys: %+v, %v", ofUser, err)
	}

	// An administrator revokes a user's key and the user their own.
	revoked, err := admin.AccountAdminNamespace.RevokeUserApiKey(ctx, adminID, whole.Id.String())
	if err != nil || !revoked {
		t.Fatalf("revokeUserApiKey: %v, %v", revoked, err)
	}
	_, err = everything.GreetingNamespace.Greet(ctx)
	expect(t, "greet with a key an administrator revoked", err, 401, "")
	revoked, err = admin.AccountNamespace.RevokeApiKey(ctx, made.Id.String())
	if err != nil || !revoked {
		t.Fatalf("revokeApiKey: %v, %v", revoked, err)
	}
	_, err = agent.GreetingNamespace.Greet(ctx)
	expect(t, "greet with a revoked key", err, 401, "")
	_, err = admin.AccountNamespace.RevokeApiKey(ctx, made.Id.String())
	expect(t, "revoking a revoked key", err, 404, "not_found")
	listed, err = admin.AccountNamespace.ListApiKeys(ctx)
	if err != nil || len(listed) != 0 {
		t.Fatalf("listApiKeys once both are revoked: %+v, %v", listed, err)
	}
	// The session that made them lives on.
	if _, err := admin.AccountNamespace.Me(ctx); err != nil {
		t.Fatalf("me on the session that made the keys: %v", err)
	}
}

// testCookies: over plain HTTP, a cookie login sets the session cookie and
// answers no token; a cross-origin cookie login, and a cross-origin cookie
// request that changes state, are refused 403 cross_origin; a trusted
// origin's preflight and request get the credentialed CORS headers.
func testCookies(t *testing.T, s *server) {
	post := func(path, body string, headers ...string) *http.Response {
		t.Helper()
		request, err := http.NewRequest(http.MethodPost, s.url+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		for i := 0; i+1 < len(headers); i += 2 {
			request.Header.Set(headers[i], headers[i+1])
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return response
	}
	credentials := ` + "`" + `{"login": "admin@example.com", "password": "admin password", "session": "cookie"}` + "`" + `

	refused := post("/api/auth/login", credentials, "Origin", "https://evil.example.com", "Sec-Fetch-Site", "cross-site")
	if refused.StatusCode != http.StatusForbidden || len(refused.Cookies()) != 0 {
		t.Fatalf("a cross-site cookie login answered %d with %v", refused.StatusCode, refused.Cookies())
	}

	signedIn := post("/api/auth/login", credentials, "Sec-Fetch-Site", "same-origin")
	if signedIn.StatusCode != http.StatusOK || len(signedIn.Cookies()) != 1 {
		t.Fatalf("a same-origin cookie login answered %d with %v", signedIn.StatusCode, signedIn.Cookies())
	}
	cookie := signedIn.Cookies()[0]
	if cookie.Name != identity.PlainCookieName || cookie.Secure || !cookie.HttpOnly || cookie.Value == "" {
		t.Fatalf("the session cookie is %s", cookie)
	}
	withCookie := "session=" + cookie.Value

	request, _ := http.NewRequest(http.MethodGet, s.url+"/api/auth/me", nil)
	request.Header.Set("Cookie", withCookie)
	me, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = me.Body.Close()
	if me.StatusCode != http.StatusOK {
		t.Fatalf("me with the cookie answered %d", me.StatusCode)
	}

	if out := post("/api/auth/logout", "", "Cookie", withCookie, "Origin", "https://evil.example.com", "Sec-Fetch-Site", "cross-site"); out.StatusCode != http.StatusForbidden {
		t.Fatalf("a cross-site cookie logout answered %d", out.StatusCode)
	}

	preflight, _ := http.NewRequest(http.MethodOptions, s.url+"/api/auth/logout", nil)
	preflight.Header.Set("Origin", "https://app.example.com")
	preflight.Header.Set("Access-Control-Request-Method", "POST")
	answer, err := http.DefaultClient.Do(preflight)
	if err != nil {
		t.Fatal(err)
	}
	_ = answer.Body.Close()
	if answer.StatusCode != http.StatusNoContent || answer.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" || answer.Header.Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("a trusted origin's preflight answered %d with %v", answer.StatusCode, answer.Header)
	}

	out := post("/api/auth/logout", "", "Cookie", withCookie, "Origin", "https://app.example.com", "Sec-Fetch-Site", "cross-site")
	if out.StatusCode != http.StatusOK || out.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Fatalf("a trusted origin's cookie logout answered %d with %v", out.StatusCode, out.Header)
	}
	if cleared := out.Cookies(); len(cleared) != 1 || cleared[0].MaxAge >= 0 {
		t.Fatalf("logout's cookies = %v, want the clear", cleared)
	}
	request, _ = http.NewRequest(http.MethodGet, s.url+"/api/auth/me", nil)
	request.Header.Set("Cookie", withCookie)
	after, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = after.Body.Close()
	if after.StatusCode != http.StatusUnauthorized {
		t.Fatalf("me with the cookie after logout answered %d", after.StatusCode)
	}
}
`
