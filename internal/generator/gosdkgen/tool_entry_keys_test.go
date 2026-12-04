package gosdkgen

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// writeMCPToolsOrError writes the Go SDK of fixture-mcp under hooks and
// returns the directory, or the error the api generator or the SDK
// generator fails with.
func writeMCPToolsOrError(t *testing.T, hooks ...apigen.ToolHook) (string, error) {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-mcp"))
	if err != nil {
		t.Fatalf("load fixture-mcp: %v", err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "fixture-mcp",
		ModulePath:  "example.com/schemas/api/fixture-mcp",
		TypesModule: "example.com/schemas/types/go/fixture-mcp",
		ToolHooks:   hooks,
	})
	if err != nil {
		return "", err
	}
	clock := codegen.FixedClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
	sdkOutput, err := Generate(apiOutput, "example.com/schemas/sdk/go/fixture-mcp", "sdk", clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	outDir := t.TempDir()
	return outDir, WriteSDKWithTools(sdkOutput, apiOutput, outDir, t.TempDir(), clock)
}

// toolDocuments are the tool documents of an SDK directory, keyed by name.
var toolDocuments = []string{"tools/schema.json", "tools/mcp-audit.json", "tools/mcp-binding.json", "tools/openai.json", "tools/anthropic.json"}

func readToolDocument(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// vendorEntryHook adds a token scope and a model-facing copy of the
// argument schema to each tool's entry, a profile and a control flag to
// each visible tool's mcp record, and the token scope to each audit entry.
var vendorEntryHook = apigen.ToolHook{
	Name:      "vendorEntries",
	Extension: "vendor",
	Entry: func(schema *ir.Schema, tool apigen.ToolEntry) (apigen.ToolEntryKeys, error) {
		if schema == nil || tool.Operation == nil || tool.Name == "" || tool.OperationID == "" {
			return apigen.ToolEntryKeys{}, nil
		}
		var parameters map[string]any
		if err := json.Unmarshal(tool.Parameters, &parameters); err != nil {
			return apigen.ToolEntryKeys{}, err
		}
		scope := apigen.ToolKeyValue{Key: "tokenScope", Value: tool.Namespace + ":" + tool.Operation.Name}
		keys := apigen.ToolEntryKeys{
			Tool: []apigen.ToolKeyValue{
				scope,
				{Key: "modelInputSchema", Value: parameters},
			},
			Audit: []apigen.ToolKeyValue{scope},
		}
		if tool.MCP != nil && !tool.MCP.Hidden {
			keys.MCP = []apigen.ToolKeyValue{{Key: "profile", Value: "customer"}, {Key: "control", Value: true}}
		}
		return keys, nil
	},
}

// TestToolHookEntryKeysReachTheGoDocuments: the keys a hook's Entry adds
// are in each tool's entry of tools/schema.json, in its mcp record and in
// its entry of tools/mcp-audit.json, derived from the tool as the documents
// describe it; the other documents are unchanged.
func TestToolHookEntryKeysReachTheGoDocuments(t *testing.T) {
	core := writeMCPTools(t)
	outDir, err := writeMCPToolsOrError(t, vendorEntryHook)
	if err != nil {
		t.Fatal(err)
	}

	var schemaDoc struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal([]byte(readToolDocument(t, outDir, "tools/schema.json")), &schemaDoc); err != nil {
		t.Fatalf("tools/schema.json: %v", err)
	}
	visible, hidden := 0, 0
	for _, tool := range schemaDoc.Tools {
		name := tool["name"].(string)
		if got, ok := tool["tokenScope"].(string); !ok || !strings.HasPrefix(got, tool["namespace"].(string)+":") {
			t.Errorf("%s tokenScope = %v", name, tool["tokenScope"])
		}
		if !reflect.DeepEqual(tool["modelInputSchema"], tool["parameters"]) {
			t.Errorf("%s modelInputSchema = %v, want the parameters %v", name, tool["modelInputSchema"], tool["parameters"])
		}
		record, ok := tool["mcp"].(map[string]any)
		if !ok {
			continue
		}
		if record["hidden"] == true {
			hidden++
			if _, ok := record["profile"]; ok {
				t.Errorf("%s: a hidden record carries the profile", name)
			}
			continue
		}
		visible++
		if record["profile"] != "customer" || record["control"] != true {
			t.Errorf("%s mcp record = %v, want profile customer and control true", name, record)
		}
	}
	if visible == 0 || hidden == 0 {
		t.Fatalf("fixture-mcp has %d visible and %d hidden tools; the test needs both", visible, hidden)
	}

	var audit struct {
		Entries []map[string]any `json:"registryDigestInputs"`
	}
	if err := json.Unmarshal([]byte(readToolDocument(t, outDir, "tools/mcp-audit.json")), &audit); err != nil {
		t.Fatalf("tools/mcp-audit.json: %v", err)
	}
	for _, entry := range audit.Entries {
		if _, ok := entry["tokenScope"].(string); !ok {
			t.Errorf("audit entry %v has no tokenScope", entry["operationId"])
		}
	}
	for _, name := range []string{"tools/mcp-binding.json", "tools/openai.json", "tools/anthropic.json"} {
		if readToolDocument(t, core, name) != readToolDocument(t, outDir, name) {
			t.Errorf("%s changed under the hook's entry keys", name)
		}
	}
}

// TestToolHookWithoutEntryKeysLeavesTheGoDocuments: a hook whose Entry adds
// nothing leaves every tool document byte for byte as the core writes it.
func TestToolHookWithoutEntryKeysLeavesTheGoDocuments(t *testing.T) {
	core := writeMCPTools(t)
	outDir, err := writeMCPToolsOrError(t, apigen.ToolHook{
		Name: "nothing",
		Entry: func(*ir.Schema, apigen.ToolEntry) (apigen.ToolEntryKeys, error) {
			return apigen.ToolEntryKeys{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range toolDocuments {
		if readToolDocument(t, core, name) != readToolDocument(t, outDir, name) {
			t.Errorf("%s changed under a hook that adds no keys", name)
		}
	}
}

// TestToolHookEntryKeysThatCollideAreRefused: a key the core writes in its
// place, a key two hooks add, an empty key and mcp record keys on a tool
// without a record fail the build, naming the hook and the tool.
func TestToolHookEntryKeysThatCollideAreRefused(t *testing.T) {
	adding := func(name string, keys func(apigen.ToolEntry) apigen.ToolEntryKeys) apigen.ToolHook {
		return apigen.ToolHook{
			Name: name,
			Entry: func(_ *ir.Schema, tool apigen.ToolEntry) (apigen.ToolEntryKeys, error) {
				return keys(tool), nil
			},
		}
	}
	key := func(k string) []apigen.ToolKeyValue { return []apigen.ToolKeyValue{{Key: k, Value: true}} }
	visibleOnly := func(keys apigen.ToolEntryKeys) func(apigen.ToolEntry) apigen.ToolEntryKeys {
		return func(tool apigen.ToolEntry) apigen.ToolEntryKeys {
			if tool.MCP == nil || tool.MCP.Hidden {
				return apigen.ToolEntryKeys{}
			}
			return keys
		}
	}
	for _, tc := range []struct {
		name  string
		hooks []apigen.ToolHook
		want  string
	}{
		{"core tool key", []apigen.ToolHook{adding("clash", func(apigen.ToolEntry) apigen.ToolEntryKeys {
			return apigen.ToolEntryKeys{Tool: key("parameters")}
		})}, `tool hook clash: tool order.listOrders: tool key "parameters" is written by the core`},
		{"core mcp key", []apigen.ToolHook{adding("clash", visibleOnly(apigen.ToolEntryKeys{MCP: key("handle")}))},
			`tool hook clash: tool order.listOrders: mcp record key "handle" is written by the core`},
		{"invocation key", []apigen.ToolHook{adding("clash", visibleOnly(apigen.ToolEntryKeys{MCP: key(apigen.DefaultToolInvocationKey)}))},
			`mcp record key "invocationPolicy" is written by the core`},
		{"core audit key", []apigen.ToolHook{adding("clash", func(apigen.ToolEntry) apigen.ToolEntryKeys {
			return apigen.ToolEntryKeys{Audit: key("bindingStatus")}
		})}, `audit key "bindingStatus" is written by the core`},
		{"two hooks", []apigen.ToolHook{
			adding("first", func(apigen.ToolEntry) apigen.ToolEntryKeys { return apigen.ToolEntryKeys{Tool: key("tokenScope")} }),
			adding("second", func(apigen.ToolEntry) apigen.ToolEntryKeys { return apigen.ToolEntryKeys{Tool: key("tokenScope")} }),
		}, `tool hook second: tool order.listOrders: tool key "tokenScope" is added twice`},
		{"empty key", []apigen.ToolHook{adding("blank", func(apigen.ToolEntry) apigen.ToolEntryKeys {
			return apigen.ToolEntryKeys{Tool: key("")}
		})}, `tool hook blank: tool order.listOrders: a tool key is empty`},
		{"no record", []apigen.ToolHook{adding("record", func(apigen.ToolEntry) apigen.ToolEntryKeys {
			return apigen.ToolEntryKeys{MCP: key("profile")}
		})}, `tool hook record: tool order.exportOrders: it adds mcp record keys to a tool without an @mcp record`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := writeMCPToolsOrError(t, tc.hooks...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// TestCoreToolEntryKeysAreTheDocumentsKeys: every key fixture-mcp's tool
// documents write in a tool's entry, its mcp record and its audit entry is
// one apigen.CoreToolEntryKeys lists for that place, so a hook cannot add
// a key the core writes. fixture-mcp has visible, hidden and unclassified
// tools.
func TestCoreToolEntryKeysAreTheDocumentsKeys(t *testing.T) {
	outDir := writeMCPTools(t)
	coreTool, coreMCP, coreAudit := apigen.CoreToolEntryKeys(apigen.DefaultToolInvocationKey)
	check := func(place string, entry map[string]any, core []string) {
		t.Helper()
		for key := range entry {
			if !slices.Contains(core, key) {
				t.Errorf("the %s writes %q, which apigen.CoreToolEntryKeys does not list", place, key)
			}
		}
	}
	var schemaDoc struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal([]byte(readToolDocument(t, outDir, "tools/schema.json")), &schemaDoc); err != nil {
		t.Fatal(err)
	}
	for _, tool := range schemaDoc.Tools {
		check("tool entry", tool, coreTool)
		if record, ok := tool["mcp"].(map[string]any); ok {
			check("mcp record", record, coreMCP)
		}
	}
	var audit struct {
		Entries []map[string]any `json:"registryDigestInputs"`
	}
	if err := json.Unmarshal([]byte(readToolDocument(t, outDir, "tools/mcp-audit.json")), &audit); err != nil {
		t.Fatal(err)
	}
	for _, entry := range audit.Entries {
		check("audit entry", entry, coreAudit)
	}
}
