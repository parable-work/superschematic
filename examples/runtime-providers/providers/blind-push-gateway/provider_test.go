package blindpushgateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

func TestTheManifestIsTheDefinition(t *testing.T) {
	var seen map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cap-token-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/health":
			w.WriteHeader(http.StatusOK)
		case "/v1/wake":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			seen = body
			if body["deviceHandle"] == "gone-token" {
				w.WriteHeader(http.StatusGone)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"gw-wake-1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	manifest, err := providers.ReadManifest(".")
	if err != nil {
		t.Fatal(err)
	}
	definition := Definition(srv.Client())
	instance, err := definition.Create(
		context.Background(),
		providers.NewSettings("PUSH", map[string]providers.ConfigValue{
			"URL":   providers.Text(srv.URL),
			"TOKEN": providers.Secret("cap-token-1"),
		}),
		providers.Context{Slot: "PUSH", Provider: definition.Name, Logger: zap.NewNop()},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := providers.CheckManifest(manifest, definition, instance); err != nil {
		t.Fatal(err)
	}

	wakeSender := instance.(providers.ChannelWakeSender)
	badge := 3
	res, err := wakeSender.SendWake(context.Background(), providers.OutboundWake{
		DeviceHandle:   "apns-handle-1",
		Platform:       providers.PushPlatformAPNs,
		WakeID:         "wake-99",
		Priority:       providers.WakePriorityUrgent,
		Badge:          &badge,
		IdempotencyKey: "idem-99",
	})
	if err != nil || res.ProviderMessageID != "gw-wake-1" || res.State != providers.DeliverySent || res.TokenInvalid {
		t.Fatalf("expected sent wake, got %+v err=%v", res, err)
	}
	if seen["deviceHandle"] != "apns-handle-1" || seen["wakeId"] != "wake-99" || seen["priority"] != "urgent" {
		t.Fatalf("unexpected gateway payload: %+v", seen)
	}
	for _, forbidden := range []string{"title", "body", "subject", "table", "eventKind", "recordKey"} {
		if _, exists := seen[forbidden]; exists {
			t.Fatalf("forbidden plaintext field %q leaked into gateway payload", forbidden)
		}
	}

	gone, err := wakeSender.SendWake(context.Background(), providers.OutboundWake{
		DeviceHandle: "gone-token",
		Platform:     providers.PushPlatformFCM,
		WakeID:       "wake-100",
		Priority:     providers.WakePriorityNormal,
	})
	if err != nil || !gone.TokenInvalid || gone.State != providers.DeliveryFailed {
		t.Fatalf("expected 410 Gone to map to tokenInvalid, got %+v err=%v", gone, err)
	}
}
