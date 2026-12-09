package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/mcp"
)

type tasksCorpusFile struct {
	ExtensionID     string `json:"extensionId"`
	RelatedTaskKey  string `json:"relatedTaskKey"`
	ProtocolVersion string `json:"protocolVersion"`
	Tools           []struct {
		Name        string              `json:"name"`
		Description string              `json:"description"`
		InputSchema json.RawMessage     `json:"inputSchema"`
		Task        *mcp.TaskToolConfig `json:"task"`
	} `json:"tools"`
	Scenarios []struct {
		Name                 string `json:"name"`
		Caller               string `json:"caller"`
		Method               string `json:"method"`
		ClientTasksExtension bool   `json:"clientTasksExtension"`
		AdvanceMs            int64  `json:"advanceMs"`
		SetInputRequired     *struct {
			TaskRef       string                    `json:"taskRef"`
			InputRequests map[string]map[string]any `json:"inputRequests"`
			StatusMessage string                    `json:"statusMessage"`
		} `json:"setInputRequired"`
		CompleteTask *struct {
			TaskRef       string         `json:"taskRef"`
			Result        map[string]any `json:"result"`
			StatusMessage string         `json:"statusMessage"`
		} `json:"completeTask"`
		Params                     map[string]any `json:"params"`
		TaskRef                    string         `json:"taskRef"`
		InputResponses             map[string]any `json:"inputResponses"`
		ExpectStatus               int            `json:"expectStatus"`
		ExpectResultType           string         `json:"expectResultType"`
		ExpectExtension            string         `json:"expectExtension"`
		ExpectToolErrorCode        string         `json:"expectToolErrorCode"`
		ExpectStructuredContent    map[string]any `json:"expectStructuredContent"`
		ExpectTaskStatus           string         `json:"expectTaskStatus"`
		ExpectPollIntervalMs       int            `json:"expectPollIntervalMs"`
		ExpectTTLMs                int64          `json:"expectTtlMs"`
		ExpectSameTaskIDAs         string         `json:"expectSameTaskIdAs"`
		ExpectTaskResultStructured map[string]any `json:"expectTaskResultStructured"`
		ExpectRPCErrorCode         *int           `json:"expectRpcErrorCode"`
	} `json:"scenarios"`
}

type eventsCorpusFile struct {
	ExtensionID            string                `json:"extensionId"`
	Definitions            []mcp.EventDefinition `json:"definitions"`
	StandardWebhookVectors []struct {
		Name              string `json:"name"`
		Secret            string `json:"secret"`
		WebhookID         string `json:"webhookId"`
		Timestamp         int64  `json:"timestamp"`
		Body              string `json:"body"`
		ExpectedSignature string `json:"expectedSignature"`
	} `json:"standardWebhookVectors"`
	SSRFCases []struct {
		URL     string `json:"url"`
		Allowed bool   `json:"allowed"`
	} `json:"ssrfCases"`
	PublishedEvents []struct {
		EventID        string         `json:"eventId"`
		Name           string         `json:"name"`
		Timestamp      string         `json:"timestamp"`
		Data           map[string]any `json:"data"`
		AllowedCallers []string       `json:"allowedCallers"`
	} `json:"publishedEvents"`
}

type parityTaskToolSet struct {
	tools   []mcp.Tool
	configs map[string]*mcp.TaskToolConfig
}

func (p *parityTaskToolSet) List(context.Context) ([]mcp.Tool, error) { return p.tools, nil }
func (p *parityTaskToolSet) Confirms(context.Context, string) (*mcp.Tool, error) {
	return nil, nil
}
func (p *parityTaskToolSet) Check(context.Context, string, map[string]any) (*mcp.CallOutcome, error) {
	return nil, nil
}
func (p *parityTaskToolSet) TaskConfig(_ context.Context, name string) (*mcp.TaskToolConfig, error) {
	return p.configs[name], nil
}
func (p *parityTaskToolSet) Call(_ context.Context, _ string, args map[string]any) (mcp.CallOutcome, error) {
	out := map[string]any{"sync": true}
	for k, v := range args {
		out[k] = v
	}
	raw, _ := json.Marshal(out)
	return mcp.CallOutcome{Result: raw}, nil
}

