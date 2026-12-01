// This file runs inside the generated API module of fixture-webhooks-api
// (TestWebhookRoutesDropUndeclaredKeys copies it there). A @webhook's route
// reads only the keys its input type declares, spelled as declared, at the
// top level and in a nested @allowUnknownFields type, and checks them; a
// @strictJSON input refuses a key it does not declare (D87). The
// implementation records each input it receives.
package fixturewebhooksapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	api "example.com/schemas/api/fixture-webhooks-api"
	types "example.com/schemas/types/go/fixture-webhooks-api"
)

type events struct {
	received []any
}

func (e *events) GetEvent(_ context.Context, id string) (*types.EventReceipt, error) {
	return &types.EventReceipt{Id: id, Received: true}, nil
}

func (e *events) ReceiveStripeEvent(_ context.Context, input *types.PaymentEvent) (*types.EventReceipt, error) {
	e.received = append(e.received, input)
	return &types.EventReceipt{Id: input.Id, Received: true}, nil
}

func (e *events) ReceiveGithubEvent(_ context.Context, id string, _ string) (*types.EventReceipt, error) {
	return &types.EventReceipt{Id: id, Received: true}, nil
}

func (e *events) ReceiveRawGithubEvent(_ context.Context, _ string) (*bool, error) {
	received := true
	return &received, nil
}

func (e *events) ReceivePlaidEvent(_ context.Context, input *types.PlaidItemEvent) (*types.EventReceipt, error) {
	e.received = append(e.received, input)
	return &types.EventReceipt{Id: input.ItemId, Received: true}, nil
}

func (e *events) ReceiveLedgerEvent(_ context.Context, input *types.LedgerEvent) (*types.EventReceipt, error) {
	e.received = append(e.received, input)
	return &types.EventReceipt{Id: input.Id, Received: true}, nil
}

func (e *events) ReceiveComplexEvent(_ context.Context, input *types.ComplexWebhookEvent) (*types.EventReceipt, error) {
	e.received = append(e.received, input)
	return &types.EventReceipt{Id: input.Id, Received: true}, nil
}

