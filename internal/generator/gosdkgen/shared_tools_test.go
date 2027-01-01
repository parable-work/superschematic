package gosdkgen

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
)

func TestConcurrentToolReadersShareBuildFailure(t *testing.T) {
	api := loadFixtureAPI(t)
	clock := codegen.FixedClock(time.Time{})
	failure := errors.New("could not prepare SDK")
	var builds atomic.Int32
	sdkgen.ShareTools(api, func() (*sdkgen.SDKOutput, error) {
		builds.Add(1)
		return nil, failure
	}, clock)
	var readers sync.WaitGroup
	for i := range 8 {
		readers.Go(func() {
			var err error
			if i%2 == 0 {
				_, err = sdkgen.SharedSDK(api, clock)
			} else {
				_, err = sdkgen.ToolsFor(api, nil, clock)
			}
			if !errors.Is(err, failure) {
				t.Errorf("expected SDK build failure, got %v", err)
			}
		})
	}
	readers.Wait()
	if n := builds.Load(); n != 1 {
		t.Fatalf("built SDK %d times, want once", n)
	}
}

func TestSharedSDKTools(t *testing.T) {
	api := loadFixtureAPI(t)
	clock := codegen.FixedClock(time.Time{})
	builds := 0
	sdkgen.ShareTools(api, func() (*sdkgen.SDKOutput, error) {
		builds++
		return sdkgen.Generate(api, nil, clock)
	}, clock)
	first, err := sdkgen.ToolsFor(api, nil, clock)
	if err != nil || first == nil {
		t.Fatalf("generate tools: %v", err)
	}
	client, err := sdkgen.SharedSDK(api, clock)
	if err != nil || client == nil {
		t.Fatalf("load SDK: %v", err)
	}
	next, err := sdkgen.ToolsFor(api, client, clock)
	if err != nil || next != first || builds != 1 {
		t.Fatalf("expected one shared client and tool catalog: builds=%d, err=%v", builds, err)
	}
	filtered := *api
	filtered.Endpoints = nil
	tools, err := sdkgen.ToolsFor(&filtered, nil, clock)
	if err != nil || tools != nil {
		t.Fatalf("filtered API inherited unfiltered tools: %v", err)
	}
}

func TestGoBindingsLeaveSharedToolsUnchanged(t *testing.T) {
	def := sdkgen.ToolDefinition{
		OperationID: "Run",
		MCPBinding: sdkgen.MCPToolBinding{
			MethodArgs: []sdkgen.MCPMethodArgumentBinding{{Target: "input", Kind: "scalar", Position: 1}},
		},
	}
	shared := &sdkgen.ToolsOutput{
		Tools:        []sdkgen.ToolDefinition{def},
		VisibleTools: []sdkgen.ToolDefinition{def},
		Namespaces:   []sdkgen.ToolsNamespace{{Tools: []sdkgen.ToolDefinition{def}}},
	}
	sdk := &SDKOutput{Namespaces: []NamespaceInfo{{Endpoints: []EndpointInfo{{OperationID: "Run", HasInput: true, InputType: "Request"}}}}}
	adapted := toolsForGo(shared, sdk)
	for _, output := range []*sdkgen.ToolsOutput{shared, adapted} {
		kind, position := "scalar", 1
		if output == adapted {
			kind, position = "input", 0
		}
		for _, tools := range [][]sdkgen.ToolDefinition{output.Tools, output.VisibleTools, output.Namespaces[0].Tools} {
			arg := tools[0].MCPBinding.MethodArgs[0]
			if arg.Kind != kind || arg.Position != position {
				t.Errorf("method argument = (%q, %d), want (%q, %d)", arg.Kind, arg.Position, kind, position)
			}
		}
	}
}
