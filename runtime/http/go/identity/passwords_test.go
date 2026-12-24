package identity_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/http/go/notify"
)

// IssueSession, which starts a session for a person the server verified
// itself, and a service without passwords (@userSessions({ passwords:
// false })), which checks and stores none. passwords.test.ts and
// identity_passwords.rs hold the other runtimes to the same.

const noPasswords = "This API takes no passwords"

// refused fails the test unless err is an apperror with the status, the
// code and, when it is not empty, the message.
func refused(t *testing.T, what string, err error, status int, code, message string) {
	t.Helper()
	var app *apperror.AppError
	if !errors.As(err, &app) {
		t.Errorf("%s: %v, want a refusal %d %s", what, err, status, code)
		return
	}
	if app.HTTPStatus() != status || app.ErrorCode != code || (message != "" && app.Message != message) {
		t.Errorf("%s: %d %s %q, want %d %s %q", what, app.HTTPStatus(), app.ErrorCode, app.Message, status, code, message)
	}
}

// invalid fails the test unless err is the 400 of field alone.
func invalid(t *testing.T, what string, err error, field string) {
	t.Helper()
	var app *apperror.ValidationAppError
	if !errors.As(err, &app) || len(app.Errors) != 1 || app.Errors[field] == nil {
		t.Errorf("%s: %v, want a refusal of %s", what, err, field)
	}
}

// withoutPasswords is a service without passwords over the harness's
// database, as a second API over one authDb is.
func withoutPasswords(t *testing.T, h *harness) *identity.Service {
	t.Helper()
	svc, err := identity.New(h.store, h.svc.Config(), identity.WithClock(h.clock.Now), identity.WithoutPasswords())
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func callerOf(t *testing.T, svc *identity.Service, issued identity.IssuedSession) identity.Principal {
	t.Helper()
	r, _ := http.NewRequest("GET", "http://api.example.com/auth/me", nil)
	r.Header.Set("Authorization", "Bearer "+issued.Token)
	p, err := svc.Authenticate(r)
	if err != nil {
		t.Fatalf("the issued session signs no one in: %v", err)
	}
	return p
}

// TestIssueSession: a session as login starts one, for a user by id, with
// every other session kept and no password read or written; and refused for
// an unknown, a disabled and a pending user.
func TestIssueSession(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db testDB, _ *identity.SQLStore) {
		h := newHarnessWith(t, db, testConfig, true)
		ctx := context.Background()
		without := withoutPasswords(t, h)
		before, err := h.store.FindCredential(ctx, h.memberID)
		if err != nil {
			t.Fatal(err)
		}
		signedIn := h.login("member@example.com", userPassword)
		for _, svc := range []*identity.Service{h.svc, without} {
			issued, err := svc.IssueSession(ctx, h.memberID, "")
			if err != nil {
				t.Fatal(err)
			}
			if issued.Transport != identity.TransportBearer || issued.Result.Token == nil || *issued.Result.Token != issued.Token || issued.Result.User.Login != "member@example.com" {
				t.Errorf("IssueSession answered %+v", issued)
			}
			// Either service takes a session the other started.
			for _, api := range []*identity.Service{h.svc, without} {
				if p := callerOf(t, api, issued); p.ID != h.memberID {
					t.Errorf("the session is %s's, want %s's", p.ID, h.memberID)
				}
			}
		}
		cookie, err := without.IssueSession(ctx, h.memberID, identity.TransportCookie)
		if err != nil {
			t.Fatal(err)
		}
		if cookie.Transport != identity.TransportCookie || cookie.Result.Token != nil {
			t.Errorf("a cookie session answered %+v, want no token in the result", cookie)
		}
		h.expect(h.do("GET", "/auth/me", nil, bearer(signedIn)...), 200, "")
		after, err := h.store.FindCredential(ctx, h.memberID)
		if err != nil || after.PasswordHash != before.PasswordHash {
			t.Errorf("the stored password changed (%v)", err)
		}

		_, err = without.IssueSession(ctx, h.memberID, "header")
		invalid(t, "an unknown transport", err, "session")
		for _, id := range []string{"1aB2cD3eF4gH5iJ6kL7mN8", "no id"} {
			_, err = without.IssueSession(ctx, id, "")
			refused(t, "the user "+id, err, 404, identity.CodeNotFound, "User not found")
		}
		if err := h.store.SetDisabled(ctx, h.memberID, true, h.clock.Now()); err != nil {
			t.Fatal(err)
		}
		_, err = without.IssueSession(ctx, h.memberID, "")
		refused(t, "a disabled user", err, 403, identity.CodeForbidden, "The user is disabled")
		waits, err := h.store.CreateUser(ctx, identity.NewUser{Login: "waits@example.com", At: h.clock.Now(), Pending: true})
		if err != nil {
			t.Fatal(err)
		}
		_, err = without.IssueSession(ctx, waits.ID, "")
		refused(t, "a pending user", err, 403, identity.CodePendingApproval, "")
	})
}

// TestIssueSessionWritesTheLoginIdentity: as a login does (#815).
func TestIssueSessionWritesTheLoginIdentity(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db testDB, before *identity.SQLStore) {
		user, err := before.CreateUser(context.Background(), identity.NewUser{Login: "dee@example.com", At: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		store, err := identity.NewSQLStore(db.db, db.dialect, withChannelIdentities(t, db))
		if err != nil {
			t.Fatal(err)
		}
		svc, err := identity.New(store, identity.Config{}, identity.WithoutPasswords())
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := svc.IssueSession(context.Background(), user.ID, ""); err != nil {
				t.Fatal(err)
			}
		}
		if rows := identityRows(t, db, "dee@example.com"); len(rows) != 1 || rows[0].trust != "unverified" {
			t.Errorf("the login's identities = %+v, want one, unverified", rows)
		}
	})
}

