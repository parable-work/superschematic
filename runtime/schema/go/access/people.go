package access

import "context"

// PersonAuthority says who somebody is that a principal is made of from no
// more than their id (#1360): the generated ORM's hosts and its Sharing are
// one, for a database whose people may be guests.
type PersonAuthority interface {
	// ActsAs is principal with what the database knows of the person it is or
	// acts for: that they are a guest, and the teams of a user. It takes no
	// flag off. A user who may not sign in is nobody, and one the database
	// cannot tell of is a guest.
	ActsAs(ctx context.Context, principal Principal) (Principal, error)
}

// ActsAs is principal as host knows it, where host is a PersonAuthority, and
// principal as it is where none is. Code that asks whether another than the
// caller reads a row makes their principal through it: what a guest reads is
// less than a member does.
func ActsAs(ctx context.Context, host any, principal Principal) (Principal, error) {
	if people, ok := host.(PersonAuthority); ok {
		return people.ActsAs(ctx, principal)
	}
	return principal, nil
}
