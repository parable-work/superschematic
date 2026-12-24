package importer

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

// IdentityPerson is PersonOf over an identity store: the user who started
// the import, with the permissions of the roles they hold now. A user gone,
// disabled or waiting for approval, one who is no longer a member of the
// import's tenant, and one whose API key was revoked or has expired since,
// stops the import.
func IdentityPerson(store identity.Store) PersonOf {
	return func(ctx context.Context, caller Caller) (*Person, error) {
		if described, ok := store.(interface{ Descriptor() identity.Descriptor }); ok && described.Descriptor().ExternalIdentity != nil {
			// An issuer signs these users in and may grant them what the
			// store does not hold.
			return nil, nil
		}
		user, err := store.GetUser(ctx, caller.Subject)
		if errors.Is(err, identity.ErrNotFound) {
			return nil, &Stop{"person_gone", "The person who started the import is no longer a user"}
		}
		if err != nil {
			return nil, err
		}
		if user.Disabled || user.Pending {
			return nil, &Stop{"person_disabled", "The person who started the import may no longer sign in"}
		}
		if tenant, ok := tenancy.FromContext(ctx); ok {
			member, err := memberOf(ctx, store, tenant.TenantID(), user.ID)
			if err != nil {
				return nil, err
			}
			if !member {
				return nil, &Stop{"person_not_member", "The person who started the import is no longer a member of its tenant"}
			}
		}
		if caller.APIKeyID != "" {
			var keys []identity.APIKey
			if store.HasAPIKeys() {
				if keys, err = store.ListAPIKeys(ctx, user.ID); err != nil {
					return nil, err
				}
			}
			if !slices.ContainsFunc(keys, func(key identity.APIKey) bool {
				return key.ID == caller.APIKeyID && key.ExpiresAt.After(time.Now())
			}) {
				return nil, &Stop{"key_revoked", "The API key the import was started with is revoked or past its expiry"}
			}
		}
		person := &Person{Permissions: []string{}}
		for _, role := range user.Roles {
			for _, held := range role.Permissions {
				if !slices.Contains(person.Permissions, held) {
					person.Permissions = append(person.Permissions, held)
				}
			}
		}
		return person, nil
	}
}

func memberOf(ctx context.Context, store identity.Store, tenant, user string) (bool, error) {
	tenants, ok := store.(identity.TenantStore)
	if !ok {
		return true, nil
	}
	if tenants.HasTenancy() {
		if _, found, err := tenants.ResolveTenantByKey(ctx, tenant); err != nil || !found {
			return false, err
		}
	}
	if !tenants.HasTenantMembers() {
		return true, nil
	}
	return tenants.IsTenantMember(ctx, tenant, user)
}