// TestAServiceWithoutPasswordsRefusesThem: whatever a user's credential
// holds, in the service itself; and createUser makes a user with none.
func TestAServiceWithoutPasswordsRefusesThem(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db testDB, _ *identity.SQLStore) {
		h := newHarnessWith(t, db, testConfig, true)
		ctx := context.Background()
		svc := withoutPasswords(t, h)
		issued, err := svc.IssueSession(ctx, h.adminID, "")
		if err != nil {
			t.Fatal(err)
		}
		admin := callerOf(t, svc, issued)
		before, err := h.store.FindCredential(ctx, h.memberID)
		if err != nil {
			t.Fatal(err)
		}
		const other = "another password"
		_, err = svc.Login(ctx, identity.LoginInput{Login: "member@example.com", Password: userPassword})
		refused(t, "Login", err, 403, identity.CodeForbidden, noPasswords)
		_, err = svc.Register(ctx, identity.RegisterInput{Login: "new@example.com", Password: other})
		refused(t, "Register", err, 403, identity.CodeForbidden, noPasswords)
		refused(t, "ChangePassword", svc.ChangePassword(ctx, admin, identity.ChangePasswordInput{Current: adminPassword, Password: other}), 403, identity.CodeForbidden, noPasswords)
		refused(t, "SetUserPassword", svc.SetUserPassword(ctx, admin, h.memberID, identity.SetPasswordInput{Password: other}), 403, identity.CodeForbidden, noPasswords)
		refused(t, "ResetPassword", svc.ResetPassword(ctx, h.memberID, other), 403, identity.CodeForbidden, noPasswords)
		_, err = svc.CreateUser(ctx, admin, identity.CreateUserInput{Login: "new@example.com", Password: other})
		invalid(t, "CreateUser with a password", err, "password")

		reset := &notify.PasswordReset{Identity: svc}
		if err := reset.Request(ctx, "member@example.com"); err == nil || !strings.Contains(err.Error(), noPasswords) {
			t.Errorf("a password reset's request: %v, want %q", err, noPasswords)
		}
		if _, err := reset.Complete(ctx, "member@example.com", "123456", other); err == nil || !strings.Contains(err.Error(), noPasswords) {
			t.Errorf("a password reset's completion: %v, want %q", err, noPasswords)
		}

		after, err := h.store.FindCredential(ctx, h.memberID)
		if err != nil || after.PasswordHash != before.PasswordHash {
			t.Errorf("the stored password changed (%v)", err)
		}
		made, err := svc.CreateUser(ctx, admin, identity.CreateUserInput{Login: "new@example.com", Name: "New"})
		if err != nil {
			t.Fatal(err)
		}
		if rec, err := h.store.FindCredential(ctx, made.ID); err != nil || rec.PasswordHash != "" {
			t.Errorf("the new user's password hash is %q (%v), want none", rec.PasswordHash, err)
		}
		h.expect(h.do("POST", "/auth/login", map[string]any{"login": "new@example.com", "password": other}), 401, identity.CodeInvalidCredentials)
		// The other API over the database still takes the member's.
		h.login("member@example.com", userPassword)
	})
}

// TestAServiceWithoutPasswordsServesNoPasswordRoute: Routes leaves them
// out, Handler has none for them, and the others stay.
func TestAServiceWithoutPasswordsServesNoPasswordRoute(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db testDB, _ *identity.SQLStore) {
		h := newHarnessWith(t, db, testConfig, true)
		svc := withoutPasswords(t, h)
		sessions := &ir.UserSessionsConfig{Register: true}
		paths := func(svc *identity.Service, sessions *ir.UserSessionsConfig) []string {
			var out []string
			for _, r := range svc.Routes(sessions, &ir.UserAdministrationConfig{}) {
				out = append(out, r.Method+" "+r.Path)
			}
			return out
		}
		all := paths(h.svc, sessions)
		passwords := []string{"POST /auth/login", "POST /auth/password", "POST /auth/register", "PUT /auth/admin/users/{id}/password"}
		want := slices.DeleteFunc(slices.Clone(all), func(p string) bool { return slices.Contains(passwords, p) })
		if len(all)-len(want) != len(passwords) {
			t.Fatalf("the routes %v lack one of %v", all, passwords)
		}
		if got := paths(svc, sessions); !slices.Equal(got, want) {
			t.Errorf("without passwords the routes are %v, want %v", got, want)
		}
		if got := paths(h.svc, &ir.UserSessionsConfig{Register: true, NoPasswords: true}); !slices.Equal(got, want) {
			t.Errorf("under NoPasswords the routes are %v, want %v", got, want)
		}
		for _, name := range []string{ir.IdentityOpLogin, ir.IdentityOpRegister, ir.IdentityOpChangePassword, ir.IdentityOpSetUserPassword} {
			if _, ok := svc.Handler(name); ok {
				t.Errorf("a service without passwords has a handler of %s", name)
			}
		}
		if _, ok := svc.Handler(ir.IdentityOpCreateUser); !ok {
			t.Error("a service without passwords has no handler of createUser")
		}
	})
}
