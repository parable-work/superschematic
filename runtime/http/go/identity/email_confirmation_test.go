package identity_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

// A login that is an email address is its user's email channel identity
// (#815): the store writes it with the user, a sign-in writes it for a user
// who has none, and the email confirmation routes send and check a code on
// it through the notifier's verification functions.

// channelIdentityDDL is the @channelIdentities table as the sql generator
// writes the fields the loader fills, in each dialect.
var channelIdentityDDL = map[identity.Dialect]string{
	identity.Postgres: `CREATE TABLE channel_identity (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  kind TEXT NOT NULL,
  address TEXT NOT NULL,
  principal_kind TEXT DEFAULT 'user' NOT NULL,
  principal_table TEXT,
  principal UUID NOT NULL,
  trust TEXT DEFAULT 'unverified' NOT NULL,
  verified_at TIMESTAMPTZ,
  code_hash TEXT,
  code_purpose TEXT,
  code_expires_at TIMESTAMPTZ,
  code_attempts BIGINT DEFAULT 0 NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  revoked_at TIMESTAMPTZ,
  opted_out_at TIMESTAMPTZ,
  login_owned BOOLEAN DEFAULT false NOT NULL
)`,
	identity.SQLite: `CREATE TABLE "channel_identity" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL PRIMARY KEY,
  "kind" TEXT NOT NULL,
  "address" TEXT NOT NULL,
  "principal_kind" TEXT DEFAULT 'user' NOT NULL,
  "principal_table" TEXT,
  "principal" TEXT NOT NULL,
  "trust" TEXT DEFAULT 'unverified' NOT NULL,
  "verified_at" TEXT,
  "code_hash" TEXT,
  "code_purpose" TEXT,
  "code_expires_at" TEXT,
  "code_attempts" INTEGER DEFAULT 0 NOT NULL,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "revoked_at" TEXT,
  "opted_out_at" TEXT,
  "login_owned" INTEGER DEFAULT 0 NOT NULL
)`,
}

// withChannelIdentities adds the channel identity table to db and answers
// the fixture's descriptor naming it, as identitydesc writes it for a
// schema with an email login, a UUID key and a @channelIdentities table.
func withChannelIdentities(t *testing.T, db testDB) []byte {
	t.Helper()
	if _, err := db.db.Exec(channelIdentityDDL[db.dialect]); err != nil {
		t.Fatalf("create channel_identity: %v", err)
	}
	return descriptorJSON(t, func(d map[string]any) {
		d["channelIdentity"] = map[string]any{
			"table": "channel_identity",
			"columns": map[string]any{
				"id": "id", "kind": "kind", "address": "address", "principalKind": "principal_kind", "principal": "principal",
				"trust": "trust", "verifiedAt": "verified_at", "createdAt": "created_at", "revokedAt": "revoked_at",
				"loginOwned": "login_owned",
			},
		}
	})
}

// identityRow is a channel identity row as a test reads it.
type identityRow struct {
	kind, address, principalKind, trust string
	verified, revoked, loginOwned       bool
}