func modernMCPRequest(t *testing.T, id int, method string, params map[string]any, withTasksExt bool) *http.Request {
	t.Helper()
	clientCaps := map[string]any{}
	if withTasksExt {
		clientCaps["extensions"] = map[string]any{mcp.TasksExtension: map[string]any{}}
	}
	merged := map[string]any{}
	for k, v := range params {
		merged[k] = v
	}
	merged["_meta"] = map[string]any{
		"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "parity-client", "version": "1.0.0"},
		"io.modelcontextprotocol/clientCapabilities": clientCaps,
	}
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  merged,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "https://example.test/api/mcp", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", method)
	return req
}

func TestMCPTasksParityCorpus(t *testing.T) {
	now := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	seq := 0
	store := mcp.NewMemoryTaskStore(mcp.MemoryTaskStoreOptions{
		Now: func() time.Time { return now },
		IDGenerator: func() string {
			seq++
			return fmt.Sprintf("tsk_%d", seq)
		},
	})

	meta := mcp.RelatedTaskMeta("tsk_1")
	if rel, ok := meta[mcp.RelatedTaskKey].(map[string]any); !ok || rel["taskId"] != "tsk_1" {
		t.Fatalf("unexpected RelatedTaskMeta: %#v", meta)
	}
	runTasksParity(t, parityTaskStore{
		set:     store,
		advance: func(d time.Duration) { now = now.Add(d) },
		setInputRequired: func(id string, requests map[string]map[string]any, message string) error {
			_, err := store.SetInputRequired(id, requests, message)
			return err
		},
		complete: func(id string, result map[string]any, message string) error {
			_, err := store.Complete(id, result, message)
			return err
		},
	})
}

// parityTaskStore is a task set the corpus runs against, with the
// worker-side writes its scenarios make and its clock.
type parityTaskStore struct {
	set              mcp.TaskSet
	advance          func(d time.Duration)
	setInputRequired func(id string, requests map[string]map[string]any, message string) error
	complete         func(id string, result map[string]any, message string) error
}

func loadTasksCorpus(t *testing.T) tasksCorpusFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "mcp_tasks_parity.json"))
	if err != nil {
		t.Fatalf("read corpus: %v", err)
	}
	var corpus tasksCorpusFile
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatalf("unmarshal corpus: %v", err)
	}
	return corpus
}

