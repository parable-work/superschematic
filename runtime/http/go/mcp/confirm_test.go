package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/http/go/idempotency"
	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/requestctx"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/routing"
	"github.com/parable-work/superschematic/runtime/http/go/session"
)

// The confirmation of a call of a tool whose invocation policy is ask
// (D93), as the TypeScript runtime's mcpconfirm.test.ts and the Rust
// runtime's tests/mcp_confirm.rs hold it: tokens the TypeScript runtime
// minted (runtime/http/rust/tests/testdata/mcp/confirm_vectors.json)
// redeem here, once, and the canonical JSON they bind is written alike;
// and the endpoint of a router asks before it runs, and asks no one about
// a call its route would refuse (D98).

const vectorsPath = "../../rust/tests/testdata/mcp/confirm_vectors.json"

type vectorFile struct {
	Key        string `json:"key"`
	Now        int64  `json:"now"`
	TTLSeconds int    `json:"ttlSeconds"`
	Canonical  []struct {
		JSON      string `json:"json"`
		Canonical string `json:"canonical"`
	} `json:"canonical"`
	Tokens []struct {
		Tool, Caller, Scope, Mode, Args, Token, ExpiresAt string
	} `json:"tokens"`
}

func loadVectors(t *testing.T) vectorFile {
	data, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var vectors vectorFile
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	return vectors
}

func argsOf(t *testing.T, text string) map[string]any {
	value, err := decodeJSON([]byte(text))
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return value.(map[string]any)
}

func TestCanonicalJSONIsTheTypeScriptRuntimes(t *testing.T) {
	for _, c := range loadVectors(t).Canonical {
		value, err := decodeJSON([]byte(c.JSON))
		if err != nil {
			t.Fatal(err)
		}
		if got := CanonicalJSON(value); got != c.Canonical {
			t.Errorf("CanonicalJSON(%s) = %s, want %s", c.JSON, got, c.Canonical)
		}
	}
}

