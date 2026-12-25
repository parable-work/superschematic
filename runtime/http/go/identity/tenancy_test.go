package identity_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	superscalar "github.com/parable-work/superscalar/go"
	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

const tenantSQLiteDDL = `
CREATE TABLE workspace (
	id TEXT PRIMARY KEY,
	host_domain TEXT NOT NULL UNIQUE
);

CREATE TABLE account (
	id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4))) || '-' || lower(hex(randomblob(2))) || '-4' || substr(lower(hex(randomblob(2))),2) || '-' || substr('89ab',abs(random()) % 4 + 1, 1) || substr(lower(hex(randomblob(2))),2) || '-' || lower(hex(randomblob(6)))),
	email TEXT NOT NULL UNIQUE COLLATE NOCASE,
	display_name TEXT NOT NULL
);

CREATE TABLE session (
	id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4))) || '-' || lower(hex(randomblob(2))) || '-4' || substr(lower(hex(randomblob(2))),2) || '-' || substr('89ab',abs(random()) % 4 + 1, 1) || substr(lower(hex(randomblob(2))),2) || '-' || lower(hex(randomblob(6)))),
	user_id TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
	token_hash TEXT NOT NULL UNIQUE,
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	last_seen_at TEXT,
	revoked_at TEXT
);

CREATE TABLE user_credential (
	id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4))) || '-' || lower(hex(randomblob(2))) || '-4' || substr(lower(hex(randomblob(2))),2) || '-' || substr('89ab',abs(random()) % 4 + 1, 1) || substr(lower(hex(randomblob(2))),2) || '-' || lower(hex(randomblob(6)))),
	user_id TEXT NOT NULL UNIQUE REFERENCES account(id) ON DELETE CASCADE,
	password_hash TEXT NOT NULL,
	password_changed_at TEXT NOT NULL,
	disabled_at TEXT,
	pending_at TEXT
);

CREATE TABLE user_api_key (
	id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4))) || '-' || lower(hex(randomblob(2))) || '-4' || substr(lower(hex(randomblob(2))),2) || '-' || substr('89ab',abs(random()) % 4 + 1, 1) || substr(lower(hex(randomblob(2))),2) || '-' || lower(hex(randomblob(6)))),
	user_id TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	token_hash TEXT NOT NULL UNIQUE,
	token_hint TEXT,
	permissions TEXT,
	allowed_origins TEXT,
	allowed_addresses TEXT,
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	last_used_at TEXT,
	revoked_at TEXT
);

CREATE TABLE role (
	id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4))) || '-' || lower(hex(randomblob(2))) || '-4' || substr(lower(hex(randomblob(2))),2) || '-' || substr('89ab',abs(random()) % 4 + 1, 1) || substr(lower(hex(randomblob(2))),2) || '-' || lower(hex(randomblob(6)))),
	name TEXT NOT NULL UNIQUE,
	permissions TEXT NOT NULL
);

CREATE TABLE user_role_grant (
	id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4))) || '-' || lower(hex(randomblob(2))) || '-4' || substr(lower(hex(randomblob(2))),2) || '-' || substr('89ab',abs(random()) % 4 + 1, 1) || substr(lower(hex(randomblob(2))),2) || '-' || lower(hex(randomblob(6)))),
	tenant_id TEXT NOT NULL REFERENCES workspace(id) ON DELETE CASCADE,
	user_id TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
	role_id TEXT NOT NULL REFERENCES role(id) ON DELETE CASCADE,
	granted_at TEXT NOT NULL,
	UNIQUE(tenant_id, user_id, role_id)
);

CREATE TABLE workspace_member (
	id TEXT PRIMARY KEY,
	tenant_id TEXT NOT NULL REFERENCES workspace(id) ON DELETE CASCADE,
	user_id TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
	created_at TEXT NOT NULL,
	revoked_at TEXT,
	UNIQUE(tenant_id, user_id)
);
`