// runTasksParity runs the shared tasks corpus against store.
func runTasksParity(t *testing.T, store parityTaskStore) {
	t.Helper()
	corpus := loadTasksCorpus(t)
	toolSet := &parityTaskToolSet{configs: map[string]*mcp.TaskToolConfig{}}
	for _, td := range corpus.Tools {
		toolSet.tools = append(toolSet.tools, mcp.Tool{
			Name:        td.Name,
			Description: td.Description,
			InputSchema: td.InputSchema,
		})
		toolSet.configs[td.Name] = td.Task
	}

	captured := map[string]string{}
	for idx, sc := range corpus.Scenarios {
		if sc.AdvanceMs > 0 {
			store.advance(time.Duration(sc.AdvanceMs) * time.Millisecond)
		}
		if sc.SetInputRequired != nil {
			tid := captured[sc.SetInputRequired.TaskRef]
			if err := store.setInputRequired(tid, sc.SetInputRequired.InputRequests, sc.SetInputRequired.StatusMessage); err != nil {
				t.Fatalf("%s: SetInputRequired: %v", sc.Name, err)
			}
		}
		if sc.CompleteTask != nil {
			tid := captured[sc.CompleteTask.TaskRef]
			if err := store.complete(tid, sc.CompleteTask.Result, sc.CompleteTask.StatusMessage); err != nil {
				t.Fatalf("%s: Complete: %v", sc.Name, err)
			}
		}

		params := map[string]any{}
		for k, v := range sc.Params {
			params[k] = v
		}
		if sc.TaskRef != "" {
			params["taskId"] = captured[sc.TaskRef]
		}
		if sc.InputResponses != nil {
			params["inputResponses"] = sc.InputResponses
		}

		req := modernMCPRequest(t, idx+1, sc.Method, params, sc.ClientTasksExtension)
		rec := httptest.NewRecorder()
		mcp.Serve(rec, req, toolSet, mcp.Options{
			ServerInfo: mcp.ServerInfo{Name: "parity-api", Version: "1.0.0"},
			Caller:     sc.Caller,
			Tasks:      store.set,
		})

		if rec.Code != sc.ExpectStatus {
			t.Fatalf("%s: got status %d, want %d (body: %s)", sc.Name, rec.Code, sc.ExpectStatus, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: decode response: %v", sc.Name, err)
		}
		if sc.ExpectRPCErrorCode != nil {
			errObj, ok := body["error"].(map[string]any)
			if !ok {
				t.Fatalf("%s: expected JSON-RPC error, got %v", sc.Name, body)
			}
			if int(errObj["code"].(float64)) != *sc.ExpectRPCErrorCode {
				t.Fatalf("%s: got rpc error code %v, want %d", sc.Name, errObj["code"], *sc.ExpectRPCErrorCode)
			}
			continue
		}
		if body["error"] != nil {
			t.Fatalf("%s: unexpected error: %v", sc.Name, body["error"])
		}
		res := body["result"].(map[string]any)
		if res["resultType"] != sc.ExpectResultType {
			t.Fatalf("%s: got resultType %v, want %s", sc.Name, res["resultType"], sc.ExpectResultType)
		}
		if sc.ExpectExtension != "" {
			caps := res["capabilities"].(map[string]any)
			exts := caps["extensions"].(map[string]any)
			if _, ok := exts[sc.ExpectExtension]; !ok {
				t.Fatalf("%s: missing extension %s in %v", sc.Name, sc.ExpectExtension, exts)
			}
		}
		if sc.ExpectToolErrorCode != "" {
			if res["isError"] != true {
				t.Fatalf("%s: expected isError=true", sc.Name)
			}
			scObj := res["structuredContent"].(map[string]any)
			if scObj["code"] != sc.ExpectToolErrorCode {
				t.Fatalf("%s: got code %v, want %s", sc.Name, scObj["code"], sc.ExpectToolErrorCode)
			}
		}
		if sc.ExpectStructuredContent != nil {
			gotBytes, _ := json.Marshal(res["structuredContent"])
			wantBytes, _ := json.Marshal(sc.ExpectStructuredContent)
			if string(gotBytes) != string(wantBytes) {
				t.Fatalf("%s: got structuredContent %s, want %s", sc.Name, gotBytes, wantBytes)
			}
		}
		if sc.ExpectTaskStatus != "" && res["status"] != sc.ExpectTaskStatus {
			t.Fatalf("%s: got status %v, want %s", sc.Name, res["status"], sc.ExpectTaskStatus)
		}
		if sc.ExpectPollIntervalMs != 0 && int(res["pollIntervalMs"].(float64)) != sc.ExpectPollIntervalMs {
			t.Fatalf("%s: got pollIntervalMs %v, want %d", sc.Name, res["pollIntervalMs"], sc.ExpectPollIntervalMs)
		}
		if sc.ExpectTTLMs != 0 && int64(res["ttlMs"].(float64)) != sc.ExpectTTLMs {
			t.Fatalf("%s: got ttlMs %v, want %d", sc.Name, res["ttlMs"], sc.ExpectTTLMs)
		}
		if tid, ok := res["taskId"].(string); ok && tid != "" {
			captured[sc.Name] = tid
		}
		if sc.ExpectSameTaskIDAs != "" && res["taskId"] != captured[sc.ExpectSameTaskIDAs] {
			t.Fatalf("%s: got taskId %v, want %s", sc.Name, res["taskId"], captured[sc.ExpectSameTaskIDAs])
		}
		if sc.ExpectTaskResultStructured != nil {
			taskRes := res["result"].(map[string]any)
			gotBytes, _ := json.Marshal(taskRes["structuredContent"])
			wantBytes, _ := json.Marshal(sc.ExpectTaskResultStructured)
			if string(gotBytes) != string(wantBytes) {
				t.Fatalf("%s: got task result structuredContent %s, want %s", sc.Name, gotBytes, wantBytes)
			}
		}
	}
}

func loadEventsCorpus(t *testing.T) eventsCorpusFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "mcp_events_parity.json"))
	if err != nil {
		t.Fatalf("read corpus: %v", err)
	}
	var corpus eventsCorpusFile
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatalf("unmarshal corpus: %v", err)
	}
	return corpus
}