// identityRows are the live and revoked email identities of address.
func identityRows(t *testing.T, db testDB, address string) []identityRow {
	t.Helper()
	query := `SELECT kind, address, principal_kind, trust, verified_at IS NOT NULL, revoked_at IS NOT NULL, login_owned FROM channel_identity WHERE address = ? ORDER BY created_at`
	if db.dialect == identity.Postgres {
		query = strings.Replace(query, "?", "$1", 1)
	}
	rows, err := db.db.Query(query, address)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []identityRow
	for rows.Next() {
		var r identityRow
		if err := rows.Scan(&r.kind, &r.address, &r.principalKind, &r.trust, &r.verified, &r.revoked, &r.loginOwned); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// principalDB returns the database-form principal UUID of the first identity row for address.
func principalDB(t *testing.T, db testDB, address string) string {
	t.Helper()
	query := `SELECT CAST(principal AS TEXT) FROM channel_identity WHERE address = ? LIMIT 1`
	if db.dialect == identity.Postgres {
		query = strings.Replace(query, "?", "$1", 1)
	}
	var p string
	if err := db.db.QueryRow(query, address).Scan(&p); err != nil {
		t.Fatalf("principal of %s: %v", address, err)
	}
	return p
}

// execOn runs a statement written with ? placeholders on db.
func execOn(t *testing.T, db testDB, query string, args ...any) {
	t.Helper()
	if db.dialect == identity.Postgres {
		for i := 1; strings.Contains(query, "?"); i++ {
			query = strings.Replace(query, "?", "$"+strconv.Itoa(i), 1)
		}
	}
	if _, err := db.db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// TestLoginIdentityStore (#815): CreateUser writes the login's email
// identity, unverified or entered, in its transaction; LoginIdentity finds
// it, and writes one for a user who has none; a store whose descriptor
// names no channel identity table keeps none.
func TestLoginIdentityStore(t *testing.T) {
	ctx := context.Background()
	for _, db := range databases(t) {
		t.Run(string(db.dialect), func(t *testing.T) {
			plain, err := identity.NewSQLStore(db.db, db.dialect, descriptorJSON(t, nil))
			if err != nil {
				t.Fatal(err)
			}
			if plain.HasLoginIdentities() {
				t.Fatal("a descriptor with no channelIdentity keeps login identities")
			}
			store, err := identity.NewSQLStore(db.db, db.dialect, withChannelIdentities(t, db))
			if err != nil {
				t.Fatal(err)
			}
			if !store.HasLoginIdentities() {
				t.Fatal("a descriptor with channelIdentity keeps no login identities")
			}
			if got, err := plain.LoginIdentity(ctx, mustCreateUser(t, plain, "plain@example.com", "Plain").ID, identity.TrustUnverified, at(0)); err != nil || got != nil {
				t.Fatalf("a plain store's LoginIdentity = %+v, %v", got, err)
			}
			if rows := identityRows(t, db, "plain@example.com"); len(rows) != 0 {
				t.Fatalf("a plain store wrote %+v", rows)
			}

			erin, err := store.CreateUser(ctx, identity.NewUser{Login: "Erin@Example.com", Name: "Erin", PasswordHash: "hash", At: at(0)})
			if err != nil {
				t.Fatal(err)
			}
			if rows := identityRows(t, db, "erin@example.com"); len(rows) != 1 || rows[0] != (identityRow{kind: "email", address: "erin@example.com", principalKind: "user", trust: "unverified", loginOwned: true}) {
				t.Fatalf("CreateUser wrote %+v", rows)
			}
			if _, err := store.CreateUser(ctx, identity.NewUser{Login: "fay@example.com", Name: "Fay", PasswordHash: "hash", At: at(0), IdentityTrust: identity.TrustEntered}); err != nil {
				t.Fatal(err)
			}
			if rows := identityRows(t, db, "fay@example.com"); len(rows) != 1 || rows[0].trust != "entered" || !rows[0].verified {
				t.Fatalf("an entered login wrote %+v", rows)
			}
			// A login that is taken writes no second identity.
			if _, err := store.CreateUser(ctx, identity.NewUser{Login: "erin@example.com", Name: "Erin", PasswordHash: "hash", At: at(0)}); err == nil {
				t.Fatal("a taken login was created")
			}
			if rows := identityRows(t, db, "erin@example.com"); len(rows) != 1 {
				t.Fatalf("a taken login wrote %+v", rows)
			}

			found, err := store.LoginIdentity(ctx, erin.ID, identity.TrustEntered, at(1))
			if err != nil || found == nil || found.Address != "erin@example.com" || found.Trust != identity.TrustUnverified || found.ID == "" {
				t.Fatalf("LoginIdentity = %+v, %v; want the unverified row CreateUser wrote", found, err)
			}
			// A user with no identity, one created before the table was, has
			// one written with the trust given.
			execOn(t, db, "DELETE FROM channel_identity WHERE address = ?", "erin@example.com")
			written, err := store.LoginIdentity(ctx, erin.ID, identity.TrustUnverified, at(2))
			if err != nil || written == nil || written.Trust != identity.TrustUnverified || written.ID == found.ID {
				t.Fatalf("LoginIdentity of a user with none = %+v, %v", written, err)
			}
			again, err := store.LoginIdentity(ctx, erin.ID, identity.TrustUnverified, at(3))
			if err != nil || again == nil || again.ID != written.ID {
				t.Fatalf("a second LoginIdentity = %+v, %v; want %+v", again, err, written)
			}
			if rows := identityRows(t, db, "erin@example.com"); len(rows) != 1 {
				t.Fatalf("LoginIdentity wrote %+v", rows)
			}
			if _, err := store.LoginIdentity(ctx, "1aB2cD3eF4gH5iJ6kL7mN8", identity.TrustUnverified, at(0)); err != identity.ErrNotFound {
				t.Fatalf("LoginIdentity of no user = %v, want ErrNotFound", err)
			}
		})
	}
}

// fakeVerifier stands in for the notifier: it records each code it starts,
// and confirms code 123456 by marking address verified, as the notifier's
// checkCode does.
type fakeVerifier struct {
	mu      sync.Mutex
	db      testDB
	t       *testing.T
	address string
	started []string
}

func (f *fakeVerifier) StartVerification(_ context.Context, id, purpose string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if purpose != "verify" {
		f.t.Errorf("a verification of purpose %q", purpose)
	}
	f.started = append(f.started, id)
	return nil
}

func (f *fakeVerifier) ConfirmIdentity(_ context.Context, id, code string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.started) == 0 || f.started[len(f.started)-1] != id || code != "123456" {
		return false, nil
	}
	execOn(f.t, f.db, "UPDATE channel_identity SET trust = 'verified' WHERE address = ?", f.address)
	return true, nil
}

func (f *fakeVerifier) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.started)
}

