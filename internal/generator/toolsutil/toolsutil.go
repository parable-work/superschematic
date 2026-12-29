package toolsutil

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
)

// JSONSchemaObject is the JSON Schema of one tool's arguments. It encodes
// with the vendor keys first, then the struct fields in declaration order:
// that encoding is what the input schema digest hashes.
type JSONSchemaObject struct {
	// Vendor holds the ToolKeys.Parameters entries, written first.
	Vendor               []apigen.ToolKeyValue         `json:"-"`
	AdditionalProperties bool                          `json:"additionalProperties"`
	Type                 string                        `json:"type"`
	Properties           map[string]JSONSchemaProperty `json:"properties"`
	Required             []string                      `json:"required,omitempty"`
}

// MarshalJSON writes the vendor keys ahead of the schema's own keys.
func (object JSONSchemaObject) MarshalJSON() ([]byte, error) {
	type plain JSONSchemaObject
	encoded, err := json.Marshal(plain(object))
	if err != nil {
		return nil, err
	}
	for i := len(object.Vendor) - 1; i >= 0; i-- {
		if encoded, err = prependKey(encoded, object.Vendor[i].Key, object.Vendor[i].Value); err != nil {
			return nil, err
		}
	}
	return encoded, nil
}

// DigestJSON is the encoding the input schema digest hashes: MarshalJSON's,
// or, with internalTypes (ToolKeys.DigestInternalTypes), the same with each
// property of the internal `any` type written as "type": "any" in its place,
// not as the type list the documents write.
func (object JSONSchemaObject) DigestJSON(internalTypes bool) ([]byte, error) {
	if !internalTypes {
		return json.Marshal(object)
	}
	marked := object
	marked.Properties = internalAnyProperties(object.Properties)
	return json.Marshal(marked)
}

// internalAnyProperties is properties, each one marked to encode the
// internal `any` type as written in the IR, at every depth.
func internalAnyProperties(properties map[string]JSONSchemaProperty) map[string]JSONSchemaProperty {
	if properties == nil {
		return nil
	}
	out := make(map[string]JSONSchemaProperty, len(properties))
	for name, property := range properties {
		out[name] = property.withInternalAny()
	}
	return out
}

// withInternalAny is property marked to encode the internal `any` type as
// written, and so is each schema it holds.
func (property JSONSchemaProperty) withInternalAny() JSONSchemaProperty {
	property.internalAny = true
	if property.Items != nil {
		items := property.Items.withInternalAny()
		property.Items = &items
	}
	property.Properties = internalAnyProperties(property.Properties)
	if property.OneOf != nil {
		members := make([]JSONSchemaProperty, len(property.OneOf))
		for i, member := range property.OneOf {
			members[i] = member.withInternalAny()
		}
		property.OneOf = members
	}
	if property.AdditionalProperties != nil && property.AdditionalProperties.Schema != nil {
		schema := property.AdditionalProperties.Schema.withInternalAny()
		property.AdditionalProperties = &JSONSchemaAdditionalProperties{Bool: property.AdditionalProperties.Bool, Schema: &schema}
	}
	return property
}

// JSONSchemaProperty represents a property in JSON Schema.
type JSONSchemaProperty struct {
	// ScalarType is generator-only semantic provenance and is never serialized.
	ScalarType string `json:"-"`
	Nullable   bool   `json:"-"`
	// TypeName names the object type or union this property expands, and
	// GeneratedDescription marks a description the generator wrote from a
	// name ("Address object", "id parameter", "Array of string values").
	// DescribedUse marks a property of a named type whose Description is
	// its field's, not its type's, and TypeDescription is then its type's
	// own description, empty when that was generated. All four are
	// provenance for the model-facing schema (model_schema.go) and are
	// never serialized.
	TypeName             string `json:"-"`
	GeneratedDescription bool   `json:"-"`
	DescribedUse         bool   `json:"-"`
	TypeDescription      string `json:"-"`
	// internalAny encodes the internal `any` type as "any", the digest
	// form DigestJSON asks for.
	internalAny bool
	// anyNull writes null among the internal `any` type's types whether
	// or not the property is nullable (ToolKeys.AnyJSONAlwaysNull).
	anyNull bool
	// CanonicalScalar is the scalar's schema name; it is written under
	// ScalarKey, first, when both are set.
	CanonicalScalar string `json:"-"`
	ScalarKey       string `json:"-"`
	// Reference is the reference the value holds (D61), written under
	// ReferenceKey after the scalar key when both are set; on a list, the
	// list's, and each item refers.
	Reference    *ir.ToolSchemaReference `json:"-"`
	ReferenceKey string                  `json:"-"`
	// Search marks an operation's search argument (D62), written as true
	// under SearchKey after the reference key when both are set.
	Search    bool   `json:"-"`
	SearchKey string `json:"-"`
	// Sort marks a paged operation's sort argument (SortBy, D60 amended),
	// whose Enum holds its values, written as true under SortKey after the
	// search key when both are set.
	Sort                 bool                            `json:"-"`
	SortKey              string                          `json:"-"`
	AdditionalProperties *JSONSchemaAdditionalProperties `json:"additionalProperties,omitempty"`
	Type                 string                          `json:"type"`
	Format               string                          `json:"format,omitempty"`
	Description          string                          `json:"description,omitempty"`
	Pattern              string                          `json:"pattern,omitempty"`
	Enum                 []string                        `json:"enum,omitempty"`
	MinLength            *int                            `json:"minLength,omitempty"`
	MaxLength            *int                            `json:"maxLength,omitempty"`
	Minimum              *int64                          `json:"minimum,omitempty"`
	Maximum              *int64                          `json:"maximum,omitempty"`
	MinItems             *int                            `json:"minItems,omitempty"`
	MaxItems             *int                            `json:"maxItems,omitempty"`
	Items                *JSONSchemaProperty             `json:"items,omitempty"`
	Properties           map[string]JSONSchemaProperty   `json:"properties,omitempty"`
	Required             []string                        `json:"required,omitempty"`
	OneOf                []JSONSchemaProperty            `json:"oneOf,omitempty"`
}