func TestATokenTheTypeScriptRuntimeMintedRedeemsHereOnce(t *testing.T) {
	vectors := loadVectors(t)
	now := time.UnixMilli(vectors.Now)
	for _, token := range vectors.Tokens {
		confirmations, err := NewConfirmations(ConfirmationOptions{Key: []byte(vectors.Key), Scope: token.Scope, TTL: time.Duration(vectors.TTLSeconds) * time.Second, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		binding := ConfirmationBinding{Tool: token.Tool, Caller: token.Caller, Args: argsOf(t, token.Args)}
		other := ModeElicit
		if token.Mode == string(ModeElicit) {
			other = ModeToken
		}
		ctx := context.Background()
		if refused, _ := confirmations.Redeem(ctx, token.Token, other, binding); refused != RefusedMismatch {
			t.Errorf("%s in the other mode = %q, want mismatch", token.Tool, refused)
		}
		if refused, _ := confirmations.Redeem(ctx, token.Token, ConfirmationMode(token.Mode), binding); refused != "" {
			t.Errorf("%s = %q, want it redeemed", token.Tool, refused)
		}
		if refused, _ := confirmations.Redeem(ctx, token.Token, ConfirmationMode(token.Mode), binding); refused != RefusedUsed {
			t.Errorf("%s again = %q, want used", token.Tool, refused)
		}
		minted, err := confirmations.Mint(ModeToken, binding)
		if err != nil {
			t.Fatal(err)
		}
		if minted.ExpiresAt != token.ExpiresAt {
			t.Errorf("a token minted at the vectors' clock expires at %s, want %s", minted.ExpiresAt, token.ExpiresAt)
		}
		if parts := strings.Split(minted.Token, "."); parts[4] != strings.Split(token.Token, ".")[4] {
			t.Errorf("%s binds its call as %s, the TypeScript runtime as %s", token.Tool, parts[4], strings.Split(token.Token, ".")[4])
		}
	}
}

func TestATokenRefusesAnotherCallAKeyItWasNotMintedWithAndItsEnd(t *testing.T) {
	key := []byte("kkkkkkkkkkkkkkkkeeeeeeeeeeeeeeeey")
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	confirmations, _ := NewConfirmations(ConfirmationOptions{Key: key, Scope: "items-api", TTL: time.Minute, Now: clock})
	binding := ConfirmationBinding{Tool: "rename_item", Caller: `["ada",null]`, Args: map[string]any{"id": "i1"}}
	minted, _ := confirmations.Mint(ModeToken, binding)
	ctx := context.Background()
	other := binding
	other.Args = map[string]any{"id": "i2"}
	if refused, _ := confirmations.Redeem(ctx, minted.Token, ModeToken, other); refused != RefusedMismatch {
		t.Errorf("another call's = %q, want mismatch", refused)
	}
	someone := binding
	someone.Caller = `["bo",null]`
	if refused, _ := confirmations.Redeem(ctx, minted.Token, ModeToken, someone); refused != RefusedMismatch {
		t.Errorf("another caller's = %q, want mismatch", refused)
	}
	foreign, _ := NewConfirmations(ConfirmationOptions{Key: []byte("kkkkkkkkkkkkkkkkeeeeeeeeeeeeeeeez"), Scope: "items-api", Now: clock})
	if refused, _ := foreign.Redeem(ctx, minted.Token, ModeToken, binding); refused != RefusedInvalid {
		t.Errorf("under another key = %q, want invalid", refused)
	}
	for _, tampered := range []any{strings.Replace(minted.Token, "v1.token.", "v1.elicit.", 1), minted.Token + "x", "v1.token", 7} {
		if refused, _ := confirmations.Redeem(ctx, tampered, ModeToken, binding); refused != RefusedInvalid {
			t.Errorf("%v = %q, want invalid", tampered, refused)
		}
	}
	now = now.Add(time.Minute)
	if refused, _ := confirmations.Redeem(ctx, minted.Token, ModeToken, binding); refused != RefusedExpired {
		t.Errorf("at its end = %q, want expired", refused)
	}
	if _, err := NewConfirmations(ConfirmationOptions{Key: []byte("short")}); err == nil {
		t.Error("a short key was taken")
	}
	if _, err := NewConfirmations(ConfirmationOptions{Key: key, TTL: 1500 * time.Millisecond}); err == nil {
		t.Error("a TTL of no whole seconds was taken")
	}
	store := NewMemoryConfirmationStore(1)
	if ok, _ := store.Claim(ctx, "a", time.Second, now); !ok {
		t.Error("a first claim was refused")
	}
	if ok, _ := store.Claim(ctx, "b", time.Second, now); ok {
		t.Error("a full store forgot a live claim")
	}
	if ok, _ := store.Claim(ctx, "b", time.Second, now.Add(2*time.Second)); !ok {
		t.Error("a full store of expired claims refused a new one")
	}
}

// items is a router as a generated one makes it: a route per operation,
// whose handler decodes its request and stops at CheckContext for a
// route's check, and the endpoint over them.
type items struct {
	mux     *chi.Mux
	renames atomic.Int64
	calls   []*http.Request
}

const itemTools = `[
  {"name": "rename_item", "title": "Rename an item", "description": "Renames an item.", "inputSchema": {"type": "object", "properties": {"id": {"type": "string"}, "newName": {"type": "string"}}, "required": ["id", "newName"]}, "annotations": {"readOnlyHint": false}, "_meta": {"invocationPolicy": "ask"}, "operation": "items.rename", "method": "POST", "path": "/api/items/{id}/rename", "arguments": [{"key": "id", "in": "path", "name": "id"}, {"key": "newName", "in": "body", "name": "newName"}], "confirm": true, "autonomy": {"class": "moneyMovement"}},
  {"name": "get_item", "title": "Get an item", "description": "Reads an item.", "inputSchema": {"type": "object", "properties": {"id": {"type": "string"}, "where": {"type": "object"}}}, "annotations": {"readOnlyHint": true}, "_meta": {"invocationPolicy": "auto"}, "operation": "items.get", "method": "GET", "path": "/api/items/{id}", "arguments": [{"key": "id", "in": "path", "name": "id"}, {"key": "where", "in": "filter", "name": "filter"}], "idempotent": {}},
  {"name": "purge", "title": "Purge", "description": "Purges.", "inputSchema": {"type": "object"}, "_meta": {"invocationPolicy": "auto"}, "operation": "items.purge", "method": "DELETE", "path": "/api/items", "arguments": []}
]`

func newItems(t *testing.T, opts EndpointOptions) *items {
	it := &items{mux: chi.NewRouter()}
	it.mux.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if token, ok := session.BearerToken(r.Header); ok {
				ctx := session.ContextWithPrincipalID(r.Context(), token)
				if token == "admin" {
					ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "admin", Permissions: []string{"items.purge"}}})
				}
				r = r.WithContext(ctx)
			}
			next.ServeHTTP(w, r)
		})
	})
	envelope := func(w http.ResponseWriter, data any) {
		response.JSON(w, http.StatusOK, map[string]any{"data": data, "meta": map[string]any{"requestId": "r1"}})
	}
	it.mux.Post("/api/items/{id}/rename", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			NewName *string `json:"newName"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.NewName == nil || *body.NewName == "" {
			response.Error(w, http.StatusBadRequest, "newName is required", "BAD_REQUEST")
			return
		}
		if err := requestctx.CheckContext(r.Context()); err != nil {
			apperror.Respond(w, nil, err)
			return
		}
		it.renames.Add(1)
		envelope(w, map[string]any{"id": chi.URLParam(r, "id"), "name": *body.NewName})
	})
	it.mux.Get("/api/items/{id}", func(w http.ResponseWriter, r *http.Request) {
		it.calls = append(it.calls, r)
		id, _ := routing.PathParam(r, "id")
		envelope(w, map[string]any{"id": id, "query": r.URL.RawQuery, "key": r.Header.Get("Idempotency-Key")})
	})
	it.mux.With(session.RequirePermissions("items.purge")).Delete("/api/items", func(w http.ResponseWriter, r *http.Request) {
		envelope(w, map[string]any{"purged": true})
	})
	tools, err := ParseRouteTools(itemTools)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := Mount{
		API: "items-api", Version: "1.0.0", RequiresAuth: true, Tools: tools, Routes: it.mux,
		Permits: map[string]func(http.Handler) http.Handler{"purge": session.RequirePermissions("items.purge")},
		Checked: map[string]bool{"rename_item": true},
	}.Handler(opts)
	if err != nil {
		t.Fatal(err)
	}
	it.mux.Handle(Path, handler)
	return it
}

var testKey = []byte("kkkkkkkkkkkkkkkkeeeeeeeeeeeeeeeey")

// rpc posts one request as caller and reads its one answer.
func (it *items) rpc(t *testing.T, caller, body string, modern bool) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	if modern {
		r.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	}
	if caller != "" {
		r.Header.Set("Authorization", "Bearer "+caller)
	}
	w := httptest.NewRecorder()
	it.mux.ServeHTTP(w, r)
	text := w.Body.String()
	if strings.HasPrefix(text, "event: message\ndata: ") {
		text = strings.TrimSuffix(strings.TrimPrefix(text, "event: message\ndata: "), "\n\n")
	}
	var answer map[string]any
	_ = json.Unmarshal([]byte(text), &answer)
	return w.Code, answer
}

func (it *items) call(t *testing.T, caller, tool, arguments string) map[string]any {
	t.Helper()
	_, answer := it.rpc(t, caller, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":`+arguments+`}}`, false)
	result, _ := answer["result"].(map[string]any)
	if result == nil {
		t.Fatalf("tools/call %s answered %v", tool, answer)
	}
	return result
}

