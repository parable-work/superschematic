package importer

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

// oneUser is an identity store that holds one user, ada, a member of the
// tenant acme.
type oneUser struct {
	identity.Store
	user   identity.User
	keys   []identity.APIKey
	broken error
}

func (s *oneUser) GetUser(_ context.Context, id string) (identity.User, error) {
	if s.broken != nil {
		return identity.User{}, s.broken
	}
	if id != s.user.ID {
		return identity.User{}, identity.ErrNotFound
	}
	return s.user, nil
}
func (s *oneUser) HasAPIKeys() bool { return true }
func (s *oneUser) ListAPIKeys(context.Context, string) ([]identity.APIKey, error) {
	return s.keys, nil
}
func (s *oneUser) HasTenancy() bool       { return true }
func (s *oneUser) HasTenantMembers() bool { return true }
func (s *oneUser) IsTenantMember(_ context.Context, tenant, user string) (bool, error) {
	return tenant == "acme" && user == s.user.ID, nil
}
func (s *oneUser) ResolveTenantByHost(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (s *oneUser) ResolveTenantByKey(_ context.Context, key string) (string, bool, error) {
	return key, key != "closed", nil
}

// TestIdentityPerson: an import acts as the user the store holds now, and
// stops for one who may no longer act (#820).
func TestIdentityPerson(t *testing.T) {
	key := identity.APIKey{ID: "key", ExpiresAt: time.Now().Add(time.Hour)}
	ada := func() *oneUser {
		return &oneUser{user: identity.User{ID: "ada", Roles: []identity.Role{
			{Name: "reader", Permissions: []string{"contacts.read"}},
			{Name: "writer", Permissions: []string{"contacts.read", "contacts.write"}},
		}}, keys: []identity.APIKey{key}}
	}
	in := func(tenant string) context.Context {
		made, err := tenancy.RestoreForWorker(tenant)
		if err != nil {
			t.Fatal(err)
		}
		return tenancy.WithContext(context.Background(), made)
	}
	for _, test := range []struct {
		name   string
		ctx    context.Context
		edit   func(s *oneUser)
		caller Caller
		stop   string
	}{
		{name: "a user", caller: Caller{Subject: "ada"}},
		{name: "a user's key", caller: Caller{Subject: "ada", APIKeyID: "key"}},
		{name: "a member", ctx: in("acme"), caller: Caller{Subject: "ada"}},
		{name: "a user who is gone", caller: Caller{Subject: "bob"}, stop: "person_gone"},
		{name: "a user who is disabled", edit: func(s *oneUser) { s.user.Disabled = true }, caller: Caller{Subject: "ada"}, stop: "person_disabled"},
		{name: "a user who waits", edit: func(s *oneUser) { s.user.Pending = true }, caller: Caller{Subject: "ada"}, stop: "person_disabled"},
		{name: "a member of another tenant", ctx: in("other"), caller: Caller{Subject: "ada"}, stop: "person_not_member"},
		{name: "a tenant that is closed", ctx: in("closed"), caller: Caller{Subject: "ada"}, stop: "person_not_member"},
		{name: "a key that was revoked", edit: func(s *oneUser) { s.keys = nil }, caller: Caller{Subject: "ada", APIKeyID: "key"}, stop: "key_revoked"},
		{name: "a key that expired", edit: func(s *oneUser) { s.keys[0].ExpiresAt = time.Now() }, caller: Caller{Subject: "ada", APIKeyID: "key"}, stop: "key_revoked"},
	} {
		store, ctx := ada(), test.ctx
		if test.edit != nil {
			test.edit(store)
		}
		if ctx == nil {
			ctx = context.Background()
		}
		person, err := IdentityPerson(store)(ctx, test.caller)
		var stop *Stop
		if errors.As(err, &stop); test.stop != "" {
			if stop == nil || stop.Code != test.stop || person != nil {
				t.Errorf("%s: %v, %v; want the stop %s", test.name, person, err, test.stop)
			}
			continue
		}
		if err != nil || !slices.Equal(person.Permissions, []string{"contacts.read", "contacts.write"}) {
			t.Errorf("%s: %v, %v", test.name, person, err)
		}
	}
	broken := &oneUser{broken: errors.New("the database is away")}
	if _, err := IdentityPerson(broken)(context.Background(), Caller{Subject: "ada"}); !errors.Is(err, broken.broken) {
		t.Errorf("a store that fails answers %v", err)
	}
}