// JSONSchemaAdditionalProperties is either false for closed structural objects
// or a nested schema for typed string-keyed maps.
type JSONSchemaAdditionalProperties struct {
	Bool   *bool
	Schema *JSONSchemaProperty
}

// MarshalJSON writes the nested schema, else the boolean; an empty value is
// open.
func (additional JSONSchemaAdditionalProperties) MarshalJSON() ([]byte, error) {
	if additional.Schema != nil {
		return json.Marshal(additional.Schema)
	}
	if additional.Bool != nil {
		return json.Marshal(*additional.Bool)
	}
	return json.Marshal(true)
}

// jsonValueTypes is the type a property of the internal `any` type (a
// scalar whose json_schema type mapping is "any", Generic.JSON) writes:
// every JSON type but null (D14, amended). A nullable one adds null, as
// any other nullable type does, and so does every one under
// ToolKeys.AnyJSONAlwaysNull.
var jsonValueTypes = []string{"object", "array", "string", "number", "boolean"}

// MarshalJSON preserves body-field nullability independently from whether the
// containing object requires the field. Array items retain their own
// contract. The vendor keys come first: the scalar's, the reference's,
// the search's, then the sort's, each when set.
func (property JSONSchemaProperty) MarshalJSON() ([]byte, error) {
	encoded, err := property.marshalShape()
	if err != nil {
		return nil, err
	}
	if property.SortKey != "" && property.Sort {
		if encoded, err = prependKey(encoded, property.SortKey, true); err != nil {
			return nil, err
		}
	}
	if property.SearchKey != "" && property.Search {
		if encoded, err = prependKey(encoded, property.SearchKey, true); err != nil {
			return nil, err
		}
	}
	if property.ReferenceKey != "" && property.Reference != nil {
		if encoded, err = prependKey(encoded, property.ReferenceKey, property.Reference); err != nil {
			return nil, err
		}
	}
	if property.ScalarKey != "" && property.CanonicalScalar != "" {
		return prependKey(encoded, property.ScalarKey, property.CanonicalScalar)
	}
	return encoded, nil
}

func (property JSONSchemaProperty) marshalShape() ([]byte, error) {
	type plain JSONSchemaProperty
	if property.Type == "" && len(property.OneOf) > 0 && !property.Nullable {
		// Members of different JSON types (a filter's value or its
		// operators, D106): the property has no type of its own.
		return json.Marshal(struct {
			plain
			Type string `json:"type,omitempty"`
		}{plain: plain(property)})
	}
	if property.Type == "any" && property.internalAny {
		// The digest form of ToolKeys.DigestInternalTypes: the internal
		// type in its place, nullable or not.
		return json.Marshal(plain(property))
	}
	if property.Type == "any" {
		types := append([]string(nil), jsonValueTypes...)
		if property.Nullable || property.anyNull {
			types = append(types, "null")
		}
		return json.Marshal(struct {
			plain
			Type []string `json:"type"`
		}{plain(property), types})
	}
	if !property.Nullable || property.Type == "null" {
		return json.Marshal(plain(property))
	}
	oneOf := property.OneOf
	if len(oneOf) > 0 {
		oneOf = append(append([]JSONSchemaProperty(nil), oneOf...), JSONSchemaProperty{Type: "null"})
	}
	var enum []any
	if len(property.Enum) > 0 {
		for _, value := range property.Enum {
			enum = append(enum, value)
		}
		enum = append(enum, nil)
	}
	return json.Marshal(struct {
		plain
		Type  []string             `json:"type"`
		Enum  []any                `json:"enum,omitempty"`
		OneOf []JSONSchemaProperty `json:"oneOf,omitempty"`
	}{plain(property), []string{property.Type, "null"}, enum, oneOf})
}

// prependKey writes "key": value as the first member of the encoded object.
func prependKey(object []byte, key string, value any) ([]byte, error) {
	encodedKey, err := json.Marshal(key)
	if err != nil {
		return nil, err
	}
	encodedValue, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	out.WriteByte('{')
	out.Write(encodedKey)
	out.WriteByte(':')
	out.Write(encodedValue)
	if !bytes.Equal(object, []byte("{}")) {
		out.WriteByte(',')
	}
	out.Write(object[1:])
	return out.Bytes(), nil
}

// withVendorKeys sets the property keys of keys (the scalar's, the
// reference's, the search's and the sort's) on the property and every
// property nested in it.
func (property JSONSchemaProperty) withVendorKeys(keys apigen.ToolKeys) JSONSchemaProperty {
	property.ScalarKey, property.ReferenceKey, property.SearchKey, property.SortKey = keys.Scalar, keys.Reference, keys.Search, keys.Sort
	property.anyNull = keys.AnyJSONAlwaysNull
	if property.Items != nil {
		items := property.Items.withVendorKeys(keys)
		property.Items = &items
	}
	if property.AdditionalProperties != nil && property.AdditionalProperties.Schema != nil {
		values := property.AdditionalProperties.Schema.withVendorKeys(keys)
		property.AdditionalProperties = &JSONSchemaAdditionalProperties{Schema: &values}
	}
	if len(property.Properties) > 0 {
		nested := make(map[string]JSONSchemaProperty, len(property.Properties))
		for name, child := range property.Properties {
			nested[name] = child.withVendorKeys(keys)
		}
		property.Properties = nested
	}
	if len(property.OneOf) > 0 {
		members := make([]JSONSchemaProperty, len(property.OneOf))
		for i, member := range property.OneOf {
			members[i] = member.withVendorKeys(keys)
		}
		property.OneOf = members
	}
	return property
}

