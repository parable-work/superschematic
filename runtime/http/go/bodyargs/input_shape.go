package bodyargs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/runtime/schema/go/validate"
)

// InputShape describes the reachable object and union graph of a @webhook
// input so ReadInputDroppingUnknownShape can strip undeclared and
// case-mismatched keys recursively while rejecting unknown keys on closed
// nested types (@strictJSON or @denyUnknownFields).
//
// Types and Unions are flat name-keyed maps so cyclic type graphs
// (self-referential or mutually recursive types) are represented finitely.
type InputShape struct {
	Root   string
	Types  map[string]ObjectShape
	Unions map[string]UnionShape
}

// ObjectShape describes one object type in an InputShape.
type ObjectShape struct {
	// Fields lists every declared JSON key of the type.
	Fields []string
	// Closed marks a @strictJSON or @denyUnknownFields object whose own
	// undeclared keys must be rejected rather than dropped.
	Closed bool
	// StrictJSON marks a @strictJSON object specifically (distinguished from
	// @denyUnknownFields during untagged union selection and default handling).
	StrictJSON bool
	// Nested maps declared JSON keys whose values hold nested object types,
	// arrays/maps of objects, unions, or variants to their FieldShape.
	Nested map[string]FieldShape
	// Required lists JSON keys required for untagged union matching.
	Required []string
	// Kinds maps declared JSON keys to their expected JSON kind ("string",
	// "number", "integer", "boolean", "array", "object", "null") for
	// untagged union matching.
	Kinds map[string]string
	// Enums maps single enum field keys to their allowed serialized values
	// for untagged union matching.
	Enums map[string][]string
}

// FieldShape describes how one nested field's JSON value is traversed.
type FieldShape struct {
	// Ref names an ObjectShape in InputShape.Types.
	Ref string
	// Union names a UnionShape in InputShape.Unions.
	Union string
	// VariantBy names the sibling JSON key for a Variant<By, Arms> field
	// (D149); VariantArms maps sibling string values to ObjectShape names
	// in InputShape.Types; VariantDefault is the sibling's wire @default
	// value when set.
	VariantBy      string
	VariantDefault string
	VariantArms    map[string]string
	// Depth is the array nesting depth (0 for T, 1 for T[], 2 for T[][]).
	Depth int
	// IsMap is true for Record<string, T> (and Record<string, T[]> with Depth > 0).
	IsMap bool
}

// UnionShape describes one union in an InputShape.
type UnionShape struct {
	// Discriminator is the discriminator JSON key for a discriminated union,
	// or empty for an untagged union.
	Discriminator string
	// Members lists the union's members in declaration order.
	Members []UnionMemberShape
}

// UnionMemberShape is one member of a UnionShape.
type UnionMemberShape struct {
	Type string
	Tag  string
	Tags [][2]string
}

// ReadInputDroppingUnknownShape reads the body of a @webhook input and
// recursively drops undeclared and case-mismatched keys across open object
// types, arrays, arrays of arrays, maps, unions, and variants (D87), while
// rejecting undeclared or case-mismatched keys on closed nested types
// (@strictJSON or @denyUnknownFields).
func ReadInputDroppingUnknownShape(r io.Reader, shape InputShape, opts ...ReadOption) (json.RawMessage, *InputRefusal) {
	raw, refusal := readJSON(r, readOptionsOf(opts))
	if refusal != nil {
		return nil, refusal
	}
	cleaned, isObject, refusal := stripObjectShape(raw, shape.Root, shape, "")
	if refusal != nil {
		return nil, refusal
	}
	if !isObject {
		return nil, Mismatch("expected an object", nil)
	}
	return cleaned, nil
}

type rawMember struct {
	key string
	val json.RawMessage
}

func readRawMembers(raw json.RawMessage) ([]rawMember, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, false
	}
	var members []rawMember
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, false
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		members = append(members, rawMember{key: key, val: value})
	}
	return members, true
}

