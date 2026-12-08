package verify

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// keyedWatchOp is a hand-written read under a team, which no @tableOperation
// and no @source narrows: its watch is what its watches entries say (#1052).
func keyedWatchOp(restPath string, keys ...ir.SubscribableWatchKey) *ir.FieldDef {
	return &ir.FieldDef{
		Name:       "teamBoard",
		HTTPMethod: "GET",
		RestPath:   restPath,
		Required:   true,
		TypeRef:    ir.TypeRef{Name: "OrderView"},
		Subscribable: &ir.SubscribableConfig{
			Watches:   []string{"Order", "Team"},
			WatchKeys: keys,
		},
	}
}

func TestCheckSubscribableKeyedWatches(t *testing.T) {
	t.Run("narrows an explicit watch by key and by path parameter", func(t *testing.T) {
		db := subscribableTestDB(true, []string{"customerId", "teamId"})
		op := keyedWatchOp("teams/{team}/board",
			ir.SubscribableWatchKey{Table: "Order", By: []ir.SubscribableWatchKeyMember{{Member: "teamId", Param: "team"}}},
			ir.SubscribableWatchKey{Table: "Team", Key: "team"},
		)
		res := Run(subscribableTestAPI(op, false), Input{Database: db, TypeScriptServer: true})
		if err := res.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		watches := op.Subscribable.ResolvedWatches
		if len(watches) != 2 {
			t.Fatalf("resolved watches = %+v, want 2", watches)
		}
		order, team := watches[0], watches[1]
		if order.Table != "Order" || order.Key != "" || len(order.By) != 1 || order.By[0] != (ir.SubscriptionWatchFilter{Column: "team_id", Param: "team"}) {
			t.Fatalf("Order watch = %+v, want it held to team_id = {team}", order)
		}
		if team.Table != "Team" || team.Key != "team" || len(team.By) != 0 {
			t.Fatalf("Team watch = %+v, want its key held to {team}", team)
		}
	})

	t.Run("a relation's name reads its key", func(t *testing.T) {
		db := subscribableTestDB(true, []string{"team"})
		op := keyedWatchOp("teams/{team}/board",
			ir.SubscribableWatchKey{Table: "Order", By: []ir.SubscribableWatchKeyMember{{Member: "team", Param: "team"}}},
		)
		res := Run(subscribableTestAPI(op, false), Input{Database: db, TypeScriptServer: true})
		if err := res.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if by := op.Subscribable.ResolvedWatches[0].By; len(by) != 1 || by[0].Column != "team_id" {
			t.Fatalf("Order watch by = %+v, want team_id", by)
		}
	})

	t.Run("a table with no entry wakes every stream", func(t *testing.T) {
		db := subscribableTestDB(true, []string{"teamId"})
		op := keyedWatchOp("teams/{team}/board",
			ir.SubscribableWatchKey{Table: "Order", By: []ir.SubscribableWatchKeyMember{{Member: "teamId", Param: "team"}}},
		)
		res := Run(subscribableTestAPI(op, false), Input{Database: db, TypeScriptServer: true})
		if err := res.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if team := op.Subscribable.ResolvedWatches[1]; team.Key != "" || len(team.By) != 0 {
			t.Fatalf("Team watch = %+v, want the whole table", team)
		}
	})

	for name, tc := range map[string]struct {
		notifyBy []string
		path     string
		key      ir.SubscribableWatchKey
		want     string
	}{
		"a member the notice does not carry": {
			notifyBy: []string{"customerId"},
			path:     "teams/{team}/board",
			key:      ir.SubscribableWatchKey{Table: "Order", By: []ir.SubscribableWatchKeyMember{{Member: "teamId", Param: "team"}}},
			want:     `@notifyChanges({ by: ["teamId"] }) on Order`,
		},
		"a member that is no column": {
			notifyBy: []string{"teamId"},
			path:     "teams/{team}/board",
			key:      ir.SubscribableWatchKey{Table: "Order", By: []ir.SubscribableWatchKeyMember{{Member: "squadId", Param: "team"}}},
			want:     `"squadId" in by, which is not a column or to-one relation key of Order`,
		},
		"a by parameter the path lacks": {
			notifyBy: []string{"teamId"},
			path:     "teams/{team}/board",
			key:      ir.SubscribableWatchKey{Table: "Order", By: []ir.SubscribableWatchKeyMember{{Member: "teamId", Param: "teamId"}}},
			want:     `"teamId", which is no parameter of the operation's path teams/{team}/board; it has {team}`,
		},
		"a key parameter the path lacks": {
			notifyBy: []string{"teamId"},
			path:     "board",
			key:      ir.SubscribableWatchKey{Table: "Team", Key: "team"},
			want:     `key "team", which is no parameter of the operation's path board; it has none`,
		},
		"one column under two names": {
			notifyBy: []string{"teamId"},
			path:     "teams/{team}/board/{other}",
			key: ir.SubscribableWatchKey{Table: "Order", By: []ir.SubscribableWatchKeyMember{
				{Member: "team", Param: "team"}, {Member: "teamId", Param: "other"},
			}},
			want: `column "team_id" (teamId) more than once`,
		},
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			db := subscribableTestDB(true, tc.notifyBy)
			op := keyedWatchOp(tc.path, tc.key)
			res := CheckSubscribable(subscribableTestAPI(op, false), Input{Database: db})
			if err := res.Err(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q", err, tc.want)
			}
			if len(op.Subscribable.ResolvedWatches) != 0 {
				t.Fatalf("a refused operation resolved watches %+v", op.Subscribable.ResolvedWatches)
			}
		})
	}

	t.Run("refuses an entry for the table its @tableOperation narrows", func(t *testing.T) {
		db := subscribableTestDB(true, []string{"teamId"})
		op := &ir.FieldDef{
			Name:       "getOrder",
			HTTPMethod: "GET",
			RestPath:   "orders/{id}",
			Auth:       true,
			Required:   true,
			TypeRef:    ir.TypeRef{Name: "OrderView"},
			Arguments: []*ir.ArgumentDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			},
			TableOperation: &ir.TableOperation{},
			Subscribable: &ir.SubscribableConfig{
				Watches:   []string{"Order"},
				WatchKeys: []ir.SubscribableWatchKey{{Table: "Order", Key: "id"}},
			},
		}
		res := Run(subscribableTestAPI(op, true), Input{
			Database:         db,
			ExternalTypes:    map[string]*ir.TypeDef{"shop-db.Order": db.Types["Order"]},
			TypeScriptServer: true,
		})
		if err := res.Err(); err == nil || !strings.Contains(err.Error(), "the operation's @tableOperation already narrows its watch of Order") {
			t.Fatalf("err = %v, want the @tableOperation refusal", err)
		}
	})
}

