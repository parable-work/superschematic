package apigen

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
)

// SDKModel belongs to the API output whose resolved endpoints and tool
// hooks define its tools. A copy of that output may have a different set
// of endpoints and cannot implicitly inherit its SDK model.
type SDKModel interface {
	SourceAPI() *APIOutput
}

// The vendor-extension keys the SDK tool documents carry by default. A
// distribution renames them, or adds its own, with a ToolHook.
const (
	// DefaultToolScalarKey is the key a tool argument property carries its
	// canonical scalar name under ("Identity.UUID").
	DefaultToolScalarKey = "x-superschematic-scalar"
	// DefaultToolReferenceKey is the key a tool argument property that
	// refers to an item carries its resolved reference under (D61), the
	// OpenAPI document's key.
	DefaultToolReferenceKey = OpenAPIReferenceKey
	// DefaultToolSearchKey is the key, true, that marks the property of an
	// operation's search argument (D62), the OpenAPI document's key.
	DefaultToolSearchKey = OpenAPISearchKey
	// DefaultToolSortKey is the key, true, that marks the property of a
	// paged operation's sort argument (SortBy, D60 amended), the OpenAPI
	// document's key.
	DefaultToolSortKey = OpenAPISortKey
	// DefaultToolGuidanceKey is the MCP _meta key a visible tool carries its
	// @docs guidance (useWhen, doNotUseWhen, success, errors) under.
	DefaultToolGuidanceKey = "superschematic/operation-guidance"
)

// ToolKeys are the vendor-extension keys the SDK tool documents
// (tools/schema.json, tools/index.ts, the provider tool lists) are written
// with.
type ToolKeys struct {
	// Scalar is the key a tool argument property carries its canonical
	// scalar name under. Empty leaves the name out.
	Scalar string
	// Reference is the key a tool argument property that refers to an
	// item (D61) carries its resolved reference under: { target, options,
	// value, label, lookup, search, service }, target the type's name,
	// options the options operation's tool name, and service the API
	// dependency whose operation it is (D61, amended). Empty leaves
	// references out.
	Reference string
	// Search is the key, true, that marks the property of an operation's
	// search argument (D62). Empty leaves the mark out.
	Search string
	// Sort is the key, true, that marks the property of a paged
	// operation's sort argument (SortBy, D60 amended), whose enum holds
	// its values. Empty leaves the mark out.
	Sort string
	// Guidance is the MCP _meta key a visible tool carries its @docs
	// guidance under. Empty leaves the guidance out of _meta; the tool
	// documents' own guidance member is written either way.
	Guidance string
	// Parameters are written at the root of every tool's argument schema,
	// in order: first in the encoding the input schema digest hashes, and
	// after additionalProperties in the rendered documents. The core adds
	// none.
	Parameters []ToolKeyValue
	// DigestInternalTypes makes the input schema digest hash each property
	// of the internal `any` type (Generic.JSON) as "type": "any" in its
	// place, where the core hashes the type list the documents write (D14,
	// amended). The documents are the same either way. A distribution sets
	// it when it stores digests a compiler wrote by that rule, so the
	// digests of its unchanged tools stay the same. The core leaves it off.
	DigestInternalTypes bool
	// ModelInputSchemaBudget, above 0, writes the schema a model is shown
	// for each visible tool in tools/schema.json (modelInputSchema and
	// modelInputSchemaFull), abbreviated until the tool's definition fits
	// in that many characters (naming's model_input_schema_budget). 0, the
	// core's default, writes neither.
	ModelInputSchemaBudget int
	// AnyJSONAlwaysNull writes null among the types of every argument
	// property of the internal `any` type (Generic.JSON), nullable or not,
	// in the parameters and the model-facing schema (naming's
	// tool_any_json_null = "always"). The core writes null only for a
	// nullable one. The input schema digest hashes the documents' list
	// unless DigestInternalTypes is set.
	AnyJSONAlwaysNull bool
}

