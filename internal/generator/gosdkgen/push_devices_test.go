package gosdkgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
)

func TestPushDevicesGoSDKMethodsEmittedWhenEnabled(t *testing.T) {
	clock := codegen.FixedClock(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	makeAPI := func(pushDevices bool) *apigen.APIOutput {
		out := &apigen.APIOutput{
			SchemaName: "wake-api",
			HasAuth:    true,
			Endpoints: []apigen.EndpointInfo{
				{Name: "ping", Method: "GET", Path: "/api/ping", RoutePath: "/ping", HandlerName: "PingHandler", ImplName: "Ping", ShortImplName: "Ping"},
			},
		}
		if pushDevices {
			out.Deps.Wiring = &apigen.DepsWiring{PushDevices: true}
		}
		return out
	}

	dirOn := t.TempDir()
	sdkOn, err := Generate(makeAPI(true), "example.com/wake-sdk", "wakesdk", clock)
	if err != nil {
		t.Fatalf("Generate(on): %v", err)
	}
	if !sdkOn.HasPushDevices {
		t.Fatal("expected HasPushDevices=true")
	}
	if err := WriteSDK(sdkOn, dirOn, "", clock); err != nil {
		t.Fatalf("WriteSDK(on): %v", err)
	}
	srcOn, err := os.ReadFile(filepath.Join(dirOn, "sdk.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"RegisterPushDevice(", "RevokePushDevice(", "PullInboxSince(", "/api/notifications/devices", "/api/notifications/inbox/since"} {
		if !strings.Contains(string(srcOn), want) {
			t.Errorf("sdk.go missing %q", want)
		}
	}

	dirOff := t.TempDir()
	sdkOff, err := Generate(makeAPI(false), "example.com/wake-sdk", "wakesdk", clock)
	if err != nil {
		t.Fatalf("Generate(off): %v", err)
	}
	if err := WriteSDK(sdkOff, dirOff, "", clock); err != nil {
		t.Fatalf("WriteSDK(off): %v", err)
	}
	srcOff, err := os.ReadFile(filepath.Join(dirOff, "sdk.go"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(srcOff), "RegisterPushDevice(") {
		t.Errorf("sdk.go should omit push device methods when PushDevices is false")
	}
}
