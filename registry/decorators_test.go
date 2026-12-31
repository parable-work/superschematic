package registry

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func TestNewRegistersCoreDecoratorsForEveryWalkerCase(t *testing.T) {
	reg := New(naming.Naming{})
	want := map[DecoratorTarget][]string{
		TargetType:         {"trait", "source", "envVars", "jsonField", "denyUnknownFields", "strictJSON", "allowUnknownFields", "versioned", "optimistic", "versionGraph", "graphMember", "index", "check", "rawSql", "table", "projection", "join", "behavior", "display", "stack", "server", "database", "network", "environment", "tasks", "task", "taskFamily", "job", "queue", "worker", "enqueueOnChange", "notifyChanges", "stateMachine", "fenced", "audience", "accessGrants", "accessLog", "shareLinks", "invitations", "mentions", "auditChain", "team", "teamMembers", "tenant", "tenantMembers", "tenantScoped", "tenantGlobal", "erasureRoot", "erasure", "classificationPolicy", "classification", "calendarSource", "event", "notifier", "moderation", "channelIdentities", "party", "conversations", "runRequests", "agents", "mcpTasks", "mcpEvents", "imports", "references", "attachments", "searchable", "query", "seedRoles", "seedRows", "deriver", "channel", "key", "app", "behaviorWorker", "providers", "block"},
		TargetField:        {"key", "unique", "searchField", "blindIndex", "jsonField", "uiHidden", "internalMetadata", "temporalFormat", "writeNull", "omitEmpty", "orderedKeys", "conflictUnit", "virtual", "decrypted", "computed", "sourceMustProject", "halfvec", "docs", "purpose", "icon", "uiControl", "display", "column"},
		TargetOperationSet: {"rateLimit", "bodyLimit", "timeout", "requireService", "allowService", "userSessions", "userAdministration", "behaviorOperations", "graphOperations", "rowFeatureOperations", "triageOperations", "accessGrantsOperations", "shareLinkOperations", "invitationOperations", "erasureOperations", "moderationOperations", "webhookEndpointOperations", "importer", "mcpEvents", "auth", "publicRoute", "requirePermission", "mcp"},
		TargetOperation:    {"rest", "requirePermission", "requireOwnership", "auth", "encrypted", "publicRoute", "webhook", "hmacVerified", "manualRouteRegistration", "rateLimit", "bodyLimit", "timeout", "requireService", "allowService", "paginated", "subscribable", "tableOperation", "docs", "mcp", "mcpEvent", "icon", "idempotent", "httpBinaryStream", "autonomy", "linkAccess"},
	}
	total := 0
	for target, names := range want {
		for _, name := range names {
			spec, ok := reg.Decorator(name, target)
			if !ok {
				t.Errorf("core decorator @%s missing for target %v", name, target)
				continue
			}
			if spec.Extension != "" || len(spec.Packages) == 0 {
				t.Errorf("@%s: core spec must have no extension and at least one package: %+v", name, spec)
			}
			total++
		}
	}
	if got := len(reg.Decorators()); got != total {
		t.Errorf("Decorators() = %d specs, want %d", got, total)
	}
	if len(reg.Extensions()) != 0 {
		t.Errorf("core registry lists extensions: %v", reg.Extensions())
	}
}