func structured(result map[string]any) map[string]any {
	out, _ := result["structuredContent"].(map[string]any)
	return out
}

func TestARoutersEndpointAsksBeforeItRunsAndAsksNoOneAboutACallItsRouteRefuses(t *testing.T) {
	it := newItems(t, EndpointOptions{ConfirmationKey: testKey})
	if status, _ := it.rpc(t, "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, false); status != http.StatusUnauthorized {
		t.Errorf("tools/list with no caller = %d, want 401", status)
	}
	_, listed := it.rpc(t, "ada", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, false)
	tools := listed["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("ada is offered %v, want rename_item and get_item, not purge", tools)
	}
	rename := tools[0].(map[string]any)
	properties := rename["inputSchema"].(map[string]any)["properties"].(map[string]any)
	if properties[ConfirmationArgument] == nil || properties[IdempotencyArgument] != nil {
		t.Errorf("rename_item takes %v, want its confirmation argument and no key", properties)
	}
	if get := tools[1].(map[string]any)["inputSchema"].(map[string]any)["properties"].(map[string]any); get[IdempotencyArgument] == nil {
		t.Errorf("get_item, @idempotent, takes %v, want its key argument", get)
	}
	_, admin := it.rpc(t, "admin", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, false)
	if got := len(admin["result"].(map[string]any)["tools"].([]any)); got != 3 {
		t.Errorf("admin is offered %d tools, want 3", got)
	}

	asked := it.call(t, "ada", "rename_item", `{"id":"i1","newName":"Desk"}`)
	problem := structured(asked)
	details, _ := problem["details"].(map[string]any)
	token, _ := details[ConfirmationArgument].(string)
	if asked["isError"] != true || problem["status"] != float64(428) || problem["code"] != ConfirmationRequired || token == "" || it.renames.Load() != 0 {
		t.Fatalf("the first call answered %v and renamed %d, want confirmation_required with a token and nothing run", asked, it.renames.Load())
	}
	if summary := details["summary"]; summary != `Rename an item (rename_item) with {"id":"i1","newName":"Desk"}` {
		t.Errorf("the summary is %v", summary)
	}
	// The route refuses an empty name: the call answers its 400 at once,
	// and the token sent with it is not spent (D98).
	refused := it.call(t, "ada", "rename_item", `{"id":"i1","newName":"","confirmationToken":"`+token+`"}`)
	if p := structured(refused); refused["isError"] != true || p["status"] != float64(400) || p["detail"] != "newName is required" {
		t.Errorf("a call the route refuses answered %v, want its 400", refused)
	}
	if extra := structured(it.call(t, "ada", "rename_item", `{"id":"i1","newName":"Desk","colour":"red"}`)); extra["detail"] != `rename_item takes id, newName, not "colour"` {
		t.Errorf("an argument the tool does not take answered %v", extra)
	}
	if other := structured(it.call(t, "bo", "rename_item", `{"id":"i1","newName":"Desk","confirmationToken":"`+token+`"}`)); other["code"] != ConfirmationRequired || other["details"].(map[string]any)["refused"] != "mismatch" {
		t.Errorf("another caller's token answered %v, want it asked again as a mismatch", other)
	}
	ran := it.call(t, "ada", "rename_item", `{"id":"i1","newName":"Desk","confirmationToken":"`+token+`"}`)
	if got := string(marshal(structured(ran))); got != `{"id":"i1","name":"Desk"}` || it.renames.Load() != 1 {
		t.Errorf("the call with its token answered %v and renamed %d", ran, it.renames.Load())
	}
	if text := ran["content"].([]any)[0].(map[string]any)["text"]; text != `{"id":"i1","name":"Desk"}` {
		t.Errorf("its text is %v", text)
	}
	again := structured(it.call(t, "ada", "rename_item", `{"id":"i1","newName":"Desk","confirmationToken":"`+token+`"}`))
	if again["code"] != ConfirmationRequired || again["details"].(map[string]any)["refused"] != "used" || it.renames.Load() != 1 {
		t.Errorf("a used token answered %v, want it asked again", again)
	}

	// A 2026-07-28 client that elicits is asked in band.
	envelope := `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},"io.modelcontextprotocol/clientCapabilities":{"elicitation":{"form":{}}}}`
	_, input := it.rpc(t, "ada", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"rename_item","arguments":{"id":"i2","newName":"Lamp"},`+envelope+`}}`, true)
	result := input["result"].(map[string]any)
	state, _ := result["requestState"].(string)
	if result["resultType"] != "input_required" || state == "" {
		t.Fatalf("an eliciting client was answered %v", input)
	}
	_, declined := it.rpc(t, "ada", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rename_item","arguments":{"id":"i2","newName":"Lamp"},"requestState":"`+state+`","inputResponses":{"confirm":{"action":"decline"}},`+envelope+`}}`, true)
	if p := structured(declined["result"].(map[string]any)); p["code"] != ConfirmationDeclined || it.renames.Load() != 1 {
		t.Errorf("a decline answered %v", declined)
	}
	_, input = it.rpc(t, "ada", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"rename_item","arguments":{"id":"i2","newName":"Lamp"},`+envelope+`}}`, true)
	state = input["result"].(map[string]any)["requestState"].(string)
	_, accepted := it.rpc(t, "ada", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"rename_item","arguments":{"id":"i2","newName":"Lamp"},"requestState":"`+state+`","inputResponses":{"confirm":{"action":"accept"}},`+envelope+`}}`, true)
	if got := accepted["result"].(map[string]any); got["resultType"] != "complete" || it.renames.Load() != 2 {
		t.Errorf("an accept answered %v", accepted)
	}

	// A tool the caller has not got is invalid params.
	_, unknown := it.rpc(t, "ada", `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"purge","arguments":{}}}`, false)
	if got := string(marshal(unknown["error"])); got != `{"code":-32602,"message":"items-api has no tool \"purge\""}` {
		t.Errorf("a tool ada has not got answered %s", got)
	}
}