// ToolKeyValue is one key of ToolKeys.Parameters. Value must encode as
// JSON; a number, a string or a boolean also renders as a TypeScript
// literal type in tools/index.ts.
type ToolKeyValue struct {
	Key   string
	Value any
}

// DefaultToolKeys returns the keys the core writes.
func DefaultToolKeys() ToolKeys {
	return ToolKeys{
		Scalar: DefaultToolScalarKey, Reference: DefaultToolReferenceKey, Search: DefaultToolSearchKey,
		Sort: DefaultToolSortKey, Guidance: DefaultToolGuidanceKey,
	}
}

// ToolKeysForNaming returns the vendor keys seeded from n's
// VendorExtensionPrefix, keeping DefaultToolGuidanceKey for the MCP _meta
// guidance key.
func ToolKeysForNaming(n naming.Naming) ToolKeys {
	return ToolKeys{
		Scalar:    n.VendorKey("scalar"),
		Reference: n.VendorKey("reference"),
		Search:    n.VendorKey("search"),
		Sort:      n.VendorKey("sort"),
		Guidance:  DefaultToolGuidanceKey,

		ModelInputSchemaBudget: n.ModelInputSchemaBudget,
		AnyJSONAlwaysNull:      n.ToolAnyJSONNull == naming.ToolAnyJSONNullAlways,
	}
}

// ToolHook edits what the SDK generators publish about an API's MCP tools:
// the vendor keys of the tool documents, each operation's resolved @mcp
// record, and keys of the hook's own in each tool's entries. It is how an
// extension renames the core's keys, adds its own argument-schema keys,
// fills in the family and style of its icon set, adds _meta entries, or
// adds tool-level keys, without a core option. Registered with
// Registry.RegisterToolHook; Edit runs in registration order after the api
// generator resolves the records and before it checks them for collisions,
// and Entry runs when an SDK generator builds the tool documents.
type ToolHook struct {
	// Name identifies the hook in errors.
	Name string
	// Extension is the registering extension's Name().
	Extension string
	// Edit receives the API schema and the tool set and edits the set in
	// place. An error fails the api generator and names the hook. Nil
	// edits nothing.
	Edit func(schema *ir.Schema, tools *ToolSet) error
	// Entry returns the keys the hook adds to one tool's entries in the
	// tool documents. Each SDK generator calls it once per tool, in hook
	// registration order, after every hook's Edit has run, with the tool
	// as its documents describe it, so a key's value can be derived from
	// the tool's argument schema. An error, or a key the core writes in
	// that place or another key already added there, fails the generator
	// and names the hook and the tool. Nil adds nothing.
	Entry func(schema *ir.Schema, tool ToolEntry) (ToolEntryKeys, error)
}

// ToolEntry is one tool as its documents describe it, which a ToolHook's
// Entry reads. Read it; do not change it.
type ToolEntry struct {
	// Name is the tool's name ("catalog.listItems").
	Name string
	// OperationID is the operation's OpenAPI operation id, its handler
	// name.
	OperationID string
	// Namespace is the tool's namespace ("catalog").
	Namespace string
	// Operation is the schema's operation.
	Operation *ir.FieldDef
	// MCP is the @mcp record the documents write, the guidance in its
	// _meta; nil when the operation has no @mcp.
	MCP *ir.OperationMCP
	// Description is the tool's description as the documents write it.
	Description string
	// Parameters is the tool's argument schema, the JSON Schema object the
	// documents write under "parameters".
	Parameters json.RawMessage
}

// ToolEntryKeys are the keys a ToolHook's Entry adds to one tool's entries
// in the tool documents. Each list is written in order after the core's
// keys of its place, and after the lists of the hooks registered before.
// A value must encode as JSON.
type ToolEntryKeys struct {
	// Tool are keys of the tool's entry in tools/schema.json.
	Tool []ToolKeyValue
	// MCP are keys of the tool's mcp record in tools/schema.json. A tool
	// without an @mcp record has none, so it takes none.
	MCP []ToolKeyValue
	// Audit are keys of the tool's entry in tools/mcp-audit.json.
	Audit []ToolKeyValue
}

