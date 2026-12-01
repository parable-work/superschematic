package verify

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

func intPtr(v int) *int { return &v }

func subscribableTestDB(withNotify bool, notifyBy []string) *ir.Schema {
	db := ir.NewSchema("shop-db", ir.SchemaKindDB)
	order := &ir.TypeDef{
		Name: "Order",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
			{Name: "customerId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "team", TypeRef: ir.TypeRef{Name: "Team"}, Relation: &ir.RelationDef{Type: "Team"}, Required: true},
			{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "secretNote", TypeRef: ir.TypeRef{Name: "string"}, Secret: true},
		},
	}
	if withNotify {
		order.NotifyChanges = &ir.NotifyChangesDef{By: notifyBy}
	}
	team := &ir.TypeDef{
		Name: "Team",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	if withNotify {
		team.NotifyChanges = &ir.NotifyChangesDef{}
	}
	db.Types["Order"] = order
	db.Types["Team"] = team
	return db
}

func subscribableTestAPI(op *ir.FieldDef, withSource bool) *ir.Schema {
	api := ir.NewSchema("shop-api", ir.SchemaKindAPI)
	api.Dependencies = []ir.ServiceRef{{Name: "shop-db", Kind: ir.SchemaKindDB}}
	view := &ir.TypeDef{
		Name: "OrderView",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "customerId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "teamId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	if withSource {
		view.Role = ir.RoleAPIView
		view.Source = &ir.SourceRef{Target: "shop-db.Order"}
	}
	api.Types["OrderView"] = view
	api.OperationSets = []*ir.OperationSet{
		{
			Name:       "Orders",
			Operations: []*ir.FieldDef{op},
		},
	}
	return api
}

func TestCheckNotifyChanges(t *testing.T) {
	t.Run("valid table with by columns", func(t *testing.T) {
		db := subscribableTestDB(true, []string{"customerId", "teamId"})
		r := &Result{}
		checkNotifyChanges(db, r)
		if err := r.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("refuses unknown by column", func(t *testing.T) {
		db := subscribableTestDB(true, []string{"missingCol"})
		r := &Result{}
		checkNotifyChanges(db, r)
		if err := r.Err(); err == nil || !strings.Contains(err.Error(), "missingCol") {
			t.Fatalf("got err=%v, want unknown column error", err)
		}
	})

	t.Run("refuses secret column in by", func(t *testing.T) {
		db := subscribableTestDB(true, []string{"secretNote"})
		r := &Result{}
		checkNotifyChanges(db, r)
		if err := r.Err(); err == nil || !strings.Contains(err.Error(), "secret") {
			t.Fatalf("got err=%v, want secret column refusal", err)
		}
	})
}

func TestCheckSubscribable(t *testing.T) {
	t.Run("derives narrowed watch for tableOperation read and list", func(t *testing.T) {
		db := subscribableTestDB(true, []string{"customerId", "teamId"})
		getOp := &ir.FieldDef{
			Name:       "getOrder",
			HTTPMethod: "GET",
			RestPath:   "teams/{teamId}/orders/{id}",
			Auth:       true,
			Required:   true,
			TypeRef:    ir.TypeRef{Name: "OrderView"},
			Arguments: []*ir.ArgumentDef{
				{Name: "teamId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			},
			TableOperation: &ir.TableOperation{
				By:                 []string{"customerId"},
				OverridePermission: "orders.admin",
			},
			Subscribable: &ir.SubscribableConfig{},
			Middleware:   &ir.MiddlewareConfig{RateLimit: intPtr(60)},
			Permissions:  []string{"orders.read"},
		}
		api := subscribableTestAPI(getOp, true)
		in := Input{
			Database:         db,
			ExternalTypes:    map[string]*ir.TypeDef{"shop-db.Order": db.Types["Order"]},
			TypeScriptServer: true,
		}
		res := Run(api, in)
		if err := res.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(getOp.Subscribable.ResolvedWatches) != 1 {
			t.Fatalf("resolved watches = %+v, want 1", getOp.Subscribable.ResolvedWatches)
		}
		w := getOp.Subscribable.ResolvedWatches[0]
		if w.Table != "Order" || w.SQLTable != "order" || w.Key != "id" || w.OverridePermission != "orders.admin" {
			t.Fatalf("watch = %+v", w)
		}
		if len(w.By) != 2 || w.By[0].Column != "team_id" || w.By[0].Param != "teamId" || w.By[1].Column != "customer_id" || w.By[1].Param != "" {
			t.Fatalf("watch.By = %+v", w.By)
		}
	})

	t.Run("derives watch from result @source view", func(t *testing.T) {
		db := subscribableTestDB(true, nil)
		op := &ir.FieldDef{
			Name:         "listRecent",
			HTTPMethod:   "GET",
			RestPath:     "orders/recent",
			Required:     true,
			TypeRef:      ir.TypeRef{Name: "OrderView", IsArray: true},
			Subscribable: &ir.SubscribableConfig{},
		}
		api := subscribableTestAPI(op, true)
		res := Run(api, Input{
			Database:         db,
			ExternalTypes:    map[string]*ir.TypeDef{"shop-db.Order": db.Types["Order"]},
			TypeScriptServer: true,
		})
		if err := res.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(op.Subscribable.ResolvedWatches) != 1 || op.Subscribable.ResolvedWatches[0].Table != "Order" {
			t.Fatalf("resolved watches = %+v", op.Subscribable.ResolvedWatches)
		}
	})

	t.Run("accepts explicit watches on plain view", func(t *testing.T) {
		db := subscribableTestDB(true, nil)
		op := &ir.FieldDef{
			Name:         "dashboard",
			HTTPMethod:   "GET",
			RestPath:     "dashboard",
			Required:     true,
			TypeRef:      ir.TypeRef{Name: "OrderView"},
			Subscribable: &ir.SubscribableConfig{Watches: []string{"Order", "Team"}},
		}
		api := subscribableTestAPI(op, false)
		res := Run(api, Input{Database: db, TypeScriptServer: true})
		if err := res.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(op.Subscribable.ResolvedWatches) != 2 {
			t.Fatalf("resolved watches = %+v, want 2", op.Subscribable.ResolvedWatches)
		}
	})

	t.Run("refuses non-GET method", func(t *testing.T) {
		db := subscribableTestDB(true, nil)
		op := &ir.FieldDef{
			Name:         "createOrder",
			HTTPMethod:   "POST",
			RestPath:     "orders",
			Required:     true,
			TypeRef:      ir.TypeRef{Name: "OrderView"},
			Subscribable: &ir.SubscribableConfig{Watches: []string{"Order"}},
		}
		api := subscribableTestAPI(op, false)
		res := CheckSubscribable(api, Input{Database: db})
		if err := res.Err(); err == nil || !strings.Contains(err.Error(), "GET") {
			t.Fatalf("got err=%v, want GET refusal", err)
		}
	})

	t.Run("refuses operation with neither derived nor explicit watches", func(t *testing.T) {
		db := subscribableTestDB(true, nil)
		op := &ir.FieldDef{
			Name:         "stats",
			HTTPMethod:   "GET",
			RestPath:     "stats",
			Required:     true,
			TypeRef:      ir.TypeRef{Name: "OrderView"},
			Subscribable: &ir.SubscribableConfig{},
		}
		api := subscribableTestAPI(op, false)
		res := CheckSubscribable(api, Input{Database: db})
		if err := res.Err(); err == nil || !strings.Contains(err.Error(), "could not derive any watched tables") {
			t.Fatalf("got err=%v, want watch derivation refusal", err)
		}
	})

	t.Run("refuses watched table without @notifyChanges", func(t *testing.T) {
		db := subscribableTestDB(false, nil)
		op := &ir.FieldDef{
			Name:         "listOrders",
			HTTPMethod:   "GET",
			RestPath:     "orders",
			Required:     true,
			TypeRef:      ir.TypeRef{Name: "OrderView", IsArray: true},
			Subscribable: &ir.SubscribableConfig{Watches: []string{"Order"}},
		}
		api := subscribableTestAPI(op, false)
		res := CheckSubscribable(api, Input{Database: db})
		if err := res.Err(); err == nil || !strings.Contains(err.Error(), "@notifyChanges") {
			t.Fatalf("got err=%v, want @notifyChanges refusal", err)
		}
	})

	t.Run("refuses invalid limits", func(t *testing.T) {
		db := subscribableTestDB(true, nil)
		op := &ir.FieldDef{
			Name:       "listOrders",
			HTTPMethod: "GET",
			RestPath:   "orders",
			Required:   true,
			TypeRef:    ir.TypeRef{Name: "OrderView", IsArray: true},
			Subscribable: &ir.SubscribableConfig{
				Watches:             []string{"Order"},
				MaxStreamsPerCaller: intPtr(0),
				MinIntervalMs:       intPtr(-1),
				MaxLifetimeSeconds:  intPtr(0),
			},
		}
		api := subscribableTestAPI(op, false)
		res := CheckSubscribable(api, Input{Database: db})
		if err := res.Err(); err == nil ||
			!strings.Contains(err.Error(), "maxStreamsPerCaller") ||
			!strings.Contains(err.Error(), "minIntervalMs") ||
			!strings.Contains(err.Error(), "maxLifetimeSeconds") {
			t.Fatalf("got err=%v, want limit validation errors", err)
		}
	})

	t.Run("refuses Go and Rust servers", func(t *testing.T) {
		db := subscribableTestDB(true, nil)
		op := &ir.FieldDef{
			Name:         "listOrders",
			HTTPMethod:   "GET",
			RestPath:     "orders",
			Required:     true,
			TypeRef:      ir.TypeRef{Name: "OrderView", IsArray: true},
			Subscribable: &ir.SubscribableConfig{Watches: []string{"Order"}},
		}
		api := subscribableTestAPI(op, false)
		goRes := Run(api, Input{Database: db, GoServer: true})
		if err := goRes.Err(); err == nil || !strings.Contains(err.Error(), "@subscribable") {
			t.Fatalf("Go server err=%v, want @subscribable refusal", err)
		}
		rustRes := Run(api, Input{Database: db, RustOutput: "outputs.api.language: " + registry.LangRust})
		if err := rustRes.Err(); err == nil || !strings.Contains(err.Error(), "@subscribable") {
			t.Fatalf("Rust server err=%v, want @subscribable refusal", err)
		}
	})
}