func readRawElements(raw json.RawMessage) ([]json.RawMessage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('[') {
		return nil, false
	}
	var elems []json.RawMessage
	for decoder.More() {
		var elem json.RawMessage
		if err := decoder.Decode(&elem); err != nil {
			return nil, false
		}
		elems = append(elems, elem)
	}
	return elems, true
}

func joinFieldPath(parent, child string) string {
	if parent == "" {
		return child
	}
	return parent + "." + child
}

func stringFieldValue(members []rawMember, key string) (val string, present, isNull, isString bool) {
	for _, m := range members {
		if m.key != key {
			continue
		}
		present = true
		trimmed := bytes.TrimSpace(m.val)
		if bytes.Equal(trimmed, []byte("null")) {
			isNull = true
			isString = false
			val = ""
			continue
		}
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			isNull = false
			isString = true
			val = s
		} else {
			isNull = false
			isString = false
			val = ""
		}
	}
	return val, present, isNull, isString
}

func stripObjectShape(raw json.RawMessage, typeName string, shape InputShape, path string) (json.RawMessage, bool, *InputRefusal) {
	members, ok := readRawMembers(raw)
	if !ok {
		return raw, false, nil
	}
	objShape, ok := shape.Types[typeName]
	if !ok {
		return raw, true, nil
	}
	known := make(map[string]bool, len(objShape.Fields))
	for _, field := range objShape.Fields {
		known[field] = true
	}

	if objShape.Closed {
		var unknown []string
		seen := map[string]bool{}
		for _, m := range members {
			if !known[m.key] && !seen[m.key] {
				seen[m.key] = true
				unknown = append(unknown, m.key)
			}
		}
		if len(unknown) > 0 {
			errs := validate.NewValidationErrors()
			paths := make([]string, 0, len(unknown))
			for _, key := range unknown {
				p := joinFieldPath(path, key)
				paths = append(paths, p)
				errs.SetFieldErrors(p, []validate.ValidationError{{Validator: "unknown", Message: "unknown field"}})
			}
			return nil, true, Mismatch("unknown fields: "+strings.Join(paths, ", "), errs)
		}
	}

	var out bytes.Buffer
	out.WriteByte('{')
	for _, m := range members {
		if !known[m.key] {
			continue
		}
		val := m.val
		if fieldShape, hasNested := objShape.Nested[m.key]; hasNested {
			childPath := joinFieldPath(path, m.key)
			if fieldShape.VariantBy != "" {
				byVal, present, isNull, isString := stringFieldValue(members, fieldShape.VariantBy)
				if !isString && fieldShape.VariantDefault != "" && (!present || (isNull && !objShape.StrictJSON)) {
					byVal = fieldShape.VariantDefault
					isString = true
				}
				if isString {
					if armType, ok := fieldShape.VariantArms[byVal]; ok {
						cleaned, _, refusal := stripObjectShape(val, armType, shape, childPath)
						if refusal != nil {
							return nil, true, refusal
						}
						val = cleaned
					}
				}
			} else {
				cleaned, refusal := stripFieldShape(val, fieldShape, shape, childPath)
				if refusal != nil {
					return nil, true, refusal
				}
				val = cleaned
			}
		}
		if out.Len() > 1 {
			out.WriteByte(',')
		}
		name, _ := json.Marshal(m.key)
		out.Write(name)
		out.WriteByte(':')
		out.Write(val)
	}
	out.WriteByte('}')
	return out.Bytes(), true, nil
}