// Empty reports whether keys add nothing.
func (k ToolEntryKeys) Empty() bool {
	return len(k.Tool) == 0 && len(k.MCP) == 0 && len(k.Audit) == 0
}

// coreToolEntryKeys are the keys tools/schema.json writes in a tool's
// entry; ToolEntryKeys.Tool cannot reuse them.
var coreToolEntryKeys = []string{
	"name", "operationId", "title", "mcp", "capability", "lifecycle", "visibility", "audience",
	"guidance", "replay", "description", "namespace", "methodName", "httpMethod", "httpPath",
	"requiresAuth", "requiredPermissions", "isScoped", "bindingStatus", "inputSchemaDigest",
	"parameters", "modelInputSchema", "modelInputSchemaFull", "returns",
}

// coreToolMCPKeys are the keys of an @mcp record (ir.OperationMCP's JSON
// names), which tools/schema.json's mcp record writes or a reader of it
// decodes, beside the invocation policy's key; ToolEntryKeys.MCP cannot
// reuse them.
var coreToolMCPKeys = []string{
	"handle", "hidden", "hiddenReason", "additive", "_meta", "name", "description", "icon", "annotations",
}

// coreToolAuditKeys are the keys tools/mcp-audit.json writes in a tool's
// entry, beside the invocation policy's key; ToolEntryKeys.Audit cannot
// reuse them.
var coreToolAuditKeys = []string{
	"apiId", "namespace", "operationId", "method", "path", "handle", "title", "description", "icon",
	"hidden", "hiddenReason", "requiresAuth", "requiredPermissions", "capability", "lifecycle",
	"audience", "guidance", "replay", "inputSchemaDigest", "bindingStatus",
}

// CoreToolEntryKeys returns the keys the core writes in each place a
// ToolEntryKeys list adds to, under invocationKey, the key of the
// invocation policy the documents are written with.
func CoreToolEntryKeys(invocationKey string) (tool, mcp, audit []string) {
	tool = slices.Clone(coreToolEntryKeys)
	mcp = append(slices.Clone(coreToolMCPKeys), invocationKey)
	audit = append(slices.Clone(coreToolAuditKeys), invocationKey)
	return tool, mcp, audit
}

// HasToolEntryHooks reports whether a tool hook of the API has an Entry.
func (o *APIOutput) HasToolEntryHooks() bool {
	if o == nil {
		return false
	}
	return slices.ContainsFunc(o.toolHooks, func(h ToolHook) bool { return h.Entry != nil })
}

// ToolEntryKeys runs the Entry of each of the API's tool hooks over entry,
// in registration order, and returns the keys they add. entry.Operation is
// filled in from the endpoint whose handler name is entry.OperationID when
// it is nil. It fails when a hook fails, when a key is empty, does not
// encode as JSON, is one the core writes in its place, or is added there
// twice, and when a tool without an @mcp record is given MCP keys.
func (o *APIOutput) ToolEntryKeys(entry ToolEntry) (ToolEntryKeys, error) {
	var keys ToolEntryKeys
	if !o.HasToolEntryHooks() {
		return keys, nil
	}
	if entry.Operation == nil {
		for _, endpoint := range o.Endpoints {
			if endpoint.HandlerName == entry.OperationID {
				entry.Operation = endpoint.Operation
				break
			}
		}
	}
	coreTool, coreMCP, coreAudit := CoreToolEntryKeys(o.ToolInvocation.OrDefault().Key)
	for _, hook := range o.toolHooks {
		if hook.Entry == nil {
			continue
		}
		added, err := hook.Entry(o.toolSchema, entry)
		if err == nil && len(added.MCP) > 0 && entry.MCP == nil {
			err = fmt.Errorf("it adds mcp record keys to a tool without an @mcp record")
		}
		if err == nil {
			keys.Tool, err = appendToolEntryKeys("tool", keys.Tool, added.Tool, coreTool)
		}
		if err == nil {
			keys.MCP, err = appendToolEntryKeys("mcp record", keys.MCP, added.MCP, coreMCP)
		}
		if err == nil {
			keys.Audit, err = appendToolEntryKeys("audit", keys.Audit, added.Audit, coreAudit)
		}
		if err != nil {
			return ToolEntryKeys{}, fmt.Errorf("apigen: tool hook %s: tool %s: %w", hook.Name, entry.Name, err)
		}
	}
	return keys, nil
}

