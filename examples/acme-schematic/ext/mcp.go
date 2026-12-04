package ext

import (
	"encoding/json"
	"sort"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// ToolsAPI is the API schema whose every operation acme requires to declare
// @mcp, visible or hidden. The core publishes only the operations that opt
// in and asks nothing of the rest.
const ToolsAPI = "shop-api"

// The vendor keys acme's SDK tool documents carry in place of the core's.
const (
	ToolScalarKey   = "x-acme-scalar"
	ToolGuidanceKey = "acme/operation-guidance"
	// ToolArgumentsKey versions acme's reading of a tool's arguments; every
	// argument schema carries it.
	ToolArgumentsKey = "x-acme-arguments"
)

// The keys acme's tool hook adds to each tool's entries, which the core does
// not write: a tool's argument names, which acme's storefront assistant
// lists to a person before it calls the tool, and, in the mcp record of a
// visible tool of ToolsAPI, the surface it is offered on.
const (
	ToolArgumentNamesKey = "argumentNames"
	ToolSurfaceKey       = "surface"
	ToolSurface          = "storefront"
)

// IconFamily and IconStyle name the variant of acme's icon set every tool
// icon is drawn from.
const (
	IconFamily = "acme"
	IconStyle  = "outline"
)

// acme's invocation policy, in place of the core's invocationPolicy: a
// visible tool declares confirm: "always" when a client must ask the person
// before it runs; without the key it is "never".
const (
	ConfirmKey    = "confirm"
	ConfirmNever  = "never"
	ConfirmAlways = "always"
)

// registerMCPPolicy lays acme's policy over the core MCP tools: a check that
// fails the load when an operation of ToolsAPI has no MCP classification, a
// tool hook that writes acme's vendor keys, fills in each tool icon's
// family and style and adds acme's keys to each tool's entries, and acme's
// invocation policy. None needs a core option.
func registerMCPPolicy(r *registry.Registry) error {
	if err := r.RegisterToolInvocationPolicy(registry.ToolInvocationPolicy{
		Extension: Name,
		Key:       ConfirmKey,
		Values:    []string{ConfirmNever, ConfirmAlways},
		Default:   ConfirmNever,
		// An API's MCP endpoint runs an always tool once the person
		// confirms the call (D93).
		Confirm: []string{ConfirmAlways},
	}); err != nil {
		return err
	}
	if err := r.RegisterToolHook(registry.ToolHook{
		Name:      "acmeTools",
		Extension: Name,
		Edit: func(_ *ir.Schema, tools *registry.ToolSet) error {
			tools.Keys.Scalar = ToolScalarKey
			tools.Keys.Guidance = ToolGuidanceKey
			tools.Keys.Parameters = append(tools.Keys.Parameters, registry.ToolKeyValue{Key: ToolArgumentsKey, Value: 1})
			for _, tool := range tools.Tools {
				if tool.MCP != nil && tool.MCP.Icon != nil {
					tool.MCP.Icon.Family, tool.MCP.Icon.Style = IconFamily, IconStyle
				}
			}
			return nil
		},
		Entry: func(schema *ir.Schema, tool registry.ToolEntry) (registry.ToolEntryKeys, error) {
			var parameters struct {
				Properties map[string]json.RawMessage `json:"properties"`
			}
			if err := json.Unmarshal(tool.Parameters, &parameters); err != nil {
				return registry.ToolEntryKeys{}, err
			}
			names := make([]string, 0, len(parameters.Properties))
			for name := range parameters.Properties {
				names = append(names, name)
			}
			sort.Strings(names)
			keys := registry.ToolEntryKeys{Tool: []registry.ToolKeyValue{{Key: ToolArgumentNamesKey, Value: names}}}
			if schema.Name == ToolsAPI && tool.MCP != nil && !tool.MCP.Hidden {
				keys.MCP = []registry.ToolKeyValue{{Key: ToolSurfaceKey, Value: ToolSurface}}
			}
			return keys, nil
		},
	}); err != nil {
		return err
	}
	return r.RegisterCheck(registry.CheckSpec{
		Name:      "acmeToolsClassified",
		Extension: Name,
		Kinds:     []string{string(ir.SchemaKindAPI)},
		Verify: func(schema *ir.Schema, rep registry.VerifyReporter) {
			if schema.Name != ToolsAPI {
				return
			}
			for _, set := range schema.OperationSets {
				for _, op := range set.Operations {
					if op.MCP == nil {
						rep.Errorf("", "%s.%s: every operation of %s declares @mcp, visible or hidden",
							set.Name, op.Name, ToolsAPI)
					}
				}
			}
		},
	})
}
