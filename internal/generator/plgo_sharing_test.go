package generator

import "testing"

// TestPlGoSharingWithoutTenants runs the links, the invitations and the
// people of a Go ORM over a database with no tenants (#1360), whose
// statements name none and whose guests the user's own row marks: the share
// server's tests run them over one with tenants.
func TestPlGoSharingWithoutTenants(t *testing.T) {
	plGoORMTest(t, "fixture-share-plain-db", "TestSharing", plGoSharingTest)
}

const plGoSharingTest = `package orm

import (
	"context"
	"errors"
	"fmt"
	"testing"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/share"
	"github.com/parable-work/superschematic/runtime/schema/go/sharing"
)

func TestSharing(t *testing.T) {
	db, exec := openMentions(t)
	ctx := context.Background()
	person := func(n int) string { return fmt.Sprintf("20000000-0000-4000-8000-%012d", n) }
	page := func(n int) string { return fmt.Sprintf("40000000-0000-4000-8000-%012d", n) }
	owner, member, guest := person(1), person(2), person(3)
	for i, id := range []string{owner, member, guest} {
		exec(fmt.Sprintf("INSERT INTO person (id, email, name, guest) VALUES ('%s', 'p%d@example.com', 'P', %v)", id, i, id == guest))
	}
	for i, audience := range []string{"private", "everyone", "public"} {
		exec(fmt.Sprintf("INSERT INTO page (id, title, rank, created_by, audience) VALUES ('%s', '%s', 'a%d', '%s', '%s')", page(i), audience, i, owner, audience))
	}
	store := db.Sharing()
	user := func(id string) access.Principal {
		t.Helper()
		marked, err := store.MarkGuest(ctx, access.Principal{Subject: id, Kind: access.KindUser})
		if err != nil {
			t.Fatal(err)
		}
		return marked
	}
	as := func(p access.Principal) context.Context { return WithPrincipal(ctx, p) }
	sees := func(what string, p access.Principal, want int) {
		t.Helper()
		if _, n, err := db.GetPageRepository().FindMany(as(p), nil, &PageFindOptions{Fields: PageFields{Id: true}}); err != nil || n != want {
			t.Errorf("%s sees %d pages, want %d: %v", what, n, want, err)
		}
	}
	if user(member).Guest || !user(guest).Guest {
		t.Fatalf("the guest flags are %v and %v", user(member).Guest, user(guest).Guest)
	}
	sees("the owner", user(owner), 3)
	sees("a member", user(member), 2)
	sees("a guest", user(guest), 1)

	reading, token, err := store.CreateLink(as(user(owner)), "Page", page(0), "read", nil)
	if err != nil {
		t.Fatal(err)
	}
	found, err := store.ResolveLink(ctx, token)
	if err != nil || found.ID != reading.ID {
		t.Fatalf("the token opens %+v, %v", found, err)
	}
	link := access.UUIDText(reading.ID)
	alone := access.Principal{Subject: link, Kind: access.KindLink, Links: []string{link}}
	sees("the link alone", alone, 2)
	for _, one := range []struct {
		id   string
		want int
	}{{member, 3}, {guest, 2}} {
		with := user(one.id)
		with.Links = []string{link}
		sees("with the link, "+one.id, with, one.want)
	}
	if _, _, err := store.CreateLink(as(user(guest)), "Page", page(2), "read", nil); err == nil {
		t.Error("a guest makes a link of a page they read")
	}
	if _, err := store.RevokeLink(as(user(owner)), "Page", page(0), reading.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResolveLink(ctx, token); !errors.Is(err, sharing.ErrLinkEnded) {
		t.Errorf("a revoked link resolves: %v", err)
	}
	sees("the revoked link alone", alone, 1)

	if _, token, err = store.CreateLink(as(user(owner)), "Page", page(0), "edit", nil); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := store.AcceptLink(as(user(guest)), "Page", token); err != nil {
			t.Fatal(err)
		}
	}
	sees("the guest who accepted", user(guest), 2)

	first, err := store.Invite(as(user(owner)), "Page", page(0), "New@example.com", "read", nil)
	if err != nil {
		t.Fatal(err)
	}
	again, err := store.Invite(as(user(owner)), "Page", page(0), "new@example.com", "comment", nil)
	if err != nil || again.ID != first.ID || again.Level != "comment" {
		t.Errorf("invited twice: %+v, then %+v, %v", first, again, err)
	}
	if revoked, err := store.RevokeInvitation(as(user(owner)), "Page", page(0), first.ID); err != nil || revoked.RevokedAt == nil {
		t.Errorf("revoked: %+v, %v", revoked, err)
	}

	// An agent's run is what the person it is for is, and the members' id is
	// nobody's.
	run := func(id string) access.Principal {
		marked, err := store.MarkGuest(ctx, access.Principal{Subject: person(9), Kind: access.KindAgent, ActingFor: &access.ActingFor{Kind: access.KindUser, Subject: id}})
		if err != nil {
			t.Fatal(err)
		}
		return marked
	}
	sees("a member's agent", run(member), 2)
	sees("a guest's agent", run(guest), 2)
	sees("who claims the members' id", access.Principal{Subject: share.MembersPrincipal, Kind: access.KindUser}, 1)

	// A read across a table as a command's caller (#1260) keeps to the
	// context's principal, and with none to the caller the behaviors run as.
	// Nothing says that caller is a member, so it reads the pages, whose
	// everyone is the members, as a guest does, and the boards, which are
	// never public and no link opens, as anyone who is no guest.
	ranged := func(ctx context.Context, table string) string {
		t.Helper()
		args := []any{"before"}
		conditions, err := rulesRowsFilter(ctx, table, &args, 1)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(conditions, args[1:])
	}
	reads := func(ctx context.Context, table string) string {
		args := []any{"before"}
		return fmt.Sprint(AccessConditions(ctx, table, &args, 1, false), args[1:])
	}
	named := func(ctx context.Context, subject string) context.Context {
		return WithBehaviorCaller(ctx, rules.Caller{Subject: subject})
	}
	asMember, asGuest := as(user(member)), as(access.Principal{Subject: member, Guest: true})
	for _, table := range []string{"Page", "Board"} {
		if reads(asGuest, table) == reads(asMember, table) {
			t.Fatalf("a guest reads a %s as a member does", table)
		}
	}
	for _, c := range []struct {
		who              string
		ctx, page, board context.Context
	}{
		{"a behavior caller alone", named(ctx, member), asGuest, asMember},
		{"a behavior caller on the system actor's context", named(AsSystem(ctx), member), asGuest, asMember},
		{"a behavior caller that is a guest", WithBehaviorCaller(ctx, rules.Caller{Subject: member, Kind: "guest"}), asGuest, asGuest},
		{"a behavior caller that claims the members' id", named(ctx, share.MembersPrincipal), as(access.Principal{}), as(access.Principal{})},
		{"a principal", asMember, asMember, asMember},
		{"a principal and a behavior caller", named(asMember, owner), asMember, asMember},
		{"a guest and a behavior caller", named(asGuest, owner), asGuest, asGuest},
		{"the system actor", AsSystem(ctx), ctx, ctx},
		{"no one", ctx, ctx, ctx},
	} {
		for table, want := range map[string]context.Context{"Page": c.page, "Board": c.board} {
			if got, want := ranged(c.ctx, table), reads(want, table); got != want {
				t.Errorf("a read across a %s as %s keeps %s, want %s", table, c.who, got, want)
			}
		}
	}
}
`