// appendToolEntryKeys appends added to keys, refusing an empty key, a key
// the core writes in the place, a key already in keys or added twice, and
// a value that does not encode as JSON.
func appendToolEntryKeys(place string, keys, added []ToolKeyValue, core []string) ([]ToolKeyValue, error) {
	for _, kv := range added {
		switch {
		case kv.Key == "":
			return nil, fmt.Errorf("a %s key is empty", place)
		case slices.Contains(core, kv.Key):
			return nil, fmt.Errorf("%s key %q is written by the core", place, kv.Key)
		case slices.ContainsFunc(keys, func(existing ToolKeyValue) bool { return existing.Key == kv.Key }):
			return nil, fmt.Errorf("%s key %q is added twice", place, kv.Key)
		}
		if _, err := json.Marshal(kv.Value); err != nil {
			return nil, fmt.Errorf("%s key %q: value does not encode as JSON: %w", place, kv.Key, err)
		}
		keys = append(keys, kv)
	}
	return keys, nil
}

// ToolSet is what a ToolHook edits.
type ToolSet struct {
	// Keys starts as ToolKeysForNaming(Naming) (DefaultToolKeys under the
	// default naming).
	Keys ToolKeys
	// Tools holds one entry per operation of the API, in endpoint order.
	// A hook edits entries; it does not add or remove them.
	Tools []Tool
}

// Tool is one operation as a ToolHook sees it.
type Tool struct {
	// Namespace is the operation's endpoint namespace ("order").
	Namespace string
	// Operation is the schema's operation. Read it; do not change it.
	Operation *ir.FieldDef
	// MCP is the resolved @mcp record, a copy the hook may edit or
	// replace; nil when the operation has no @mcp. The SDK generators
	// publish the record the hooks leave.
	MCP *ir.OperationMCP
}

// IsTool reports whether the SDK tool documents include the endpoint,
// independently of its @mcp visibility. A webhook has no SDK method and
// only a service can call a @requireService operation. For a list with
// an export (#820), the tool reads one page at a time.
func (e EndpointInfo) IsTool() bool {
	return !e.IsWebhook && !e.ServiceOnly() && !e.Exports()
}

// ToolName is the name the SDK tool documents give an operation's tool:
// its endpoint namespace ("root" when it has none), a dot, and the
// operation's name as the TypeScript SDK names its method
// ("catalog.listItems" for list_items). Every SDK's tools and every
// reference's options (Reference.OptionsTool) are named by it, so a
// reference names a tool that exists.
func ToolName(namespace, operation string) string {
	if strings.TrimSpace(namespace) == "" {
		namespace = "root"
	}
	return namespace + "." + tsutil.ToCamelCase(operation)
}

// BehaviorOperation is the behavior operation the endpoint runs (D103):
// the loader's marker on its operation, nil for every authored endpoint.
func (e EndpointInfo) BehaviorOperation() *ir.BehaviorOperation {
	if e.Operation == nil {
		return nil
	}
	return e.Operation.BehaviorOperation
}

// reservedToolParameterKeys are the argument-schema keys the core writes;
// ToolKeys.Parameters cannot reuse them.
var reservedToolParameterKeys = []string{"type", "additionalProperties", "properties", "required"}