func TestMCPEventsParityCorpus(t *testing.T) {
	corpus := loadEventsCorpus(t)

	// 1. Standard Webhooks golden vectors
	for _, vec := range corpus.StandardWebhookVectors {
		hdrs, err := mcp.SignStandardWebhook(vec.Secret, vec.WebhookID, vec.Timestamp, []byte(vec.Body))
		if err != nil {
			t.Fatalf("%s: sign error: %v", vec.Name, err)
		}
		if hdrs.WebhookSignature != vec.ExpectedSignature {
			t.Fatalf("%s: got sig %q, want %q", vec.Name, hdrs.WebhookSignature, vec.ExpectedSignature)
		}
		hdrMap := map[string]string{
			"webhook-id":        hdrs.WebhookID,
			"webhook-timestamp": hdrs.WebhookTimestamp,
			"webhook-signature": hdrs.WebhookSignature,
		}
		if !mcp.VerifyStandardWebhook(vec.Secret, hdrMap, []byte(vec.Body), vec.Timestamp+60, 5*time.Minute) {
			t.Fatalf("%s: expected verification within tolerance to pass", vec.Name)
		}
		if mcp.VerifyStandardWebhook(vec.Secret, hdrMap, []byte(vec.Body), vec.Timestamp+301, 5*time.Minute) {
			t.Fatalf("%s: expected verification outside tolerance to fail", vec.Name)
		}
		if mcp.VerifyStandardWebhook(vec.Secret, hdrMap, []byte(vec.Body+" "), vec.Timestamp, 5*time.Minute) {
			t.Fatalf("%s: expected tampered body verification to fail", vec.Name)
		}
	}

	// 2. SSRF cases
	for _, tc := range corpus.SSRFCases {
		_, err := mcp.ValidateWebhookCallbackURL(tc.URL, false)
		if tc.Allowed && err != nil {
			t.Fatalf("expected %s to be allowed, got %v", tc.URL, err)
		}
		if !tc.Allowed && err == nil {
			t.Fatalf("expected %s to be rejected by SSRF guard", tc.URL)
		}
	}

	// 3. Full JSON-RPC event flows
	now := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	store := mcp.NewMemoryEventStore(mcp.MemoryEventStoreOptions{
		Definitions:       corpus.Definitions,
		MaxRetainedEvents: 2,
		WebhookMaxTTL:     time.Hour,
		Now:               func() time.Time { return now },
		AuthorizeEvent: func(caller string, def mcp.EventDefinition) bool {
			return caller == "user:alice" || def.Name == "ticket.changed"
		},
	})
	runEventsParity(t, parityEventStore{
		set: store,
		publish: func(eventID, name, timestamp string, data map[string]any, allowedCallers []string) {
			store.Publish(name, data, eventID, timestamp, allowedCallers)
		},
		eventID: func(raw string) string { return raw },
		subscriptionID: func(t *testing.T, id string) {
			if !strings.HasPrefix(id, "sub_") {
				t.Fatalf("unexpected subscriptionId: %s", id)
			}
		},
	})
}

// parityEventStore is an event set the corpus's flows run against, made
// with the corpus's definitions, a retention of two occurrences, a webhook
// TTL of at most an hour, the clock at 2026-07-28T00:00:00Z, and alice
// seeing every event and bob ticket.changed only: publish appends an
// occurrence only allowedCallers see, eventID is the wire id of an
// upstream id, and subscriptionID checks a new subscription's id.
type parityEventStore struct {
	set            mcp.EventSet
	publish        func(eventID, name, timestamp string, data map[string]any, allowedCallers []string)
	eventID        func(raw string) string
	subscriptionID func(t *testing.T, id string)
}

