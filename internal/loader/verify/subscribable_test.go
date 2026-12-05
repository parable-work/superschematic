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

	t.Run("accepts Go, Rust, and SQLite servers", func(t *testing.T) {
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
		goRes := Run(api, Input{
			Database:         db,
			GoServer:         true,
			DatabaseDialects: []string{registry.SQLDialectSQLite},
		})
		if err := goRes.Err(); err != nil {
			t.Fatalf("Go server unexpected err=%v", err)
		}
		rustRes := Run(api, Input{
			Database:         db,
			RustOutput:       "outputs.api.language: " + registry.LangRust,
			DatabaseDialects: []string{registry.SQLDialectSQLite},
		})
		if err := rustRes.Err(); err != nil {
			t.Fatalf("Rust server unexpected err=%v", err)
		}
		tsRes := Run(api, Input{
			Database:         db,
			TypeScriptServer: true,
			DatabaseDialects: []string{registry.SQLDialectSQLite},
		})
		if err := tsRes.Err(); err != nil {
			t.Fatalf("TypeScript SQLite server unexpected err=%v", err)
		}
	})

	t.Run("derives watched tables from declared @query SQL and queries.lock", func(t *testing.T) {
		db := subscribableTestDB(true, nil)
		db.Types["OrderSummaryParams"] = &ir.TypeDef{
			Name: "OrderSummaryParams",
			Role: ir.RoleEmbeddedStruct,
			Fields: []*ir.FieldDef{
				{Name: "teamId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			},
		}
		db.Types["OrderSummaryRow"] = &ir.TypeDef{
			Name: "OrderSummaryRow",
			Role: ir.RoleEmbeddedStruct,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
				{Name: "teamName", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			},
		}
		db.Types["OrderSummaryQuery"] = &ir.TypeDef{
			Name: "OrderSummaryQuery",
			Role: ir.RoleQuery,
			Query: &ir.QueryDef{
				Name:   "orderSummary",
				Params: "OrderSummaryParams",
				Row:    "OrderSummaryRow",
				SQL:    `SELECT o.id, t.name AS team_name FROM "order" o JOIN team t ON t.id = o.team_id WHERE o.team_id = :teamId`,
			},
		}

		// Case 1: API view with @source(OrderSummaryRow), derived from SQL scan.
		opFromSQL := &ir.FieldDef{
			Name:         "getOrderSummary",
			HTTPMethod:   "GET",
			RestPath:     "orders/summary",
			Required:     true,
			TypeRef:      ir.TypeRef{Name: "OrderSummaryView", IsArray: true},
			Subscribable: &ir.SubscribableConfig{},
		}
		api := ir.NewSchema("shop-api", ir.SchemaKindAPI)
		api.Dependencies = []ir.ServiceRef{{Name: "shop-db", Kind: ir.SchemaKindDB}}
		api.Types["OrderSummaryView"] = &ir.TypeDef{
			Name:   "OrderSummaryView",
			Role:   ir.RoleAPIView,
			Source: &ir.SourceRef{Target: "shop-db.OrderSummaryRow"},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
				{Name: "teamName", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			},
		}
		api.OperationSets = []*ir.OperationSet{
			{Name: "Reports", Operations: []*ir.FieldDef{opFromSQL}},
		}
		res := Run(api, Input{
			Database:      db,
			ExternalTypes: map[string]*ir.TypeDef{"shop-db.OrderSummaryRow": db.Types["OrderSummaryRow"]},
			GoServer:      true,
		})
		if err := res.Err(); err != nil {
			t.Fatalf("unexpected error deriving @query watches from SQL: %v", err)
		}
		if len(opFromSQL.Subscribable.ResolvedWatches) != 2 ||
			opFromSQL.Subscribable.ResolvedWatches[0].Table != "Order" ||
			opFromSQL.Subscribable.ResolvedWatches[1].Table != "Team" {
			t.Fatalf("resolved watches from SQL = %+v, want [Order Team]", opFromSQL.Subscribable.ResolvedWatches)
		}

		// Case 2: queries.lock overrides/supplies watched tables via DatabaseQueryTables.
		opFromLock := &ir.FieldDef{
			Name:         "getOrderSummaryLocked",
			HTTPMethod:   "GET",
			RestPath:     "orders/summary-locked",
			Required:     true,
			TypeRef:      ir.TypeRef{Name: "OrderSummaryRow", IsArray: true},
			Subscribable: &ir.SubscribableConfig{},
		}
		apiLock := ir.NewSchema("shop-api", ir.SchemaKindAPI)
		apiLock.Dependencies = []ir.ServiceRef{{Name: "shop-db", Kind: ir.SchemaKindDB}}
		apiLock.OperationSets = []*ir.OperationSet{
			{Name: "Reports", Operations: []*ir.FieldDef{opFromLock}},
		}
		resLock := CheckSubscribable(apiLock, Input{
			Database:            db,
			DatabaseQueryTables: map[string][]string{"orderSummary": {"Order"}},
		})
		if err := resLock.Err(); err != nil {
			t.Fatalf("unexpected error deriving @query watches from queries.lock: %v", err)
		}
		if len(opFromLock.Subscribable.ResolvedWatches) != 1 || opFromLock.Subscribable.ResolvedWatches[0].Table != "Order" {
			t.Fatalf("resolved watches from lock = %+v, want [Order]", opFromLock.Subscribable.ResolvedWatches)
		}

		// Case 3: refuses when one of the @query's watched tables lacks @notifyChanges.
		dbNoTeamNotify := subscribableTestDB(true, nil)
		dbNoTeamNotify.Types["Team"].NotifyChanges = nil
		dbNoTeamNotify.Types["OrderSummaryParams"] = db.Types["OrderSummaryParams"]
		dbNoTeamNotify.Types["OrderSummaryRow"] = db.Types["OrderSummaryRow"]
		dbNoTeamNotify.Types["OrderSummaryQuery"] = db.Types["OrderSummaryQuery"]
		opMissing := &ir.FieldDef{
			Name:         "getOrderSummaryMissing",
			HTTPMethod:   "GET",
			RestPath:     "orders/summary-missing",
			Required:     true,
			TypeRef:      ir.TypeRef{Name: "OrderSummaryRow", IsArray: true},
			Subscribable: &ir.SubscribableConfig{},
		}
		apiMissing := ir.NewSchema("shop-api", ir.SchemaKindAPI)
		apiMissing.Dependencies = []ir.ServiceRef{{Name: "shop-db", Kind: ir.SchemaKindDB}}
		apiMissing.OperationSets = []*ir.OperationSet{
			{Name: "Reports", Operations: []*ir.FieldDef{opMissing}},
		}
		resMissing := CheckSubscribable(apiMissing, Input{Database: dbNoTeamNotify})
		if err := resMissing.Err(); err == nil || !strings.Contains(err.Error(), "Team") || !strings.Contains(err.Error(), "@notifyChanges") {
			t.Fatalf("got err=%v, want Team @notifyChanges refusal", err)
		}
	})

	t.Run("delta mode validates cursorField and @audience visibility (#927)", func(t *testing.T) {
		db := subscribableTestDB(true, []string{"customerId"})
		db.Types["Order"].Fields = append(db.Types["Order"].Fields,
			&ir.FieldDef{Name: "updatedAt", TypeRef: ir.TypeRef{Name: "Time.DateTime"}, Required: true},
			&ir.FieldDef{Name: "active", TypeRef: ir.TypeRef{Name: "boolean"}, Required: true},
		)
		db.Types["Order"].Audience = &ir.AudienceDef{Owner: "customerId"}

		// Valid authenticated delta operation on @audience table.
		validOp := &ir.FieldDef{
			Name:       "listOrdersDelta",
			HTTPMethod: "GET",
			RestPath:   "orders",
			Auth:       true,
			Required:   true,
			TypeRef:    ir.TypeRef{Name: "OrderView", IsArray: true},
			TableOperation: &ir.TableOperation{
				Kind: ir.TableOperationList,
				Type: "Order",
				By:   []string{"customerId"},
			},
			Subscribable: &ir.SubscribableConfig{
				Mode:            ir.SubscribableModeDelta,
				CursorField:     "updatedAt",
				MaxBackfillRows: intPtr(500),
			},
		}
		api := subscribableTestAPI(validOp, true)
		res := CheckSubscribable(api, Input{Database: db})
		if err := res.Err(); err != nil {
			t.Fatalf("unexpected error on valid delta @audience op: %v", err)
		}
		if len(validOp.Subscribable.ResolvedWatches) != 1 || !validOp.Subscribable.ResolvedWatches[0].AudienceScoped {
			t.Fatalf("expected AudienceScoped=true on resolved watch, got %+v", validOp.Subscribable.ResolvedWatches)
		}
		if len(validOp.Subscribable.ResolvedWatches[0].By) != 0 {
			t.Fatalf("expected @audience table not to narrow out caller-only by filters, got %+v", validOp.Subscribable.ResolvedWatches[0].By)
		}

		// Refuses unauthenticated subscription on @audience table.
		unauthOp := &ir.FieldDef{
			Name:       "listOrdersPublic",
			HTTPMethod: "GET",
			RestPath:   "orders/public",
			Auth:       false,
			Required:   true,
			TypeRef:    ir.TypeRef{Name: "OrderView", IsArray: true},
			Subscribable: &ir.SubscribableConfig{
				Watches:     []string{"Order"},
				Mode:        ir.SubscribableModeDelta,
				CursorField: "updatedAt",
			},
		}
		resUnauth := CheckSubscribable(subscribableTestAPI(unauthOp, true), Input{Database: db})
		if err := resUnauth.Err(); err == nil || !strings.Contains(err.Error(), "@audience") {
			t.Fatalf("got err=%v, want @audience authentication refusal", err)
		}

		// Refuses missing cursorField column.
		missingCursorOp := &ir.FieldDef{
			Name:       "listOrdersMissingCursor",
			HTTPMethod: "GET",
			RestPath:   "orders/missing",
			Auth:       true,
			Required:   true,
			TypeRef:    ir.TypeRef{Name: "OrderView", IsArray: true},
			Subscribable: &ir.SubscribableConfig{
				Watches:     []string{"Order"},
				Mode:        ir.SubscribableModeDelta,
				CursorField: "nonexistentCol",
			},
		}
		resMissing := CheckSubscribable(subscribableTestAPI(missingCursorOp, true), Input{Database: db})
		if err := resMissing.Err(); err == nil || !strings.Contains(err.Error(), "nonexistentCol") {
			t.Fatalf("got err=%v, want missing cursorField refusal", err)
		}

		// Refuses boolean cursorField (not monotonic).
		boolCursorOp := &ir.FieldDef{
			Name:       "listOrdersBoolCursor",
			HTTPMethod: "GET",
			RestPath:   "orders/bool",
			Auth:       true,
			Required:   true,
			TypeRef:    ir.TypeRef{Name: "OrderView", IsArray: true},
			Subscribable: &ir.SubscribableConfig{
				Watches:     []string{"Order"},
				Mode:        ir.SubscribableModeDelta,
				CursorField: "active",
			},
		}
		resBool := CheckSubscribable(subscribableTestAPI(boolCursorOp, true), Input{Database: db})
		if err := resBool.Err(); err == nil || !strings.Contains(err.Error(), "monotonic") {
			t.Fatalf("got err=%v, want monotonic cursorField refusal", err)
		}
	})
}