// TestEmailConfirmationRoutes (#815): register writes the login's identity
// unverified, a sign-in writes it for a user who has none, the caller sends
// a code to it and confirms it, a wrong or empty code is 400, an API key
// is refused, and "trusted" writes it entered.
func TestEmailConfirmationRoutes(t *testing.T) {
	for _, db := range databases(t) {
		t.Run(string(db.dialect), func(t *testing.T) {
			descriptor := withChannelIdentities(t, db)
			verifier := &fakeVerifier{db: db, t: t, address: "erin@example.com"}
			h := newHarnessOver(t, db, descriptor, testConfig, true, identity.WithAPIKeys(), identity.WithEmailConfirmation(identity.EmailConfirmationCode, verifier))

			r := h.do("POST", "/auth/register", map[string]any{"login": "Erin@example.com", "name": "Erin", "password": userPassword})
			h.expect(r, 200, "")
			if rows := identityRows(t, db, "erin@example.com"); len(rows) != 1 || rows[0].trust != "unverified" || rows[0].verified {
				t.Fatalf("register wrote %+v", rows)
			}
			token := bearer(r.data()["token"].(string))

			// A sign-in writes the identity of a user who has none.
			execOn(t, db, "DELETE FROM channel_identity WHERE address = ?", "member@example.com")
			member := h.login("member@example.com", userPassword)
			if rows := identityRows(t, db, "member@example.com"); len(rows) != 1 || rows[0].trust != "unverified" {
				t.Fatalf("a sign-in wrote %+v", rows)
			}
			h.login("member@example.com", userPassword)
			if rows := identityRows(t, db, "member@example.com"); len(rows) != 1 {
				t.Fatalf("a second sign-in wrote %+v", rows)
			}

			h.expect(h.do("POST", "/auth/email/code", nil), 401, identity.CodeUnauthorized)
			h.expectTrue(h.do("POST", "/auth/email/code", nil, token...))
			if verifier.count() != 1 {
				t.Fatalf("sendEmailConfirmation started %d verifications", verifier.count())
			}
			h.expectField(h.do("POST", "/auth/email/confirm", map[string]any{"code": ""}, token...), "code", "required")
			h.expectField(h.do("POST", "/auth/email/confirm", map[string]any{"code": "000000"}, token...), "code", "invalid")
			if rows := identityRows(t, db, "erin@example.com"); rows[0].trust != "unverified" {
				t.Fatalf("a wrong code left %+v", rows)
			}
			h.expectTrue(h.do("POST", "/auth/email/confirm", map[string]any{"code": "123456"}, token...))
			if rows := identityRows(t, db, "erin@example.com"); len(rows) != 1 || rows[0].trust != "verified" {
				t.Fatalf("the code left %+v", rows)
			}
			// A verified address is sent nothing, and is confirmed.
			h.expectTrue(h.do("POST", "/auth/email/code", nil, token...))
			h.expectTrue(h.do("POST", "/auth/email/confirm", map[string]any{"code": "999999"}, token...))
			if verifier.count() != 1 {
				t.Fatalf("a verified address started %d verifications", verifier.count())
			}

			// An API key does not confirm its user's address.
			key := keyOf(h.createKey(bearer(member), map[string]any{"name": "ci"}))
			h.expect(h.do("POST", "/auth/email/code", nil, key...), 403, identity.CodeForbidden)
			h.expect(h.do("POST", "/auth/email/confirm", map[string]any{"code": "123456"}, key...), 403, identity.CodeForbidden)
		})
	}
}

