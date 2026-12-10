package mcptools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	// ManifestFile is the tool manifest of an API's standalone package
	// (#1098), written beside its bundle.
	ManifestFile = "mcp-manifest.json"
	// ManifestVersion is the version of the manifest's shape. A key added
	// keeps it; a key renamed, removed or given another meaning raises it.
	ManifestVersion = 1
	// openAPIExtensionPrefix opens a vendor extension key of an OpenAPI
	// document.
	openAPIExtensionPrefix = "x-"
)

// toolSource is what a manifest says of a tool beyond the router's table:
// the tool's record in the tool documents, the route its calls run
// through, the argument schema its InputSchema encodes, its operation's
// @idempotent and the naming's budget for the schema a model is shown.
type toolSource struct {
	definition sdkgen.ToolDefinition
	route      Route
	parameters toolsutil.JSONSchemaObject
	idempotent *ir.IdempotentConfig
	limits     *ToolLimits
	boundaries *ToolBoundaries
	budget     int
}

// Manifest is mcp-manifest.json (#1098): an API's MCP tools as a host reads
// them without running the API's code. Its tools are the endpoint's table,
// the one mcp.ts declares, each with what the table leaves to the runtime
// and the tool documents: its route, what it confirms, how a call is
// repeated, the schema a model is shown, and what the extensions' tool and
// OpenAPI hooks added.
type Manifest struct {
	ManifestVersion int              `json:"manifestVersion"`
	Service         string           `json:"service"`
	Endpoint        ManifestEndpoint `json:"endpoint"`
	Tools           []ManifestTool   `json:"tools"`
	// Events are the endpoint's SEP-3415 event definitions.
	Events []Event `json:"events"`
	// Omitted are the visible tools the endpoint leaves out, with why.
	Omitted []ManifestOmitted `json:"omitted"`
	// OpenAPIExtensions are the x- keys at the root of openapi.json.
	OpenAPIExtensions map[string]any `json:"openapiExtensions"`
}

// ManifestEndpoint is the endpoint the API's own router serves the tools
// at.
type ManifestEndpoint struct {
	// Served reports whether the router serves the endpoint
	// (outputs.api.mcp). The tools are listed either way: a gateway runs a
	// call through the tool's route.
	Served       bool   `json:"served"`
	Path         string `json:"path"`
	RequiresAuth bool   `json:"requiresAuth"`
	Instructions string `json:"instructions,omitempty"`
}

// ManifestOmitted is a visible tool the endpoint does not serve.
type ManifestOmitted struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// ManifestTool is one tool. Name, Title, Description, Annotations, Meta,
// InputSchema, Autonomy and Task are the table's, as tools/list answers
// them.
type ManifestTool struct {
	Name        string                `json:"name"`
	Title       string                `json:"title"`
	Description string                `json:"description"`
	Annotations ToolAnnotations       `json:"annotations"`
	Meta        map[string]any        `json:"_meta"`
	Operation   ManifestOperation     `json:"operation"`
	Autonomy    *ir.OperationAutonomy `json:"autonomy,omitempty"`
	Task        *ir.MCPTaskConfig     `json:"task,omitempty"`
	Limits      *ToolLimits           `json:"limits,omitempty"`
	Boundaries  *ToolBoundaries       `json:"boundaries,omitempty"`

	Confirmation ManifestConfirmation `json:"confirmation"`
	// Idempotency is the operation's @idempotent (D140); absent without
	// one.
	Idempotency *ManifestIdempotency `json:"idempotency,omitempty"`
	Replay      ManifestReplay       `json:"replay"`

	// InputSchema is the JSON Schema of the tool's arguments, the contract
	// a call is validated against.
	InputSchema json.RawMessage `json:"inputSchema"`
	// InputSchemaDigest is the digest tools/schema.json states for the
	// tool's parameters.
	InputSchemaDigest string `json:"inputSchemaDigest"`
	// ModelInputSchema is the concise schema a model is shown: a shape
	// used twice written once under $defs, no description that restates a
	// name and no vendor key. ModelInputSchemaFull spells out the shapes
	// it abbreviates under the naming's budget; absent when it abbreviates
	// none.
	ModelInputSchema     json.RawMessage `json:"modelInputSchema"`
	ModelInputSchemaFull json.RawMessage `json:"modelInputSchemaFull,omitempty"`

	// Extensions are the keys the extensions' tool hooks add to the tool's
	// entries in the tool documents (registry.ToolHook's Entry).
	Extensions ManifestExtensions `json:"extensions"`
	// OpenAPIExtensions are the x- keys of the tool's operation in
	// openapi.json, the core's and those an OpenAPI hook added.
	OpenAPIExtensions map[string]any `json:"openapiExtensions"`
}