func TestACallsRequestCarriesItsArgumentsWhereTheRouteReadsThem(t *testing.T) {
	it := newItems(t, EndpointOptions{ConfirmationKey: testKey})
	got := structured(it.call(t, "ada", "get_item", `{"id":"a b/c","where":{"name":"Hex bolt","quantity":{"in":[3,4],"gte":2.0}},"idempotencyKey":"k1"}`))
	if got["id"] != "a b/c" || got["key"] != "k1" {
		t.Errorf("get_item read %v", got)
	}
	if query := fmt.Sprint(got["query"]); query != "filter%5Bname%5D=Hex+bolt&filter%5Bquantity%5D%5Bgte%5D=2&filter%5Bquantity%5D%5Bin%5D=3%2C4" {
		t.Errorf("the filter went as %s", query)
	}
	// A filter's groups (#816) go each under filter[or][n].
	grouped := structured(it.call(t, "ada", "get_item", `{"id":"g","where":{"name":"x","or":[{"quantity":1},{"name":{"ne":"y"}}]}}`))
	if query := fmt.Sprint(grouped["query"]); query != "filter%5Bname%5D=x&filter%5Bor%5D%5B0%5D%5Bquantity%5D=1&filter%5Bor%5D%5B1%5D%5Bname%5D%5Bne%5D=y" {
		t.Errorf("the groups went as %s", query)
	}
	if call := it.calls[0]; call.Header.Get("Authorization") != "Bearer ada" || call.Header.Get("Mcp-Protocol-Version") != "" {
		t.Errorf("the call's request carried %v", call.Header)
	}
	for args, want := range map[string]string{
		`{"where":{}}`:                         "get_item: id is required",
		`{"id":"x","where":{"a":[1]}}`:         "get_item: where.a is a value, for equality, or an object of operators",
		`{"id":"x","where":{"a":{"in":[""]}}}`: "get_item: where.a.in[0] must not be blank or hold a comma or a space at either end",
		// Groups (#816).
		`{"id":"x","where":{"or":[{},{"a":1}]}}`:                                      "get_item: where.or[0] must hold at least one filter",
		`{"id":"x","where":{"or":[{"a":1},{"b":{"in":["x,y"]}}]}}`:                    "get_item: where.or[1].b.in[0] must not be blank or hold a comma or a space at either end",
		`{"id":"x","where":{"or":[{"or":[{"a":1}]}]}}`:                                "get_item: where.or[0].or is a value, for equality, or an object of operators",
		`{"id":"x","where":{"or":[1]}}`:                                               "get_item: where.or[0] is an object with a member per field",
		`{"id":"x","where":{"or":[{"a":1},{"a":1},{"a":1},{"a":1},{"a":1},{"a":1}]}}`: "get_item: where.or holds more than 5 groups",
		`{"id":"x","idempotencyKey":7}`:                                               "get_item: idempotencyKey is 1 to 255 printable ASCII characters",
	} {
		if p := structured(it.call(t, "ada", "get_item", args)); p["detail"] != want {
			t.Errorf("get_item %s answered %v, want %s", args, p, want)
		}
	}
}