// Holding is what the properties of a tool's arguments hold, at any
// depth: a reference (D61), a search argument (D62) and a sort argument
// (D60, amended). tools/index.ts types each key a tool holds.
type Holding struct {
	Reference, Search, Sort bool
}

// or is the union of two holdings.
func (h Holding) or(other Holding) Holding {
	return Holding{Reference: h.Reference || other.Reference, Search: h.Search || other.Search, Sort: h.Sort || other.Sort}
}

// holds reports what the property, or a property nested in it, holds.
func (property JSONSchemaProperty) holds() Holding {
	holding := Holding{Reference: property.Reference != nil, Search: property.Search, Sort: property.Sort}
	visit := func(child JSONSchemaProperty) {
		holding = holding.or(child.holds())
	}
	if property.Items != nil {
		visit(*property.Items)
	}
	if property.AdditionalProperties != nil && property.AdditionalProperties.Schema != nil {
		visit(*property.AdditionalProperties.Schema)
	}
	for _, child := range property.Properties {
		visit(child)
	}
	for _, member := range property.OneOf {
		visit(member)
	}
	return holding
}

// Holds reports what the properties of the schema hold, at any depth: a
// reference (D61), a search argument (D62) and a sort argument (D60,
// amended).
func (object JSONSchemaObject) Holds() Holding {
	var holding Holding
	for _, property := range object.Properties {
		holding = holding.or(property.holds())
	}
	return holding
}

// ToolReference is a resolved reference as the tool documents write it:
// target the type's name, options the options operation's tool name, and
// service the API dependency whose tool that is, when it is one (D61,
// amended). Nil for nil.
func ToolReference(ref *apigen.Reference) *ir.ToolSchemaReference {
	if ref == nil {
		return nil
	}
	return &ir.ToolSchemaReference{
		Target: ref.Target, Options: ref.OptionsTool, Value: ref.Value, Label: ref.Label, Lookup: ref.Lookup,
		Search: ref.Search, Service: ref.Service,
	}
}

// JSONSchemaReturn represents the return type schema. Properties and
// Required are a page's (D60), {items, next}; every other return leaves
// them empty.
type JSONSchemaReturn struct {
	Type        string                        `json:"type"`
	Description string                        `json:"description,omitempty"`
	Items       *JSONSchemaProperty           `json:"items,omitempty"`
	Properties  map[string]JSONSchemaProperty `json:"properties,omitempty"`
	Required    []string                      `json:"required,omitempty"`
}

// ToolPathParam represents a path parameter for tool invocation helpers.
// Reference is the reference it holds (D61), nil when none.
type ToolPathParam struct {
	Name        string
	TSName      string
	Type        string
	Reference   *apigen.Reference
	Description string
	// In are the members of its enum the parameter may hold; nil is any.
	In []string
}

// ToolScalarArg is one body argument of an operation without an input
// type, for tool invocation helpers. IsArray, IsArrayOfArrays and IsMap
// carry its shape (apigen.Param): the argument schema is T, T[] or T[][],
// or a map of T or T[]. Reference and Search are apigen.Param's: on a GET
// a scalar argument is a query value, and may be the search.
type ToolScalarArg struct {
	Name            string
	TSName          string
	Type            string
	Required        bool
	IsArray         bool
	IsArrayOfArrays bool
	IsMap           bool
	ir.ValueRules
	Reference   *apigen.Reference
	Search      bool
	Description string
}

// ToolQueryArg is one query parameter as a tool argument: its type,
// collection shape, requiredness, Validate<> bounds, reference, search
// mark and sort (D60, amended): a sort argument is a string of its values.
// Tool arguments are one flat object, so query values appear in the same
// JSON Schema as path and body values.
type ToolQueryArg struct {
	Name     string
	TSName   string
	Type     string
	Required bool
	IsArray  bool
	IsMap    bool
	ir.ValueRules
	Reference   *apigen.Reference
	Search      bool
	Sort        *apigen.SortParam
	Description string
}

// ParamKeyFn chooses the JSON object key for a parameter.
// name is the schema field/argument name, tsName is a caller-provided language key.
type ParamKeyFn func(name, tsName string) string

// BuildInputTypeFieldsMap maps every object type a tool argument can reach
// to its fields: the API's types and its dependencies' (TypeFields), with
// each endpoint's input type over them.
func BuildInputTypeFieldsMap(apiOutput *apigen.APIOutput) map[string][]apigen.Param {
	result := make(map[string][]apigen.Param)
	if apiOutput == nil {
		return result
	}
	for name, fields := range apiOutput.TypeFields {
		result[name] = fields
	}
	for _, endpoint := range apiOutput.Endpoints {
		if endpoint.InputType != "" && len(endpoint.InputTypeFields) > 0 {
			result[endpoint.InputType] = endpoint.InputTypeFields
		}
	}
	return result
}

// IdempotencyKeyParam is the parameter name added to tool schemas for
// @idempotent operations whose own arguments do not already name one (#594).
const IdempotencyKeyParam = "idempotencyKey"

const idempotencyKeyDescription = "A key you make for this call, a UUID say. Send the same key with the same arguments to repeat the call safely: it runs once, and the repeat is answered what the first call was. Use a new key for a new call."