// ManifestOperation is the route a call of the tool runs through, and
// where each argument goes in its request.
type ManifestOperation struct {
	// Key is the operation's key in the router's operation table.
	Key                 string         `json:"key"`
	OperationID         string         `json:"operationId"`
	Method              string         `json:"method"`
	Path                string         `json:"path"`
	Arguments           []ToolArgument `json:"arguments"`
	RequiresAuth        bool           `json:"requiresAuth"`
	RequiredPermissions []string       `json:"requiredPermissions"`
}

// ManifestConfirmation is whether the endpoint runs the tool only once the
// person confirms the call (D93), the argument the confirmation token
// comes back in, and the invocation policy that decides it.
type ManifestConfirmation struct {
	Required bool                `json:"required"`
	Argument string              `json:"argument,omitempty"`
	Policy   ManifestPolicyValue `json:"policy"`
}

// ManifestPolicyValue is a tool's invocation policy: the policy's key and
// the tool's value.
type ManifestPolicyValue struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// ManifestIdempotency is the @idempotent of a tool's operation (D140): the
// header a request carries the call's key in, the argument the endpoint
// takes it in and adds to the schema it lists (absent when an argument of
// the operation's own has the name), whether a call needs one, and how
// long a key's answer is kept.
type ManifestIdempotency struct {
	Header     string `json:"header"`
	Argument   string `json:"argument,omitempty"`
	Required   bool   `json:"required"`
	TTLSeconds int    `json:"ttlSeconds"`
}

// ManifestReplay is the operation's @docs replay contract.
type ManifestReplay struct {
	Mode                     string   `json:"mode"`
	IdempotencyKeyPointers   []string `json:"idempotencyKeyPointers"`
	ExpectedRevisionPointers []string `json:"expectedRevisionPointers"`
}

// ManifestExtensions are the keys the tool hooks add in each place of the
// tool documents: the tool's entry and its mcp record in
// tools/schema.json, and its entry in tools/mcp-audit.json.
type ManifestExtensions struct {
	Tool  map[string]any `json:"tool"`
	MCP   map[string]any `json:"mcp"`
	Audit map[string]any `json:"audit"`
}

// Manifest is the manifest of the endpoint for service, whose router
// serves it when served is set, and whose openapi.json is openAPI. The
// tools are e.Tools in order, so the manifest and the table a router
// declares are one list. It fails for a tool Build did not make.
func (e *Endpoint) Manifest(service string, served bool, openAPI string) (*Manifest, error) {
	rootExtensions, operationExtensions, err := openAPIExtensions(openAPI)
	if err != nil {
		return nil, fmt.Errorf("the MCP manifest of %s: %w", service, err)
	}
	manifest := &Manifest{
		ManifestVersion: ManifestVersion,
		Service:         service,
		Endpoint: ManifestEndpoint{
			Served:       served,
			Path:         Path,
			RequiresAuth: e.RequiresAuth,
			Instructions: e.Instructions,
		},
		Tools:             make([]ManifestTool, 0, len(e.Tools)),
		Events:            slices.Clone(e.Events),
		Omitted:           make([]ManifestOmitted, 0, len(e.Left)),
		OpenAPIExtensions: rootExtensions,
	}
	if manifest.Events == nil {
		manifest.Events = []Event{}
	}
	for _, left := range e.Left {
		name, reason, _ := strings.Cut(left, ": ")
		manifest.Omitted = append(manifest.Omitted, ManifestOmitted{Name: name, Reason: reason})
	}
	for _, tool := range e.Tools {
		if tool.source == nil {
			return nil, fmt.Errorf("the MCP manifest of %s: tool %s was not built from the tool documents", service, tool.Name)
		}
		entry, err := manifestTool(tool, operationExtensions[tool.source.definition.OperationID])
		if err != nil {
			return nil, fmt.Errorf("the MCP manifest of %s: tool %s: %w", service, tool.Name, err)
		}
		manifest.Tools = append(manifest.Tools, entry)
	}
	return manifest, nil
}

// JSON is the manifest as it is written: codegen.CanonicalJSON.
func (m *Manifest) JSON() ([]byte, error) {
	return codegen.CanonicalJSON(m)
}

