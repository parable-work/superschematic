package chatbridge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

// TestTheManifestIsTheDefinition holds the package.json this directory
// declares the provider in, which the build reads, to the Go definition
// and to a provider it makes (D159, D184).
func TestTheManifestIsTheDefinition(t *testing.T) {
	manifest, err := providers.ReadManifest(".")
	if err != nil {
		t.Fatal(err)
	}
	definition := Definition()
	instance, err := definition.Create(
		context.Background(),
		providers.NewSettings("CHAT", map[string]providers.ConfigValue{
			"URL":               providers.Text("http://chat.test"),
			"TOKEN":             providers.Secret("net-token"),
			providers.CallerKey: providers.Secret("relay-key"),
		}),
		providers.Context{Slot: "CHAT", Provider: definition.Name, Logger: zap.NewNop()},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := providers.CheckManifest(manifest, definition, instance); err != nil {
		t.Fatal(err)
	}
}

func TestSendHealthInboundAndBridge(t *testing.T) {
	const (
		apiToken = "net-token-test"
		relayKey = "chat-relay-key-test"
	)
	var sentBodies []map[string]string
	var sentKeys []string
	var healthStatus = http.StatusOK
	at := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)

	network := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+apiToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/messages":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			sentBodies = append(sentBodies, body)
			sentKeys = append(sentKeys, r.Header.Get("Idempotency-Key"))
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "net-1"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/health":
			w.WriteHeader(healthStatus)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/events":
			if r.URL.Query().Get("after") == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"events": []RelayedMessage{{ID: "m-1", From: "@fay", Text: "Gate fixed", At: at}},
					"cursor": "c1",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"events": []RelayedMessage{{ID: "m-2", From: "@stranger", Text: "Hello", At: at.Add(time.Minute), ReplyTo: "m-1"}},
				"cursor": "",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer network.Close()

	def := Definition(network.Client())
	raw, err := def.Create(
		context.Background(),
		providers.NewSettings("CHAT", map[string]providers.ConfigValue{
			"URL":               providers.Text(network.URL + "/"),
			"TOKEN":             providers.Secret(apiToken),
			providers.CallerKey: providers.Secret(relayKey),
		}),
		providers.Context{Slot: "CHAT", Provider: def.Name, Logger: zap.NewNop()},
	)
	if err != nil {
		t.Fatal(err)
	}
	ch := raw.(providers.ChannelAdapter)
	if ch.Kind() != "chat" {
		t.Fatalf("Kind = %q, want chat", ch.Kind())
	}

	res, err := ch.Send(context.Background(), providers.OutboundMessage{
		To:             "@fay",
		Body:           "Reply 123456",
		InReplyTo:      "m-0",
		IdempotencyKey: "idem-1",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if res.ProviderMessageID != "net-1" || res.State != providers.DeliverySent {
		t.Fatalf("Send result = %+v", res)
	}
	if len(sentBodies) != 1 || sentBodies[0]["to"] != "@fay" || sentBodies[0]["replyTo"] != "m-0" || sentKeys[0] != "idem-1" {
		t.Fatalf("sent = %+v keys=%v", sentBodies, sentKeys)
	}

	h, err := ch.Health(context.Background())
	if err != nil || !h.OK {
		t.Fatalf("Health ok = %+v, %v", h, err)
	}
	healthStatus = http.StatusServiceUnavailable
	h, err = ch.Health(context.Background())
	if err != nil || h.OK || !strings.Contains(h.Detail, "503") {
		t.Fatalf("Health 503 = %+v, %v", h, err)
	}

	// Poll the network and relay through RunBridge into an app server whose
	// route hands the request to adapter.Inbound.
	events, err := PollNetwork(context.Background(), PollOptions{
		URL:    network.URL,
		Token:  apiToken,
		Client: network.Client(),
	})
	if err != nil {
		t.Fatalf("PollNetwork: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("PollNetwork events = %d, want 2", len(events))
	}

	inbound := raw.(providers.ChannelInboundReader)
	var received []providers.InboundMessage
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		msgs, err := inbound.Inbound(r.Context(), providers.WebhookRequest{
			Headers: map[string]string{"authorization": r.Header.Get("Authorization")},
			Body:    string(body),
		})
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		received = append(received, msgs...)
		w.WriteHeader(http.StatusOK)
	}))
	defer app.Close()

	// Wrong key is refused.
	if _, err := RunBridge(context.Background(), BridgeOptions{
		Messages: events[:1],
		Inbound:  app.URL + "/webhooks/chat/inbound",
		Key:      "wrong-key",
		Client:   app.Client(),
	}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("RunBridge wrong key = %v, want 401", err)
	}

	count, err := RunBridge(context.Background(), BridgeOptions{
		Messages: events,
		Inbound:  app.URL + "/webhooks/chat/inbound",
		Key:      relayKey,
		Client:   app.Client(),
	})
	if err != nil || count != 2 {
		t.Fatalf("RunBridge = %d, %v", count, err)
	}
	if len(received) != 2 || received[0].From != "@fay" || received[1].InReplyTo != "m-1" {
		t.Fatalf("received = %+v", received)
	}
}