func serve(t *testing.T) (*httptest.Server, *events) {
	t.Helper()
	impl := &events{}
	pass := func(next http.Handler) http.Handler { return next }
	router := chi.NewRouter()
	if err := api.RegisterRoutes(router, api.Config{
		Logger: zap.NewNop(),
		Implementations: api.Implementations{
			Event:            impl,
			Webhook:          impl,
			WebhookVerifiers: map[string]api.WebhookVerifier{"stripe": pass, "github": pass},
		},
	}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return server, impl
}

// post sends body to path and returns the status and the decoded
// response object.
func post(t *testing.T, server *httptest.Server, path, body string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Post(server.URL+path, "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("%s: response is not a JSON object: %s", body, raw)
	}
	return resp.StatusCode, decoded
}

// jsonOf is v's JSON as a generic value, for comparing what an
// implementation received.
func jsonOf(t *testing.T, v any) any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAWebhookInputDropsTheKeysItsTypeDoesNotDeclare(t *testing.T) {
	server, impl := serve(t)
	// Item_Id and Error_Code differ from declared keys in case alone, which
	// encoding/json would read into the fields; the route drops them.
	status, response := post(t, server, "/api/webhooks/plaid",
		`{"webhook_type":"TRANSACTIONS","webhook_code":"SYNC_UPDATES_AVAILABLE","item_id":"item-1","environment":"sandbox","Item_Id":"another",`+
			`"error":{"error_code":"ITEM_LOGIN_REQUIRED","error_message":"the login changed","Error_Code":"OTHER"}}`)
	if status != http.StatusOK {
		t.Fatalf("status %d: %v", status, response)
	}
	if len(impl.received) != 1 {
		t.Fatalf("received %d inputs, want 1", len(impl.received))
	}
	want := map[string]any{
		"webhook_type": "TRANSACTIONS", "webhook_code": "SYNC_UPDATES_AVAILABLE", "item_id": "item-1",
		"error": map[string]any{"error_code": "ITEM_LOGIN_REQUIRED"},
	}
	if got := jsonOf(t, impl.received[0]); !reflect.DeepEqual(got, want) {
		t.Fatalf("received %v, want %v", got, want)
	}

	status, response = post(t, server, "/api/webhooks/plaid", `{"webhook_type":"TRANSACTIONS","webhook_code":7,"item_id":"item-1","environment":"sandbox"}`)
	if status != http.StatusBadRequest {
		t.Fatalf("a mistyped declared key: status %d: %v", status, response)
	}
	status, response = post(t, server, "/api/webhooks/plaid", `["item-1"]`)
	details, _ := response["details"].(map[string]any)
	if status != http.StatusBadRequest || details["reason"] != "expected an object" {
		t.Fatalf("a body that is not an object: status %d: %v", status, response)
	}
	if len(impl.received) != 1 {
		t.Fatalf("a refused input reached the implementation: %v", impl.received)
	}

	// A @webhook whose type is neither @strictJSON nor @allowUnknownFields
	// drops them too.
	status, response = post(t, server, "/api/webhooks/stripe", `{"id":"evt_1","type":"invoice.paid","livemode":false}`)
	if status != http.StatusOK {
		t.Fatalf("stripe: status %d: %v", status, response)
	}
	if got, want := jsonOf(t, impl.received[1]), map[string]any{"id": "evt_1", "type": "invoice.paid"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("stripe: received %v, want %v", got, want)
	}
}

func TestAStrictJSONWebhookInputRefusesAKeyItsTypeDoesNotDeclare(t *testing.T) {
	server, impl := serve(t)
	status, response := post(t, server, "/api/webhooks/ledger", `{"id":"ledger-1","environment":"sandbox"}`)
	details, _ := response["details"].(map[string]any)
	if status != http.StatusBadRequest || details["reason"] != "unknown fields: environment" {
		t.Fatalf("status %d: %v", status, response)
	}
	if status, response := post(t, server, "/api/webhooks/ledger", `{"id":"ledger-1"}`); status != http.StatusOK {
		t.Fatalf("a declared body: status %d: %v", status, response)
	}
	if len(impl.received) != 1 {
		t.Fatalf("received %d inputs, want 1", len(impl.received))
	}
}

// TestALenientTypeDropsUndeclaredKeysWhereverItIsDecoded holds the type's
// own decoders to the route's reading: PlaidError is @allowUnknownFields,
// so FromJSON, a strict decoder, drops a key it does not declare and one
// that differs in case.
func TestALenientTypeDropsUndeclaredKeysWhereverItIsDecoded(t *testing.T) {
	decoded, err := types.PlaidErrorFromJSON([]byte(`{"error_code":"A","Error_Code":"B","error_message":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := jsonOf(t, decoded), map[string]any{"error_code": "A"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded %v, want %v", got, want)
	}
}

func TestWebhookInputRecursivelyStripsOpenAndRejectsClosed(t *testing.T) {
	server, impl := serve(t)
	// Nested open objects (without @allowUnknownFields), case-mismatched nested
	// keys (which encoding/json would otherwise match case-insensitively),
	// arrays, 2D arrays, maps, maps of arrays, discriminated & untagged unions,
	// variants, and cyclic types all strip undeclared keys while closed nested
	// types (@strictJSON and @denyUnknownFields) keep rejecting them (#666).
	accepted := `{
		"id": "cx-1",
		"top_extra": 1,
		"Id": "wrong-case",
		"open": {"code": "ok", "Code": "wrong-case", "extra": 2},
		"strict_child": {"name": "s1", "inner": {"code": "in1", "extra": 3}},
		"deny_child": {"token": "t1", "inner": {"code": "in2", "extra": 4}},
		"items": [{"code": "a", "extra": 1}, {"code": "b", "Code": "drop"}],
		"strict_items": [{"name": "si1", "inner": {"code": "in3", "extra": 5}}],
		"matrix": [[{"code": "m1", "extra": 1}], [{"code": "m2", "extra": 2}]],
		"by_key": {"k1": {"code": "d1", "extra": 1}},
		"disc": {"kind": "open", "value": "v1", "extra": 9, "detail": {"code": "dd1", "extra": 10}},
		"untagged": {"open_key": "u1", "extra": 11, "detail": {"code": "ud1", "extra": 12}},
		"variant_mode": "open",
		"variant_data": {"code": "vo1", "extra": 13},
		"tree": {"label": "root", "extra": 1, "next": {"label": "child", "extra": 2}, "children": [{"label": "leaf", "extra": 3}]},
		"cycle": {"a": "a1", "extra": 1, "b": {"b": "b1", "extra": 2, "a": {"a": "a2", "extra": 3}}}
	}`
	status, response := post(t, server, "/api/webhooks/complex", accepted)
	if status != http.StatusOK {
		t.Fatalf("accepted nested webhook: status %d: %v", status, response)
	}
	want := map[string]any{
		"id":           "cx-1",
		"open":         map[string]any{"code": "ok"},
		"strict_child": map[string]any{"name": "s1", "inner": map[string]any{"code": "in1"}},
		"deny_child":   map[string]any{"token": "t1", "inner": map[string]any{"code": "in2"}},
		"items":        []any{map[string]any{"code": "a"}, map[string]any{"code": "b"}},
		"strict_items": []any{map[string]any{"name": "si1", "inner": map[string]any{"code": "in3"}}},
		"matrix":       []any{[]any{map[string]any{"code": "m1"}}, []any{map[string]any{"code": "m2"}}},
		"by_key":       map[string]any{"k1": map[string]any{"code": "d1"}},
		"disc":         map[string]any{"kind": "open", "value": "v1", "detail": map[string]any{"code": "dd1"}},
		"untagged":     map[string]any{"open_key": "u1", "detail": map[string]any{"code": "ud1"}},
		"variant_mode": "open",
		"variant_data": map[string]any{"code": "vo1"},
		"tree":         map[string]any{"label": "root", "next": map[string]any{"label": "child"}, "children": []any{map[string]any{"label": "leaf"}}},
		"cycle":        map[string]any{"a": "a1", "b": map[string]any{"b": "b1", "a": map[string]any{"a": "a2"}}},
	}
	if got := jsonOf(t, impl.received[len(impl.received)-1]); !reflect.DeepEqual(got, want) {
		t.Fatalf("received:\n%#v\nwant:\n%#v", got, want)
	}

	// Case-mismatched nested key alone must NOT populate the required field.
	status, response = post(t, server, "/api/webhooks/complex", `{"id":"cm-1","open":{"Code":"wrong-case"}}`)
	if status != http.StatusBadRequest {
		t.Fatalf("case-mismatched nested key: status %d: %v", status, response)
	}

	refused := []struct {
		name string
		body string
	}{
		{"strict child unknown", `{"id":"r1","strict_child":{"name":"s","bogus":1}}`},
		{"strict child case mismatch", `{"id":"r2","strict_child":{"Name":"s"}}`},
		{"deny child unknown", `{"id":"r3","deny_child":{"token":"t","bogus":1}}`},
		{"deny child case mismatch", `{"id":"r4","deny_child":{"Token":"t"}}`},
		{"strict array element unknown", `{"id":"r5","strict_items":[{"name":"s","bogus":1}]}`},
		{"disc strict unknown", `{"id":"r6","disc":{"kind":"strict","strict_val":"v","bogus":1}}`},
		{"disc deny unknown", `{"id":"r7","disc":{"kind":"deny","deny_val":"v","bogus":1}}`},
		{"untagged strict unknown", `{"id":"r8","untagged":{"strict_key":"s","bogus":1}}`},
		{"untagged deny unknown", `{"id":"r9","untagged":{"deny_key":"d","bogus":1}}`},
		{"variant strict unknown", `{"id":"r10","variant_mode":"strict","variant_data":{"name":"s","bogus":1}}`},
		{"variant deny unknown", `{"id":"r11","variant_mode":"deny","variant_data":{"token":"t","bogus":1}}`},
	}
	for _, tc := range refused {
		status, response := post(t, server, "/api/webhooks/complex", tc.body)
		if status != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400: %v", tc.name, status, response)
		}
	}

	validClosed := []string{
		`{"id":"ok1","disc":{"kind":"strict","strict_val":"v"}}`,
		`{"id":"ok2","disc":{"kind":"deny","deny_val":"v"}}`,
		`{"id":"ok3","untagged":{"strict_key":"s"}}`,
		`{"id":"ok4","untagged":{"deny_key":"d"}}`,
		`{"id":"ok5","variant_mode":"strict","variant_data":{"name":"s","inner":{"code":"c","extra":1}}}`,
		`{"id":"ok6","variant_mode":"deny","variant_data":{"token":"t","inner":{"code":"c","extra":1}}}`,
		`{"id":"ok7","variant_data":{"code":"default-arm","extra":1}}`,
	}
	for _, body := range validClosed {
		status, response := post(t, server, "/api/webhooks/complex", body)
		if status != http.StatusOK {
			t.Errorf("valid closed %s: status %d: %v", body, status, response)
		}
	}
	// Verify default-arm variant (ok7) dropped the undeclared key on OpenDetail.
	if got := jsonOf(t, impl.received[len(impl.received)-1]); !reflect.DeepEqual(got, map[string]any{
		"id":           "ok7",
		"variant_mode": "open",
		"variant_data": map[string]any{"code": "default-arm"},
	}) {
		t.Fatalf("default-arm variant received %#v", got)
	}
}