// TestEmailConfirmationTrusted (#815): under "trusted" a registration's
// login identity is entered, which the notifier mails, and without email
// confirmation the routes are not served though the identity is written.
func TestEmailConfirmationTrusted(t *testing.T) {
	for _, db := range databases(t) {
		t.Run(string(db.dialect), func(t *testing.T) {
			descriptor := withChannelIdentities(t, db)
			h := newHarnessOver(t, db, descriptor, testConfig, false, identity.WithEmailConfirmation(identity.EmailConfirmationTrusted, &fakeVerifier{db: db, t: t}))
			h.expect(h.do("POST", "/auth/register", map[string]any{"login": "gil@example.com", "password": userPassword}), 200, "")
			if rows := identityRows(t, db, "gil@example.com"); len(rows) != 1 || rows[0].trust != "entered" || !rows[0].verified {
				t.Fatalf("a trusted registration wrote %+v", rows)
			}

			off := newHarnessOver(t, db, descriptor, testConfig, false)
			r := off.do("POST", "/auth/register", map[string]any{"login": "hal@example.com", "password": userPassword})
			off.expect(r, 200, "")
			if rows := identityRows(t, db, "hal@example.com"); len(rows) != 1 || rows[0].trust != "unverified" {
				t.Fatalf("a registration with no email confirmation wrote %+v", rows)
			}
			if got := off.do("POST", "/auth/email/code", nil, bearer(r.data()["token"].(string))...); got.status != 404 && got.status != 405 {
				t.Fatalf("a service with no email confirmation routed sendEmailConfirmation: %d", got.status)
			}
		})
	}
}

// TestDescriptorChannelIdentity (#815): a descriptor reads its
// channelIdentity member, refuses one with an empty name, and reads one
// written before #815, which has none.
func TestDescriptorChannelIdentity(t *testing.T) {
	member := func(edit func(map[string]any)) func(map[string]any) {
		return func(d map[string]any) {
			columns := map[string]any{
				"id": "id", "kind": "kind", "address": "address", "principalKind": "principal_kind", "principal": "principal",
				"trust": "trust", "verifiedAt": "verified_at", "createdAt": "created_at", "revokedAt": "revoked_at",
				"loginOwned": "login_owned",
			}
			ci := map[string]any{"table": "channel_identity", "columns": columns}
			if edit != nil {
				edit(ci)
			}
			d["channelIdentity"] = ci
		}
	}
	d, err := identity.ParseDescriptor(descriptorJSON(t, member(nil)))
	if err != nil || d.ChannelIdentity == nil || d.ChannelIdentity.Table != "channel_identity" || d.ChannelIdentity.Columns.PrincipalKind != "principal_kind" || d.ChannelIdentity.Columns.LoginOwned != "login_owned" {
		t.Fatalf("ParseDescriptor = %+v, %v", d.ChannelIdentity, err)
	}
	// A legacy descriptor omitting loginOwned parses cleanly.
	legacy, err := identity.ParseDescriptor(descriptorJSON(t, member(func(ci map[string]any) {
		delete(ci["columns"].(map[string]any), "loginOwned")
	})))
	if err != nil || legacy.ChannelIdentity == nil || legacy.ChannelIdentity.Columns.LoginOwned != "" {
		t.Fatalf("legacy ParseDescriptor = %+v, %v", legacy.ChannelIdentity, err)
	}
	if d, err := identity.ParseDescriptor(descriptorJSON(t, nil)); err != nil || d.ChannelIdentity != nil {
		t.Fatalf("a descriptor before #815 = %+v, %v", d.ChannelIdentity, err)
	}
	for name, c := range map[string]struct {
		edit func(map[string]any)
		want string
	}{
		"an empty table":      {func(ci map[string]any) { ci["table"] = "" }, "channelIdentity.table is empty"},
		"a column left out":   {func(ci map[string]any) { delete(ci["columns"].(map[string]any), "trust") }, "channelIdentity.columns.trust is empty"},
		"an empty loginOwned": {func(ci map[string]any) { ci["columns"].(map[string]any)["loginOwned"] = "" }, "channelIdentity.columns.loginOwned is empty"},
		"an empty tenant":     {func(ci map[string]any) { ci["columns"].(map[string]any)["tenant"] = "" }, "channelIdentity.columns.tenant is empty"},
		"an unknown member":   {func(ci map[string]any) { ci["type"] = "ChannelIdentity" }, "unknown field"},
	} {
		if _, err := identity.ParseDescriptor(descriptorJSON(t, member(c.edit))); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: ParseDescriptor = %v, want an error saying %q", name, err, c.want)
		}
	}
}