const tenantDescriptorJSON = `{
  "version": 1,
  "user": {
    "type": "Account",
    "table": "account",
    "columns": {
      "key": "id",
      "login": "email",
      "name": "display_name"
    },
    "keyScalar": "Identity.UUID",
    "loginScalar": "Contact.Email",
    "nameScalar": "string"
  },
  "session": {
    "table": "session",
    "columns": {
      "id": "id",
      "user": "user_id",
      "tokenHash": "token_hash",
      "createdAt": "created_at",
      "expiresAt": "expires_at",
      "lastSeenAt": "last_seen_at",
      "revokedAt": "revoked_at"
    }
  },
  "credential": {
    "table": "user_credential",
    "columns": {
      "id": "id",
      "user": "user_id",
      "passwordHash": "password_hash",
      "passwordChangedAt": "password_changed_at",
      "disabledAt": "disabled_at",
      "pendingAt": "pending_at"
    }
  },
  "apiKey": {
    "table": "user_api_key",
    "columns": {
      "id": "id",
      "user": "user_id",
      "name": "name",
      "tokenHash": "token_hash",
      "tokenHint": "token_hint",
      "permissions": "permissions",
      "allowedOrigins": "allowed_origins",
      "allowedAddresses": "allowed_addresses",
      "createdAt": "created_at",
      "expiresAt": "expires_at",
      "lastUsedAt": "last_used_at",
      "revokedAt": "revoked_at"
    }
  },
  "role": {
    "type": "Role",
    "table": "role",
    "columns": {
      "key": "id",
      "name": "name",
      "permissions": "permissions"
    },
    "keyScalar": "Identity.UUID"
  },
  "roleGrant": {
    "table": "user_role_grant",
    "columns": {
      "id": "id",
      "user": "user_id",
      "role": "role_id",
      "grantedAt": "granted_at",
      "tenant": "tenant_id"
    }
  },
  "tenancy": {
    "tenantTable": "workspace",
    "tenantKey": "id",
    "hostColumn": "host_domain",
    "members": {
      "table": "workspace_member",
      "columns": {
        "id": "id",
        "tenant": "tenant_id",
        "user": "user_id",
        "createdAt": "created_at",
        "revokedAt": "revoked_at"
      }
    }
  }
}`

func openTenantSQLite(t *testing.T, options ...identity.Option) (*sql.DB, *identity.SQLStore, *identity.Service) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "tenant_identity.sqlite")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.Exec(tenantSQLiteDDL)
	require.NoError(t, err)

	store, err := identity.NewSQLStore(db, identity.SQLite, []byte(tenantDescriptorJSON))
	require.NoError(t, err)

	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	mem, iter, par := uint32(1024), uint32(1), uint32(1)
	svc, err := identity.New(store, identity.Config{
		Password: identity.PasswordConfig{
			Argon2: identity.Argon2Config{
				MemoryKiB:   &mem,
				Iterations:  &iter,
				Parallelism: &par,
			},
		},
	}, append([]identity.Option{identity.WithClock(func() time.Time { return now }), identity.WithAPIKeys()}, options...)...)
	require.NoError(t, err)

	return db, store, svc
}

func TestParseDescriptor_Tenancy(t *testing.T) {
	desc, err := identity.ParseDescriptor([]byte(tenantDescriptorJSON))
	require.NoError(t, err)
	require.NotNil(t, desc.Tenancy)
	assert.Equal(t, "workspace", desc.Tenancy.TenantTable)
	assert.Equal(t, "id", desc.Tenancy.TenantKey)
	assert.Equal(t, "host_domain", desc.Tenancy.HostColumn)
	require.NotNil(t, desc.Tenancy.Members)
	assert.Equal(t, "workspace_member", desc.Tenancy.Members.Table)
	assert.Equal(t, "tenant_id", desc.Tenancy.Members.Columns.Tenant)
	assert.Equal(t, "tenant_id", desc.RoleGrant.Columns.Tenant)

	// Explicit empty tenant column is rejected.
	var bad map[string]any
	require.NoError(t, json.Unmarshal([]byte(tenantDescriptorJSON), &bad))
	bad["roleGrant"].(map[string]any)["columns"].(map[string]any)["tenant"] = ""
	badBytes, err := json.Marshal(bad)
	require.NoError(t, err)
	_, err = identity.ParseDescriptor(badBytes)
	require.Error(t, err)
}

