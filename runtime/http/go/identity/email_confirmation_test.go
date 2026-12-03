package identity_test

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/identity"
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
  opted_out_at TIMESTAMPTZ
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
  "opted_out_at" TEXT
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
			},
		}
	})
}

// identityRow is a channel identity row as a test reads it.
type identityRow struct {
	kind, address, principalKind, trust string
	verified, revoked                   bool
}

// identityRows are the live and revoked email identities of address.
func identityRows(t *testing.T, db testDB, address string) []identityRow {
	t.Helper()
	query := `SELECT kind, address, principal_kind, trust, verified_at IS NOT NULL, revoked_at IS NOT NULL FROM channel_identity WHERE address = ? ORDER BY created_at`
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
		if err := rows.Scan(&r.kind, &r.address, &r.principalKind, &r.trust, &r.verified, &r.revoked); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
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
			if rows := identityRows(t, db, "erin@example.com"); len(rows) != 1 || rows[0] != (identityRow{kind: "email", address: "erin@example.com", principalKind: "user", trust: "unverified"}) {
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
			}
			ci := map[string]any{"table": "channel_identity", "columns": columns}
			if edit != nil {
				edit(ci)
			}
			d["channelIdentity"] = ci
		}
	}
	d, err := identity.ParseDescriptor(descriptorJSON(t, member(nil)))
	if err != nil || d.ChannelIdentity == nil || d.ChannelIdentity.Table != "channel_identity" || d.ChannelIdentity.Columns.PrincipalKind != "principal_kind" {
		t.Fatalf("ParseDescriptor = %+v, %v", d.ChannelIdentity, err)
	}
	if d, err := identity.ParseDescriptor(descriptorJSON(t, nil)); err != nil || d.ChannelIdentity != nil {
		t.Fatalf("a descriptor before #815 = %+v, %v", d.ChannelIdentity, err)
	}
	for name, c := range map[string]struct {
		edit func(map[string]any)
		want string
	}{
		"an empty table":    {func(ci map[string]any) { ci["table"] = "" }, "channelIdentity.table is empty"},
		"a column left out": {func(ci map[string]any) { delete(ci["columns"].(map[string]any), "trust") }, "channelIdentity.columns.trust is empty"},
		"an unknown member": {func(ci map[string]any) { ci["type"] = "ChannelIdentity" }, "unknown field"},
	} {
		if _, err := identity.ParseDescriptor(descriptorJSON(t, member(c.edit))); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: ParseDescriptor = %v, want an error saying %q", name, err, c.want)
		}
	}
}