func stripFieldShape(raw json.RawMessage, field FieldShape, shape InputShape, path string) (json.RawMessage, *InputRefusal) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return raw, nil
	}
	if field.IsMap {
		entries, ok := readRawMembers(raw)
		if !ok {
			return raw, nil
		}
		var out bytes.Buffer
		out.WriteByte('{')
		for i, entry := range entries {
			cleaned, refusal := stripLevelsShape(entry.val, field, field.Depth, shape, joinFieldPath(path, entry.key))
			if refusal != nil {
				return nil, refusal
			}
			if i > 0 {
				out.WriteByte(',')
			}
			name, _ := json.Marshal(entry.key)
			out.Write(name)
			out.WriteByte(':')
			out.Write(cleaned)
		}
		out.WriteByte('}')
		return out.Bytes(), nil
	}
	return stripLevelsShape(raw, field, field.Depth, shape, path)
}

func stripLevelsShape(raw json.RawMessage, field FieldShape, depth int, shape InputShape, path string) (json.RawMessage, *InputRefusal) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return raw, nil
	}
	if depth > 0 {
		elems, ok := readRawElements(raw)
		if !ok {
			return raw, nil
		}
		var out bytes.Buffer
		out.WriteByte('[')
		for i, elem := range elems {
			cleaned, refusal := stripLevelsShape(elem, field, depth-1, shape, fmt.Sprintf("%s[%d]", path, i))
			if refusal != nil {
				return nil, refusal
			}
			if i > 0 {
				out.WriteByte(',')
			}
			out.Write(cleaned)
		}
		out.WriteByte(']')
		return out.Bytes(), nil
	}
	if field.Ref != "" {
		cleaned, _, refusal := stripObjectShape(raw, field.Ref, shape, path)
		return cleaned, refusal
	}
	if field.Union != "" {
		return stripUnionShape(raw, field.Union, shape, path)
	}
	return raw, nil
}

func stripUnionShape(raw json.RawMessage, unionName string, shape InputShape, path string) (json.RawMessage, *InputRefusal) {
	members, ok := readRawMembers(raw)
	if !ok {
		return raw, nil
	}
	u, ok := shape.Unions[unionName]
	if !ok {
		return raw, nil
	}
	if u.Discriminator != "" {
		tag, _, _, isString := stringFieldValue(members, u.Discriminator)
		if !isString {
			return raw, nil
		}
		for _, member := range u.Members {
			if member.Tag == tag {
				cleaned, _, refusal := stripObjectShape(raw, member.Type, shape, path)
				return cleaned, refusal
			}
		}
		return raw, nil
	}

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		return raw, nil
	}
	// Pass 1: exact-key match (every payload key declared on the member).
	for _, member := range u.Members {
		if unionTagsAllow(member.Tags, payload) && matchesObjectShape(member.Type, payload, shape, true) {
			cleaned, _, refusal := stripObjectShape(raw, member.Type, shape, path)
			return cleaned, refusal
		}
	}
	// Pass 2: tolerate undeclared keys on open members.
	for _, member := range u.Members {
		if shape.Types[member.Type].Closed {
			continue
		}
		if unionTagsAllow(member.Tags, payload) && matchesObjectShape(member.Type, payload, shape, false) {
			cleaned, _, refusal := stripObjectShape(raw, member.Type, shape, path)
			return cleaned, refusal
		}
	}
	// Pass 3: if only a closed member matches once unknown keys are ignored,
	// run stripObjectShape on it so @strictJSON / @denyUnknownFields refuses it.
	for _, member := range u.Members {
		if !shape.Types[member.Type].Closed {
			continue
		}
		if unionTagsAllow(member.Tags, payload) && matchesObjectShape(member.Type, payload, shape, false) {
			cleaned, _, refusal := stripObjectShape(raw, member.Type, shape, path)
			return cleaned, refusal
		}
	}
	return raw, nil
}

func unionTagsAllow(tags [][2]string, payload map[string]any) bool {
	for _, tag := range tags {
		if raw, present := payload[tag[0]]; present {
			text, ok := raw.(string)
			if !ok || text != tag[1] {
				return false
			}
		}
	}
	return true
}