func TestAGateHoldsACallAndAServedToolIsOffered(t *testing.T) {
	var gated []string
	it := newItems(t, EndpointOptions{
		ConfirmationKey: testKey,
		CallGate: CallGateFunc(func(ctx context.Context, tool RouteTool, args map[string]any) (json.RawMessage, error) {
			gated = append(gated, tool.Name+" "+CanonicalJSON(args)+" "+fmt.Sprint(ToolCallOf(ctx) == nil))
			if tool.Name == "get_item" && args["id"] == "held" {
				return marshal(map[string]any{"type": "about:blank", "title": "approval_required", "status": 428, "code": "approval_required"}), nil
			}
			return nil, nil
		}),
		Tools: []ServedTool{{
			Tool: Tool{Name: "search", InputSchema: json.RawMessage(`{"type":"object"}`)},
			Call: func(ctx context.Context, args map[string]any) (any, *ServedProblem, error) {
				if args["q"] == "" {
					return nil, &ServedProblem{Status: 400, Title: "Bad Request", Detail: "q is required"}, nil
				}
				return map[string]any{"as": session.GetPrincipalID(ctx), "limit": args["limit"]}, nil, nil
			},
		}},
	})
	if p := structured(it.call(t, "ada", "get_item", `{"id":"held"}`)); p["code"] != "approval_required" || len(it.calls) != 0 {
		t.Errorf("a held call answered %v and reached the route %d times", p, len(it.calls))
	}
	it.call(t, "ada", "get_item", `{"id":"free"}`)
	if len(it.calls) != 1 || len(gated) != 2 || gated[1] != `get_item {"id":"free"} true` {
		t.Errorf("the gate heard %v", gated)
	}
	_, listed := it.rpc(t, "ada", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, false)
	if tools := listed["result"].(map[string]any)["tools"].([]any); tools[len(tools)-1].(map[string]any)["name"] != "search" {
		t.Errorf("the served tool is not listed: %v", tools)
	}
	if got := string(marshal(structured(it.call(t, "ada", "search", `{"q":"desk","limit":5}`)))); got != `{"as":"ada","limit":5}` {
		t.Errorf("search answered %s", got)
	}
	if p := structured(it.call(t, "ada", "search", `{"q":""}`)); p["status"] != float64(400) || p["detail"] != "q is required" {
		t.Errorf("a refused search answered %v", p)
	}
	tools, _ := ParseRouteTools(itemTools)
	if _, err := (Mount{API: "items-api", Tools: tools, Routes: it.mux}).Handler(EndpointOptions{}); err == nil || !strings.Contains(err.Error(), "ConfirmationKey is required") {
		t.Errorf("a tool that confirms with no key mounted: %v", err)
	}
	if _, err := (Mount{API: "items-api", Tools: tools, Routes: it.mux}).Handler(EndpointOptions{ConfirmationKey: testKey, Tools: []ServedTool{{Tool: Tool{Name: "purge"}}}}); err == nil {
		t.Error("a served tool named as a route's tool mounted")
	}
}