// BuildParametersSchema builds the JSON Schema for tool parameters: path
// parameters, query parameters, the input type's fields (nested objects
// expanded, unions as oneOf, enums with their values) or the scalar
// arguments, the encryption key of an encrypted endpoint, a paged
// endpoint's cursor and limit (D60), a filtered endpoint's filter (D106),
// and an @idempotent endpoint's idempotencyKey (#594). A value that refers
// to an item gives its reference (D61), the search argument its mark (D62),
// and the sort argument its values and its mark (D60, amended), under the
// keys' names. keys supplies the vendor keys; page, filter, and idempotent
// are nil when unused.
func BuildParametersSchema(
	pathParams []ToolPathParam,
	queryArgs []ToolQueryArg,
	hasInput bool,
	inputType string,
	inputTypeFields map[string][]apigen.Param,
	inputTypeUnions map[string]apigen.ToolUnionInfo,
	inputTypeEnums map[string]apigen.ToolEnumInfo,
	scalarArgs []ToolScalarArg,
	encrypted bool,
	scalars map[string]apigen.ScalarJSONSchemaInfo,
	paramKeyFn ParamKeyFn,
	keys apigen.ToolKeys,
	page *apigen.PageInfo,
	filter *apigen.FilterInfo,
	idempotent *ir.IdempotentConfig,
) JSONSchemaObject {
	schema := JSONSchemaObject{
		Vendor:     append([]apigen.ToolKeyValue(nil), keys.Parameters...),
		Type:       "object",
		Properties: make(map[string]JSONSchemaProperty),
		Required:   []string{},
	}

	for _, param := range pathParams {
		prop := typeToJSONSchemaProperty(param.Type, scalars, inputTypeEnums)
		if param.In != nil {
			prop.Enum = append([]string(nil), param.In...)
		}
		if param.Description != "" {
			prop.Description = param.Description
			prop.GeneratedDescription = false
		} else {
			prop.Description = fmt.Sprintf("%s parameter", param.Name)
			prop.GeneratedDescription = true
		}
		prop.Reference = ToolReference(param.Reference)
		key := paramKeyFn(param.Name, param.TSName)
		schema.Properties[key] = prop
		schema.Required = append(schema.Required, key)
	}

	for _, arg := range queryArgs {
		prop := FieldToJSONSchemaProperty(apigen.Param{
			// Optional query values are omitted by the SDK; JSON null is a body contract.
			Name: arg.Name, Type: arg.Type, Required: true, IsArray: arg.IsArray, IsMap: arg.IsMap,
			ValueRules:  arg.ValueRules,
			Reference:   arg.Reference,
			Search:      arg.Search,
			Sort:        arg.Sort,
			Description: arg.Description,
		}, scalars, inputTypeFields, inputTypeUnions, inputTypeEnums, nil)
		key := paramKeyFn(arg.Name, arg.TSName)
		schema.Properties[key] = prop
		if arg.Required {
			schema.Required = append(schema.Required, key)
		}
	}

	if hasInput && inputType != "" {
		if fields, ok := inputTypeFields[inputType]; ok {
			for _, field := range fields {
				prop := FieldToJSONSchemaProperty(field, scalars, inputTypeFields, inputTypeUnions, inputTypeEnums, nil)
				key := paramKeyFn(field.Name, "")
				schema.Properties[key] = prop
				if field.Required {
					schema.Required = append(schema.Required, key)
				}
			}
		}
	}

	for _, arg := range scalarArgs {
		prop := FieldToJSONSchemaProperty(apigen.Param{
			Name: arg.Name, Type: arg.Type, Required: arg.Required,
			IsArray: arg.IsArray, IsArrayOfArrays: arg.IsArrayOfArrays, IsMap: arg.IsMap,
			ValueRules: arg.ValueRules,
			Reference:  arg.Reference, Search: arg.Search, Description: arg.Description,
		}, scalars, inputTypeFields, inputTypeUnions, inputTypeEnums, nil)
		key := paramKeyFn(arg.Name, arg.TSName)
		schema.Properties[key] = prop
		if arg.Required {
			schema.Required = append(schema.Required, key)
		}
	}

	if encrypted {
		schema.Properties["publicEncryptionKey"] = JSONSchemaProperty{
			Type:                 "object",
			AdditionalProperties: closedObject(),
			Description:          "Public key details used to encrypt this request payload",
			Properties: map[string]JSONSchemaProperty{
				"publicKey": {
					Type:        "string",
					Description: "PEM-encoded RSA public key",
				},
				"algorithm": {
					Type:        "string",
					Description: "Encryption algorithm identifier from the server",
				},
				"keyId": {
					Type:        "string",
					Description: "Server key identifier for the public key",
				},
			},
			Required: []string{"publicKey", "algorithm", "keyId"},
		}
	}

	if page != nil {
		for name, prop := range PageParameters(page) {
			schema.Properties[paramKeyFn(name, "")] = prop
		}
	}

	if filter != nil {
		schema.Properties[paramKeyFn(filter.Argument, "")] = FilterProperty(filter, scalars, inputTypeEnums)
	}

	if idempotent != nil {
		if _, exists := schema.Properties[IdempotencyKeyParam]; !exists {
			minLen, maxLen := 1, 255
			schema.Properties[IdempotencyKeyParam] = JSONSchemaProperty{
				Type:        "string",
				MinLength:   &minLen,
				MaxLength:   &maxLen,
				Description: idempotencyKeyDescription,
			}
			if idempotent.Required {
				schema.Required = append(schema.Required, IdempotencyKeyParam)
			}
		}
	}

	for name, prop := range schema.Properties {
		schema.Properties[name] = prop.withVendorKeys(keys)
	}
	sort.Strings(schema.Required)
	return schema
}

