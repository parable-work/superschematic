package generator

import "testing"

// TestPlGoPoolInADatabaseWithGuests runs Pool's pick through the generated
// Go repositories of a database that marks its guests, on both dialects
// (#1260, #1360): a behavior caller with no principal picks a runner open to
// everyone, unless it says it is a guest, and a desk open to everyone is the
// members', whom nothing says it is one of.
func TestPlGoPoolInADatabaseWithGuests(t *testing.T) {
	plGoORMTest(t, "fixture-pool-guests-db", "TestPoolGuests", plGoPoolGuestsTest)
}

const plGoPoolGuestsTest = `package orm

import (
	"context"
	"fmt"
	"testing"

	types "example.com/schemas/types/go/fixture-pool-guests-db"
	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

func TestPoolGuests(t *testing.T) {
	ctx := context.Background()
	db, _ := openMentions(t)
	id := func(n int) types.IdentityUUID {
		t.Helper()
		parsed, err := types.ParseIdentityUUID(fmt.Sprintf("20000000-0000-4000-8000-%012d", n))
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	owner, bob, run := id(1), id(2), id(3)
	// Each pool has its owner's own member, then one for everyone that no
	// agent run sees and one for everyone; a desk of rank 4 is public.
	setup := WithUserID(ctx, owner)
	for rank, audience := range []string{"", "private", "everyone", "everyone", "public"} {
		agents := "followRole"
		if rank == 2 {
			agents = "none"
		}
		if audience == "private" || audience == "everyone" {
			if _, err := db.GetRunnerRepository().CreateOne(setup, &RunnerCreate{Owner: owner, Rank: types.GenericInt64(rank), Audience: audience, AgentAccess: agents}); err != nil {
				t.Fatalf("create the runner of rank %d: %v", rank, err)
			}
		}
		if rank > 0 {
			if _, err := db.GetDeskRepository().CreateOne(setup, &DeskCreate{Owner: owner, Rank: types.GenericInt64(rank), Audience: audience, AgentAccess: agents}); err != nil {
				t.Fatalf("create the desk of rank %d: %v", rank, err)
			}
		}
	}

	named := func(ctx context.Context, caller rules.Caller) context.Context { return WithBehaviorCaller(ctx, caller) }
	subject := func(id types.IdentityUUID) rules.Caller { return rules.Caller{Subject: fmt.Sprint(id)} }
	agent := func(kind string) rules.Caller {
		return rules.Caller{Subject: fmt.Sprint(run), Kind: "agent", ActingFor: fmt.Sprint(bob), ActingForKind: kind}
	}
	as := func(principal access.Principal) context.Context { return WithPrincipal(ctx, principal) }
	member := access.Principal{Subject: fmt.Sprint(bob), Kind: access.KindUser}
	guest := access.Principal{Subject: fmt.Sprint(bob), Kind: access.KindUser, Guest: true}
	worker := rules.Caller{Subject: "desk-api/RunnerPool"}
	for _, c := range []struct {
		who          string
		ctx          context.Context
		runner, desk int
	}{
		{"no caller", ctx, 1, 1},
		{"the system actor", AsSystem(ctx), 1, 1},
		{"a member", as(member), 2, 2},
		{"a guest", as(guest), 0, 4},
		{"a behavior caller", named(ctx, subject(bob)), 2, 4},
		{"a behavior caller on the system actor's context", named(AsSystem(ctx), subject(bob)), 2, 4},
		{"a user id", WithUserID(ctx, bob), 2, 4},
		{"the owner as the behavior caller", named(ctx, subject(owner)), 1, 1},
		{"a behavior worker", named(ctx, worker), 2, 4},
		{"a behavior worker that names no caller", named(named(ctx, worker), rules.Caller{}), 1, 1},
		{"an agent run that acts for a user", named(ctx, agent("user")), 3, 4},
		{"an agent run that acts for a guest", named(ctx, agent("guest")), 0, 4},
		{"a guest as the behavior caller", named(ctx, rules.Caller{Subject: fmt.Sprint(bob), Kind: "guest"}), 0, 4},
		{"a guest and the owner as the behavior caller", named(as(guest), subject(owner)), 0, 4},
	} {
		runner, err := db.GetRunnerRepository().Pool().Pick(c.ctx, RunnerPoolPickParams{})
		if err != nil {
			t.Fatalf("pick a runner as %s: %v", c.who, err)
		}
		desk, err := db.GetDeskRepository().Pool().Pick(c.ctx, DeskPoolPickParams{})
		if err != nil {
			t.Fatalf("pick a desk as %s: %v", c.who, err)
		}
		var ranks [2]int
		if runner.Member != nil && runner.Member.Order != nil {
			ranks[0] = int(*runner.Member.Order)
		}
		if desk.Member != nil && desk.Member.Order != nil {
			ranks[1] = int(*desk.Member.Order)
		}
		if want := [2]int{c.runner, c.desk}; ranks != want {
			t.Errorf("picked as %s: the runner and the desk of ranks %v, want %v (0 for none)", c.who, ranks, want)
		}
	}

	// A behavior worker's event handler picks as the worker, so among the
	// runners open to everyone, and under no caller among them all.
	if _, err := db.GetRunnerRepository().RunEvent(named(ctx, worker), types.RunnerEvent{}, nil, func(ctx context.Context, tx TxInterface) error {
		for _, c := range []struct {
			ctx  context.Context
			want int
		}{{ctx, 2}, {named(ctx, rules.Caller{}), 1}} {
			picked, err := tx.GetRunnerRepository().Pool().Pick(c.ctx, RunnerPoolPickParams{})
			if err != nil {
				return err
			}
			if picked.Member == nil || picked.Member.Order == nil || int(*picked.Member.Order) != c.want {
				t.Errorf("picked in a worker's handler: %+v, want the runner of rank %d", picked.Member, c.want)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
`
