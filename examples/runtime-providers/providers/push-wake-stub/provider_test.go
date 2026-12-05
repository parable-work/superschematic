package pushwakestub

import (
	"context"
	"testing"

	"go.uber.org/zap"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

func TestTheManifestIsTheDefinition(t *testing.T) {
	manifest, err := providers.ReadManifest(".")
	if err != nil {
		t.Fatal(err)
	}
	sink := &Sink{}
	definition := Definition(sink)
	instance, err := definition.Create(
		context.Background(),
		providers.NewSettings("PUSH", map[string]providers.ConfigValue{
			"INVALID_TOKENS": providers.Text("dead-token"),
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
	res, err := wakeSender.SendWake(context.Background(), providers.OutboundWake{
		DeviceHandle: "live-token",
		Platform:     providers.PushPlatformAPNs,
		WakeID:       "wake-1",
		Priority:     providers.WakePriorityNormal,
	})
	if err != nil || res.State != providers.DeliverySent || res.TokenInvalid {
		t.Fatalf("expected sent wake, got %+v err=%v", res, err)
	}
	dead, err := wakeSender.SendWake(context.Background(), providers.OutboundWake{
		DeviceHandle: "dead-token",
		Platform:     providers.PushPlatformFCM,
		WakeID:       "wake-2",
		Priority:     providers.WakePriorityUrgent,
	})
	if err != nil || !dead.TokenInvalid || dead.State != providers.DeliveryFailed {
		t.Fatalf("expected tokenInvalid wake, got %+v err=%v", dead, err)
	}
	if len(sink.Wakes()) != 2 {
		t.Fatalf("expected 2 recorded wakes, got %d", len(sink.Wakes()))
	}
}