// ScalarToJSONSchemaProperty converts a scalar type to a JSON Schema property.
func ScalarToJSONSchemaProperty(typeName string, scalars map[string]apigen.ScalarJSONSchemaInfo) JSONSchemaProperty {
	if info, ok := scalars[typeName]; ok {
		return JSONSchemaProperty{
			ScalarType:           typeName,
			CanonicalScalar:      info.CanonicalName,
			Type:                 info.Type,
			Format:               info.Format,
			Description:          info.Description,
			GeneratedDescription: generatedScalarDescription(typeName, info.Description),
			Pattern:              info.Pattern,
			MinLength:            info.MinLength,
			MaxLength:            info.MaxLength,
			Minimum:              info.Minimum,
			Maximum:              info.Maximum,
		}
	}

	return JSONSchemaProperty{
		ScalarType:           typeName,
		Type:                 "string",
		Description:          fmt.Sprintf("A %s value", typeName),
		GeneratedDescription: true,
	}
}

// generatedScalarDescription reports a scalar description that only
// restates its type: the "A <type> value" the api generator writes for an
// undocumented scalar, and the three primitives' descriptions.
func generatedScalarDescription(typeName, description string) bool {
	switch description {
	case fmt.Sprintf("A %s value", typeName), "A string value", "A numeric value", "A boolean value (true or false)":
		return true
	}
	return false
}

// typeToJSONSchemaProperty is ScalarToJSONSchemaProperty for a type name
// that may also be an enum, which lists its values.
func typeToJSONSchemaProperty(
	typeName string,
	scalars map[string]apigen.ScalarJSONSchemaInfo,
	enums map[string]apigen.ToolEnumInfo,
) JSONSchemaProperty {
	property := ScalarToJSONSchemaProperty(typeName, scalars)
	if _, scalar := scalars[typeName]; !scalar {
		if enum, ok := enums[typeName]; ok && len(enum.Values) > 0 {
			property.Enum = append([]string(nil), enum.Values...)
		}
	}
	return property
}

// FieldToJSONSchemaProperty converts a field to a JSON Schema property. An
// object type expands to its fields (closed with additionalProperties
// false), a union to oneOf with each member's discriminator pinned, an enum
// to a string listing its values, an array to items (an array of arrays to
// items of items), a map to typed additionalProperties. The field's value
// constraints go on the innermost items and its list bounds on the outer
// array. A type already on the expansion stack stays a plain reference, so
// recursive types end. A field that is not required is nullable; the inner
// lists of an array of arrays never are. A field's reference and search
// mark sit on its outer schema, a list's on the list. A sort argument
// (D60, amended) is a string of its values (SortProperty).
func FieldToJSONSchemaProperty(
	field apigen.Param,
	scalars map[string]apigen.ScalarJSONSchemaInfo,
	typeFields map[string][]apigen.Param,
	typeUnions map[string]apigen.ToolUnionInfo,
	typeEnums map[string]apigen.ToolEnumInfo,
	stack map[string]bool,
) JSONSchemaProperty {
	if field.RichText != nil {
		value := richTextProperty(field.RichText, field.Description)
		value.Nullable = !field.Required
		return value
	}
	value := typeToJSONSchemaProperty(field.Type, scalars, typeEnums)
	if _, scalar := scalars[field.Type]; !scalar {
		if stack == nil {
			stack = make(map[string]bool)
		}
		if !stack[field.Type] {
			nextStack := make(map[string]bool, len(stack)+1)
			for name, active := range stack {
				nextStack[name] = active
			}
			nextStack[field.Type] = true
			if union, ok := typeUnions[field.Type]; ok && len(union.Members) > 0 {
				oneOf := make([]JSONSchemaProperty, 0, len(union.Members))
				for _, member := range union.Members {
					memberValue := FieldToJSONSchemaProperty(
						apigen.Param{Type: member.Name, Required: true}, scalars, typeFields, typeUnions, typeEnums, nextStack,
					)
					if union.Discriminator != "" && member.DiscriminatorValue != "" && memberValue.Properties != nil {
						discriminator := memberValue.Properties[union.Discriminator]
						discriminator.Enum = []string{member.DiscriminatorValue}
						memberValue.Properties[union.Discriminator] = discriminator
					}
					oneOf = append(oneOf, memberValue)
				}
				description := union.Description
				if description == "" {
					description = fmt.Sprintf("%s object union", field.Type)
				}
				value = JSONSchemaProperty{
					Type: "object", Description: description, OneOf: oneOf,
					TypeName: field.Type, GeneratedDescription: union.Description == "",
				}
			} else if fields, ok := typeFields[field.Type]; ok {
				properties := make(map[string]JSONSchemaProperty, len(fields))
				required := make([]string, 0, len(fields))
				for _, nested := range fields {
					properties[nested.Name] = FieldToJSONSchemaProperty(nested, scalars, typeFields, typeUnions, typeEnums, nextStack)
					if nested.Required {
						required = append(required, nested.Name)
					}
				}
				sort.Strings(required)
				value = JSONSchemaProperty{
					Type: "object", Description: fmt.Sprintf("%s object", field.Type),
					AdditionalProperties: closedObject(),
					Properties:           properties, Required: required,
					TypeName: field.Type, GeneratedDescription: true,
				}
			}
		}
	}
	if depth := field.ArrayDepth(); depth > 0 {
		itemField := field
		itemField.ValueRules = field.Element()
		itemField.IsArray = false
		itemField.IsArrayOfArrays = false
		applyFieldValidation(&value, itemField)
		value = wrapArrayProperty(value, depth, field.Type)
		value.MinItems = field.ValidateListMin
		value.MaxItems = field.ValidateListMax
	} else {
		applyFieldValidation(&value, field)
	}
	if field.IsMap {
		value = JSONSchemaProperty{
			Type:                 "object",
			Description:          fmt.Sprintf("Map of %s values", field.Type),
			GeneratedDescription: true,
			AdditionalProperties: mapValues(value),
		}
	}
	value.Nullable = !field.Required
	value.Reference = ToolReference(field.Reference)
	value.Search = field.Search
	if field.Description != "" {
		if value.TypeName != "" {
			value.DescribedUse = true
			if !value.GeneratedDescription {
				value.TypeDescription = value.Description
			}
		}
		value.Description = field.Description
		value.GeneratedDescription = false
	}
	if field.Sort != nil {
		value = SortProperty(value, field.Sort)
	}
	return value
}

