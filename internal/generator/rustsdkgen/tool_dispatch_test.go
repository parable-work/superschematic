package rustsdkgen

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sdkgen/sdktest"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/internal/loader/batchops"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// mcpFixture is the API whose operations the tool dispatch's tests call:
// a read by a path value, a read with query parameters, two writes with a
// JSON body, a hidden tool and an operation with no @mcp.
const mcpFixture = "fixture-mcp"

// withOrderExport turns the fixture's ordinary string-returning exportOrders
// into a list export (#820), whose SDK method returns ExportRows<Order>.
func withOrderExport(schema *ir.Schema) {
	for _, set := range schema.OperationSets {
		if op := set.Operation("exportOrders"); op != nil {
			op.TypeRef = set.Operation("listOrders").TypeRef
			op.ExportOperation = &ir.ExportOperation{Operation: "listOrders"}
			op.HTTPBinaryStream = &ir.HTTPBinaryStreamDef{ContentType: batchops.ExportContentType}
		}
	}
}

// loadDispatchAPI loads fixture with its edits applied and generates its
// API.
func loadDispatchAPI(t *testing.T, fixture string, edits ...func(*ir.Schema)) (*ir.Schema, *apigen.APIOutput) {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture))
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	for _, edit := range edits {
		edit(schema)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: fixture, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return schema, apiOutput
}