// reservedToolPropertyKeys are the JSON Schema keywords a tool argument's
// property is written with (toolsutil.JSONSchemaProperty), those a
// schema's property holds elsewhere ($ref, allOf, anyOf, nullable), and the
// others JSON Schema reads on a property: its annotations (default, title,
// examples, deprecated, readOnly, writeOnly), its identity ($id, $schema)
// and its other rules (const, not, if, then, else). The scalar,
// reference, search and sort keys cannot be one: the property would carry
// the keyword twice, or a vendor value where JSON Schema reads its own.
var reservedToolPropertyKeys = []string{
	"$id", "$ref", "$schema", "additionalProperties", "allOf", "anyOf", "const", "default",
	"deprecated", "description", "else", "enum", "examples", "format", "if", "items",
	"maxItems", "maxLength", "maximum", "minItems", "minLength", "minimum", "not", "nullable",
	"oneOf", "pattern", "properties", "readOnly", "required", "then", "title", "type", "writeOnly",
}

// ResolveToolKeys returns the vendor keys the tool documents are written
// with for schema: DefaultToolKeys as hooks leave them, run over a tool set
// with no tools, and an error when a hook leaves a key a JSON Schema
// keyword.
func ResolveToolKeys(schema *ir.Schema, hooks []ToolHook) (ToolKeys, error) {
	return applyToolHooks(schema, nil, DefaultToolKeys(), hooks)
}

// applyToolHooks runs hooks over the endpoints' tool set starting from keys,
// writes the MCP records they leave back onto the endpoints, and returns the
// keys. With no hooks it returns keys and changes nothing.
func applyToolHooks(schema *ir.Schema, endpoints []EndpointInfo, keys ToolKeys, hooks []ToolHook) (ToolKeys, error) {
	if len(hooks) == 0 {
		return keys, nil
	}
	set := &ToolSet{Keys: keys, Tools: make([]Tool, len(endpoints))}
	for i, endpoint := range endpoints {
		set.Tools[i] = Tool{Namespace: endpoint.Namespace, Operation: endpoint.Operation, MCP: endpoint.MCP}
	}
	for _, hook := range hooks {
		if hook.Edit == nil {
			continue
		}
		if err := hook.Edit(schema, set); err != nil {
			return ToolKeys{}, fmt.Errorf("apigen: tool hook %s: %w", hook.Name, err)
		}
		if len(set.Tools) != len(endpoints) {
			return ToolKeys{}, fmt.Errorf("apigen: tool hook %s: the tool set has %d entries, want %d; a hook edits tools, it does not add or remove them", hook.Name, len(set.Tools), len(endpoints))
		}
		if err := validateToolKeys(set.Keys); err != nil {
			return ToolKeys{}, fmt.Errorf("apigen: tool hook %s: %w", hook.Name, err)
		}
	}
	for i := range endpoints {
		endpoints[i].MCP = set.Tools[i].MCP
	}
	return set.Keys, nil
}

func validateToolKeys(keys ToolKeys) error {
	// A property's own keys: two of one name would write one key twice.
	propertyKeys := []struct{ name, key string }{
		{"scalar", keys.Scalar}, {"reference", keys.Reference}, {"search", keys.Search}, {"sort", keys.Sort},
	}
	for _, k := range propertyKeys {
		if slices.Contains(reservedToolPropertyKeys, k.key) {
			return fmt.Errorf("the %s key %q is a JSON Schema keyword a tool argument's property is written with", k.name, k.key)
		}
	}
	for i, a := range propertyKeys {
		for _, b := range propertyKeys[i+1:] {
			if a.key != "" && a.key == b.key {
				return fmt.Errorf("the %s key and the %s key are both %q", a.name, b.name, a.key)
			}
		}
	}
	seen := make(map[string]bool, len(keys.Parameters))
	for _, kv := range keys.Parameters {
		switch {
		case kv.Key == "":
			return fmt.Errorf("a tool parameter key is empty")
		case slices.Contains(reservedToolParameterKeys, kv.Key):
			return fmt.Errorf("tool parameter key %q is written by the core", kv.Key)
		case kv.Key == keys.Scalar:
			return fmt.Errorf("tool parameter key %q is the scalar key", kv.Key)
		case kv.Key == keys.Reference:
			return fmt.Errorf("tool parameter key %q is the reference key", kv.Key)
		case kv.Key == keys.Search:
			return fmt.Errorf("tool parameter key %q is the search key", kv.Key)
		case kv.Key == keys.Sort:
			return fmt.Errorf("tool parameter key %q is the sort key", kv.Key)
		case seen[kv.Key]:
			return fmt.Errorf("tool parameter key %q is listed twice", kv.Key)
		}
		seen[kv.Key] = true
		if _, err := json.Marshal(kv.Value); err != nil {
			return fmt.Errorf("tool parameter key %q: value does not encode as JSON: %w", kv.Key, err)
		}
	}
	return nil
}