type failingClaimMemoryStore struct {
	memorystore.Store
	err error
}

func (f failingClaimMemoryStore) Available() bool { return true }

func (f failingClaimMemoryStore) Claim(context.Context, memorystore.Ref, time.Duration) (bool, error) {
	return false, f.err
}

func TestMemoryStoreConfirmationStoreSharesClaimsAndFailsClosed(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	shared := memorystore.NewInProcess("shop-cache", memorystore.WithClock(func() time.Time { return now }))
	replicaA, err := NewConfirmations(ConfirmationOptions{
		Key:   testKey,
		Scope: "items-api",
		Store: NewMemoryStoreConfirmationStore(shared, "items-api"),
		Now:   func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	replicaB, err := NewConfirmations(ConfirmationOptions{
		Key:   testKey,
		Scope: "items-api",
		Store: NewMemoryStoreConfirmationStore(shared, "items-api"),
		Now:   func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	binding := ConfirmationBinding{Tool: "purge", Caller: `["ada",null]`, Args: map[string]any{"id": "i1"}}
	minted, err := replicaA.Mint(ModeToken, binding)
	if err != nil {
		t.Fatal(err)
	}
	if refused, err := replicaB.Redeem(ctx, minted.Token, ModeToken, binding); err != nil || refused != "" {
		t.Fatalf("first redeem on replica B = %q, %v; want redeemed", refused, err)
	}
	if refused, err := replicaA.Redeem(ctx, minted.Token, ModeToken, binding); err != nil || refused != RefusedUsed {
		t.Fatalf("second redeem on replica A = %q, %v; want used", refused, err)
	}

	// TTL clamping against max TTL and non-positive refusal.
	store := NewMemoryStoreConfirmationStore(shared, "items-api")
	if ok, err := store.Claim(ctx, "long-ttl", confirmationMaxTTL+time.Hour, now); err != nil || !ok {
		t.Fatalf("clamped long TTL claim = %v, %v; want true, nil", ok, err)
	}
	if ok, err := store.Claim(ctx, "long-ttl", confirmationMaxTTL+time.Hour, now); err != nil || ok {
		t.Fatalf("repeat clamped claim = %v, %v; want false, nil", ok, err)
	}
	if ok, err := store.Claim(ctx, "zero-ttl", 0, now); err != nil || ok {
		t.Fatalf("zero TTL claim = %v, %v; want false, nil", ok, err)
	}

	// Unavailable or nil store fails closed.
	if _, err := NewMemoryStoreConfirmationStore(nil, "items-api").Claim(ctx, "n1", time.Minute, now); !errors.Is(err, memorystore.ErrUnavailable) {
		t.Fatalf("nil store err = %v, want ErrUnavailable", err)
	}
	if _, err := NewMemoryStoreConfirmationStore(memorystore.Disabled("shop-cache"), "items-api").Claim(ctx, "n1", time.Minute, now); !errors.Is(err, memorystore.ErrUnavailable) {
		t.Fatalf("disabled store err = %v, want ErrUnavailable", err)
	}

	// Outage through the endpoint fails closed with JSON-RPC internal error and runs nothing.
	outage := failingClaimMemoryStore{Store: shared, err: memorystore.ErrUnavailable}
	it := newItems(t, EndpointOptions{
		ConfirmationKey:   testKey,
		ConfirmationStore: NewMemoryStoreConfirmationStore(outage, "items-api"),
	})
	first := structured(it.call(t, "ada", "rename_item", `{"id":"i1","newName":"Desk"}`))
	token := first["details"].(map[string]any)[ConfirmationArgument].(string)
	_, reply := it.rpc(t, "ada", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"rename_item","arguments":{"id":"i1","newName":"Desk","confirmationToken":"`+token+`"}}}`, false)
	errObj, _ := reply["error"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(-32603) {
		t.Fatalf("outage reply = %v, want JSON-RPC -32603 internal error", reply)
	}
	if it.renames.Load() != 0 {
		t.Fatalf("outage still ran the tool %d times", it.renames.Load())
	}
}

func TestConfirmingIdempotentReplayShortCircuitsConfirmation(t *testing.T) {
	mux := chi.NewRouter()
	mux.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if caller, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && caller != "" {
				r = r.WithContext(session.ContextWithPrincipalID(r.Context(), caller))
			}
			next.ServeHTTP(w, r)
		})
	})

	store := idempotency.NewMemoryStore()
	writeEnvelope := func(w http.ResponseWriter, data any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "meta": map[string]any{}})
	}
	var runs atomic.Int32
	mux.With(idempotency.Middleware(idempotency.Options{
		Store:     store,
		Operation: "orders.placeOrder",
		Principal: idempotency.CallerPrincipal,
	})).Post("/api/orders", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SKU *string `json:"sku"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.SKU == nil || *body.SKU == "" {
			response.RequestError(w, r, http.StatusBadRequest, "sku is required", "bad_request")
			return
		}
		if err := requestctx.CheckContext(r.Context()); err != nil {
			apperror.Respond(w, nil, err)
			return
		}
		n := runs.Add(1)
		writeEnvelope(w, map[string]any{"number": n, "sku": *body.SKU})
	})

	mux.With(idempotency.Middleware(idempotency.Options{
		Store:     store,
		Operation: "orders.cancelOrder",
		Required:  true,
		Principal: idempotency.CallerPrincipal,
	})).Delete("/api/orders/{number}", func(w http.ResponseWriter, r *http.Request) {
		if err := requestctx.CheckContext(r.Context()); err != nil {
			apperror.Respond(w, nil, err)
			return
		}
		runs.Add(1)
		writeEnvelope(w, map[string]any{"number": chi.URLParam(r, "number"), "cancelled": true})
	})

	rawTools := `[
	  {
	    "name": "place_order",
	    "title": "Place an order",
	    "inputSchema": {"type":"object","additionalProperties":false,"properties":{"sku":{"type":"string"}},"required":["sku"]},
	    "operation": "orders.placeOrder",
	    "method": "POST",
	    "path": "/api/orders",
	    "arguments": [{"key":"sku","in":"body","name":"sku"}],
	    "confirm": true,
	    "idempotent": {"required": false}
	  },
	  {
	    "name": "cancel_order",
	    "title": "Cancel an order",
	    "inputSchema": {"type":"object","additionalProperties":false,"properties":{"number":{"type":"string"}},"required":["number"]},
	    "operation": "orders.cancelOrder",
	    "method": "DELETE",
	    "path": "/api/orders/{number}",
	    "arguments": [{"key":"number","in":"path","name":"number"}],
	    "confirm": true,
	    "idempotent": {"required": true}
	  }
	]`
	tools, err := ParseRouteTools(rawTools)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := Mount{
		API:          "orders-api",
		Version:      "1.0.0",
		RequiresAuth: true,
		Tools:        tools,
		Routes:       mux,
		Checked:      map[string]bool{"place_order": true, "cancel_order": true},
	}.Handler(EndpointOptions{ConfirmationKey: testKey})
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle(Path, handler)
	it := &items{mux: mux}

	// Missing required idempotencyKey returns 400 before asking for confirmation.
	missing := structured(it.call(t, "ada", "cancel_order", `{"number":"7"}`))
	if missing["status"] != float64(400) || missing["code"] != idempotency.CodeRequired {
		t.Fatalf("missing required key = %v, want 400 %s", missing, idempotency.CodeRequired)
	}
	if runs.Load() != 0 {
		t.Fatalf("missing key ran %d times", runs.Load())
	}

	// First call asks for confirmation and inserts no idempotency row.
	asked := structured(it.call(t, "ada", "place_order", `{"sku":"tea","idempotencyKey":"order-1"}`))
	if asked["status"] != float64(428) || asked["code"] != ConfirmationRequired {
		t.Fatalf("first call = %v, want 428 confirmation_required", asked)
	}
	token := asked["details"].(map[string]any)[ConfirmationArgument].(string)
	if runs.Load() != 0 {
		t.Fatalf("first call ran %d times", runs.Load())
	}

	// Confirmed call runs once and stores the answer.
	confirmed := it.call(t, "ada", "place_order", `{"sku":"tea","idempotencyKey":"order-1","confirmationToken":"`+token+`"}`)
	if confirmed["isError"] != nil || structured(confirmed)["number"] != float64(1) || structured(confirmed)["sku"] != "tea" {
		t.Fatalf("confirmed call = %v", confirmed)
	}
	if runs.Load() != 1 {
		t.Fatalf("confirmed call ran %d times, want 1", runs.Load())
	}

	// Repeated call with same idempotencyKey and NO confirmationToken replays immediately without asking!
	replayed := it.call(t, "ada", "place_order", `{"sku":"tea","idempotencyKey":"order-1"}`)
	if replayed["isError"] != nil || structured(replayed)["number"] != float64(1) || structured(replayed)["sku"] != "tea" {
		t.Fatalf("replayed call = %v, want cached answer without confirmation", replayed)
	}
	if runs.Load() != 1 {
		t.Fatalf("replayed call ran %d times, want 1", runs.Load())
	}

	// Mismatched payload with same idempotencyKey returns 422 before asking for confirmation!
	mismatch := it.call(t, "ada", "place_order", `{"sku":"coffee","idempotencyKey":"order-1"}`)
	if mismatch["isError"] != true || structured(mismatch)["status"] != float64(422) || structured(mismatch)["code"] != idempotency.CodeReused {
		t.Fatalf("mismatch call = %v, want 422 %s", mismatch, idempotency.CodeReused)
	}
	if runs.Load() != 1 {
		t.Fatalf("mismatch call ran %d times, want 1", runs.Load())
	}
}

func TestConfirmationSurvivesCleanRefusalAndStaysSpentOn500(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store func() ConfirmationStore
	}{
		{"memory", func() ConfirmationStore { return NewMemoryConfirmationStore(0) }},
		{"memorystore", func() ConfirmationStore {
			return NewMemoryStoreConfirmationStore(memorystore.NewInProcess("shop-cache"), "items-api")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var nextStatus atomic.Int32
			var runs atomic.Int32
			mux := chi.NewRouter()
			mux.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if token, ok := session.BearerToken(r.Header); ok {
						r = r.WithContext(session.ContextWithPrincipalID(r.Context(), token))
					}
					next.ServeHTTP(w, r)
				})
			})
			mux.Post("/api/items/{id}/rename", func(w http.ResponseWriter, r *http.Request) {
				if err := requestctx.CheckContext(r.Context()); err != nil {
					apperror.Respond(w, nil, err)
					return
				}
				if code := int(nextStatus.Load()); code != 0 {
					w.Header().Set("Content-Type", "application/problem+json")
					w.WriteHeader(code)
					_, _ = fmt.Fprintf(w, `{"type":"about:blank","title":"Refused","status":%d,"detail":"refused %d"}`, code, code)
					return
				}
				runs.Add(1)
				response.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{"id": chi.URLParam(r, "id"), "name": "Desk"}})
			})
			tools, err := ParseRouteTools(itemTools)
			if err != nil {
				t.Fatal(err)
			}
			handler, err := Mount{
				API:          "items-api",
				Version:      "1.0.0",
				RequiresAuth: true,
				Tools:        tools,
				Routes:       mux,
				Checked:      map[string]bool{"rename_item": true},
			}.Handler(EndpointOptions{ConfirmationKey: testKey, ConfirmationStore: tc.store()})
			if err != nil {
				t.Fatal(err)
			}
			mux.Handle(Path, handler)
			it := &items{mux: mux}

			// Mint confirmation token.
			asked := it.call(t, "ada", "rename_item", `{"id":"i1","newName":"Desk"}`)
			token := structured(asked)["details"].(map[string]any)[ConfirmationArgument].(string)

			// 429 rate limit, 409 conflict, and 503 unavailable are clean refusals:
			// the confirmation claim is released so the same token can retry.
			for _, status := range []int32{http.StatusTooManyRequests, http.StatusConflict, http.StatusServiceUnavailable} {
				nextStatus.Store(status)
				refused := it.call(t, "ada", "rename_item", `{"id":"i1","newName":"Desk","confirmationToken":"`+token+`"}`)
				if p := structured(refused); refused["isError"] != true || p["status"] != float64(status) {
					t.Fatalf("status %d answered %v", status, refused)
				}
			}
			// Retry with the same token succeeds once the refusal clears.
			nextStatus.Store(0)
			okRes := it.call(t, "ada", "rename_item", `{"id":"i1","newName":"Desk","confirmationToken":"`+token+`"}`)
			if okRes["isError"] != nil || runs.Load() != 1 {
				t.Fatalf("retry after clean refusal answered %v (runs=%d)", okRes, runs.Load())
			}

			// 500 internal error is ambiguous: the confirmation stays spent.
			asked500 := it.call(t, "ada", "rename_item", `{"id":"i2","newName":"Lamp"}`)
			token500 := structured(asked500)["details"].(map[string]any)[ConfirmationArgument].(string)
			nextStatus.Store(http.StatusInternalServerError)
			fail500 := it.call(t, "ada", "rename_item", `{"id":"i2","newName":"Lamp","confirmationToken":"`+token500+`"}`)
			if p := structured(fail500); fail500["isError"] != true || p["status"] != float64(500) {
				t.Fatalf("500 answered %v", fail500)
			}
			nextStatus.Store(0)
			replayed := structured(it.call(t, "ada", "rename_item", `{"id":"i2","newName":"Lamp","confirmationToken":"`+token500+`"}`))
			if replayed["code"] != ConfirmationRequired || replayed["details"].(map[string]any)["refused"] != "used" {
				t.Fatalf("token after 500 should be spent as used, got %v", replayed)
			}
		})
	}
}
