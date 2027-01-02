package smsrelaya

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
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
	instance, err := definition.Create(context.Background(), providers.NewSettings("SLOT", map[string]providers.ConfigValue{"URL": providers.Text("http://relay.test"), "TOKEN": providers.Secret("t")}), providers.Context{Slot: "SLOT", Provider: definition.Name, Logger: nopLogger()})
	if err != nil {
		t.Fatal(err)
	}
	if err := providers.CheckManifest(manifest, definition, instance); err != nil {
		t.Fatal(err)
	}
}

func nopLogger() *zap.Logger { return zap.NewNop() }

func TestRegistryHTTPAndSignedCallbacks(t *testing.T) {
	recorder := &providers.RecordingTransport{Reply: func(call providers.RecordedRequest) (int, []byte) {
		if call.URL != "https://relay.test/v1/messages" || call.Header.Get("Idempotency-Key") != "once" || call.Header.Get("Authorization") != "Bearer token" {
			t.Fatal("missing request headers or wrong destination")
		}
		return 202, []byte(`{"id":"msg-1","status":"accepted"}`)
	}}
	registry, err := providers.From(providers.Options{
		HTTP: &http.Client{Transport: recorder}, Slots: map[string]providers.Interface{"SMS": providers.Channel},
		Config:      map[string]providers.ConfigValue{"SMS": providers.Text("sms-relay-a"), "SMS_URL": providers.Text("https://relay.test"), "SMS_TOKEN": providers.Secret("token")},
		Definitions: []providers.Definition{Definition()},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	a, err := registry.Channel(ctx, "SMS")
	if err != nil {
		t.Fatal(err)
	}
	msg := providers.OutboundMessage{To: "+15550100", Body: "done", IdempotencyKey: "once"}
	sent, err := a.Send(ctx, msg)
	if err != nil || sent.ProviderMessageID != "msg-1" || sent.State != providers.DeliveryQueued {
		t.Fatalf("send: %+v, %v", sent, err)
	}
	calls := recorder.Requests()
	if len(calls) != 1 || calls[0].Method != "POST" || string(calls[0].Body) != `{"text":"done","to":"+15550100"}` {
		t.Fatal("wrong recorded request")
	}
	calls[0].Body[0] = '!'
	if recorder.Requests()[0].Body[0] != '{' {
		t.Fatal("recorded body is aliased")
	}
	recorder.Reply = func(providers.RecordedRequest) (int, []byte) { return 503, nil }
	_, err = a.Send(ctx, msg)
	var status *providers.HTTPStatusError
	if !errors.As(err, &status) || status.StatusCode != 503 {
		t.Fatalf("send error: %v", err)
	}
	body := `{"messages":[{"id":"in-1","from":"+15550100","text":"done 142","at":"2026-11-25T12:00:00Z","replyTo":"msg-1"}]}`
	mac := hmac.New(sha256.New, []byte("token"))
	_, _ = mac.Write([]byte(body))
	req := providers.WebhookRequest{Body: body, Headers: map[string]string{"x-relay-signature": hex.EncodeToString(mac.Sum(nil))}}
	reader := a.(providers.ChannelInboundReader)
	replies, err := reader.Inbound(ctx, req)
	if err != nil || len(replies) != 1 || !replies[0].ReceivedAt.Equal(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("reply time: %+v, %v", replies, err)
	}
	req.Body += " "
	if _, err := reader.Inbound(ctx, req); err == nil {
		t.Error("accepted changed callback")
	}
}