// ToolUnionInfo describes a union the tool argument schemas render as
// oneOf.
type ToolUnionInfo struct {
	Description   string
	Discriminator string
	Members       []ToolUnionMemberInfo
}

// ToolUnionMemberInfo is one object member of a union and its
// discriminator value.
type ToolUnionMemberInfo struct {
	Name               string
	DiscriminatorValue string
}

// allTypeUnions returns the unions of the schema and its dependencies; the
// schema's own win a name clash, then dependencies in name order.
func (m *typeMapper) allTypeUnions() map[string]ToolUnionInfo {
	result := make(map[string]ToolUnionInfo)
	add := func(schema *ir.Schema) {
		if schema == nil {
			return
		}
		for _, union := range codegen.ExtractUnions(schema) {
			if _, exists := result[union.Name]; exists {
				continue
			}
			members := make([]ToolUnionMemberInfo, 0, len(union.Members))
			for _, member := range union.Members {
				members = append(members, ToolUnionMemberInfo{Name: member.Name, DiscriminatorValue: member.DiscriminatorValue})
			}
			result[union.Name] = ToolUnionInfo{Description: union.Doc(), Discriminator: union.Discriminator, Members: members}
		}
	}
	add(m.schema)
	names := slices.Sorted(maps.Keys(m.dependencies))
	for _, name := range names {
		add(m.dependencies[name])
	}
	return result
}

// ToolEnumInfo is an enum the tool argument schemas list the values of.
type ToolEnumInfo struct {
	// Values are the serialized values in declaration order.
	Values []string
}

// allTypeEnums returns the enums of the schema and its dependencies; the
// schema's own win a name clash, then dependencies in name order.
func (m *typeMapper) allTypeEnums() map[string]ToolEnumInfo {
	result := make(map[string]ToolEnumInfo)
	add := func(schema *ir.Schema) {
		if schema == nil {
			return
		}
		for _, enum := range codegen.ExtractEnums(schema) {
			if _, exists := result[enum.Name]; exists {
				continue
			}
			values := make([]string, 0, len(enum.Values))
			for _, value := range enum.Values {
				values = append(values, value.Value)
			}
			result[enum.Name] = ToolEnumInfo{Values: values}
		}
	}
	add(m.schema)
	names := slices.Sorted(maps.Keys(m.dependencies))
	for _, name := range names {
		add(m.dependencies[name])
	}
	return result
}

// allTypeFields returns the fields of every type in the schema and its
// dependencies. On a name clash the type with more fields wins; on a tie
// the schema's own, then the dependency first in name order.
func (m *typeMapper) allTypeFields() map[string][]Param {
	result := make(map[string][]Param)
	for name, typeDef := range m.schema.Types {
		if typeDef != nil {
			result[name] = m.fieldsFromTypeDef(typeDef)
		}
	}
	names := slices.Sorted(maps.Keys(m.dependencies))
	for _, depName := range names {
		dependency := m.dependencies[depName]
		if dependency == nil {
			continue
		}
		for name, typeDef := range dependency.Types {
			if typeDef == nil {
				continue
			}
			fields := m.fieldsFromTypeDef(typeDef)
			if current, exists := result[name]; !exists || len(fields) > len(current) {
				result[name] = fields
			}
		}
	}
	return result
}