func TestTenancy_PerTenantRolesAndMembershipRevocation(t *testing.T) {
	db, store, svc := openTenantSQLite(t)
	ctx := context.Background()

	const (
		tenantAlphaID = "11111111-1111-4111-8111-111111111111"
		tenantBetaID  = "22222222-2222-4222-8222-222222222222"
	)

	// Seed two workspaces.
	_, err := db.Exec(`INSERT INTO workspace (id, host_domain) VALUES (?, ?), (?, ?)`,
		tenantAlphaID, "alpha.example.com",
		tenantBetaID, "beta.example.com",
	)
	require.NoError(t, err)

	// Verify host and key resolution on SQLStore.
	resolvedID, found, err := store.ResolveTenantByHost(ctx, "ALPHA.EXAMPLE.COM")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, tenantAlphaID, resolvedID)

	_, found, err = store.ResolveTenantByHost(ctx, "unknown.example.com")
	require.NoError(t, err)
	assert.False(t, found)

	resolvedKey, found, err := store.ResolveTenantByKey(ctx, tenantBetaID)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, tenantBetaID, resolvedKey)

	// Create roles (shared role definitions) and one global user.
	adminRole, err := store.CreateRole(ctx, "admin", []string{"items.read", "items.write"})
	require.NoError(t, err)
	viewerRole, err := store.CreateRole(ctx, "viewer", []string{"items.read"})
	require.NoError(t, err)

	hash, err := identity.HashPassword("correct-horse-battery-staple", svc.Config().Argon2Params())
	require.NoError(t, err)
	alice, err := store.CreateUser(ctx, identity.NewUser{
		Login:        "alice@example.com",
		Name:         "Alice",
		PasswordHash: hash,
		At:           at(0),
	})
	require.NoError(t, err)

	// Convert Alice's wire UUID to DB hyphenated form for workspace_member inserts.
	aliceUUID, err := superscalar.ParseUUID(alice.ID)
	require.NoError(t, err)
	aliceDBID := aliceUUID.ToUUID().String()

	// Add Alice as an active member of both workspaces.
	_, err = db.Exec(`INSERT INTO workspace_member (id, tenant_id, user_id, created_at) VALUES (?, ?, ?, ?), (?, ?, ?, ?)`,
		"m-alpha", tenantAlphaID, aliceDBID, at(0).Format(identity.SQLiteTimeLayout),
		"m-beta", tenantBetaID, aliceDBID, at(0).Format(identity.SQLiteTimeLayout),
	)
	require.NoError(t, err)

	ctxAlpha := tenancy.WithContext(ctx, tenancy.NewForTest(tenantAlphaID, "alpha.example.com"))
	ctxBeta := tenancy.WithContext(ctx, tenancy.NewForTest(tenantBetaID, "beta.example.com"))

	// Without tenant context, tenant-scoped UserRoles and GrantRole fail closed.
	_, err = store.UserRoles(ctx, alice.ID)
	require.ErrorIs(t, err, identity.ErrMissingTenant)
	err = store.GrantRole(ctx, alice.ID, adminRole.ID, at(0))
	require.ErrorIs(t, err, identity.ErrMissingTenant)

	// Grant admin in Workspace Alpha and viewer in Workspace Beta.
	require.NoError(t, store.GrantRole(ctxAlpha, alice.ID, adminRole.ID, at(0)))
	require.NoError(t, store.GrantRole(ctxBeta, alice.ID, viewerRole.ID, at(0)))

	// Single global sign-in produces one session token usable across workspaces.
	issued, err := svc.Login(ctx, identity.LoginInput{
		Login:    "alice@example.com",
		Password: "correct-horse-battery-staple",
		Session:  identity.TransportBearer,
	})
	require.NoError(t, err)
	require.NotNil(t, issued.Result.Token)
	token := *issued.Result.Token

	// Build an HTTP chain: tenancy.Middleware(ModeHost) -> identity.Service.Middleware -> /me
	tenantMW := tenancy.Middleware(tenancy.MiddlewareConfig{
		Mode:       tenancy.ModeHost,
		LookupHost: store.ResolveTenantByHost,
	})
	meHandler, ok := svc.Handler("me")
	require.True(t, ok)
	chain := tenantMW(svc.Middleware(meHandler))

	callMe := func(host string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://"+host+"/api/auth/me", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		chain.ServeHTTP(rec, req)
		return rec
	}

	// Authenticating under Workspace Alpha yields admin permissions.
	recAlpha := callMe("alpha.example.com")
	require.Equal(t, http.StatusOK, recAlpha.Code)
	var envAlpha struct {
		Data identity.CurrentUser `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recAlpha.Body.Bytes(), &envAlpha))
	assert.Equal(t, []string{"items.read", "items.write"}, envAlpha.Data.Permissions)
	require.Len(t, envAlpha.Data.Roles, 1)
	assert.Equal(t, "admin", envAlpha.Data.Roles[0].Name)

	// Authenticating under Workspace Beta with the SAME token yields viewer permissions.
	recBeta := callMe("beta.example.com")
	require.Equal(t, http.StatusOK, recBeta.Code)
	var envBeta struct {
		Data identity.CurrentUser `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recBeta.Body.Bytes(), &envBeta))
	assert.Equal(t, []string{"items.read"}, envBeta.Data.Permissions)
	require.Len(t, envBeta.Data.Roles, 1)
	assert.Equal(t, "viewer", envBeta.Data.Roles[0].Name)

	// Create an API key for Alice and confirm API key auth enforces tenant roles & membership too.
	principalAlpha, err := svc.AuthenticateToken(ctxAlpha, token, identity.TransportBearer)
	require.NoError(t, err)
	createdKey, err := svc.CreateAPIKey(ctxAlpha, principalAlpha, identity.CreateAPIKeyInput{Name: "ci-key"})
	require.NoError(t, err)

	keyPrincipalBeta, err := svc.AuthenticateToken(ctxBeta, createdKey.Token, identity.TransportBearer)
	require.NoError(t, err)
	assert.Equal(t, []string{"items.read"}, keyPrincipalBeta.Permissions)

	// Revoke Workspace Alpha membership: Alpha immediately fails with 403 forbidden
	// (ErrTenantAccessDenied), while Beta continues succeeding with the same session!
	_, err = db.Exec(`UPDATE workspace_member SET revoked_at = ? WHERE tenant_id = ? AND user_id = ?`,
		at(time.Minute).Format(identity.SQLiteTimeLayout), tenantAlphaID, aliceDBID)
	require.NoError(t, err)

	_, err = svc.AuthenticateToken(ctxAlpha, token, identity.TransportBearer)
	require.ErrorIs(t, err, identity.ErrTenantAccessDenied)

	_, err = svc.AuthenticateToken(ctxAlpha, createdKey.Token, identity.TransportBearer)
	require.ErrorIs(t, err, identity.ErrTenantAccessDenied)

	recAlphaRevoked := callMe("alpha.example.com")
	assert.Equal(t, http.StatusForbidden, recAlphaRevoked.Code)
	var problemBody map[string]any
	require.NoError(t, json.Unmarshal(recAlphaRevoked.Body.Bytes(), &problemBody))
	assert.Equal(t, identity.CodeForbidden, problemBody["code"])
	assert.Empty(t, recAlphaRevoked.Header().Get("Set-Cookie"), "revoked workspace must not clear global session cookie")

	// Workspace Beta still succeeds with the exact same session token!
	recBetaStillOK := callMe("beta.example.com")
	assert.Equal(t, http.StatusOK, recBetaStillOK.Code)

	// Verify cookie session is also not cleared on tenant refusal.
	cookieIssued, err := svc.Login(ctx, identity.LoginInput{
		Login:    "alice@example.com",
		Password: "correct-horse-battery-staple",
		Session:  identity.TransportCookie,
	})
	require.NoError(t, err)
	cookieReq := httptest.NewRequest(http.MethodGet, "https://alpha.example.com/api/auth/me", nil)
	cookieReq.AddCookie(&http.Cookie{Name: svc.Config().CookieName(), Value: cookieIssued.Token})
	cookieRec := httptest.NewRecorder()
	chain.ServeHTTP(cookieRec, cookieReq)
	assert.Equal(t, http.StatusForbidden, cookieRec.Code)
	assert.Empty(t, cookieRec.Header().Get("Set-Cookie"))

	cookieReqBeta := httptest.NewRequest(http.MethodGet, "https://beta.example.com/api/auth/me", nil)
	cookieReqBeta.AddCookie(&http.Cookie{Name: svc.Config().CookieName(), Value: cookieIssued.Token})
	cookieRecBeta := httptest.NewRecorder()
	chain.ServeHTTP(cookieRecBeta, cookieReqBeta)
	assert.Equal(t, http.StatusOK, cookieRecBeta.Code)

	// Revoking a role in Tenant Alpha leaves Tenant Beta's grant untouched.
	require.NoError(t, store.RevokeRole(ctxAlpha, alice.ID, adminRole.ID))
	rolesAlpha, err := store.UserRoles(ctxAlpha, alice.ID)
	require.NoError(t, err)
	assert.Empty(t, rolesAlpha)
	rolesBeta, err := store.UserRoles(ctxBeta, alice.ID)
	require.NoError(t, err)
	require.Len(t, rolesBeta, 1)
	assert.Equal(t, "viewer", rolesBeta[0].Name)
}

