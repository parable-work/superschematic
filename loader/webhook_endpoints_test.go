package loader

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

const webhookEndpointsFixtures = "../internal/loader/tsreader/testdata/services/"

// webhookEndpointsDB loads a database of the fixtures.
func webhookEndpointsDB(t *testing.T, name string) *ir.Schema {
	t.Helper()
	db, err := LoadService(filepath.FromSlash(webhookEndpointsFixtures + name))
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// webhookEndpointsAPI loads fixture-webhook-endpoints-api over its database.
func webhookEndpointsAPI(t *testing.T) (api, db *ir.Schema) {
	t.Helper()
	db = webhookEndpointsDB(t, "fixture-webhook-endpoints-db")
	api, err := LoadService(filepath.FromSlash(webhookEndpointsFixtures+"fixture-webhook-endpoints-api"), WithDependencyLoader(func(string) (*ir.Schema, error) { return db, nil }))
	if err != nil {
		t.Fatal(err)
	}
	return api, db
}

func webhookEndpointsFields(fields []*ir.FieldDef) []string {
	var out []string
	for _, fd := range fields {
		name := fd.Name + ":" + fd.TypeRef.Name
		if !fd.Required {
			name += "?"
		}
		out = append(out, name)
	}
	return out
}

// TestWebhookEndpointsTables: a database whose subscriptions take endpoints
// holds the seven columns and the two indexes of #821, each the loader's,
// with the old secret sealed as the secret is; one that does not has what it
// had.
func TestWebhookEndpointsTables(t *testing.T) {
	db := webhookEndpointsDB(t, "fixture-webhook-endpoints-db")
	without := webhookEndpointsDB(t, "fixture-mcp-durable-db")
	subscriptions, deliveries := db.Types["McpEventSubscription"], db.Types["McpEventDelivery"]
	before, beforeDeliveries := without.Types["McpEventSubscription"], without.Types["McpEventDelivery"]

	added := webhookEndpointsFields(subscriptions.Fields)
	for _, fd := range webhookEndpointsFields(before.Fields) {
		i := slices.Index(added, fd)
		if i < 0 {
			t.Fatalf("the subscriptions lost %s", fd)
		}
		added = slices.Delete(added, i, i+1)
	}
	want := []string{"endpoint:boolean", "owner:string?", "description:string?", "disabledAt:Temporal.DateTime?", "disabledReason:string?", "previousSecret:string?", "previousSecretUntil:Temporal.DateTime?"}
	if !slices.Equal(added, want) {
		t.Errorf("endpoints: true adds %v, want %v", added, want)
	}
	for _, fd := range subscriptions.Fields {
		if fd.Origin != ir.OriginMCPEvents && fd.Name != "id" {
			t.Errorf("%s has the origin %q", fd.Name, fd.Origin)
		}
		switch fd.Name {
		case "endpoint":
			if fd.Default == nil || *fd.Default != "false" {
				t.Errorf("endpoint has the default %v, so a row before it would have none", fd.Default)
			}
		case "secret", "previousSecret":
			if !fd.EncryptedAtRest || !fd.Secret {
				t.Errorf("%s is not encrypted at rest", fd.Name)
			}
		}
	}

	indexes := func(td *ir.TypeDef) []string {
		var out []string
		for _, idx := range td.Indexes {
			var keys []string
			for _, key := range idx.Keys {
				keys = append(keys, key.Field)
			}
			out = append(out, idx.Name+"("+strings.Join(keys, ",")+")")
			if idx.Origin != ir.OriginMCPEvents {
				t.Errorf("%s's index %s has the origin %q", td.Name, idx.Name, idx.Origin)
			}
		}
		return out
	}
	if got, had := indexes(subscriptions), indexes(before); !slices.Equal(got, append(had, "owner_created(owner,createdAt)")) {
		t.Errorf("the subscriptions' indexes are %v, and were %v", got, had)
	}
	if got, had := indexes(deliveries), indexes(beforeDeliveries); !slices.Equal(got, append(had, "subscription_created(subscriptionId,createdAt)")) {
		t.Errorf("the deliveries' indexes are %v, and were %v", got, had)
	}
	if !subscriptions.KeepsWebhookEndpoints() || before.KeepsWebhookEndpoints() {
		t.Error("KeepsWebhookEndpoints does not tell the two apart")
	}
}

// TestWebhookEndpointsOperations: the set holds its thirteen operations, in
// order, at their routes, each with a caller, the class's permission and its
// marker, and none of them a tool.
func TestWebhookEndpointsOperations(t *testing.T) {
	api, _ := webhookEndpointsAPI(t)
	set := api.WebhookEndpointSet()
	if set == nil || set.Name != "Webhooks" {
		t.Fatalf("the API's set is %+v", set)
	}
	if cfg := set.WebhookEndpointOperations; cfg.Table != "McpEventSubscription" || cfg.ManagePermission != "webhooks.manage" {
		t.Errorf("the set's options are %+v", cfg)
	}
	var got []string
	for i, op := range set.Operations {
		line := op.Name + " " + op.HTTPMethod + " " + op.RestPath + " ("
		for j, arg := range op.Arguments {
			if j > 0 {
				line += ", "
			}
			line += arg.Name + ":" + arg.TypeRef.Name
			if !arg.Required {
				line += "?"
			}
			if arg.IsQuery != (arg.Name == "all" || arg.Name == "state") {
				t.Errorf("%s: %s is in the query: %v", op.Name, arg.Name, arg.IsQuery)
			}
		}
		line += ") " + op.TypeRef.Name
		if op.TypeRef.IsArray {
			line += "[]"
		}
		if op.Page != nil {
			if op.Page.DefaultLimit != 50 || op.Page.MaxLimit != 200 {
				t.Errorf("%s: the page is %+v", op.Name, op.Page)
			}
			line += " paged"
		}
		if ir.WebhookEndpointManaged(op.Name) {
			line += " managed"
		}
		got = append(got, line)

		if op.Name != ir.WebhookEndpointOperationNames[i] || op.Origin != ir.OriginWebhookEndpoints {
			t.Errorf("operation %d is %s of origin %q", i, op.Name, op.Origin)
		}
		if marker := op.WebhookEndpointOperation; marker == nil || *marker != (ir.WebhookEndpointOperation{Op: op.Name, Database: "fixture-webhook-endpoints-db", Table: "McpEventSubscription"}) {
			t.Errorf("%s: the marker is %+v", op.Name, marker)
		}
		if !op.Auth || op.Public || !slices.Equal(op.Permissions, []string{"webhooks.use"}) {
			t.Errorf("%s: auth %v, public %v, permissions %v", op.Name, op.Auth, op.Public, op.Permissions)
		}
		if op.MCP == nil || !op.MCP.Hidden || op.MCP.HiddenReason != "An MCP client subscribes with events/subscribe; this operation's answer or effect is a webhook of another system (#821)." {
			t.Errorf("%s: mcp %+v", op.Name, op.MCP)
		}
		if op.Docs == nil || op.Docs.Title == "" || op.Docs.Description == "" || op.Docs.Capability == "" {
			t.Errorf("%s: docs %+v", op.Name, op.Docs)
		}
	}
	want := []string{
		"listWebhookEvents GET webhook-events () WebhookEvent[]",
		"createWebhookEndpoint POST webhook-endpoints (input:CreateWebhookEndpointInput) WebhookEndpointSecret",
		"listWebhookEndpoints GET webhook-endpoints (all:boolean?) WebhookEndpoint[] paged managed",
		"getWebhookEndpoint GET webhook-endpoints/{endpointId} (endpointId:Identity.UUID) WebhookEndpoint managed",
		"updateWebhookEndpoint PATCH webhook-endpoints/{endpointId} (endpointId:Identity.UUID, input:UpdateWebhookEndpointInput) WebhookEndpoint",
		"deleteWebhookEndpoint DELETE webhook-endpoints/{endpointId} (endpointId:Identity.UUID) boolean managed",
		"rotateWebhookEndpointSecret POST webhook-endpoints/{endpointId}/rotate-secret (endpointId:Identity.UUID, input:RotateWebhookEndpointSecretInput) WebhookEndpointSecret",
		"enableWebhookEndpoint POST webhook-endpoints/{endpointId}/enable (endpointId:Identity.UUID) WebhookEndpoint",
		"disableWebhookEndpoint POST webhook-endpoints/{endpointId}/disable (endpointId:Identity.UUID) WebhookEndpoint managed",
		"testWebhookEndpoint POST webhook-endpoints/{endpointId}/test (endpointId:Identity.UUID) WebhookDelivery",
		"listWebhookDeliveries GET webhook-endpoints/{endpointId}/deliveries (endpointId:Identity.UUID, state:WebhookDeliveryState?) WebhookDelivery[] paged managed",
		"getWebhookDelivery GET webhook-endpoints/{endpointId}/deliveries/{deliveryId} (endpointId:Identity.UUID, deliveryId:Identity.UUID) WebhookDelivery managed",
		"redeliverWebhookDelivery POST webhook-endpoints/{endpointId}/deliveries/{deliveryId}/redeliver (endpointId:Identity.UUID, deliveryId:Identity.UUID) WebhookDelivery",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the operations are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestWebhookEndpointsTypes: what the operations take and answer. A secret
// is in the answer of a create and a rotation and nowhere else, and no
// answer says when an endpoint ends.
func TestWebhookEndpointsTypes(t *testing.T) {
	api, _ := webhookEndpointsAPI(t)
	for name, want := range map[string][]string{
		"WebhookEvent":                     {"name:string", "description:string?", "filterSchema:Generic.JSON?", "payloadSchema:Generic.JSON"},
		"CreateWebhookEndpointInput":       {"event:string", "url:string", "filter:Generic.JSON?", "description:string?", "secret:string?"},
		"UpdateWebhookEndpointInput":       {"url:string?", "filter:Generic.JSON?", "description:string?"},
		"RotateWebhookEndpointSecretInput": {"secret:string?", "overlapSeconds:Generic.Int64?"},
		"WebhookEndpoint": {"id:Identity.UUID", "event:string", "url:string", "filter:Generic.JSON?", "description:string?", "owner:string", "mine:boolean",
			"status:WebhookEndpointStatus", "disabledAt:Temporal.DateTime?", "disabledReason:WebhookEndpointDisabledReason?", "previousSecretUntil:Temporal.DateTime?",
			"createdAt:Temporal.DateTime", "updatedAt:Temporal.DateTime"},
		"WebhookEndpointSecret": {"endpoint:WebhookEndpoint", "secret:string"},
		"WebhookDelivery": {"id:Identity.UUID", "endpointId:Identity.UUID", "event:string", "eventId:string", "state:WebhookDeliveryState", "attempts:Generic.Int64",
			"nextAttemptAt:Temporal.DateTime?", "lastError:string?", "test:boolean", "createdAt:Temporal.DateTime", "updatedAt:Temporal.DateTime", "payload:Generic.JSON?"},
	} {
		td := api.Types[name]
		if td == nil || td.Origin != ir.OriginWebhookEndpoints {
			t.Errorf("%s is %+v", name, td)
			continue
		}
		if got := webhookEndpointsFields(td.Fields); !slices.Equal(got, want) {
			t.Errorf("%s holds %v, want %v", name, got, want)
		}
	}
	for name, td := range api.Types {
		if td.Origin != ir.OriginWebhookEndpoints {
			continue
		}
		for _, fd := range td.Fields {
			// What masks or prints one of these types leaves its secret out.
			if fd.Secret != (fd.Name == "secret") {
				t.Errorf("%s.%s is marked secret: %v", name, fd.Name, fd.Secret)
			}
		}
	}
	for name, want := range map[string][]string{
		"WebhookEndpointStatus":         {"active", "disabled"},
		"WebhookEndpointDisabledReason": {"owner", "manager", "failures"},
		"WebhookDeliveryState":          {"waiting", "sending", "delivered", "dead"},
	} {
		ed := api.Enums[name]
		if ed == nil || ed.Origin != ir.OriginWebhookEndpoints {
			t.Errorf("%s is %+v", name, ed)
			continue
		}
		var got []string
		for _, value := range ed.Values {
			got = append(got, value.SerializedAs)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s holds %v, want %v", name, got, want)
		}
	}
	for _, fd := range api.Types["RotateWebhookEndpointSecretInput"].Fields {
		if fd.Name == "overlapSeconds" && (fd.ValidateMin == nil || *fd.ValidateMin != 0 || fd.ValidateMax == nil || *fd.ValidateMax != 604800) {
			t.Errorf("overlapSeconds is held to %v and %v", fd.ValidateMin, fd.ValidateMax)
		}
	}
	for _, name := range []string{"Generic.JSON", "Generic.Int64", "Temporal.DateTime", "Identity.UUID"} {
		if api.Scalars[name] == nil || len(api.Scalars[name].TypeMappings) == 0 {
			t.Errorf("the API does not hold the scalar %s", name)
		}
	}
}

// TestWebhookEndpointsWithoutOptions: the options and the clause are
// optional, and with neither any signed-in caller may use the endpoints.
func TestWebhookEndpointsWithoutOptions(t *testing.T) {
	db := webhookEndpointsDB(t, "fixture-webhook-endpoints-db")
	api, err := webhookEndpointsWritten(t, db, `@webhookEndpointOperations(McpEventSubscription)
export abstract class Webhooks {}`)
	if err != nil {
		t.Fatal(err)
	}
	set := api.WebhookEndpointSet()
	if set == nil || len(set.Operations) != 13 || set.WebhookEndpointOperations.ManagePermission != "" {
		t.Fatalf("the set is %+v", set)
	}
	for _, op := range set.Operations {
		if !op.Auth || len(op.Permissions) != 0 {
			t.Errorf("%s: auth %v, permissions %v", op.Name, op.Auth, op.Permissions)
		}
	}
}

// webhookEndpointsWritten loads fixture-webhook-endpoints-api over db, with
// set in place of its @webhookEndpointOperations class.
func webhookEndpointsWritten(t *testing.T, db *ir.Schema, set string) (*ir.Schema, error) {
	t.Helper()
	return webhookEndpointsEdited(t, db, func(source string) string {
		start := strings.Index(source, "@webhookEndpointOperations(")
		end := strings.Index(source, "export abstract class Webhooks {}")
		if start < 0 || end < start {
			t.Fatal("the fixture has no Webhooks class")
		}
		return source[:start] + set + source[end+len("export abstract class Webhooks {}"):]
	})
}

// webhookEndpointsEdited loads a copy of fixture-webhook-endpoints-api over
// db, whose schema file edit changed.
func webhookEndpointsEdited(t *testing.T, db *ir.Schema, edit func(source string) string) (*ir.Schema, error) {
	t.Helper()
	dir := t.TempDir()
	fixture := filepath.Join(filepath.FromSlash(webhookEndpointsFixtures), "fixture-webhook-endpoints-api")
	files := map[string]string{"tsconfig.json": viewTSConfig(t)}
	for _, name := range []string{"package.json", "schema.config.ts", "src/tickets.schema.ts"} {
		data, err := os.ReadFile(filepath.Join(fixture, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(data)
	}
	// What a case writes beside the fixture's own.
	before := strings.Replace(files["src/tickets.schema.ts"], "import {\n  Authenticated,", "import {\n  accessGrantsOperations,\n  publicRoute,\n  Authenticated,", 1)
	files["src/tickets.schema.ts"] = edit(before)
	if files["src/tickets.schema.ts"] == before {
		t.Fatal("the edit changed nothing")
	}
	for name, data := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return LoadService(dir, WithDependencyLoader(func(string) (*ir.Schema, error) { return db, nil }))
}

// TestWebhookEndpointsRefusals: each thing a @webhookEndpointOperations
// class may not say, as the loader refuses it in TypeScript, with what to
// change.
func TestWebhookEndpointsRefusals(t *testing.T) {
	db := webhookEndpointsDB(t, "fixture-webhook-endpoints-db")
	const decorator = "@webhookEndpointOperations(McpEventSubscription)\n"
	written := func(set string) func(*testing.T) (*ir.Schema, error) {
		return func(t *testing.T) (*ir.Schema, error) { return webhookEndpointsWritten(t, db, set) }
	}
	edited := func(old, new string) func(*testing.T) (*ir.Schema, error) {
		return func(t *testing.T) (*ir.Schema, error) {
			return webhookEndpointsEdited(t, db, func(source string) string { return strings.ReplaceAll(source, old, new) })
		}
	}
	for _, tc := range []struct {
		name string
		load func(*testing.T) (*ir.Schema, error)
		want string
	}{
		{"a member", written(decorator + "export abstract class Webhooks {\n  note: string;\n}"),
			"Webhooks: a @webhookEndpointOperations class has no members: the loader adds the routes of the webhook endpoints, and the generated server runs them; move an operation of the project's own to another class"},
		{"an Authenticated base", written(decorator + "export abstract class Webhooks extends Authenticated {}"),
			"Webhooks: a @webhookEndpointOperations class does not extend Authenticated"},
		{"a public set", written("@publicRoute\n" + decorator + "export abstract class Webhooks {}"),
			"Webhooks: @publicRoute on a @webhookEndpointOperations class would register an endpoint for no one"},
		{"twice on one class", written(decorator + decorator + "export abstract class Webhooks {}"),
			"@webhookEndpointOperations appears twice on the class: an API serves its webhook endpoints from one set"},
		{"twice in one API", written(decorator + "export abstract class Webhooks {}\n\n" + decorator + "export abstract class MoreWebhooks {}"),
			"MoreWebhooks: @webhookEndpointOperations appears on Webhooks too: an API serves its webhook endpoints from one set, at /api/webhook-endpoints; remove one"},
		{"beside another set the loader fills", written(decorator + "@accessGrantsOperations({})\nexport abstract class Webhooks {}"),
			"@accessGrantsOperations contradicts @webhookEndpointOperations on the same class: a class takes one of them"},
		{"before another set the loader fills", written("@accessGrantsOperations({})\n" + decorator + "export abstract class Webhooks {}"),
			"@webhookEndpointOperations contradicts @accessGrantsOperations on the same class: a class takes one of them"},
		{"an option it does not take", written("// @ts-expect-error no such option\n@webhookEndpointOperations(McpEventSubscription, { path: \"hooks\" })\nexport abstract class Webhooks {}"),
			"@webhookEndpointOperations takes managePermission, not path"},
		{"an empty managePermission", written("@webhookEndpointOperations(McpEventSubscription, { managePermission: \"\" })\nexport abstract class Webhooks {}"),
			"@webhookEndpointOperations: managePermission names the permission whose holder may list, read, disable and delete every endpoint, as a string"},
		{"a managePermission that is no name", written("@webhookEndpointOperations(McpEventSubscription, { managePermission: \"manage webhooks\" })\nexport abstract class Webhooks {}"),
			`Webhooks: @webhookEndpointOperations names the managePermission "manage webhooks", which is no permission name`},
		{"a table that keeps no subscriptions", written("@webhookEndpointOperations(Ticket)\nexport abstract class Webhooks {}"),
			`Webhooks: @webhookEndpointOperations names Ticket, which keeps no webhook subscriptions; name the @mcpEvents("subscriptions", { endpoints: true }) class of fixture-webhook-endpoints-db`},
		{"no event an endpoint can receive", func(t *testing.T) (*ir.Schema, error) {
			return webhookEndpointsEdited(t, db, func(source string) string {
				return strings.ReplaceAll(strings.ReplaceAll(source, `["poll", "push", "webhook"]`, `["poll"]`), `["webhook"]`, `["poll"]`)
			})
		},
			`fixture-webhook-endpoints-api declares none an endpoint can receive: list "webhook" in the modes of an @mcpEvent`},
		{"an event that takes a test's name", edited(`name: "ticket.opened"`, `name: "webhook.test"`),
			`TicketEvents.opened: @mcpEvent takes the name "webhook.test", which is the event Webhooks sends to test an endpoint; rename it`},
		{"a type the API declares", edited("TicketView", "WebhookDelivery"),
			"Webhooks: @webhookEndpointOperations adds the type WebhookDelivery, and fixture-webhook-endpoints-api already declares or imports one of that name; rename it"},
		{"a route another operation takes", edited(`@rest(HttpMethod.POST, "tickets")`, `@rest(HttpMethod.POST, "webhook-endpoints")`),
			"Webhooks: the operation createWebhookEndpoint it adds is routed at POST /api/webhook-endpoints, which Tickets.createTicket's POST /api/webhook-endpoints also matches: move that route (#821)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.load(t)
			if err == nil {
				t.Fatalf("loaded; want %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("refused with\n%v\nwant\n%s", err, tc.want)
			}
		})
	}
}

// TestWebhookEndpointsRefusedInEveryForm: what a data form can say and
// TypeScript cannot, and what only the database shows, the verification
// pass refuses.
func TestWebhookEndpointsRefusedInEveryForm(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(api, db *ir.Schema, set *ir.OperationSet)
		want   string
	}{
		{"an authored operation", func(_, _ *ir.Schema, set *ir.OperationSet) {
			set.Operations = []*ir.FieldDef{{Name: "extra", TypeRef: ir.TypeRef{Name: "string"}}}
		}, "Webhooks: a @webhookEndpointOperations class has no members"},
		{"an encrypted set", func(_, _ *ir.Schema, set *ir.OperationSet) {
			set.Encrypted = true
		}, "Webhooks: a @webhookEndpointOperations class is not Encrypted"},
		{"a schema that is no API", func(api, _ *ir.Schema, _ *ir.OperationSet) {
			api.Kind = ir.SchemaKindDB
		}, "Webhooks: @webhookEndpointOperations is only allowed in an API schema (this schema has kind DB)"},
		{"a table that takes no endpoint", func(_, db *ir.Schema, _ *ir.OperationSet) {
			db.Types["McpEventSubscription"].MCPEvents.Endpoints = false
		}, `Webhooks: @webhookEndpointOperations names McpEventSubscription, whose table has no column for an endpoint: declare it @mcpEvents("subscriptions", { endpoints: true }) in fixture-webhook-endpoints-db`},
		{"a table the database lacks", func(_, db *ir.Schema, _ *ir.OperationSet) {
			delete(db.Types, "McpEventSubscription")
		}, "Webhooks: @webhookEndpointOperations names McpEventSubscription, which fixture-webhook-endpoints-db does not declare"},
		{"an enum the API declares", func(api, _ *ir.Schema, _ *ir.OperationSet) {
			api.Enums["WebhookDeliveryState"] = &ir.EnumDef{Name: "WebhookDeliveryState"}
		}, "Webhooks: @webhookEndpointOperations adds the enum WebhookDeliveryState, and"},
		{"an operation another set of the namespace takes", func(api, _ *ir.Schema, _ *ir.OperationSet) {
			api.OperationSets = append(api.OperationSets, &ir.OperationSet{Name: "WebhooksOperations", Operations: []*ir.FieldDef{
				{Name: "testWebhookEndpoint", HTTPMethod: "POST", RestPath: "elsewhere", TypeRef: ir.TypeRef{Name: "boolean"}},
			}})
		}, "Webhooks: @webhookEndpointOperations adds the operation testWebhookEndpoint to the namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, db := webhookEndpointsAPI(t)
			set := api.WebhookEndpointSet()
			set.Operations = nil
			for name, td := range api.Types {
				if td.Origin == ir.OriginWebhookEndpoints {
					delete(api.Types, name)
				}
			}
			for name, ed := range api.Enums {
				if ed.Origin == ir.OriginWebhookEndpoints {
					delete(api.Enums, name)
				}
			}
			tc.change(api, db, set)
			webhookEndpointsRefused(t, verify.CheckWebhookEndpointOperations(api, verify.Input{Database: db}), tc.want)
		})
	}

	t.Run("endpoints on another part", func(t *testing.T) {
		db := webhookEndpointsDB(t, "fixture-webhook-endpoints-db")
		db.Types["McpEventLog"].MCPEvents.Endpoints = true
		webhookEndpointsRefused(t, verify.Run(db, verify.Input{}),
			`@mcpEvents("log") on McpEventLog: endpoints is an option of the "subscriptions" part, whose table keeps the webhook endpoints (#821); move it there`)
	})
	t.Run("the fixture is refused nothing", func(t *testing.T) {
		api, db := webhookEndpointsAPI(t)
		for _, d := range verify.CheckWebhookEndpointOperations(api, verify.Input{Database: db}).Errors {
			t.Errorf("refused: %s", d.Msg)
		}
	})
}

func webhookEndpointsRefused(t *testing.T, result *verify.Result, want string) {
	t.Helper()
	var got []string
	for _, d := range result.Errors {
		got = append(got, d.Msg)
	}
	if !slices.ContainsFunc(got, func(message string) bool { return strings.Contains(message, want) }) {
		t.Errorf("refused with %q, want %q among them", got, want)
	}
}