func matchesObjectShape(typeName string, payload map[string]any, shape InputShape, checkUnknown bool) bool {
	obj, ok := shape.Types[typeName]
	if !ok {
		return true
	}
	if checkUnknown {
		known := make(map[string]bool, len(obj.Fields))
		for _, f := range obj.Fields {
			known[f] = true
		}
		for key := range payload {
			if !known[key] {
				return false
			}
		}
	}
	for _, req := range obj.Required {
		val, present := payload[req]
		if obj.Kinds[req] == "null" {
			if !present || val != nil {
				return false
			}
			continue
		}
		if !present || val == nil {
			return false
		}
	}
	for key, kind := range obj.Kinds {
		val, present := payload[key]
		if !present {
			continue
		}
		if kind == "null" {
			if val != nil {
				return false
			}
			continue
		}
		if val == nil {
			continue
		}
		if !matchesJSONKind(kind, val) {
			return false
		}
	}
	for key, allowed := range obj.Enums {
		val, present := payload[key]
		if !present || val == nil {
			continue
		}
		text, ok := val.(string)
		if !ok || !slices.Contains(allowed, text) {
			return false
		}
	}
	for key, nested := range obj.Nested {
		val, present := payload[key]
		if !present || val == nil {
			continue
		}
		if !matchesFieldShape(nested, val, shape, checkUnknown) {
			return false
		}
	}
	return true
}

func matchesFieldShape(field FieldShape, val any, shape InputShape, checkUnknown bool) bool {
	if field.VariantBy != "" {
		_, ok := val.(map[string]any)
		return ok
	}
	if field.IsMap {
		entries, ok := val.(map[string]any)
		if !ok {
			return false
		}
		for _, entry := range entries {
			if entry == nil || !matchesFieldLevels(field, entry, field.Depth, shape, checkUnknown) {
				return false
			}
		}
		return true
	}
	return matchesFieldLevels(field, val, field.Depth, shape, checkUnknown)
}

func matchesFieldLevels(field FieldShape, val any, depth int, shape InputShape, checkUnknown bool) bool {
	if depth > 0 {
		items, ok := val.([]any)
		if !ok {
			return false
		}
		for _, item := range items {
			if item == nil || !matchesFieldLevels(field, item, depth-1, shape, checkUnknown) {
				return false
			}
		}
		return true
	}
	if field.Ref != "" {
		sub, ok := val.(map[string]any)
		if !ok {
			return false
		}
		return matchesObjectShape(field.Ref, sub, shape, checkUnknown || shape.Types[field.Ref].Closed)
	}
	if field.Union != "" {
		sub, ok := val.(map[string]any)
		if !ok {
			return false
		}
		return matchesUnionShape(field.Union, sub, shape)
	}
	return true
}

func matchesUnionShape(unionName string, payload map[string]any, shape InputShape) bool {
	u, ok := shape.Unions[unionName]
	if !ok {
		return true
	}
	if u.Discriminator != "" {
		tag, ok := payload[u.Discriminator].(string)
		if !ok {
			return false
		}
		for _, member := range u.Members {
			if member.Tag == tag {
				return matchesObjectShape(member.Type, payload, shape, shape.Types[member.Type].Closed)
			}
		}
		return false
	}
	for _, member := range u.Members {
		if unionTagsAllow(member.Tags, payload) && matchesObjectShape(member.Type, payload, shape, true) {
			return true
		}
	}
	for _, member := range u.Members {
		if shape.Types[member.Type].Closed {
			continue
		}
		if unionTagsAllow(member.Tags, payload) && matchesObjectShape(member.Type, payload, shape, false) {
			return true
		}
	}
	return false
}

func matchesJSONKind(kind string, val any) bool {
	switch kind {
	case "string":
		_, ok := val.(string)
		return ok
	case "number":
		_, ok := val.(float64)
		return ok
	case "integer":
		n, ok := val.(float64)
		return ok && n == math.Trunc(n)
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "array":
		_, ok := val.([]any)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	case "null":
		return val == nil
	}
	return true
}