func manifestTool(tool Tool, extensions map[string]any) (ManifestTool, error) {
	source := tool.source
	definition := source.definition
	if extensions == nil {
		extensions = map[string]any{}
	}
	entry := ManifestTool{
		Name:        tool.Name,
		Title:       tool.Title,
		Description: tool.Description,
		Annotations: tool.Annotations,
		Meta:        tool.Meta,
		Operation: ManifestOperation{
			Key:                 tool.Operation,
			OperationID:         definition.OperationID,
			Method:              strings.ToUpper(source.route.Method),
			Path:                source.route.Path,
			Arguments:           tool.Arguments,
			RequiresAuth:        definition.RequiresAuth,
			RequiredPermissions: append([]string{}, definition.RequiredPerms...),
		},
		Autonomy:   tool.Autonomy,
		Task:       tool.Task,
		Limits:     source.limits,
		Boundaries: source.boundaries,
		Confirmation: ManifestConfirmation{
			Required: tool.Confirm,
			Policy:   ManifestPolicyValue{Key: definition.MCP.Invocation.Key, Value: definition.MCP.Invocation.Value},
		},
		Replay: ManifestReplay{
			Mode:                     definition.ReplayMode,
			IdempotencyKeyPointers:   append([]string{}, definition.IdempotencyKeyPointers...),
			ExpectedRevisionPointers: append([]string{}, definition.ExpectedRevisionPointers...),
		},
		InputSchema:       tool.InputSchema,
		InputSchemaDigest: definition.InputSchemaDigest,
		Extensions: ManifestExtensions{
			Tool:  keyValues(definition.EntryKeys.Tool),
			MCP:   keyValues(definition.EntryKeys.MCP),
			Audit: keyValues(definition.EntryKeys.Audit),
		},
		OpenAPIExtensions: extensions,
	}
	if tool.Confirm {
		entry.Confirmation.Argument = ConfirmationArgument
	}
	if source.idempotent != nil {
		entry.Idempotency = &ManifestIdempotency{
			Header:     ir.IdempotencyKeyHeader,
			Required:   source.idempotent.Required,
			TTLSeconds: source.idempotent.TTL(),
		}
		// The endpoint takes the key in an argument of its own unless the
		// operation has one of the name, which then stays the operation's.
		if !slices.ContainsFunc(tool.Arguments, func(a ToolArgument) bool { return a.Key == ir.IdempotencyKeyArgument }) {
			entry.Idempotency.Argument = ir.IdempotencyKeyArgument
		}
	}
	// The schema a model is shown, under the naming's budget when it sets
	// one and unabbreviated otherwise.
	budget := source.budget
	if budget <= 0 {
		budget = math.MaxInt
	}
	fixed := toolsutil.ModelDefinitionFixedChars(tool.Name, tool.Description, definition.Guidance.UseWhen, definition.Guidance.DoNotUseWhen)
	model := toolsutil.BuildModelInputSchema(source.parameters, fixed, budget)
	if len(model.Short) == 0 {
		return ManifestTool{}, fmt.Errorf("its argument schema has no model form")
	}
	entry.ModelInputSchema = model.Short
	entry.ModelInputSchemaFull = model.Full
	return entry, nil
}

// keyValues is a hook's keys as an object; a hook adds each key once.
func keyValues(keys []apigen.ToolKeyValue) map[string]any {
	out := make(map[string]any, len(keys))
	for _, kv := range keys {
		out[kv.Key] = kv.Value
	}
	return out
}

// openAPIExtensions reads the x- keys of document, an OpenAPI document:
// those at its root, and those of each operation, by operation id.
func openAPIExtensions(document string) (root map[string]any, operations map[string]map[string]any, err error) {
	root, operations = map[string]any{}, map[string]map[string]any{}
	if strings.TrimSpace(document) == "" {
		return root, operations, nil
	}
	decoder := json.NewDecoder(bytes.NewReader([]byte(document)))
	decoder.UseNumber()
	var doc map[string]any
	if err := decoder.Decode(&doc); err != nil {
		return nil, nil, fmt.Errorf("read the OpenAPI document: %w", err)
	}
	root = extensionKeys(doc)
	paths, _ := doc["paths"].(map[string]any)
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		item, _ := paths[path].(map[string]any)
		for _, method := range slices.Sorted(maps.Keys(item)) {
			operation, ok := item[method].(map[string]any)
			if !ok {
				continue
			}
			if id, ok := operation["operationId"].(string); ok && id != "" {
				operations[id] = extensionKeys(operation)
			}
		}
	}
	return root, operations, nil
}

// extensionKeys are object's x- keys.
func extensionKeys(object map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range object {
		if strings.HasPrefix(key, openAPIExtensionPrefix) {
			out[key] = value
		}
	}
	return out
}