// richTextProperty is a RichText field's property (#1348): the document and
// its first level of blocks, whose description says how the rest is
// written. A document nests without end, so no schema spells it out.
func richTextProperty(document *codegen.RichTextInfo, description string) JSONSchemaProperty {
	object := JSONSchemaProperty{Type: "object"}
	return JSONSchemaProperty{
		Type: "object", Description: document.Describe(description), Required: []string{"type"},
		Properties: map[string]JSONSchemaProperty{
			"type":  {Type: "string", Enum: []string{"doc"}},
			"attrs": object,
			"content": {Type: "array", Items: &JSONSchemaProperty{
				Type: "object", Required: []string{"type"},
				Properties: map[string]JSONSchemaProperty{
					"type":    {Type: "string", Enum: document.TopBlocks()},
					"attrs":   object,
					"content": {Type: "array", Items: &object},
				},
			}},
		},
	}
}

// SortProperty is a sort argument's property (D60, amended): a string with
// enum when only one field is offered or a comma-separated pattern when
// multiple fields are offered, described by SortDescription, and marked under
// the sort key.
func SortProperty(property JSONSchemaProperty, sort *apigen.SortParam) JSONSchemaProperty {
	property.Type = "string"
	if len(sort.Fields) == 1 {
		property.Enum = append([]string(nil), sort.Values...)
	} else {
		property.Pattern = sort.Pattern()
	}
	property.Description = SortDescription(sort)
	property.GeneratedDescription = false
	property.Sort = true
	return property
}

// SortDescription describes a sort argument in the tool documents:
// apigen.SortOpenAPIDescription, then the allowed terms and default when set.
func SortDescription(sort *apigen.SortParam) string {
	values := make([]string, len(sort.Values))
	for i, value := range sort.Values {
		values[i] = "`" + value + "`"
	}
	list := strings.Join(values, ", ")
	if len(values) > 1 {
		list = strings.Join(values[:len(values)-1], ", ") + " or " + values[len(values)-1]
	}
	base := apigen.SortOpenAPIDescription(sort)
	if len(sort.Fields) == 1 {
		if sort.Default != "" {
			return fmt.Sprintf("%s One of %s; `%s` when left out.", base, list, sort.Default)
		}
		return fmt.Sprintf("%s One of %s.", base, list)
	}
	if sort.Default != "" {
		return fmt.Sprintf("%s Terms: %s; `%s` when left out.", base, list, sort.Default)
	}
	return fmt.Sprintf("%s Terms: %s.", base, list)
}

// wrapArrayProperty wraps an item property in depth array levels. The
// level around the items is an "Array of <type> values" and the one around
// that an "Array of arrays of <type> values".
func wrapArrayProperty(item JSONSchemaProperty, depth int, typeName string) JSONSchemaProperty {
	level := 0
	return codegen.WrapArray(item, depth, func(items JSONSchemaProperty) JSONSchemaProperty {
		level++
		return JSONSchemaProperty{
			Type:                 "array",
			Description:          arrayDescription(level, typeName, " values"),
			GeneratedDescription: true,
			Items:                &items,
		}
	})
}

// arrayDescription names the list level of an array schema: "Array of T"
// around the items, "Array of arrays of T" one level out.
func arrayDescription(level int, typeName, suffix string) string {
	if level > 1 {
		return fmt.Sprintf("Array of arrays of %s%s", typeName, suffix)
	}
	return fmt.Sprintf("Array of %s%s", typeName, suffix)
}

func closedObject() *JSONSchemaAdditionalProperties {
	value := false
	return &JSONSchemaAdditionalProperties{Bool: &value}
}

func mapValues(value JSONSchemaProperty) *JSONSchemaAdditionalProperties {
	return &JSONSchemaAdditionalProperties{Schema: &value}
}

func applyFieldValidation(property *JSONSchemaProperty, field apigen.Param) {
	if field.HasIn() {
		property.Enum = append([]string(nil), field.ValidateIn...)
	}
	if field.ValidateMinLength != nil {
		property.MinLength = field.ValidateMinLength
	}
	if field.ValidateMaxLength != nil {
		property.MaxLength = field.ValidateMaxLength
	}
	if field.ValidateListMin != nil {
		property.MinItems = field.ValidateListMin
	}
	if field.ValidateListMax != nil {
		property.MaxItems = field.ValidateListMax
	}
	if field.ValidateDimensions != nil {
		property.MinItems = field.ValidateDimensions
		property.MaxItems = field.ValidateDimensions
	}
	if field.ValidatePattern != "" {
		property.Pattern = field.ValidatePattern
	}
	if field.ValidateMin != nil {
		value := int64(*field.ValidateMin)
		property.Minimum = &value
	}
	if field.ValidateMax != nil {
		value := int64(*field.ValidateMax)
		property.Maximum = &value
	}
}

// BuildReturnSchema builds the JSON Schema for a T or T[] return type. An
// endpoint's T[][] response needs BuildReturnSchemaAtDepth.
func BuildReturnSchema(typeName string, isArray bool, scalars map[string]apigen.ScalarJSONSchemaInfo) JSONSchemaReturn {
	depth := 0
	if isArray {
		depth = 1
	}
	return BuildReturnSchemaAtDepth(typeName, depth, scalars)
}

