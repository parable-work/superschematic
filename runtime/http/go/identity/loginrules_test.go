package identity_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/identity"
)

// oneDomain is the fixture's descriptor with a login pattern that admits
// one domain (#1035).
func oneDomain(t *testing.T) []byte {
	t.Helper()
	return descriptorJSON(t, func(d map[string]any) {
		d["user"].(map[string]any)["loginRules"] = map[string]any{
			"pattern":           `@example\.com$`,
			"patternJavaScript": map[string]any{"source": `@example\.com$`, "flags": "u"},
		}
	})
}

// TestStoreHoldsAWrittenLoginToItsRules: a new user's login and a changed
// one are held to the descriptor's user.loginRules, as the scalar parses
// them, and a login the store only looks up is not, so a user whose login
// an earlier schema took is still found. identity_parity.json's loginRules
// hold the rules' own answers.
func TestStoreHoldsAWrittenLoginToItsRules(t *testing.T) {
	for _, db := range databases(t) {
		t.Run(string(db.dialect), func(t *testing.T) {
			ctx := context.Background()
			plain, err := identity.NewSQLStore(db.db, db.dialect, descriptorJSON(t, nil))
			if err != nil {
				t.Fatal(err)
			}
			old := mustCreateUser(t, plain, "old@elsewhere.test", "")

			s, err := identity.NewSQLStore(db.db, db.dialect, oneDomain(t))
			if err != nil {
				t.Fatal(err)
			}
			var invalid *identity.InvalidLoginError
			_, err = s.CreateUser(ctx, identity.NewUser{Login: "eve@elsewhere.test", PasswordHash: "x", At: at(0)})
			if !errors.As(err, &invalid) || invalid.Scalar != "" || !strings.Contains(err.Error(), "does not match the pattern") {
				t.Fatalf("a login at another domain: %v, want the rules' InvalidLoginError", err)
			}
			if _, err := plain.FindLogin(ctx, "eve@elsewhere.test"); !errors.Is(err, identity.ErrNotFound) {
				t.Errorf("a refused login left a user behind: %v", err)
			}
			ada := mustCreateUser(t, s, "  Ada@Example.COM ", "")
			if ada.Login != "ada@example.com" {
				t.Errorf("created %q, want the scalar's parse, which the pattern takes", ada.Login)
			}

			_, err = s.ChangeLogin(ctx, ada.ID, "ada@elsewhere.test", identity.TrustUnverified, at(0))
			if !errors.As(err, &invalid) || invalid.Scalar != "" {
				t.Errorf("a change to a login at another domain: %v, want the rules' InvalidLoginError", err)
			}
			if u, err := s.ChangeLogin(ctx, ada.ID, "lovelace@example.com", identity.TrustUnverified, at(0)); err != nil || u.Login != "lovelace@example.com" {
				t.Errorf("a change to a login the pattern takes = %+v, %v", u, err)
			}

			if rec, err := s.FindLogin(ctx, "old@elsewhere.test"); err != nil || rec.User.ID != old.ID {
				t.Errorf("a login an earlier schema took = %+v, %v; want it found", rec, err)
			}
		})
	}
}

// TestDescriptorLoginRules: a descriptor is read with its login rules, and
// refused for rules a store could not hold a login to.
func TestDescriptorLoginRules(t *testing.T) {
	d, err := identity.ParseDescriptor(oneDomain(t))
	if err != nil || d.User.LoginRules == nil || d.User.LoginRules.Pattern != `@example\.com$` {
		t.Fatalf("ParseDescriptor = %+v, %v", d.User.LoginRules, err)
	}
	if d, err := identity.ParseDescriptor(descriptorJSON(t, nil)); err != nil || d.User.LoginRules != nil {
		t.Fatalf("the fixture's descriptor has login rules %+v, %v", d.User.LoginRules, err)
	}
	for name, rules := range map[string]map[string]any{
		"a pattern without its JavaScript form": {"pattern": "^a$"},
		"a JavaScript form without its pattern": {"patternJavaScript": map[string]any{"source": "^a$", "flags": "u"}},
		"a pattern that does not compile":       {"pattern": "(", "patternJavaScript": map[string]any{"source": "(", "flags": "u"}},
		"a length below zero":                   {"minLength": -1},
		"a minimum above the maximum":           {"minLength": 5, "maxLength": 4},
		"a member no store knows":               {"format": "email"},
	} {
		data := descriptorJSON(t, func(d map[string]any) { d["user"].(map[string]any)["loginRules"] = rules })
		if _, err := identity.ParseDescriptor(data); err == nil {
			t.Errorf("%s: the descriptor is read; want it refused", name)
		}
	}
}