// writeDispatchSDK writes the Rust SDK of apiOutput to sdkDir, with the
// tool dispatch when dispatch is set (outputs.sdk.rust.mcpDispatch).
func writeDispatchSDK(t *testing.T, fixture string, apiOutput *apigen.APIOutput, sdkDir, typesDir string, dispatch bool) *SDKOutput {
	t.Helper()
	sdkOutput, err := Generate(apiOutput, naming.Default().RustSDKCrate(fixture), naming.Default().RustTypesCrate(fixture), nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	sdkOutput.MCPDispatch = dispatch
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	return sdkOutput
}

// TestToolDispatchIsWrittenOnlyWhenAsked: without mcpDispatch the crate
// has no src/tool_dispatch.rs, no tool_dispatch module and no request-body
// shaper, and every other file is the one the build writes with it but
// for src/lib.rs, src/client.rs and src/sdk.rs, which carry the module and
// the shaper, and README.md, which describes the dispatch.
func TestToolDispatchIsWrittenOnlyWhenAsked(t *testing.T) {
	_, apiOutput := loadDispatchAPI(t, mcpFixture, withOrderExport)
	root := t.TempDir()
	plain, with := filepath.Join(root, "plain"), filepath.Join(root, "with")
	writeDispatchSDK(t, mcpFixture, apiOutput, plain, filepath.Join(root, "types"), false)
	writeDispatchSDK(t, mcpFixture, apiOutput, with, filepath.Join(root, "types"), true)

	if _, err := os.Stat(filepath.Join(plain, "src", "tool_dispatch.rs")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("without mcpDispatch src/tool_dispatch.rs is written (%v)", err)
	}
	read := func(dir, file string) string {
		t.Helper()
		source, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		return string(source)
	}
	if !strings.Contains(read(plain, "src/namespaces/order.rs"), "runtime::ExportRows<types::Order>") {
		t.Error("the SDK lost its typed export method")
	}
	for _, file := range []string{"tools/schema.json", "src/tool_dispatch.rs"} {
		source := read(with, file)
		if strings.Contains(source, "order.exportOrders") || !strings.Contains(source, "order.listOrders") {
			t.Errorf("%s must offer the list alone as a tool", file)
		}
	}
	for _, file := range goldentest.ListFiles(t, with) {
		differs := map[string]bool{"src/lib.rs": true, "src/client.rs": true, "src/sdk.rs": true, "README.md": true}
		switch rel := filepath.ToSlash(file); {
		case rel == "src/tool_dispatch.rs":
		case differs[rel]:
			for _, word := range []string{"tool_dispatch", "RequestBodyShaper", "request_body_shaper"} {
				if strings.Contains(read(plain, file), word) {
					t.Errorf("without mcpDispatch %s holds %s", rel, word)
				}
			}
		default:
			if read(plain, file) != read(with, file) {
				t.Errorf("%s differs with mcpDispatch", rel)
			}
		}
	}
	for file, wants := range map[string][]string{
		"src/lib.rs": {"pub mod tool_dispatch;"},
		"src/client.rs": {
			"pub(crate) type RequestBodyShaper = Arc<dyn Fn(&mut Value) + Send + Sync>;",
			"pub(crate) fn with_request_body_shaper(&self, shaper: RequestBodyShaper) -> Self {",
			"let request = json_body(request, method, self.shaped(body.clone()));",
			"self.send(json_body(request, method, self.shaped(body))).await",
		},
		"src/sdk.rs": {"pub(crate) fn with_request_body_shaper(&self, shaper: crate::client::RequestBodyShaper) -> Self {"},
		"README.md":  {"## Tool Dispatch", "`tool_dispatch::dispatch_tool(&sdk, name, arguments, options)`"},
	} {
		for _, want := range wants {
			if !strings.Contains(read(with, file), want) {
				t.Errorf("with mcpDispatch %s lacks %q", file, want)
			}
		}
	}
}

// TestToolDispatchCallsEachToolByItsName pins src/tool_dispatch.rs of
// fixture-mcp: an arm for each tool of tools/schema.json, visible to MCP
// or not, by its name there, each argument bound to the path, the query
// struct or the input of the tool's method. Regenerate with:
// go test ./internal/generator/rustsdkgen -run TestToolDispatchCallsEachToolByItsName -update
func TestToolDispatchCallsEachToolByItsName(t *testing.T) {
	_, apiOutput := loadDispatchAPI(t, mcpFixture)
	sdkDir := filepath.Join(t.TempDir(), "sdk")
	sdkOutput := writeDispatchSDK(t, mcpFixture, apiOutput, sdkDir, filepath.Join(t.TempDir(), "types"), true)
	compareToolsGolden(t, sdkDir, mcpFixture+"-dispatch", "src/tool_dispatch.rs")

	source, err := os.ReadFile(filepath.Join(sdkDir, "src", "tool_dispatch.rs"))
	if err != nil {
		t.Fatal(err)
	}
	tools, err := GenerateTools(sdkOutput, apiOutput, nestedArraysClock)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 6 {
		t.Fatalf("%s has %d tools, want 6", mcpFixture, len(tools.Tools))
	}
	for _, tool := range tools.Tools {
		if arm := `        "` + tool.Name + `" => Box::pin(async move {`; strings.Count(string(source), arm) != 1 {
			t.Errorf("src/tool_dispatch.rs has no one arm %s", arm)
		}
	}
	for _, want := range []string{
		`known(args, &["id"])?;`,
		`let id: types::IdentityUUID = field(args, "id")?;`,
		"let answer = sdk.order\n                .get_order(\n                    id,\n                    options,\n                )",
		`known(args, &["limit", "statuses"])?;`,
		"let query = crate::namespaces::order::ListOrdersQueryParams {\n                statuses: field(args, \"statuses\")?,\n                limit: field(args, \"limit\")?,\n            };",
		`let sent = sent_input(args, &[("requestId", "requestId"), ("orderId", "orderId"), ("reason", "reason"), ("pickup", "pickup"), ("labels", "labels")]);`,
		"let input: types::ReturnRequest = input(&sent)?;",
		"let sdk = &sdk.with_request_body_shaper(Arc::new(move |body: &mut Value| keep_sent_fields(body, &sent)));",
		`known(args, &["id", "note", "revision"])?;`,
		"_ => Err(ToolDispatchError::UnknownTool(tool.to_string())),",
	} {
		if !strings.Contains(string(source), want) {
			t.Errorf("src/tool_dispatch.rs lacks %q", want)
		}
	}
}

// TestToolDispatchBindsEveryToolOfEachFixture builds the dispatch of each
// fixture's SDK: its arms are the tools of tools/schema.json, and each
// arm's arguments are the tool's parameters there, which buildToolDispatch
// checks. A paged list's cursor and limit and a filter are fields of the
// query struct, a filter read into the method's typed one, a member per
// field by its shape (#1009); an @idempotent
// operation's key is an option of the call; and an operation of a scoped
// namespace, a file upload and an encrypted body are tools the dispatch
// names and does not call.
func TestToolDispatchBindsEveryToolOfEachFixture(t *testing.T) {
	arms := map[string]dispatchTool{}
	idempotent, table, err := sdktest.LoadIdempotentService()
	if err != nil {
		t.Fatal(err)
	}
	keyedAPI, err := apigen.Generate(idempotent, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: sdktest.IdempotentService, Clock: nestedArraysClock, IdempotencyTable: table})
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []string{mcpFixture, nestedArraysService, "fixture-paged-api", "fixture-api", "fixture-user-routes-api", "fixture-webhooks-api", sdktest.IdempotentService} {
		apiOutput := keyedAPI
		if fixture != sdktest.IdempotentService {
			_, apiOutput = loadDispatchAPI(t, fixture)
		}
		sdkOutput, err := Generate(apiOutput, "", "", nestedArraysClock)
		if err != nil {
			t.Fatalf("%s: Generate: %v", fixture, err)
		}
		tools, err := GenerateTools(sdkOutput, apiOutput, nestedArraysClock)
		if err != nil {
			t.Fatalf("%s: GenerateTools: %v", fixture, err)
		}
		dispatch, err := buildToolDispatch(sdkOutput, apiOutput, tools)
		if err != nil {
			t.Fatalf("%s: %v", fixture, err)
		}
		if len(dispatch.Tools) != len(tools.Tools) || len(dispatch.Tools) == 0 {
			t.Errorf("%s: the dispatch has %d arms for %d tools", fixture, len(dispatch.Tools), len(tools.Tools))
		}
		for _, arm := range dispatch.Tools {
			arms[fixture+" "+arm.Name] = arm
		}
	}

	parts := arms["fixture-paged-api catalog.listParts"]
	if strings.Join(parts.Keys, " ") != "cursor filter limit sort" {
		t.Errorf("catalog.listParts: arguments %v", parts.Keys)
	}
	if filter := parts.Filter; filter == nil {
		t.Errorf("catalog.listParts: the dispatch reads no filter")
	} else {
		var members []string
		for _, field := range filter.Fields {
			members = append(members, field.Name+" "+field.RustName+" "+field.Reader)
		}
		want := "id id filter_equals; name name filter_text; kind kind filter_equals; quantity quantity filter_ordered; " +
			"weight weight filter_ordered; price price filter_ordered; discontinued discontinued filter_equals; " +
			"madeAt made_at filter_ordered; retiredOn retired_on filter_ordered; supplierId supplier_id filter_equals"
		if filter.Key != "filter" || filter.Struct != "crate::namespaces::catalog::ListPartsFilter" || !filter.Groups || strings.Join(members, "; ") != want {
			t.Errorf("catalog.listParts: filter %s into %s, groups %t, members\n%s\nwant\n%s", filter.Key, filter.Struct, filter.Groups, strings.Join(members, "; "), want)
		}
	}
	var unsupported, keyed []string
	for name, arm := range arms {
		if !arm.Dispatches() {
			unsupported = append(unsupported, name+": "+arm.Unsupported)
		}
		if arm.IdempotencyKey != "" {
			keyed = append(keyed, name+" "+arm.IdempotencyKey)
		}
	}
	sort.Strings(unsupported)
	want := "fixture-api tenant.createTenant: an encrypted body; fixture-api tenant.customHandler: an encrypted body; fixture-api tenant.updateSecret: an encrypted body"
	if strings.Join(unsupported, "; ") != want {
		t.Errorf("tools the dispatch names and does not call:\n%s\nwant\n%s", strings.Join(unsupported, "; "), want)
	}
	if len(keyed) == 0 {
		t.Errorf("no tool of %s takes its Idempotency-Key as an option", sdktest.IdempotentService)
	}
	for _, each := range keyed {
		if !strings.HasSuffix(each, " idempotencyKey") {
			t.Errorf("%s: the key's argument is not idempotencyKey", each)
		}
	}
}

// TestToolDispatchRefusesAToolItsMethodDoesNotMatch: a tool whose
// parameters are not the arguments its method takes fails the build, by
// the tool's name, so the dispatch never drops or invents an argument.
func TestToolDispatchRefusesAToolItsMethodDoesNotMatch(t *testing.T) {
	_, apiOutput := loadDispatchAPI(t, mcpFixture)
	sdkOutput, err := Generate(apiOutput, "", "", nestedArraysClock)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := GenerateTools(sdkOutput, apiOutput, nestedArraysClock)
	if err != nil {
		t.Fatal(err)
	}
	for i := range tools.Tools {
		if tools.Tools[i].Name == "order.getOrder" {
			tools.Tools[i].Parameters.Properties["verbose"] = JSONSchemaProperty{Type: "boolean"}
		}
	}
	_, err = buildToolDispatch(sdkOutput, apiOutput, tools)
	if err == nil || !strings.Contains(err.Error(), "tool order.getOrder: its parameters in tools/schema.json are id, verbose, and its method get_order takes id") {
		t.Errorf("buildToolDispatch: %v", err)
	}
}