// TestTenancy_FirstAdministratorIsAMember: the registration that makes a
// tenant's first administrator makes them a member of it, and no other
// registration writes a membership.
func TestTenancy_FirstAdministratorIsAMember(t *testing.T) {
	db, _, svc := openTenantSQLite(t, identity.WithRegistration(identity.Registration{
		Approval:  true,
		FirstUser: &identity.FirstUser{Role: "admin", Permissions: []string{"identity"}},
	}))
	_, err := db.Exec(`INSERT INTO workspace (id, host_domain) VALUES ('alpha', 'alpha.app.test'), ('beta', 'beta.app.test')`)
	require.NoError(t, err)
	inTenant := func(id string) context.Context {
		return tenancy.WithContext(context.Background(), tenancy.NewForTest(id, id+".app.test"))
	}
	register := func(tenant, login string) identity.Registered {
		t.Helper()
		out, err := svc.Register(inTenant(tenant), identity.RegisterInput{Login: login, Name: "A User", Password: "a strong password", Session: "bearer"})
		require.NoError(t, err)
		return out
	}

	ada := register("alpha", "ada@example.com")
	require.NotNil(t, ada.Issued, "the first administrator is signed in")
	principal, err := svc.AuthenticateToken(inTenant("alpha"), ada.Issued.Token, identity.TransportBearer)
	require.NoError(t, err)
	assert.Equal(t, []string{"identity"}, principal.Permissions)
	assert.False(t, principal.Guest)
	_, err = svc.AuthenticateToken(inTenant("beta"), ada.Issued.Token, identity.TransportBearer)
	require.ErrorIs(t, err, identity.ErrTenantAccessDenied)

	assert.True(t, register("alpha", "bob@example.com").Pending)
	register("beta", "cy@example.com")

	rows, err := db.Query(`SELECT m.tenant_id, a.email FROM workspace_member m JOIN account a ON a.id = m.user_id WHERE m.revoked_at IS NULL ORDER BY 1`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var tenant, login string
		require.NoError(t, rows.Scan(&tenant, &login))
		got = append(got, tenant+" "+login)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"alpha ada@example.com", "beta cy@example.com"}, got)
}