// BuildReturnSchemaAtDepth builds the JSON Schema for a return type wrapped
// in arrayDepth list levels: 0 for T, 1 for T[], 2 for T[][]
// (apigen.EndpointInfo.OutputArrayDepth).
func BuildReturnSchemaAtDepth(typeName string, arrayDepth int, scalars map[string]apigen.ScalarJSONSchemaInfo) JSONSchemaReturn {
	baseType := GetReturnTypeSchema(typeName, scalars)
	if arrayDepth < 1 {
		return JSONSchemaReturn{
			Type:        baseType.Type,
			Description: baseType.Description,
		}
	}
	level := 0
	items := codegen.WrapArray(JSONSchemaProperty{
		Type:        baseType.Type,
		Description: baseType.Description,
	}, arrayDepth-1, func(inner JSONSchemaProperty) JSONSchemaProperty {
		level++
		return JSONSchemaProperty{
			Type:        "array",
			Description: arrayDescription(level, typeName, ""),
			Items:       &inner,
		}
	})
	return JSONSchemaReturn{
		Type:        "array",
		Description: arrayDescription(arrayDepth, typeName, ""),
		Items:       &items,
	}
}

// PageParameters are a paged endpoint's two tool parameters by name (D60),
// with the bounds the OpenAPI document gives them: the cursor, the `next`
// of the previous page, and the limit.
func PageParameters(page *apigen.PageInfo) map[string]JSONSchemaProperty {
	minLength, maxLength := 1, ir.PageCursorMaxLength
	minimum, maximum := int64(1), int64(page.MaxLimit)
	return map[string]JSONSchemaProperty{
		apigen.PageCursorParam: {
			Type: "string", Description: apigen.PageCursorDescription,
			MinLength: &minLength, MaxLength: &maxLength, Pattern: ir.PageCursorPattern,
		},
		apigen.PageLimitParam: {
			Type: "integer", Description: apigen.PageLimitDescription(page),
			Minimum: &minimum, Maximum: &maximum,
		},
	}
}

// FilterProperty is a filtered endpoint's filter as a tool parameter
// (D106): a closed object with a member per field a caller may filter by,
// each a value of the field's type, for equality, or a closed object of the
// field's operators: eq, ne and the comparisons a value, in and notIn a
// list of 1 to ir.FilterMaxInValues values, contains text and isNull a
// boolean. A filter that takes groups (#816) also has or, a list of 1 to
// ir.FilterMaxGroups objects of the same members. A tool's
// caller sends the object; the SDK that invokes the tool writes it as the
// bracket form.
func FilterProperty(filter *apigen.FilterInfo, scalars map[string]apigen.ScalarJSONSchemaInfo, enums map[string]apigen.ToolEnumInfo) JSONSchemaProperty {
	property := JSONSchemaProperty{
		Type:                 "object",
		Description:          apigen.FilterDescription(filter),
		AdditionalProperties: closedObject(),
		Properties:           make(map[string]JSONSchemaProperty, len(filter.Fields)),
	}
	one, most := 1, ir.FilterMaxInValues
	for _, field := range filter.Fields {
		value := typeToJSONSchemaProperty(field.Value.Type, scalars, enums)
		value.Description = ""
		operators := JSONSchemaProperty{
			Type:                 "object",
			AdditionalProperties: closedObject(),
			Properties:           make(map[string]JSONSchemaProperty, len(field.Operators)),
		}
		for _, op := range field.Operators {
			var operand JSONSchemaProperty
			switch op {
			case ir.FilterOpIn, ir.FilterOpNotIn:
				items := value
				operand = JSONSchemaProperty{Type: "array", Items: &items, MinItems: &one, MaxItems: &most}
			case ir.FilterOpContains:
				operand = JSONSchemaProperty{Type: "string", MinLength: &one}
			case ir.FilterOpIsNull:
				operand = JSONSchemaProperty{Type: "boolean"}
			default:
				operand = value
			}
			operand.Description = apigen.FilterOperatorDescription(op)
			operators.Properties[op] = operand
		}
		property.Properties[field.Name] = JSONSchemaProperty{
			Description: "Filters by " + field.Described() + ": a value it equals, or its operators (" + strings.Join(field.Operators, ", ") + ").",
			OneOf:       []JSONSchemaProperty{value, operators},
		}
	}
	if filter.Or {
		// The groups (#816): a list of the filter's object, each group's
		// members its fields alone.
		group := JSONSchemaProperty{
			Type:                 "object",
			Description:          "A group: every member holds, and it holds at least one.",
			AdditionalProperties: closedObject(),
			Properties:           maps.Clone(property.Properties),
		}
		groups := ir.FilterMaxGroups
		property.Properties[ir.FilterOr] = JSONSchemaProperty{
			Type:        "array",
			Description: apigen.FilterOrDescription(),
			Items:       &group,
			MinItems:    &one,
			MaxItems:    &groups,
		}
	}
	return property
}

// BuildEndpointReturnSchema builds the JSON Schema an endpoint's tool
// returns: its page when it has one (D60), else its T, T[] or T[][]
// (BuildReturnSchemaAtDepth).
func BuildEndpointReturnSchema(typeName string, arrayDepth int, page *apigen.PageInfo, scalars map[string]apigen.ScalarJSONSchemaInfo) JSONSchemaReturn {
	if page == nil {
		return BuildReturnSchemaAtDepth(typeName, arrayDepth, scalars)
	}
	return BuildPageReturnSchema(typeName, scalars)
}

// BuildPageReturnSchema builds the JSON Schema of a page of typeName
// (D60): {items, next}, items the list the operation returns and next the
// cursor of the next page, null after the last.
func BuildPageReturnSchema(typeName string, scalars map[string]apigen.ScalarJSONSchemaInfo) JSONSchemaReturn {
	list := BuildReturnSchemaAtDepth(typeName, 1, scalars)
	return JSONSchemaReturn{
		Type:        "object",
		Description: fmt.Sprintf("A page of %s", typeName),
		Properties: map[string]JSONSchemaProperty{
			"items": {Type: list.Type, Description: list.Description, Items: list.Items},
			"next": {
				Type: "string", Nullable: true,
				Description: apigen.PageNextDescription,
			},
		},
		Required: []string{"items", "next"},
	}
}