// runEventsParity runs the corpus's JSON-RPC event flows against store.
func runEventsParity(t *testing.T, p parityEventStore) {
	t.Helper()
	corpus := loadEventsCorpus(t)
	store := p.set
	toolSet := &parityTaskToolSet{configs: map[string]*mcp.TaskToolConfig{}}

	call := func(caller, method string, params map[string]any) map[string]any {
		req := modernMCPRequest(t, 1, method, params, false)
		rec := httptest.NewRecorder()
		mcp.Serve(rec, req, toolSet, mcp.Options{
			ServerInfo: mcp.ServerInfo{Name: "events-api", Version: "1.0.0"},
			Caller:     caller,
			Events:     store,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: got status %d (%s)", method, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: decode: %v", method, err)
		}
		return out
	}

	disc := call("user:alice", "server/discover", nil)
	exts := disc["result"].(map[string]any)["capabilities"].(map[string]any)["extensions"].(map[string]any)
	evExt := exts[mcp.EventsExtension].(map[string]any)
	modesBytes, _ := json.Marshal(evExt["deliveryModes"])
	if string(modesBytes) != `["poll","push","webhook"]` {
		t.Fatalf("unexpected deliveryModes: %s", modesBytes)
	}

	listAlice := call("user:alice", "events/list", nil)["result"].(map[string]any)["events"].([]any)
	if len(listAlice) != 2 {
		t.Fatalf("alice events count = %d, want 2", len(listAlice))
	}
	listBob := call("user:bob", "events/list", nil)["result"].(map[string]any)["events"].([]any)
	if len(listBob) != 1 {
		t.Fatalf("bob events count = %d, want 1", len(listBob))
	}

	boot := call("user:alice", "events/poll", map[string]any{"name": "ticket.changed", "cursor": nil})["result"].(map[string]any)
	if boot["cursor"] != "0" || len(boot["events"].([]any)) != 0 {
		t.Fatalf("unexpected bootstrap poll: %v", boot)
	}

	e1, e2, e3 := corpus.PublishedEvents[0], corpus.PublishedEvents[1], corpus.PublishedEvents[2]
	p.publish(e1.EventID, e1.Name, e1.Timestamp, e1.Data, e1.AllowedCallers)
	p.publish(e2.EventID, e2.Name, e2.Timestamp, e2.Data, e2.AllowedCallers)

	pollFiltered := call("user:alice", "events/poll", map[string]any{
		"name":      "ticket.changed",
		"arguments": map[string]any{"status": "closed"},
		"cursor":    "0",
	})["result"].(map[string]any)
	evts := pollFiltered["events"].([]any)
	if len(evts) != 1 || evts[0].(map[string]any)["eventId"] != p.eventID("evt_2") {
		t.Fatalf("unexpected filtered poll: %v", pollFiltered)
	}

	pollBob := call("user:bob", "events/poll", map[string]any{"name": "ticket.changed", "cursor": "0"})["result"].(map[string]any)
	bobEvts := pollBob["events"].([]any)
	if len(bobEvts) != 1 || bobEvts[0].(map[string]any)["eventId"] != p.eventID("evt_1") {
		t.Fatalf("unexpected bob poll: %v", pollBob)
	}

	// Evict seq 1 and 2 so minSeq = 3, then polling from cursor "1" reports truncated=true
	p.publish(e3.EventID, e3.Name, e3.Timestamp, e3.Data, e3.AllowedCallers)
	p.publish("evt_4", "ticket.changed", "", map[string]any{"id": "t3", "status": "open"}, []string{"user:alice"})
	pollEvicted := call("user:alice", "events/poll", map[string]any{"name": "ticket.changed", "cursor": "1"})["result"].(map[string]any)
	if pollEvicted["truncated"] != true {
		t.Fatalf("expected truncated=true, got %v", pollEvicted)
	}

	// Stream SSE
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	streamReq := modernMCPRequest(t, 2, "events/stream", map[string]any{"name": "ticket.changed", "cursor": "2"}, false).WithContext(ctx)
	streamRec := httptest.NewRecorder()
	mcp.Serve(streamRec, streamReq, toolSet, mcp.Options{
		ServerInfo: mcp.ServerInfo{Name: "events-api", Version: "1.0.0"},
		Caller:     "user:alice",
		Events:     store,
	})
	if streamRec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("expected text/event-stream, got %s", streamRec.Header().Get("Content-Type"))
	}
	if !strings.Contains(streamRec.Body.String(), "notifications/events/occurrence") || !strings.Contains(streamRec.Body.String(), p.eventID("evt_4")) {
		t.Fatalf("unexpected stream body: %s", streamRec.Body.String())
	}

	// Subscribe denied on non-webhook event
	subDenied := call("user:alice", "events/subscribe", map[string]any{
		"name":        "ticket.changed",
		"callbackUrl": "https://hooks.example.com/events",
		"secret":      "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw",
	})
	if subDenied["error"] == nil {
		t.Fatalf("expected error subscribing to non-webhook event")
	}

	// Subscribe succeeds with TTL clamping + unsubscribe
	subOK := call("user:alice", "events/subscribe", map[string]any{
		"name":        "order.shipped",
		"callbackUrl": "https://hooks.example.com/events",
		"secret":      "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw",
		"ttlSeconds":  999999,
	})["result"].(map[string]any)
	subID := subOK["subscriptionId"].(string)
	p.subscriptionID(t, subID)
	if subOK["expiresAt"] != "2026-07-28T01:00:00Z" {
		t.Fatalf("unexpected expiresAt: %v", subOK["expiresAt"])
	}

	unsubBob := call("user:bob", "events/unsubscribe", map[string]any{"subscriptionId": subID})["result"].(map[string]any)
	if unsubBob["unsubscribed"] != false {
		t.Fatalf("bob should not unsubscribe alice's subscription")
	}
	unsubAlice := call("user:alice", "events/unsubscribe", map[string]any{"subscriptionId": subID})["result"].(map[string]any)
	if unsubAlice["unsubscribed"] != true {
		t.Fatalf("alice should unsubscribe her own subscription")
	}
}