// A rerun interval is held to its floor and to the limits beside it by the
// verifier too, which is where a data form's reaches (#1053).
func TestCheckSubscribableRerunInterval(t *testing.T) {
	db := subscribableTestDB(true, nil)
	op := func(rerun int, minIntervalMs, maxLifetime *int) *ir.FieldDef {
		return &ir.FieldDef{
			Name:       "presence",
			HTTPMethod: "GET",
			RestPath:   "presence",
			Required:   true,
			TypeRef:    ir.TypeRef{Name: "OrderView"},
			Subscribable: &ir.SubscribableConfig{
				Watches:              []string{"Order"},
				RerunIntervalSeconds: &rerun,
				MinIntervalMs:        minIntervalMs,
				MaxLifetimeSeconds:   maxLifetime,
			},
		}
	}
	if err := CheckSubscribable(subscribableTestAPI(op(30, nil, nil), false), Input{Database: db}).Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for name, tc := range map[string]struct {
		op   *ir.FieldDef
		want string
	}{
		"zero":                     {op(0, nil, nil), "rerunIntervalSeconds must be at least 1, not 0"},
		"shorter than a run's gap": {op(2, intPtr(2500), nil), "shorter than minIntervalMs 2500"},
		"as long as the stream":    {op(60, nil, intPtr(60)), "must be less than maxLifetimeSeconds 60"},
	} {
		err := CheckSubscribable(subscribableTestAPI(tc.op, false), Input{Database: db}).Err()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one naming %q", name, err, tc.want)
		}
	}
}