func TestIsAuthoringPackageCoversNamingAndDecoratorPackages(t *testing.T) {
	reg := New(naming.Naming{})
	for _, pkg := range []string{"@superschematic/api", "@superschematic/db", "@superschematic/schema", "@superschematic/schema-config", "superscalar", "@superschematic/deploy"} {
		if !reg.IsAuthoringPackage(pkg) {
			t.Errorf("%s must be an authoring package by default", pkg)
		}
	}
	if reg.IsAuthoringPackage("@acme/schematic") || reg.IsAuthoringPackage("") {
		t.Fatal("unregistered packages must not be authoring packages")
	}
	err := reg.RegisterDecorator(DecoratorSpec{
		Name: "shelf", Extension: "acme", Packages: []string{"@acme/schematic"}, Target: TargetField,
		Apply: func(Node, []any, Site) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reg.IsAuthoringPackage("@acme/schematic") {
		t.Error("a registered decorator's package must join the authoring set")
	}
	if got := reg.Extensions(); len(got) != 1 || got[0] != "acme" {
		t.Errorf("Extensions() = %v, want [acme]", got)
	}

	fork := New(naming.Naming{ScalarNpmPackage: "@acme/scalars"})
	if !fork.IsAuthoringPackage("@acme/scalars") {
		t.Error("a renamed scalar package must be an authoring package")
	}
}

// The core packages are authoring packages by registration, not by list:
// every core decorator declares one of the @superschematic/* names, so they
// resolve with a Naming whose list names none of them, and a distribution
// that re-exports them under its own scope adds the aliases through
// [package_aliases], which also joins the authoring set.
func TestCorePackagesAreAuthoringByRegistration(t *testing.T) {
	core := []string{pkgAPI, pkgDB, pkgSchema, pkgSchemaConfig}
	bare := New(naming.Naming{AuthoringPackages: []string{"@acme/schematic"}, ScalarNpmPackage: "@acme/scalars"})
	for _, pkg := range core {
		if !bare.IsAuthoringPackage(pkg) {
			t.Errorf("%s must be an authoring package with no list naming it", pkg)
		}
	}
	if bare.IsAuthoringPackage("@acme/db") {
		t.Error("@acme/db is authoring only through Naming.AuthoringPackages or PackageAliases")
	}
	if scope := bare.Naming().AuthoringScope(); scope != "@acme" {
		t.Errorf("AuthoringScope() = %q, want @acme", scope)
	}

	aliased := New(naming.Naming{PackageAliases: map[string]string{"@acme/db": pkgDB}})
	if !aliased.IsAuthoringPackage("@acme/db") {
		t.Error("an aliased specifier must be an authoring package")
	}

	defaults := New(naming.Default())
	for _, pkg := range append(core, "superscalar") {
		if !defaults.IsAuthoringPackage(pkg) {
			t.Errorf("%s must be an authoring package under the defaults", pkg)
		}
	}
	if scope := defaults.Naming().AuthoringScope(); scope != "@superschematic" {
		t.Errorf("AuthoringScope() = %q, want @superschematic (the list must stay single-scope)", scope)
	}
}

func TestRegisterDecoratorValidatesSpec(t *testing.T) {
	reg := New(naming.Naming{})
	noop := func(Node, []any, Site) error { return nil }
	cases := map[string]DecoratorSpec{
		"no package":         {Name: "x", Target: TargetField, Apply: noop},
		"extension no apply": {Name: "x", Extension: "acme", Packages: []string{"@acme/s"}, Target: TargetField},
		"bad args schema":    {Name: "x", Packages: []string{"@acme/s"}, Target: TargetField, Apply: noop, Args: json.RawMessage(`{"type": 12}`)},
	}
	for name, spec := range cases {
		if err := reg.RegisterDecorator(spec); err == nil {
			t.Errorf("%s: expected registration error", name)
		}
	}
}

// TestAnExtensionCannotRegisterACoreWireRule: a decorator is registered once
// for a name and a target, whatever package declares it. An extension that
// registered a field decorator named writeNull, omitEmpty or orderedKeys
// before the core had them is refused when the registry is assembled, with
// an error that names the decorator and the extension, and the registry
// stays failed. The extension's spec never stands in for the core's, so a
// schema's rule is not dropped: nothing loads until the extension stops
// registering the name. The same holds for every other core decorator.
func TestAnExtensionCannotRegisterACoreWireRule(t *testing.T) {
	for _, name := range []string{"writeNull", "omitEmpty", "orderedKeys", "uiHidden"} {
		reg := New(naming.Naming{PackageAliases: map[string]string{"@acme/schema": pkgSchema}})
		err := reg.Use(fakeExtension{name: "acme", register: func(r *Registry) error {
			return r.RegisterDecorator(DecoratorSpec{
				Name: name, Extension: "acme", Packages: []string{"@acme/schema"}, Target: TargetField,
				// A flag in the field's extension slot, which no generator
				// reads.
				Apply: func(n Node, _ []any, _ Site) error {
					return ir.UpdateExtension(n.Field, "acme", func(data *map[string]bool) {
						if *data == nil {
							*data = map[string]bool{}
						}
						(*data)[name] = true
					})
				},
			})
		}})
		want := "registry: extension acme: registry: decorator @" + name + " is already registered for that target"
		if err == nil || err.Error() != want {
			t.Fatalf("@%s: Use = %v, want %q", name, err, want)
		}
		if err := reg.Finalize(); err == nil || err.Error() != want {
			t.Errorf("@%s: Finalize = %v, want the registration's error", name, err)
		}
		spec, ok := reg.Decorator(name, TargetField)
		if !ok || spec.Extension != "" || !spec.DeclaredIn(pkgSchema) {
			t.Errorf("@%s: the core's spec is not the one registered: %+v", name, spec)
		}
	}
	// The name is free on another target: a class decorator named as a
	// field's is a different decorator.
	reg := New(naming.Naming{})
	if err := reg.RegisterDecorator(DecoratorSpec{
		Name: "writeNull", Extension: "acme", Packages: []string{"@acme/schema"}, Target: TargetType,
		Apply: func(Node, []any, Site) error { return nil },
	}); err != nil {
		t.Errorf("@writeNull on a class: %v", err)
	}
}

func TestValidateArgsAndDecodeArgs(t *testing.T) {
	reg := New(naming.Naming{})
	err := reg.RegisterDecorator(DecoratorSpec{
		Name: "shelf", Extension: "acme", Packages: []string{"@acme/schematic"}, Target: TargetField,
		Args:  json.RawMessage(`{"type":"object","required":["aisle"],"properties":{"aisle":{"type":"integer","minimum":0}},"additionalProperties":false}`),
		Apply: func(Node, []any, Site) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := reg.Decorator("shelf", TargetField)
	if err := spec.ValidateArgs([]any{map[string]any{"aisle": float64(3)}}); err != nil {
		t.Errorf("valid argument rejected: %v", err)
	}
	if err := spec.ValidateArgs(nil); err == nil || !strings.Contains(err.Error(), "@shelf takes exactly one argument") {
		t.Errorf("missing argument error = %v", err)
	}
	err = spec.ValidateArgs([]any{map[string]any{"aisle": float64(-1)}})
	if err == nil || !strings.HasPrefix(err.Error(), "@shelf argument:") {
		t.Errorf("schema violation error = %v", err)
	}
	if err := spec.ValidateArgs([]any{map[string]any{"bay": "b"}}); err == nil {
		t.Error("additional property accepted")
	}

	var shelf struct {
		Aisle int `json:"aisle"`
	}
	if err := DecodeArgs([]any{map[string]any{"aisle": float64(3)}}, &shelf); err != nil || shelf.Aisle != 3 {
		t.Errorf("DecodeArgs = %v, shelf = %+v", err, shelf)
	}
	if err := DecodeArgs(nil, &shelf); err == nil {
		t.Error("DecodeArgs accepted zero arguments")
	}

	core, _ := reg.Decorator("key", TargetField)
	if err := core.ValidateArgs([]any{"anything"}); err != nil {
		t.Errorf("decorators without Args must not validate: %v", err)
	}
}

func TestKindErrorAndTargetNames(t *testing.T) {
	reg := New(naming.Naming{})
	source, _ := reg.Decorator("source", TargetType)
	if got := source.KindError("DB"); got != "@source is only allowed in API or General schemas (this service is kind DB)" {
		t.Errorf("KindError = %q", got)
	}
	if !source.AllowsKind("API") || source.AllowsKind("DB") {
		t.Error("AllowsKind disagrees with Kinds")
	}
	if source.Apply != nil {
		t.Error("@source is a frontend marker and must not have Apply")
	}
	for target, want := range map[DecoratorTarget]string{
		TargetType: "a type declaration", TargetField: "a field",
		TargetOperationSet: "an operation set", TargetOperation: "an operation",
	} {
		if target.String() != want {
			t.Errorf("%d.String() = %q, want %q", target, target.String(), want)
		}
	}
}

func TestCoreApplyBodiesReproduceWalkerBehaviour(t *testing.T) {
	reg := New(naming.Naming{})
	apply := func(name string, target DecoratorTarget, n Node, args ...any) error {
		spec, ok := reg.Decorator(name, target)
		if !ok {
			t.Fatalf("no core decorator @%s", name)
		}
		return spec.Apply(n, args, Site{})
	}

	td := &ir.TypeDef{}
	if err := apply("denyUnknownFields", TargetType, Node{Type: td}); err != nil || !td.DenyUnknownFields {
		t.Errorf("denyUnknownFields = %v, err %v", td.DenyUnknownFields, err)
	}
	if err := apply("strictJSON", TargetType, Node{Type: td}); err != nil || !td.StrictJSON {
		t.Errorf("strictJSON = %v, err %v", td.StrictJSON, err)
	}
	if err := apply("index", TargetType, Node{Type: td}, []any{"a", "b"}, map[string]any{"unique": true, "name": "digest"}); err != nil {
		t.Fatal(err)
	}
	if len(td.Indexes) != 1 || !td.Indexes[0].Unique || td.Indexes[0].Name != "digest" || len(td.Indexes[0].Keys) != 2 {
		t.Errorf("index = %+v", td.Indexes)
	}
	err := apply("index", TargetType, Node{Type: td}, []any{"a"}, map[string]any{"name": "Not Snake"})
	var argErr *ArgError
	if !errors.As(err, &argErr) || argErr.Index != 1 || argErr.Msg != `@index name "Not Snake" must be a lowercase identifier (e.g. digest)` {
		t.Errorf("index name error = %v", err)
	}

	for _, name := range []string{"envVars", "versioned", "versionGraph", "graphMember", "trait", "source"} {
		if spec, _ := reg.Decorator(name, TargetType); spec.Apply != nil {
			t.Errorf("@%s must stay a marker: the walker reads it before field resolution", name)
		}
	}
	for _, name := range []string{"rateLimit", "bodyLimit", "timeout"} {
		if spec, _ := reg.Decorator(name, TargetOperation); !spec.RecordsErrors() {
			t.Errorf("@%s on an operation must record errors and keep the operation", name)
		}
	}

	unit := &ir.FieldDef{TypeRef: ir.TypeRef{Name: "Generic.JSON"}}
	if err := apply("conflictUnit", TargetField, Node{Field: unit}, "keyed"); err != nil || unit.ConflictUnit != ir.ConflictUnitKeyed {
		t.Errorf("conflictUnit = %q, err %v", unit.ConflictUnit, err)
	}
	if err := apply("conflictUnit", TargetField, Node{Field: unit}, "rows"); err == nil || err.Error() != `@conflictUnit "rows" is not a strategy (atomic, keyed, jsonSchema, excluded)` {
		t.Errorf("conflictUnit error = %v", err)
	}

	fd := &ir.FieldDef{TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}}
	if err := apply("temporalFormat", TargetField, Node{Field: fd}, "unix_millis"); err != nil || fd.TemporalFormat != "unix_millis" {
		t.Errorf("temporalFormat = %q, err %v", fd.TemporalFormat, err)
	}
	if err := apply("temporalFormat", TargetField, Node{Field: fd}, "weeks"); err == nil || err.Error() != `@temporalFormat "weeks" is not a declared epoch unit (unix, unix_millis, unix_micros, unix_nanos)` {
		t.Errorf("temporalFormat error = %v", err)
	}

	set := &ir.OperationSet{}
	if err := apply("rateLimit", TargetOperationSet, Node{OperationSet: set}, map[string]any{"requestsPerMinute": float64(60)}); err != nil || *set.Middleware.RateLimit != 60 {
		t.Errorf("rateLimit = %+v, err %v", set.Middleware, err)
	}
	if err := apply("timeout", TargetOperationSet, Node{OperationSet: set}, map[string]any{"seconds": "5"}); err == nil || err.Error() != "@timeout requires a literal seconds" {
		t.Errorf("timeout error = %v", err)
	}
	// A limit is a whole number of at least 1: no server can apply 0, and a
	// fraction was truncated, 0.5 seconds to 0.
	for _, tc := range []struct {
		name, key string
		value     float64
		want      string
	}{
		{"rateLimit", "requestsPerMinute", 0, "@rateLimit requestsPerMinute must be a whole number of at least 1, not 0"},
		{"bodyLimit", "megabytes", -2, "@bodyLimit megabytes must be a whole number of at least 1, not -2"},
		{"timeout", "seconds", 0.5, "@timeout seconds must be a whole number of at least 1, not 0.5"},
		{"rateLimit", "requestsPerMinute", 1.5, "@rateLimit requestsPerMinute must be a whole number of at least 1, not 1.5"},
	} {
		limited := &ir.OperationSet{}
		if err := apply(tc.name, TargetOperationSet, Node{OperationSet: limited}, map[string]any{tc.key: tc.value}); err == nil || err.Error() != tc.want {
			t.Errorf("@%s %v error = %v, want %q", tc.name, tc.value, err, tc.want)
		}
	}
	if err := apply("timeout", TargetOperationSet, Node{OperationSet: set}, map[string]any{"seconds": float64(1)}); err != nil || *set.Middleware.Timeout != 1 {
		t.Errorf("timeout = %+v, err %v", set.Middleware, err)
	}

	op := &ir.FieldDef{}
	if err := apply("rest", TargetOperation, Node{Field: op}, "GET", "tenants/{id}"); err != nil || op.HTTPMethod != "GET" || op.RestPath != "tenants/{id}" {
		t.Errorf("rest = %+v, err %v", op, err)
	}
	if err := apply("rest", TargetOperation, Node{Field: op}, "FETCH"); err == nil || err.Error() != `unsupported HTTP method "FETCH"` {
		t.Errorf("rest error = %v", err)
	}
	// A :name segment is a router's parameter, which OpenAPI and every
	// generated router read as text: the path is refused, at the argument,
	// with the braces written in (D100). A colon inside a segment is text.
	for path, want := range map[string]string{
		"businesses/:businessId/export":     `@rest path "businesses/:businessId/export" writes a path parameter as ":businessId", which OpenAPI and the generated routers read as text; write it in braces: "businesses/{businessId}/export"`,
		"/orgs/:org/members/:member/":       `@rest path "/orgs/:org/members/:member/" writes path parameters as ":org" and ":member", which OpenAPI and the generated routers read as text; write it in braces: "/orgs/{org}/members/{member}/"`,
		"a/:b/c/:d/:e":                      `@rest path "a/:b/c/:d/:e" writes path parameters as ":b", ":d" and ":e", which OpenAPI and the generated routers read as text; write it in braces: "a/{b}/c/{d}/{e}"`,
		"orders/{orderId}:cancel":           "",
		"orders/{orderId}/notes/:":          "",
		"reports/{year}/v1:summary/{month}": "",
	} {
		pathOp := &ir.FieldDef{}
		err := apply("rest", TargetOperation, Node{Field: pathOp}, "GET", path)
		switch {
		case want == "" && (err != nil || pathOp.RestPath != path):
			t.Errorf("rest %q = %q, err %v", path, pathOp.RestPath, err)
		case want != "" && (err == nil || err.Error() != want || pathOp.RestPath != ""):
			t.Errorf("rest %q error = %v, RestPath %q; want %s", path, err, pathOp.RestPath, want)
		}
		var argErr *ArgError
		if want != "" && (!errors.As(err, &argErr) || argErr.Index != 1) {
			t.Errorf("rest %q error %v locates no path argument", path, err)
		}
	}
	if err := apply("requirePermission", TargetOperation, Node{Field: op}, []any{}); err == nil || err.Error() != "@requirePermission requires a non-empty array of permission strings" {
		t.Errorf("requirePermission error = %v", err)
	}
	if err := apply("hmacVerified", TargetOperation, Node{Field: op}, map[string]any{"provider": ""}); err == nil || err.Error() != "@hmacVerified requires a literal provider" {
		t.Errorf("hmacVerified error = %v", err)
	}
	if err := apply("bodyLimit", TargetOperation, Node{Field: op}, map[string]any{"megabytes": float64(1)}); err != nil || *op.Middleware.BodyLimit != 1 {
		t.Errorf("operation bodyLimit = %+v, err %v", op.Middleware, err)
	}
}

// TestServiceCallersApply: @requireService and @allowService write the
// operation's or the set's clause, with each from handle as its service
// name; an operation or a set takes one of the pair, once; and a handle
// that is not an API service, or not a handle, is refused at the config.
func TestServiceCallersApply(t *testing.T) {
	reg := New(naming.Naming{})
	apply := func(name string, target DecoratorTarget, n Node, args ...any) error {
		spec, ok := reg.Decorator(name, target)
		if !ok {
			t.Fatalf("no core decorator @%s for %v", name, target)
		}
		if spec.Args != nil {
			t.Errorf("@%s: Args must stay nil, since the config is optional", name)
		}
		return spec.Apply(n, args, Site{})
	}
	handle := func(name, kind string) map[string]any { return map[string]any{"name": name, "kind": kind} }

	op := &ir.FieldDef{}
	if err := apply("requireService", TargetOperation, Node{Field: op}); err != nil {
		t.Fatal(err)
	}
	if want := (&ir.ServiceCallers{Mode: ir.ServiceCallersRequire}); !reflect.DeepEqual(op.ServiceCallers, want) {
		t.Errorf("requireService() = %+v, want %+v", op.ServiceCallers, want)
	}
	if err := apply("allowService", TargetOperation, Node{Field: op}); err == nil || err.Error() != "@allowService contradicts @requireService on the same operation: declare one of them" {
		t.Errorf("both on one operation: %v", err)
	}
	if err := apply("requireService", TargetOperation, Node{Field: op}); err == nil || err.Error() != "@requireService is declared twice on the same operation" {
		t.Errorf("twice on one operation: %v", err)
	}

	set := &ir.OperationSet{}
	from := []any{handle("orders-api", "API"), handle("billing-api", "API")}
	if err := apply("allowService", TargetOperationSet, Node{OperationSet: set}, map[string]any{"from": from}); err != nil {
		t.Fatal(err)
	}
	if want := (&ir.ServiceCallers{Mode: ir.ServiceCallersAllow, From: []string{"orders-api", "billing-api"}}); !reflect.DeepEqual(set.ServiceCallers, want) {
		t.Errorf("allowService({ from }) = %+v, want %+v", set.ServiceCallers, want)
	}
	if err := apply("requireService", TargetOperationSet, Node{OperationSet: set}); err == nil || err.Error() != "@requireService contradicts @allowService on the same operation set: declare one of them" {
		t.Errorf("both on one set: %v", err)
	}

	empty := &ir.FieldDef{}
	if err := apply("requireService", TargetOperation, Node{Field: empty}, map[string]any{"from": []any{}}); err != nil || empty.ServiceCallers.From != nil {
		t.Errorf("from: [] = %+v, err %v; want every edge", empty.ServiceCallers, err)
	}

	for _, tc := range []struct {
		arg  any
		want string
	}{
		{map[string]any{"from": []any{handle("orders-db", "DB")}}, `@requireService from lists "orders-db", a DB service: only an API service's server calls an operation`},
		{map[string]any{"from": []any{"orders-api"}}, "@requireService from entries must be service handles: import the API service's sentinel from its package"},
		{map[string]any{"from": "orders-api"}, "@requireService from must be an array of service handles"},
		{map[string]any{"services": []any{}}, `@requireService config has unknown key "services"`},
		{"orders-api", "@requireService config must be an object literal"},
	} {
		err := apply("requireService", TargetOperation, Node{Field: &ir.FieldDef{}}, tc.arg)
		var argErr *ArgError
		if !errors.As(err, &argErr) || argErr.Index != 0 || argErr.Msg != tc.want {
			t.Errorf("requireService(%v) = %v, want the config error %q", tc.arg, err, tc.want)
		}
	}
	if err := apply("requireService", TargetOperation, Node{Field: &ir.FieldDef{}}, map[string]any{}, map[string]any{}); err == nil || err.Error() != "@requireService takes at most one config object" {
		t.Errorf("two configs: %v", err)
	}
}

// TestIdentityRoutesApply: @userSessions and @userAdministration write the
// set's config, login on and register off by default; a class takes one
// of the two, once; register needs the login; and a key the config does
// not take, or a value of the wrong type, is refused at the config.
func TestIdentityRoutesApply(t *testing.T) {
	reg := New(naming.Naming{})
	apply := func(name string, set *ir.OperationSet, args ...any) error {
		spec, ok := reg.Decorator(name, TargetOperationSet)
		if !ok {
			t.Fatalf("no core decorator @%s for an operation set", name)
		}
		if spec.Args != nil || !spec.DeclaredIn("@superschematic/api") {
			t.Errorf("@%s: Args must stay nil and the package be @superschematic/api: %+v", name, spec)
		}
		return spec.Apply(Node{OperationSet: set}, args, Site{})
	}

	for _, tc := range []struct {
		arg  any
		want ir.UserSessionsConfig
	}{
		{nil, ir.UserSessionsConfig{}},
		{map[string]any{}, ir.UserSessionsConfig{}},
		{map[string]any{"path": "account", "register": true}, ir.UserSessionsConfig{Path: "account", Register: true}},
		{map[string]any{"login": true, "register": false}, ir.UserSessionsConfig{}},
		{map[string]any{"login": false}, ir.UserSessionsConfig{NoLogin: true}},
		{map[string]any{"passwords": true, "register": true}, ir.UserSessionsConfig{Register: true}},
		{map[string]any{"passwords": false, "login": true, "register": false}, ir.UserSessionsConfig{NoPasswords: true}},
		{
			map[string]any{"passwords": false, "apiKeys": true, "oauth": map[string]any{"signInPath": "/auth/start"}},
			ir.UserSessionsConfig{NoPasswords: true, APIKeys: true, OAuth: &ir.IdentityOAuthConfig{SignInPath: "/auth/start"}},
		},
		// D114: apiKeys adds the API key routes, false when absent.
		{map[string]any{"apiKeys": true}, ir.UserSessionsConfig{APIKeys: true}},
		{map[string]any{"apiKeys": false, "register": true}, ir.UserSessionsConfig{Register: true}},
		// #695: oauth true is every default, false none, and an object
		// sets the members it names.
		{map[string]any{"oauth": true}, ir.UserSessionsConfig{OAuth: &ir.IdentityOAuthConfig{}}},
		{map[string]any{"oauth": false}, ir.UserSessionsConfig{}},
		{
			map[string]any{"oauth": map[string]any{
				"accessTokenTtlSeconds": 900.0, "refreshTokenTtlSeconds": 86400.0, "grantMaxTtlSeconds": 86400.0,
				"clients": map[string]any{"registration": false}, "consentPath": "/connect",
			}},
			ir.UserSessionsConfig{OAuth: &ir.IdentityOAuthConfig{
				AccessTokenTTLSeconds: 900, RefreshTokenTTLSeconds: 86400, GrantMaxTTLSeconds: 86400,
				Clients: &ir.IdentityOAuthClients{Registration: new(false)}, ConsentPath: "/connect",
			}},
		},
		// D81: registration, defaultRoles and firstUser; "open" is the
		// default and leaves Registration empty.
		{map[string]any{"register": true, "registration": "open"}, ir.UserSessionsConfig{Register: true}},
		{
			map[string]any{
				"register": true, "registration": "approval", "defaultRoles": []any{"member", "viewer"},
				"firstUser": map[string]any{"role": "admin", "permissions": []any{"identity", "finances"}},
			},
			ir.UserSessionsConfig{
				Register: true, Registration: ir.IdentityRegistrationApproval, DefaultRoles: []string{"member", "viewer"},
				FirstUser: &ir.IdentityFirstUser{Role: "admin", Permissions: []string{"identity", "finances"}},
			},
		},
		// #815: emailConfirmation true, "trusted" or false.
		{map[string]any{"emailConfirmation": true}, ir.UserSessionsConfig{EmailConfirmation: ir.IdentityEmailConfirmationCode}},
		{map[string]any{"emailConfirmation": "trusted"}, ir.UserSessionsConfig{EmailConfirmation: ir.IdentityEmailConfirmationTrusted}},
		{map[string]any{"emailConfirmation": false}, ir.UserSessionsConfig{}},
	} {
		set := &ir.OperationSet{}
		var args []any
		if tc.arg != nil {
			args = []any{tc.arg}
		}
		if err := apply("userSessions", set, args...); err != nil {
			t.Fatalf("userSessions(%v): %v", tc.arg, err)
		}
		if !reflect.DeepEqual(set.UserSessions, &tc.want) {
			t.Errorf("userSessions(%v) = %+v, want %+v", tc.arg, set.UserSessions, tc.want)
		}
	}
	admin := &ir.OperationSet{}
	if err := apply("userAdministration", admin, map[string]any{"path": "admin"}); err != nil {
		t.Fatal(err)
	}
	keyed := &ir.OperationSet{}
	if err := apply("userAdministration", keyed, map[string]any{"apiKeys": true}); err != nil {
		t.Fatal(err)
	}
	if want := (&ir.UserAdministrationConfig{APIKeys: true}); !reflect.DeepEqual(keyed.UserAdministration, want) {
		t.Errorf("userAdministration({apiKeys: true}) = %+v, want %+v", keyed.UserAdministration, want)
	}
	oauthAdmin := &ir.OperationSet{}
	if err := apply("userAdministration", oauthAdmin, map[string]any{"oauth": true}); err != nil {
		t.Fatal(err)
	}
	if want := (&ir.UserAdministrationConfig{OAuth: true}); !reflect.DeepEqual(oauthAdmin.UserAdministration, want) {
		t.Errorf("userAdministration({oauth: true}) = %+v, want %+v", oauthAdmin.UserAdministration, want)
	}
	if want := (&ir.UserAdministrationConfig{Path: "admin"}); !reflect.DeepEqual(admin.UserAdministration, want) {
		t.Errorf("userAdministration({ path }) = %+v, want %+v", admin.UserAdministration, want)
	}

	if err := apply("userAdministration", admin); err == nil || err.Error() != "@userAdministration is declared twice on the same class" {
		t.Errorf("twice on one class: %v", err)
	}
	if err := apply("userSessions", admin); err == nil || err.Error() != "@userSessions contradicts @userAdministration on the same class: a class takes one of them" {
		t.Errorf("both on one class: %v", err)
	}
	sessions := &ir.OperationSet{}
	if err := apply("userSessions", sessions); err != nil {
		t.Fatal(err)
	}
	if err := apply("userAdministration", sessions); err == nil || err.Error() != "@userAdministration contradicts @userSessions on the same class: a class takes one of them" {
		t.Errorf("both on one class: %v", err)
	}

	for _, tc := range []struct {
		name string
		arg  any
		want string
	}{
		{"userSessions", map[string]any{"login": false, "register": true}, "@userSessions: register needs the login; drop register: true or login: false"},
		{"userSessions", map[string]any{"roles": true}, `@userSessions config has unknown key "roles"; it takes apiKeys, defaultRoles, emailConfirmation, firstUser, login, oauth, passwords, path, register and registration`},
		{"userSessions", map[string]any{"login": false, "apiKeys": true}, "@userSessions: apiKeys needs the login, since a key is made by a caller signed in with a session; drop apiKeys: true or login: false"},
		{"userSessions", map[string]any{"registration": "approval"}, "@userSessions: registration configures register, so it needs register: true"},
		{"userSessions", map[string]any{"defaultRoles": []any{"member"}, "firstUser": map[string]any{"role": "admin", "permissions": []any{"identity"}}}, "@userSessions: defaultRoles and firstUser configure register, so they need register: true"},
		{"userSessions", map[string]any{"register": true, "registration": "invite"}, `@userSessions registration must be "open" or "approval"`},
		{"userSessions", map[string]any{"register": true, "defaultRoles": "member"}, "@userSessions defaultRoles must be a list of strings"},
		{"userSessions", map[string]any{"register": true, "defaultRoles": []any{"member", ""}}, "@userSessions defaultRoles holds an empty string"},
		{"userSessions", map[string]any{"register": true, "defaultRoles": []any{"member", "member"}}, `@userSessions defaultRoles names "member" twice`},
		{"userSessions", map[string]any{"register": true, "firstUser": "admin"}, "@userSessions firstUser must be an object literal: { role, permissions }"},
		{"userSessions", map[string]any{"register": true, "firstUser": map[string]any{"permissions": []any{"identity"}}}, "@userSessions firstUser needs role, the name of the administrator's role"},
		{"userSessions", map[string]any{"register": true, "firstUser": map[string]any{"role": "admin"}}, "@userSessions firstUser needs permissions, at least one, which the role carries when register creates it"},
		{"userSessions", map[string]any{"register": true, "firstUser": map[string]any{"role": "admin", "permissions": []any{"identity"}, "roles": []any{}}}, `@userSessions firstUser has unknown key "roles"; it takes role and permissions`},
		{"userSessions", map[string]any{"login": "yes"}, "@userSessions login must be true or false"},
		{"userSessions", map[string]any{"passwords": "no"}, "@userSessions passwords must be true or false"},
		{"userSessions", map[string]any{"passwords": false, "login": false}, "@userSessions: passwords: false serves the API's own sessions, and login: false serves none; use passwords: false alone to issue sessions here with issueSession, or login: false alone for an API whose users sign in through another API of its authDb"},
		{"userSessions", map[string]any{"passwords": false, "register": true}, "@userSessions: register sets the new user's password; drop register: true or passwords: false"},
		{"userSessions", map[string]any{"passwords": false, "registration": "approval"}, "@userSessions: registration configures register, which passwords: false does not serve; drop registration or passwords: false"},
		{"userSessions", map[string]any{"passwords": false, "defaultRoles": []any{"member"}, "registration": "approval"}, "@userSessions: defaultRoles and registration configure register, which passwords: false does not serve; drop defaultRoles and registration or passwords: false"},
		{"userSessions", map[string]any{"oauth": map[string]any{"signInPath": "/auth/start"}}, "@userSessions: oauth.signInPath is where the consent page sends a person to sign in, and the page has a sign-in form of its own unless passwords is false; set passwords: false or drop signInPath"},
		{"userSessions", map[string]any{"passwords": false, "oauth": map[string]any{"signInPath": "/auth/start", "consentPath": "/connect"}}, "@userSessions: oauth.signInPath is the runtime's own consent page's, which consentPath replaces; drop signInPath or consentPath"},
		{"userSessions", map[string]any{"passwords": false, "oauth": map[string]any{"signInPath": "https://example.com/start"}}, "@userSessions oauth.signInPath must be a path on the API's own origin: one leading /, then path characters, such as /auth/start"},
		{"userSessions", map[string]any{"passwords": false, "oauth": map[string]any{"signInPath": "//example.com"}}, "@userSessions oauth.signInPath must be a path on the API's own origin: one leading /, then path characters, such as /auth/start"},
		{"userSessions", map[string]any{"path": 1.0}, "@userSessions path must be a string literal"},
		{"userSessions", "auth", "@userSessions config must be an object literal"},
		{"userSessions", map[string]any{"emailConfirmation": "always"}, `@userSessions emailConfirmation must be true, false or "trusted"`},
		{"userSessions", map[string]any{"login": false, "emailConfirmation": true}, "@userSessions: emailConfirmation needs the login, since a caller confirms the address that is their login; drop emailConfirmation or login: false"},
		{"userSessions", map[string]any{"login": false, "oauth": true}, "@userSessions: oauth needs the login, since a person signs in to consent; drop oauth or login: false"},
		{"userSessions", map[string]any{"oauth": "yes"}, "@userSessions oauth must be true or an object literal: { accessTokenTtlSeconds?, refreshTokenTtlSeconds?, grantMaxTtlSeconds?, clients?, consentPath?, signInPath? }"},
		{"userSessions", map[string]any{"oauth": map[string]any{"issuer": "x"}}, `@userSessions oauth has unknown key "issuer"; it takes accessTokenTtlSeconds, clients, consentPath, grantMaxTtlSeconds, refreshTokenTtlSeconds and signInPath`},
		{"userSessions", map[string]any{"oauth": map[string]any{"accessTokenTtlSeconds": 0.0}}, "@userSessions oauth.accessTokenTtlSeconds must be a positive whole number of seconds"},
		{"userSessions", map[string]any{"oauth": map[string]any{"accessTokenTtlSeconds": 1.5}}, "@userSessions oauth.accessTokenTtlSeconds must be a positive whole number of seconds"},
		{"userSessions", map[string]any{"oauth": map[string]any{"accessTokenTtlSeconds": 2592000.0}}, "@userSessions oauth: an access token's lifetime (2592000 s) must be shorter than a refresh token's (2592000 s)"},
		{"userSessions", map[string]any{"oauth": map[string]any{"grantMaxTtlSeconds": 3600.0 * 24}}, "@userSessions oauth: a refresh token's lifetime (2592000 s) must be no longer than a grant's (86400 s)"},
		{"userSessions", map[string]any{"oauth": map[string]any{"clients": map[string]any{"metadataDocuments": false, "registration": false}}}, "@userSessions oauth.clients turns off both kinds of client, so no client could connect; keep metadataDocuments or registration"},
		{"userSessions", map[string]any{"oauth": map[string]any{"clients": map[string]any{"dcr": true}}}, `@userSessions oauth.clients has unknown key "dcr"; it takes metadataDocuments and registration`},
		{"userSessions", map[string]any{"oauth": map[string]any{"consentPath": ""}}, "@userSessions oauth.consentPath must be a non-empty string, the path or URL of the project's consent page"},
		{"userAdministration", map[string]any{"oauth": "yes"}, "@userAdministration oauth must be true or false"},
		{"userAdministration", map[string]any{"register": true}, `@userAdministration config has unknown key "register"; it takes apiKeys, oauth, path and review`},
		{"userAdministration", map[string]any{"review": "yes"}, "@userAdministration review must be an object literal: { permission }"},
		{"userAdministration", map[string]any{"review": map[string]any{}}, "@userAdministration review needs permission, the permission reviewers must hold"},
		{"userAdministration", map[string]any{"review": map[string]any{"permission": "roles.review", "extra": true}}, `@userAdministration review has unknown key "extra"; it takes permission`},
	} {
		set := &ir.OperationSet{}
		err := apply(tc.name, set, tc.arg)
		var argErr *ArgError
		if !errors.As(err, &argErr) || argErr.Index != 0 || argErr.Msg != tc.want {
			t.Errorf("%s(%v) = %v, want the config error %q", tc.name, tc.arg, err, tc.want)
		}
		if set.IsIdentityRoutes() {
			t.Errorf("%s(%v) failed and still marked the set: %+v", tc.name, tc.arg, set)
		}
	}
	if err := apply("userSessions", &ir.OperationSet{}, map[string]any{}, map[string]any{}); err == nil || err.Error() != "@userSessions takes at most one config object" {
		t.Errorf("two configs: %v", err)
	}
}

// TestGraphOperationsApply: @graphOperations(Root, options) records the
// root a set serves and its options (D138), once per class and not beside
// another set decorator, and refuses an option it has no member for or
// whose value is not the shape it reads. The names inside the options are
// the verification pass's to check.
func TestGraphOperationsApply(t *testing.T) {
	reg := New(naming.Naming{})
	apply := func(name string, set *ir.OperationSet, args ...any) error {
		spec, ok := reg.Decorator(name, TargetOperationSet)
		if !ok {
			t.Fatalf("no core decorator @%s for an operation set", name)
		}
		if spec.Args != nil || !spec.DeclaredIn("@superschematic/api") {
			t.Errorf("@%s: Args must stay nil and the package be @superschematic/api: %+v", name, spec)
		}
		return spec.Apply(Node{OperationSet: set}, args, Site{})
	}
	root := map[string]any{"class": "Recipe"}

	set := &ir.OperationSet{}
	if err := apply("graphOperations", set, root); err != nil {
		t.Fatal(err)
	}
	if want := (&ir.GraphOperationsConfig{Type: "Recipe"}); !reflect.DeepEqual(set.GraphOperations, want) || !set.IsGraphOperations() {
		t.Errorf("graphOperations(Recipe) = %+v, want %+v", set.GraphOperations, want)
	}
	if err := apply("graphOperations", set, root); err == nil || err.Error() != "@graphOperations appears twice on the class: a set serves one graph" {
		t.Errorf("twice on one class: %v", err)
	}
	for _, other := range []string{"userSessions", "userAdministration", "behaviorOperations"} {
		args := []any{}
		if other == "behaviorOperations" {
			args = append(args, map[string]any{"class": "Order"})
		}
		want := "@" + other + " contradicts @graphOperations on the same class: a class takes one of them"
		if err := apply(other, set, args...); err == nil || err.Error() != want {
			t.Errorf("@%s beside it: %v, want %q", other, err, want)
		}
		taken := &ir.OperationSet{}
		if err := apply(other, taken, args...); err != nil {
			t.Fatal(err)
		}
		want = "@graphOperations contradicts @" + other + " on the same class: a class takes one of them"
		if err := apply("graphOperations", taken, root); err == nil || err.Error() != want {
			t.Errorf("after @%s: %v, want %q", other, err, want)
		}
	}

	full := &ir.OperationSet{}
	err := apply("graphOperations", full, root, map[string]any{
		"operations":         []any{"branch", "save", "release"},
		"permissions":        map[string]any{"release": []any{"recipes.release"}},
		"by":                 []any{"createdBy"},
		"overridePermission": "recipes.admin",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := &ir.GraphOperationsConfig{
		Type:               "Recipe",
		Operations:         []string{"branch", "save", "release"},
		Permissions:        map[string][]string{"release": {"recipes.release"}},
		By:                 []string{"createdBy"},
		OverridePermission: "recipes.admin",
	}
	if !reflect.DeepEqual(full.GraphOperations, want) {
		t.Errorf("graphOperations(Recipe, options) = %+v, want %+v", full.GraphOperations, want)
	}

	for _, args := range [][]any{nil, {root, map[string]any{}, map[string]any{}}} {
		err := apply("graphOperations", &ir.OperationSet{}, args...)
		if err == nil || !strings.HasPrefix(err.Error(), "@graphOperations takes the root of the version graph the set serves") {
			t.Errorf("graphOperations(%v): %v", args, err)
		}
	}
	var argErr *ArgError
	err = apply("graphOperations", &ir.OperationSet{}, "Recipe")
	if !errors.As(err, &argErr) || argErr.Index != 0 || !strings.HasPrefix(argErr.Msg, "@graphOperations takes the graph's root as a class, imported from the API's database: want a class") {
		t.Errorf("graphOperations(\"Recipe\") = %v, want the class error", err)
	}
	for _, c := range []struct {
		options any
		want    string
	}{
		{"all", "@graphOperations takes its options as an object, { operations?, permissions?, by?, overridePermission? }"},
		{map[string]any{"paths": true}, "@graphOperations takes operations, permissions, by and overridePermission, not paths"},
		{map[string]any{"operations": []any{}}, "@graphOperations: operations lists the operations the set serves by name, such as \"branch\" or \"save\", at least one"},
		{map[string]any{"operations": "save"}, "@graphOperations: operations lists the operations the set serves by name, such as \"branch\" or \"save\", at least one"},
		{map[string]any{"permissions": []any{"recipes.release"}}, "@graphOperations: permissions names a permission list per operation, { release: [\"recipes.release\"] }"},
		{map[string]any{"permissions": map[string]any{"release": "recipes.release"}}, "@graphOperations: permissions.release lists the permissions the operation needs, at least one"},
		{map[string]any{"by": "createdBy"}, "@graphOperations: by lists the members of a change set's ref that name who may write it: [\"createdBy\"]"},
		{map[string]any{"overridePermission": 3.0}, "@graphOperations: overridePermission names one permission, whose holder writes every change set"},
	} {
		err := apply("graphOperations", &ir.OperationSet{}, root, c.options)
		if !errors.As(err, &argErr) || argErr.Index != 1 || argErr.Msg != c.want {
			t.Errorf("graphOperations(Recipe, %v) = %v, want %q at the options", c.options, err, c.want)
		}
	}
}

// TestBehaviorOperationsApply: @behaviorOperations(Type) records the table
// a set serves (D103), once per class and not beside a user model's route
// set; the set's @auth, @publicRoute and @requirePermission write its
// clause, with the operation's checks; and @requireOwnership has no class
// form.
func TestBehaviorOperationsApply(t *testing.T) {
	reg := New(naming.Naming{})
	apply := func(name string, set *ir.OperationSet, args ...any) error {
		spec, ok := reg.Decorator(name, TargetOperationSet)
		if !ok {
			t.Fatalf("no core decorator @%s for an operation set", name)
		}
		if spec.Args != nil || !spec.DeclaredIn("@superschematic/api") {
			t.Errorf("@%s: Args must stay nil and the package be @superschematic/api: %+v", name, spec)
		}
		return spec.Apply(Node{OperationSet: set}, args, Site{})
	}

	set := &ir.OperationSet{}
	if err := apply("behaviorOperations", set, map[string]any{"class": "Order"}); err != nil {
		t.Fatal(err)
	}
	if want := (&ir.BehaviorOperationsConfig{Type: "Order"}); !reflect.DeepEqual(set.BehaviorOperations, want) || !set.IsBehaviorOperations() {
		t.Errorf("behaviorOperations(Order) = %+v, want %+v", set.BehaviorOperations, want)
	}
	if err := apply("behaviorOperations", set, map[string]any{"class": "Shipment"}); err == nil || err.Error() != "@behaviorOperations appears twice on the class: a set serves one table" {
		t.Errorf("twice on one class: %v", err)
	}
	if err := apply("userSessions", set); err == nil || err.Error() != "@userSessions contradicts @behaviorOperations on the same class: a class takes one of them" {
		t.Errorf("@userSessions beside it: %v", err)
	}
	if err := apply("userAdministration", set); err == nil || err.Error() != "@userAdministration contradicts @behaviorOperations on the same class: a class takes one of them" {
		t.Errorf("@userAdministration beside it: %v", err)
	}
	for _, other := range []string{"userSessions", "userAdministration"} {
		routes := &ir.OperationSet{}
		if err := apply(other, routes); err != nil {
			t.Fatal(err)
		}
		want := "@behaviorOperations contradicts @" + other + " on the same class: a class takes one of them"
		if err := apply("behaviorOperations", routes, map[string]any{"class": "Order"}); err == nil || err.Error() != want {
			t.Errorf("after @%s: %v, want %q", other, err, want)
		}
	}

	for _, args := range [][]any{nil, {map[string]any{"class": "Order"}, map[string]any{}, map[string]any{}}} {
		err := apply("behaviorOperations", &ir.OperationSet{}, args...)
		if err == nil || !strings.HasPrefix(err.Error(), "@behaviorOperations takes the table whose behaviors' operations the set serves") {
			t.Errorf("behaviorOperations(%v): %v", args, err)
		}
	}
	err := apply("behaviorOperations", &ir.OperationSet{}, "Order")
	var argErr *ArgError
	if !errors.As(err, &argErr) || argErr.Index != 0 || !strings.HasPrefix(argErr.Msg, "@behaviorOperations takes the table as a class, imported from the API's database: want a class") {
		t.Errorf("behaviorOperations(\"Order\") = %v, want the class error", err)
	}

	withMCP := &ir.OperationSet{}
	if err := apply("behaviorOperations", withMCP, map[string]any{"class": "Order"}, map[string]any{
		"mcp": map[string]any{
			"writeInvocationPolicy": "ask",
			"behaviors": map[string]any{
				"comments": map[string]any{"hidden": true, "reason": "Keep MCP tool count small."},
			},
			"operations": map[string]any{
				"comments.list": map[string]any{"hidden": false},
				"comments.post": map[string]any{"hidden": false, "invocationPolicy": "ask"},
			},
		},
	}); err != nil {
		t.Fatalf("behaviorOperations(Order, { mcp }): %v", err)
	}
	wantMCP := &ir.BehaviorOperationsConfig{
		Type: "Order",
		MCP: &ir.BehaviorOperationsMCP{
			WriteInvocationPolicy: "ask",
			Behaviors: map[string]*ir.BehaviorOperationMCP{
				"comments": {Hidden: true, Reason: "Keep MCP tool count small."},
			},
			Operations: map[string]*ir.BehaviorOperationMCP{
				"comments.list": {},
				"comments.post": {InvocationPolicy: "ask"},
			},
		},
	}
	if !reflect.DeepEqual(withMCP.BehaviorOperations, wantMCP) {
		t.Errorf("behaviorOperations(Order, { mcp }) = %+v, want %+v", withMCP.BehaviorOperations, wantMCP)
	}

	// The operations that also take a batch of rows (#819).
	withBatch := &ir.OperationSet{}
	if err := apply("behaviorOperations", withBatch, map[string]any{"class": "Order"}, map[string]any{
		"batch": map[string]any{"status.transition": true, "statusHold": map[string]any{"max": float64(20)}},
	}); err != nil {
		t.Fatalf("behaviorOperations(Order, { batch }): %v", err)
	}
	if want := map[string]*ir.BatchConfig{"status.transition": {}, "statusHold": {Max: 20}}; !reflect.DeepEqual(withBatch.BehaviorOperations.Batch, want) {
		t.Errorf("behaviorOperations(Order, { batch }) = %+v, want %+v", withBatch.BehaviorOperations.Batch, want)
	}

	for _, c := range []struct {
		options any
		want    string
	}{
		{"bad", "@behaviorOperations takes its options as an object, { mcp?, batch? }"},
		{map[string]any{"other": true}, "@behaviorOperations takes mcp and batch, not other"},
		{map[string]any{"batch": map[string]any{}}, "@behaviorOperations: batch is an object of the operations that take a batch, by \"<use>.<op>\" or operation name: { batch: { \"status.transition\": true } }"},
		{map[string]any{"batch": map[string]any{"status.transition": false}}, "@behaviorOperations: batch.status.transition is true, for at most 100 rows a request, or { max }, a whole number of rows from 1 to 1000"},
		{map[string]any{"mcp": "yes"}, "@behaviorOperations: mcp must be an object literal"},
		{map[string]any{"mcp": map[string]any{"hidden": true}}, "@behaviorOperations: mcp: hidden: true requires a non-empty reason"},
		{map[string]any{"mcp": map[string]any{"reason": "orphan"}}, "@behaviorOperations: mcp: reason applies only when hidden is true"},
		{map[string]any{"mcp": map[string]any{"hidden": true, "reason": "no", "invocationPolicy": "ask"}}, "@behaviorOperations: mcp: hidden: true cannot be combined with invocationPolicy or writeInvocationPolicy"},
		{map[string]any{"mcp": map[string]any{"invocationPolicy": "never"}}, `@behaviorOperations: mcp.invocationPolicy: invocationPolicy "never" is not one of "auto", "ask"`},
		{map[string]any{"mcp": map[string]any{"operations": map[string]any{"comments.post": map[string]any{"writeInvocationPolicy": "ask"}}}}, "@behaviorOperations: mcp.operations.comments.post does not take writeInvocationPolicy; use invocationPolicy on an individual operation"},
	} {
		err := apply("behaviorOperations", &ir.OperationSet{}, map[string]any{"class": "Order"}, c.options)
		if !errors.As(err, &argErr) || argErr.Index != 1 || argErr.Msg != c.want {
			t.Errorf("behaviorOperations(Order, %v) = %v, want %q at options", c.options, err, c.want)
		}
	}

	clause := &ir.OperationSet{}
	if err := apply("auth", clause); err != nil {
		t.Fatal(err)
	}
	if err := apply("publicRoute", clause); err != nil {
		t.Fatal(err)
	}
	if err := apply("requirePermission", clause, []any{"orders.write", "orders.read"}); err != nil {
		t.Fatal(err)
	}
	if !clause.Auth || !clause.Public || !reflect.DeepEqual(clause.Permissions, []string{"orders.write", "orders.read"}) {
		t.Errorf("the set's clause = auth %v, public %v, permissions %v", clause.Auth, clause.Public, clause.Permissions)
	}
	for _, tc := range []struct {
		args []any
		want string
	}{
		{nil, "@requirePermission takes exactly one array argument"},
		{[]any{[]any{}}, "@requirePermission requires a non-empty array of permission strings"},
		{[]any{"orders.write"}, "@requirePermission requires a non-empty array of permission strings"},
		{[]any{[]any{1.0}}, "@requirePermission entries must be string literals"},
	} {
		if err := apply("requirePermission", &ir.OperationSet{}, tc.args...); err == nil || err.Error() != tc.want {
			t.Errorf("requirePermission(%v) on a set = %v, want %q", tc.args, err, tc.want)
		}
	}
	if _, ok := reg.Decorator("requireOwnership", TargetOperationSet); ok {
		t.Error("@requireOwnership is registered for an operation set; it has no class form (D103)")
	}
}