// TestChangeLoginAndLoginOwned (#815): ChangeLogin updates login, revokes old
// login-owned identity, inserts a new unverified (or entered under trusted)
// login-owned row, and preserves app-added rows; direct DB edit + Login revokes
// stale login-owned rows; same-login is a no-op; conflict rolls back; unknown
// user returns not_found; and a legacy descriptor omitting loginOwned works.
func TestChangeLoginAndLoginOwned(t *testing.T) {
	ctx := context.Background()
	expectAppErr := func(t *testing.T, err error, wantCode string) {
		t.Helper()
		var appErr *apperror.AppError
		if !errors.As(err, &appErr) || appErr.ErrorCode != wantCode {
			t.Fatalf("err = %v, want AppError %q", err, wantCode)
		}
	}

	for _, db := range databases(t) {
		t.Run(string(db.dialect), func(t *testing.T) {
			descriptor := withChannelIdentities(t, db)
			verifier := &fakeVerifier{db: db, t: t, address: "ada@example.com"}
			h := newHarnessOver(t, db, descriptor, testConfig, false, identity.WithEmailConfirmation(identity.EmailConfirmationCode, verifier))

			// 1. Register, confirm email, add app-added identity, then ChangeLogin.
			reg := h.do("POST", "/auth/register", map[string]any{"login": "ada@example.com", "name": "Ada", "password": userPassword})
			h.expect(reg, 200, "")
			adaID := reg.data()["user"].(map[string]any)["id"].(string)
			adaToken := bearer(reg.data()["token"].(string))
			h.expectTrue(h.do("POST", "/auth/email/code", nil, adaToken...))
			h.expectTrue(h.do("POST", "/auth/email/confirm", map[string]any{"code": "123456"}, adaToken...))

			pDB := principalDB(t, db, "ada@example.com")
			execOn(t, db, "INSERT INTO channel_identity (kind, address, principal_kind, principal, trust, verified_at) VALUES (?, ?, ?, ?, ?, ?)",
				"email", "alt@example.com", "user", pDB, "verified", at(0).Format(identity.SQLiteTimeLayout))

			updated, err := h.svc.ChangeLogin(ctx, adaID, "  Ada2@Example.COM  ")
			if err != nil || updated == nil || updated.Login != "ada2@example.com" {
				t.Fatalf("ChangeLogin = %+v, %v", updated, err)
			}
			if rows := identityRows(t, db, "ada@example.com"); len(rows) != 1 || !rows[0].revoked || !rows[0].loginOwned {
				t.Fatalf("old login identity = %+v, want revoked loginOwned", rows)
			}
			if rows := identityRows(t, db, "ada2@example.com"); len(rows) != 1 || rows[0].revoked || rows[0].trust != "unverified" || rows[0].verified || !rows[0].loginOwned {
				t.Fatalf("new login identity = %+v, want live unverified loginOwned", rows)
			}
			if rows := identityRows(t, db, "alt@example.com"); len(rows) != 1 || rows[0].revoked || rows[0].trust != "verified" || rows[0].loginOwned {
				t.Fatalf("app-added identity = %+v, want live verified non-loginOwned", rows)
			}

			// Under trusted mode, ChangeLogin inserts entered + verified_at.
			trustedHarness := newHarnessOver(t, db, descriptor, testConfig, false, identity.WithEmailConfirmation(identity.EmailConfirmationTrusted, verifier))
			updatedTrusted, err := trustedHarness.svc.ChangeLogin(ctx, adaID, "ada3@example.com")
			if err != nil || updatedTrusted == nil || updatedTrusted.Login != "ada3@example.com" {
				t.Fatalf("trusted ChangeLogin = %+v, %v", updatedTrusted, err)
			}
			if rows := identityRows(t, db, "ada3@example.com"); len(rows) != 1 || rows[0].revoked || rows[0].trust != "entered" || !rows[0].verified || !rows[0].loginOwned {
				t.Fatalf("trusted new login identity = %+v, want live entered verified loginOwned", rows)
			}

			// 2. Direct DB edit of users.email followed by Login() revokes stale login_owned row,
			// inserts new unverified row, and leaves app-added row untouched.
			execOn(t, db, `UPDATE "user" SET "email" = ? WHERE "email" = ?`, "direct@example.com", "ada3@example.com")
			h.login("direct@example.com", userPassword)
			if rows := identityRows(t, db, "ada3@example.com"); len(rows) != 1 || !rows[0].revoked || !rows[0].loginOwned {
				t.Fatalf("stale login identity after direct edit + login = %+v, want revoked", rows)
			}
			if rows := identityRows(t, db, "direct@example.com"); len(rows) != 1 || rows[0].revoked || rows[0].trust != "unverified" || !rows[0].loginOwned {
				t.Fatalf("new login identity after direct edit + login = %+v, want live unverified loginOwned", rows)
			}
			if rows := identityRows(t, db, "alt@example.com"); len(rows) != 1 || rows[0].revoked || rows[0].trust != "verified" || rows[0].loginOwned {
				t.Fatalf("app-added identity after direct edit + login = %+v, want untouched", rows)
			}

			// 3. Same login is an idempotent no-op keeping verified trust intact.
			execOn(t, db, "UPDATE channel_identity SET trust = 'verified' WHERE address = ? AND revoked_at IS NULL", "direct@example.com")
			same, err := h.svc.ChangeLogin(ctx, adaID, "  DIRECT@example.com ")
			if err != nil || same == nil || same.Login != "direct@example.com" {
				t.Fatalf("same-login ChangeLogin = %+v, %v", same, err)
			}
			if rows := identityRows(t, db, "direct@example.com"); len(rows) != 1 || rows[0].revoked || rows[0].trust != "verified" {
				t.Fatalf("same-login left %+v, want single live verified row", rows)
			}

			// 4. Conflict with another user's email fails with conflict and rolls back.
			bobReg := h.do("POST", "/auth/register", map[string]any{"login": "bob@example.com", "name": "Bob", "password": userPassword})
			h.expect(bobReg, 200, "")
			_, err = h.svc.ChangeLogin(ctx, adaID, "BOB@example.com")
			expectAppErr(t, err, identity.CodeConflict)
			if got, err := h.store.GetUser(ctx, adaID); err != nil || got.Login != "direct@example.com" {
				t.Fatalf("after conflict user = %+v, %v; want login unchanged", got, err)
			}
			if rows := identityRows(t, db, "direct@example.com"); len(rows) != 1 || rows[0].revoked || rows[0].trust != "verified" {
				t.Fatalf("after conflict identity = %+v, want verified row intact", rows)
			}

			// 5. Unknown user fails with not_found; empty/invalid login fails with validation error.
			_, err = h.svc.ChangeLogin(ctx, "1aB2cD3eF4gH5iJ6kL7mN8", "nobody@example.com")
			expectAppErr(t, err, identity.CodeNotFound)

			for _, bad := range []string{"", "not-an-email"} {
				_, err = h.svc.ChangeLogin(ctx, adaID, bad)
				var valErr *apperror.ValidationAppError
				if !errors.As(err, &valErr) {
					t.Fatalf("ChangeLogin(%q) = %v, want ValidationAppError", bad, err)
				}
			}

			// 6. Legacy descriptor omitting loginOwned works gracefully.
			legacyDesc := descriptorJSON(t, func(d map[string]any) {
				d["channelIdentity"] = map[string]any{
					"table": "channel_identity",
					"columns": map[string]any{
						"id": "id", "kind": "kind", "address": "address", "principalKind": "principal_kind", "principal": "principal",
						"trust": "trust", "verifiedAt": "verified_at", "createdAt": "created_at", "revokedAt": "revoked_at",
					},
				}
			})
			legacyHarness := newHarnessOver(t, db, legacyDesc, testConfig, false)
			legReg := legacyHarness.do("POST", "/auth/register", map[string]any{"login": "leg@example.com", "name": "Leg", "password": userPassword})
			legacyHarness.expect(legReg, 200, "")
			legID := legReg.data()["user"].(map[string]any)["id"].(string)
			legPDB := principalDB(t, db, "leg@example.com")
			execOn(t, db, "INSERT INTO channel_identity (kind, address, principal_kind, principal, trust, verified_at) VALUES (?, ?, ?, ?, ?, ?)",
				"email", "leg-alt@example.com", "user", legPDB, "verified", at(0).Format(identity.SQLiteTimeLayout))
			if _, err := legacyHarness.svc.ChangeLogin(ctx, legID, "leg2@example.com"); err != nil {
				t.Fatalf("legacy ChangeLogin: %v", err)
			}
			if rows := identityRows(t, db, "leg@example.com"); len(rows) != 1 || !rows[0].revoked {
				t.Fatalf("legacy old identity = %+v, want revoked", rows)
			}
			if rows := identityRows(t, db, "leg2@example.com"); len(rows) != 1 || rows[0].revoked || rows[0].trust != "unverified" {
				t.Fatalf("legacy new identity = %+v, want live unverified", rows)
			}
			if rows := identityRows(t, db, "leg-alt@example.com"); len(rows) != 1 || rows[0].revoked || rows[0].trust != "verified" {
				t.Fatalf("legacy app-added identity = %+v, want untouched", rows)
			}
		})
	}
}

