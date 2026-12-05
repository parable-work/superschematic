package rustsdkgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
)

func TestPushDevicesRustSDKMethodsEmittedWhenEnabled(t *testing.T) {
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

	apiOn := makeAPI(true)
	dirOn := t.TempDir()
	sdkOn, err := Generate(apiOn, "wake-sdk", "wake-types", clock)
	if err != nil {
		t.Fatalf("Generate(on): %v", err)
	}
	if !sdkOn.HasPushDevices || !sdkOn.HasPathParams {
		t.Fatalf("expected HasPushDevices=true and HasPathParams=true, got %+v", sdkOn)
	}
	if err := WriteSDKWithTools(sdkOn, apiOn, dirOn, "", clock); err != nil {
		t.Fatalf("WriteSDKWithTools(on): %v", err)
	}
	srcOn, err := os.ReadFile(filepath.Join(dirOn, "src", "sdk.rs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pub async fn register_push_device(", "pub async fn revoke_push_device(", "pub async fn pull_inbox_since(", "/api/notifications/devices", "/api/notifications/inbox/since", "pub notices: Vec<Value>", "pub cursor: String"} {
		if !strings.Contains(string(srcOn), want) {
			t.Errorf("sdk.rs missing %q", want)
		}
	}

	apiOff := makeAPI(false)
	dirOff := t.TempDir()
	sdkOff, err := Generate(apiOff, "wake-sdk", "wake-types", clock)
	if err != nil {
		t.Fatalf("Generate(off): %v", err)
	}
	if err := WriteSDKWithTools(sdkOff, apiOff, dirOff, "", clock); err != nil {
		t.Fatalf("WriteSDKWithTools(off): %v", err)
	}
	srcOff, err := os.ReadFile(filepath.Join(dirOff, "src", "sdk.rs"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(srcOff), "register_push_device") {
		t.Errorf("sdk.rs should omit push device methods when PushDevices is false")
	}
}