// GetReturnTypeSchema gets the JSON Schema for an endpoint return type.
func GetReturnTypeSchema(typeName string, scalars map[string]apigen.ScalarJSONSchemaInfo) JSONSchemaProperty {
	if info, ok := scalars[typeName]; ok {
		return JSONSchemaProperty{
			Type:        info.Type,
			Description: info.Description,
		}
	}
	return JSONSchemaProperty{
		Type:        "object",
		Description: fmt.Sprintf("%s object", typeName),
	}
}

// JSONSchemaPropertyLiteral renders a complete nested property as JSON with
// sorted keys. A property that does not encode renders as the schema every
// JSON value satisfies.
func JSONSchemaPropertyLiteral(property JSONSchemaProperty) string {
	encoded, err := json.Marshal(property)
	if err != nil {
		return `{"type":["object","array","string","number","boolean","null"]}`
	}
	var value any
	if err := json.Unmarshal(encoded, &value); err != nil {
		return string(encoded)
	}
	normalized, err := json.Marshal(value)
	if err != nil {
		return string(encoded)
	}
	return string(normalized)
}

// JSONLiteral renders a value (guidance, _meta, a vendor key's value) for a
// generated JSON document or TypeScript object literal. A value that does
// not encode renders as an empty object; the loader accepts only literal
// values, so that does not happen for schema input.
func JSONLiteral(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

// ValidateReplayContract checks an operation's @docs replay pointers against
// the tool arguments they address: each pointer resolves, every segment is a
// required argument and every segment but the last an object with
// properties, an idempotency key is a string and an expected revision a
// number, an integer or plain text (D124).
func ValidateReplayContract(
	schema JSONSchemaObject,
	mode string,
	idempotencyKeyPointers []string,
	expectedRevisionPointers []string,
) error {
	if mode == "" {
		if len(idempotencyKeyPointers) > 0 || len(expectedRevisionPointers) > 0 {
			return fmt.Errorf("replay pointers require a replay mode")
		}
		return nil
	}
	if mode == "read_only" {
		if len(idempotencyKeyPointers) > 0 || len(expectedRevisionPointers) > 0 {
			return fmt.Errorf("read_only operations cannot declare replay pointers")
		}
		return nil
	}
	for _, pointer := range idempotencyKeyPointers {
		property, err := resolveRequiredProperty(schema, pointer)
		if err != nil {
			return fmt.Errorf("idempotency pointer %q: %w", pointer, err)
		}
		if property.Type != "string" {
			return fmt.Errorf("idempotency pointer %q resolves to a %s argument, want a string", pointer, property.Type)
		}
	}
	for _, pointer := range expectedRevisionPointers {
		property, err := resolveRequiredProperty(schema, pointer)
		if err != nil {
			return fmt.Errorf("expected revision pointer %q: %w", pointer, err)
		}
		// A revision is a counter, or plain text that the route compares
		// whole, such as the hash of a document. A string scalar names
		// something else, such as an id (D124).
		if property.Type != "integer" && property.Type != "number" && !isPlainText(property) {
			what := property.Type
			if property.ScalarType != "" && property.ScalarType != property.Type {
				what = property.ScalarType
			}
			return fmt.Errorf("expected revision pointer %q resolves to a %s argument, want a number or plain text", pointer, what)
		}
	}
	return nil
}

// isPlainText reports whether a tool argument is a string with no scalar
// behind it.
func isPlainText(property JSONSchemaProperty) bool {
	return property.Type == "string" && property.CanonicalScalar == "" && (property.ScalarType == "" || property.ScalarType == "string")
}

func resolveRequiredProperty(schema JSONSchemaObject, pointer string) (JSONSchemaProperty, error) {
	segments, err := decodeJSONPointer(pointer)
	if err != nil {
		return JSONSchemaProperty{}, err
	}
	properties := schema.Properties
	required := schema.Required
	var property JSONSchemaProperty
	var ok bool
	for index, segment := range segments {
		property, ok = properties[segment]
		if !ok {
			return JSONSchemaProperty{}, fmt.Errorf("does not resolve at segment %q", segment)
		}
		if !slices.Contains(required, segment) {
			return JSONSchemaProperty{}, fmt.Errorf("segment %q is optional", segment)
		}
		if index == len(segments)-1 {
			return property, nil
		}
		if property.Type != "object" || len(property.Properties) == 0 {
			return JSONSchemaProperty{}, fmt.Errorf("segment %q is not a concrete object", segment)
		}
		properties = property.Properties
		required = property.Required
	}
	return JSONSchemaProperty{}, fmt.Errorf("pointer is empty")
}

func decodeJSONPointer(pointer string) ([]string, error) {
	if pointer == "" || pointer[0] != '/' {
		return nil, fmt.Errorf("must be a non-empty RFC 6901 pointer")
	}
	raw := strings.Split(pointer[1:], "/")
	segments := make([]string, len(raw))
	for index, segment := range raw {
		for position := 0; position < len(segment); position++ {
			if segment[position] == '~' && (position+1 >= len(segment) || (segment[position+1] != '0' && segment[position+1] != '1')) {
				return nil, fmt.Errorf("contains an invalid RFC 6901 escape")
			}
		}
		segment = strings.ReplaceAll(segment, "~1", "/")
		segment = strings.ReplaceAll(segment, "~0", "~")
		segments[index] = segment
	}
	return segments, nil
}

// EscapeJSON escapes s for a JSON string, as tsutil.EscapeString does for
// a double-quoted TypeScript string, which is a JSON string too.
func EscapeJSON(s string) string {
	return tsutil.EscapeString(s)
}