// withTenantChannelIdentities is withChannelIdentities over a table that is
// a tenant's (#923), whose descriptor names the tenant's column.
func withTenantChannelIdentities(t *testing.T, db testDB) []byte {
	t.Helper()
	var d map[string]any
	if err := json.Unmarshal(withChannelIdentities(t, db), &d); err != nil {
		t.Fatal(err)
	}
	d["channelIdentity"].(map[string]any)["columns"].(map[string]any)["tenant"] = "tenant_id"
	kind := map[identity.Dialect]string{identity.Postgres: "UUID", identity.SQLite: "TEXT"}[db.dialect]
	for _, ddl := range []string{"DROP TABLE channel_identity", strings.Replace(channelIdentityDDL[db.dialect], "\n)", ",\n  tenant_id "+kind+" NOT NULL\n)", 1)} {
		if _, err := db.db.Exec(ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	out, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// tenantIdentities are the channel identity rows as "tenant address", with
// " revoked" after a revoked one, sorted.
func tenantIdentities(t *testing.T, db testDB) []string {
	t.Helper()
	rows, err := db.db.Query(`SELECT CAST(tenant_id AS TEXT), address, revoked_at IS NOT NULL FROM channel_identity`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var tenant, address string
		var revoked bool
		if err := rows.Scan(&tenant, &address, &revoked); err != nil {
			t.Fatal(err)
		}
		row := map[string]string{tenantAlpha: "alpha ", tenantBeta: "beta "}[tenant] + address
		if revoked {
			row += " revoked"
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

const (
	tenantAlpha = "11111111-1111-4111-8111-111111111111"
	tenantBeta  = "22222222-2222-4222-8222-222222222222"
)

// TestLoginIdentityInTenant (#923): over a tenant's channel identity table a
// registration, a sign-in and a changed login write and read the login's
// identity in the request's tenant alone; a registration and a changed
// login in no tenant, or under a system bypass, are 403 and change nothing;
// and a sign-in in no tenant passes and writes none.
func TestLoginIdentityInTenant(t *testing.T) {
	none := context.Background()
	alpha := tenancy.WithContext(none, tenancy.NewForTest(tenantAlpha, ""))
	beta := tenancy.WithContext(none, tenancy.NewForTest(tenantBeta, ""))
	for _, db := range databases(t) {
		t.Run(string(db.dialect), func(t *testing.T) {
			verifier := &fakeVerifier{db: db, t: t, address: "ada@example.com"}
			h := newHarnessOver(t, db, withTenantChannelIdentities(t, db), testConfig, false, identity.WithEmailConfirmation(identity.EmailConfirmationCode, verifier))
			refused := func(what string, err error) {
				t.Helper()
				var appErr *apperror.AppError
				if !errors.As(err, &appErr) || appErr.ErrorCode != identity.CodeForbidden {
					t.Fatalf("%s = %v, want AppError %q", what, err, identity.CodeForbidden)
				}
			}
			expect := func(what string, want ...string) {
				t.Helper()
				if got := tenantIdentities(t, db); !slices.Equal(got, want) {
					t.Fatalf("%s left %q, want %q", what, got, want)
				}
			}
			register := identity.RegisterInput{Login: "ada@example.com", Name: "Ada", Password: userPassword}
			login := func(ctx context.Context, address string) {
				t.Helper()
				if _, err := h.svc.Login(ctx, identity.LoginInput{Login: address, Password: userPassword}); err != nil {
					t.Fatalf("Login(%s) = %v", address, err)
				}
			}

			for what, ctx := range map[string]context.Context{"no tenant": none, "a system bypass": tenancy.WithSystemBypass(none)} {
				_, err := h.svc.Register(ctx, register)
				refused("Register in "+what, err)
			}
			if users, err := h.store.ListUsers(none); err != nil || len(users) != 0 {
				t.Fatalf("a refused registration left %+v, %v", users, err)
			}

			registered, err := h.svc.Register(alpha, register)
			if err != nil {
				t.Fatal(err)
			}
			ada := registered.User.ID
			expect("Register", "alpha ada@example.com")
			login(alpha, "ada@example.com")
			expect("a sign-in in the same tenant", "alpha ada@example.com")
			login(none, "ada@example.com")
			expect("a sign-in in no tenant", "alpha ada@example.com")
			login(beta, "ada@example.com")
			expect("a sign-in in another tenant", "alpha ada@example.com", "beta ada@example.com")
			in, err := h.store.LoginIdentity(alpha, ada, identity.TrustUnverified, at(0))
			if err != nil {
				t.Fatal(err)
			}
			if other, err := h.store.LoginIdentity(beta, ada, identity.TrustUnverified, at(0)); err != nil || other.ID == in.ID {
				t.Fatalf("LoginIdentity in another tenant = %+v, %v; want a row beside %+v", other, err, in)
			}

			_, err = h.svc.ChangeLogin(none, ada, "ada2@example.com")
			refused("ChangeLogin in no tenant", err)
			if user, err := h.store.GetUser(none, ada); err != nil || user.Login != "ada@example.com" {
				t.Fatalf("a refused ChangeLogin left %+v, %v", user, err)
			}
			if _, err := h.svc.ChangeLogin(beta, ada, "ada2@example.com"); err != nil {
				t.Fatal(err)
			}
			expect("ChangeLogin", "alpha ada@example.com", "beta ada2@example.com", "beta ada@example.com revoked")
			// The other tenant's row follows at the user's next sign-in there.
			login(alpha, "ada2@example.com")
			expect("a sign-in after ChangeLogin", "alpha ada2@example.com", "alpha ada@example.com revoked", "beta ada2@example.com", "beta ada@example.com revoked")
		})
	}
}
