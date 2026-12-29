package apigen

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// openAPIVendorKeys holds the vendor-extension keys written into an OpenAPI
// document, derived from Naming.VendorExtensionPrefix before OpenAPIHook runs.
type openAPIVendorKeys struct {
	checks    string
	docs      string
	reference string
	search    string
	sort      string
}

func openAPIKeysForNaming(n naming.Naming) openAPIVendorKeys {
	return openAPIVendorKeys{
		checks:    n.VendorKey("checks"),
		docs:      n.VendorKey("docs"),
		reference: n.VendorKey("reference"),
		search:    n.VendorKey("search"),
		sort:      n.VendorKey("sort"),
	}
}

// generateOpenAPISpec builds the OpenAPI 3.0 document for the API output.
// Returns (rawJSON, backtickEscapedForGoEmbed, error). The version and base
// URL carry placeholder tokens that the generated routes.go replaces at
// runtime with configured values. hooks edit the document before it is
// serialized (OpenAPIHook).
func generateOpenAPISpec(output *APIOutput, schema *ir.Schema, dependencies map[string]*ir.Schema, hooks []OpenAPIHook) (string, string, error) {
	scalarMap := buildOpenAPIScalarMap(schema, dependencies)
	scalarExamples, scalarDescriptions := collectOpenAPIScalarMetadata(schema, dependencies)

	keys := openAPIKeysForNaming(output.Naming)
	components, built := buildOpenAPISchemas(output.Endpoints, scalarExamples, scalarDescriptions, scalarMap, schema, dependencies)
	addOpenAPIFieldReferences(components, built.types, schema, dependencies, keys.reference)
	addOpenAPIChecks(components, built.types, keys.checks)
	markOwnedFieldsReadOnly(components, built.types, schema, dependencies)

	// info.version and servers are placeholders: the generated server
	// replaces both at startup (injectOpenAPIRuntimeValues in routes.tmpl).
	spec := map[string]interface{}{
		"openapi": "3.0.3",
		"info": map[string]interface{}{
			"title":       fmt.Sprintf("%s API", codegen.TitleCase(output.SchemaName)),
			"description": fmt.Sprintf("REST API generated from the %s schema", output.SchemaName),
			"version":     "__OPENAPI_VERSION__",
		},
		"servers": []map[string]interface{}{
			{
				"url":         "__OPENAPI_BASE_URL__",
				"description": "Runtime server",
			},
		},
		"paths": buildOpenAPIPaths(output, scalarExamples, scalarDescriptions, scalarMap, schema, dependencies),
		"components": map[string]interface{}{
			"schemas": components,
			"securitySchemes": map[string]interface{}{
				"bearerAuth": map[string]interface{}{
					"type":         "http",
					"scheme":       "bearer",
					"bearerFormat": "JWT",
				},
			},
		},
	}

	if output.HasServiceCallers {
		schemes := spec["components"].(map[string]interface{})["securitySchemes"].(map[string]interface{})
		schemes[openAPIServiceAuthScheme] = openAPIServiceAuth()
	}

	doc, err := applyOpenAPIHooks(spec, schema, hooks)
	if err != nil {
		return "", "", err
	}
	specJSON, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", "", fmt.Errorf("marshal OpenAPI spec: %w", err)
	}

	rawSpec := string(specJSON)
	escapedSpec := strings.ReplaceAll(rawSpec, "`", "` + \"`\" + `")
	return rawSpec, escapedSpec, nil
}

// TypeOpenAPISchema returns a standalone OpenAPI schema for one named type
// of schema: the type's component schema with a title, and the components
// it references under definitions, so it can be handed to a consumer
// without the surrounding API document. References to the type itself
// become "#" and references to other components "#/definitions/<Name>".
// Its fields carry no reference key (OpenAPIReferenceKey): the options
// operation a reference names is an operation of the API's document.
func TypeOpenAPISchema(typeName string, schema *ir.Schema, dependencies map[string]*ir.Schema) (map[string]interface{}, error) {
	if schema == nil || schema.Types[typeName] == nil {
		return nil, fmt.Errorf("build OpenAPI schema for unknown type %q", typeName)
	}

	scalarMap := buildOpenAPIScalarMap(schema, dependencies)
	scalarExamples, scalarDescriptions := collectOpenAPIScalarMetadata(schema, dependencies)
	components := make(map[string]interface{})
	addSchemaFromIR(components, typeName, schema, dependencies, scalarExamples, scalarDescriptions, scalarMap, newOpenAPIComponents())

	root, ok := components[typeName].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("build OpenAPI schema for type %q", typeName)
	}
	root["title"] = typeName
	delete(components, typeName)
	if len(components) > 0 {
		root["definitions"] = components
	}
	rewriteOpenAPIComponentRefs(root, typeName)
	return root, nil
}

// rewriteOpenAPIComponentRefs points #/components/schemas references at the
// standalone schema's own layout.
func rewriteOpenAPIComponentRefs(value interface{}, rootTypeName string) {
	const componentPrefix = "#/components/schemas/"

	switch typed := value.(type) {
	case map[string]interface{}:
		if ref, ok := typed["$ref"].(string); ok {
			if ref == componentPrefix+rootTypeName {
				typed["$ref"] = "#"
			} else {
				typed["$ref"] = strings.Replace(ref, componentPrefix, "#/definitions/", 1)
			}
		}
		for _, child := range typed {
			rewriteOpenAPIComponentRefs(child, rootTypeName)
		}
	case []interface{}:
		for _, child := range typed {
			rewriteOpenAPIComponentRefs(child, rootTypeName)
		}
	case []map[string]interface{}:
		for _, child := range typed {
			rewriteOpenAPIComponentRefs(child, rootTypeName)
		}
	}
}

// buildOpenAPIScalarMap maps every resolvable type name to a JSON-schema-ish
// primitive token: "string", "number", "integer", "boolean", "object", or
// the internal sentinel "any" for a scalar whose value may be any JSON value
// (an empty Schema Object). Bare language primitives map directly; semantic
// scalars map through their LanguagePrimitive (refined to "integer" by
// scalar traits), and a json_schema type mapping overrides both.
func buildOpenAPIScalarMap(schema *ir.Schema, dependencies map[string]*ir.Schema) map[string]string {
	scalarMap := map[string]string{
		codegen.PrimitiveString:  "string",
		codegen.PrimitiveNumber:  "number",
		codegen.PrimitiveBoolean: "boolean",
	}

	addScalars := func(scalars map[string]*ir.ScalarDef) {
		for name, scalarDef := range scalars {
			primitive := scalarDef.LanguagePrimitive.String()
			if primitive == "number" {
				tokens := codegen.BuildScalarTokens(name)
				if codegen.BuildScalarTraits(scalarDef, tokens, "").IsIntegerLike {
					primitive = "integer"
				}
			}
			if jsType, ok := scalarDef.TypeMappings["json_schema"]; ok && jsType != "" {
				primitive = jsType
			}
			if primitive == "" {
				primitive = "string"
			}
			scalarMap[name] = primitive
		}
	}

	addScalars(schema.Scalars)
	for _, depSchema := range dependencies {
		if depSchema != nil {
			addScalars(depSchema.Scalars)
		}
	}

	return scalarMap
}

func collectOpenAPIScalarMetadata(schema *ir.Schema, dependencies map[string]*ir.Schema) (map[string]string, map[string]string) {
	scalarExamples := make(map[string]string)
	scalarDescriptions := make(map[string]string)
	addMetadata := func(scalars map[string]*ir.ScalarDef) {
		for name, scalarDef := range scalars {
			if scalarDef.Example != "" {
				scalarExamples[name] = scalarDef.Example
			}
			if doc := codegen.DocText(scalarDef.Description, scalarDef.Comment); doc != "" {
				scalarDescriptions[name] = doc
			}
		}
	}

	addMetadata(schema.Scalars)
	for _, depSchema := range dependencies {
		if depSchema != nil {
			addMetadata(depSchema.Scalars)
		}
	}

	return scalarExamples, scalarDescriptions
}

// buildCommonHeaderParameters lists the header parameters every operation
// carries: the provider's own (a routing header, say) then X-Request-ID on
// public APIs.
func buildCommonHeaderParameters(output *APIOutput) []map[string]interface{} {
	parameters := []map[string]interface{}{}
	parameters = append(parameters, output.Provider.OpenAPIParameters(output)...)
	if !output.IsPublic {
		return parameters
	}
	return append(parameters, map[string]interface{}{
		"name":        "X-Request-ID",
		"in":          "header",
		"required":    false,
		"description": "Optional request correlation ID echoed back in the response.",
		"schema": map[string]interface{}{
			"type":    "string",
			"format":  "uuid",
			"example": "550e8400-e29b-41d4-a716-446655440000",
		},
	})
}

// buildQueryParams converts query parameters, the arguments of a GET
// operation and @query parameters, into OpenAPI parameter definitions. Each
// schema is built as a body argument's is (openAPIFieldSchema): the
// scalar's own constraints and the argument's bounds on each value, the
// items of a list, and the list bounds on the list. A query parameter is
// present or absent, never null, so the schema is never nullable;
// "required" says whether it may be absent. A list uses style=form and
// explode=false, the ?name=a,b encoding the generated servers and SDKs use.
// A parameter that refers to an item gives its reference, and the search
// argument says so, on the parameter object (D61, D62). The sort argument
// is a string of its values, its default when absent, and says so too
// (D60, amended).
func buildQueryParams(params []Param, scalarExamples, scalarDescriptions, scalarMap map[string]string, schema *ir.Schema, dependencies map[string]*ir.Schema, keys openAPIVendorKeys) []map[string]interface{} {
	var result []map[string]interface{}
	for _, param := range params {
		definition := map[string]interface{}{
			"name":     param.Name,
			"in":       "query",
			"required": param.Required,
			"schema":   queryParamOpenAPISchema(param, scalarExamples, scalarDescriptions, scalarMap, schema, dependencies),
		}
		if param.IsArray {
			definition["style"] = "form"
			definition["explode"] = false
		}
		if param.Sort != nil {
			// A sort accepts single terms (enum when only one field is offered)
			// or comma-separated multi-field combinations (pattern when multiple
			// fields are offered), with an optional default (D60, amended).
			definition["description"] = SortOpenAPIDescription(param.Sort)
			schema := map[string]interface{}{
				"type": "string",
			}
			if len(param.Sort.Fields) == 1 {
				schema["enum"] = param.Sort.Values
			} else {
				schema["pattern"] = param.Sort.Pattern()
			}
			if param.Sort.Default != "" {
				schema["default"] = param.Sort.Default
			}
			definition["schema"] = schema
		}
		openAPIParameterKeys(definition, param, keys)
		result = append(result, definition)
	}
	return result
}

// queryParamOpenAPISchema is the schema of a query parameter's value, as
// buildQueryParams describes it: never nullable, with its scalar's
// constraints and the argument's bounds. One value of a filter's field
// (D106) takes the same schema, a query parameter of the field's type.
func queryParamOpenAPISchema(param Param, scalarExamples, scalarDescriptions, scalarMap map[string]string, schema *ir.Schema, dependencies map[string]*ir.Schema) map[string]interface{} {
	typeRef := ir.TypeRef{Name: param.Type, IsArray: param.IsArray}
	return openAPIFieldSchema(typeRef, true, openAPIBounds{
		min: param.ValidateMin, max: param.ValidateMax,
		minLength: param.ValidateMinLength, maxLength: param.ValidateMaxLength,
		pattern: param.ValidatePattern,
		listMin: param.ValidateListMin, listMax: param.ValidateListMax,
		dimensions: param.ValidateDimensions,
		in:         param.ValidateIn,
	}, scalarExamples, scalarDescriptions, scalarMap, schema, dependencies)
}

func applyOpenAPIValidationConstraints(
	schema map[string]interface{},
	validateMin *float64,
	validateMax *float64,
	validateMinLength *int,
	validateMaxLength *int,
	validatePattern string,
	validateListMin *int,
	validateListMax *int,
) {
	if validateMin != nil {
		schema["minimum"] = *validateMin
	}
	if validateMax != nil {
		schema["maximum"] = *validateMax
	}
	if validateMinLength != nil {
		schema["minLength"] = *validateMinLength
	}
	if validateMaxLength != nil {
		schema["maxLength"] = *validateMaxLength
	}
	if validatePattern != "" {
		schema["pattern"] = validatePattern
	}
	if validateListMin != nil {
		schema["minItems"] = *validateListMin
	}
	if validateListMax != nil {
		schema["maxItems"] = *validateListMax
	}
}

func buildOpenAPIPaths(output *APIOutput, scalarExamples, scalarDescriptions, scalarMap map[string]string, schema *ir.Schema, dependencies map[string]*ir.Schema) map[string]interface{} {
	keys := openAPIKeysForNaming(output.Naming)
	paths := make(map[string]interface{})
	opensToLinks := output.OpensToLinks()

	for _, endpoint := range output.Endpoints {
		if paths[endpoint.Path] == nil {
			paths[endpoint.Path] = make(map[string]interface{})
		}
		pathItem := paths[endpoint.Path].(map[string]interface{})

		summary := endpoint.Name
		if endpoint.Title != "" {
			summary = endpoint.Title
		}
		operation := map[string]interface{}{
			"summary":     summary,
			"operationId": endpoint.HandlerName,
			"tags":        []string{endpoint.Namespace},
		}
		description := endpoint.Description
		if endpoint.Docs != nil {
			description = endpoint.Docs.Description
			operation[keys.docs] = openAPIDocsExtension(endpoint.Docs)
			if endpoint.Docs.Lifecycle == ir.DocsLifecycleDeprecated || endpoint.Docs.Lifecycle == ir.DocsLifecycleRetired {
				operation["deprecated"] = true
			}
		}
		if description != "" {
			operation["description"] = description
		}

		parameters := buildCommonHeaderParameters(output)
		for _, param := range endpoint.PathParams {
			paramSchema := typeToOpenAPISchema(param.Type, scalarExamples, scalarDescriptions, scalarMap)
			if param.HasIn() {
				paramSchema = enumPartSchema(param.ValidateIn)
			}
			definition := map[string]interface{}{
				"name":        param.Name,
				"in":          "path",
				"required":    true, // OpenAPI 3.0 spec: path parameters MUST be required
				"description": fmt.Sprintf("%s parameter", param.Name),
				"schema":      paramSchema,
			}
			openAPIParameterKeys(definition, param, keys)
			parameters = append(parameters, definition)
		}

		// GET endpoints carry scalar args in the query string instead of a body.
		if !endpoint.ArgumentsInBody() && len(endpoint.ScalarArgs) > 0 {
			parameters = append(parameters, buildQueryParams(endpoint.ScalarArgs, scalarExamples, scalarDescriptions, scalarMap, schema, dependencies, keys)...)
		}

		if len(endpoint.QueryParams) > 0 {
			parameters = append(parameters, buildQueryParams(endpoint.QueryParams, scalarExamples, scalarDescriptions, scalarMap, schema, dependencies, keys)...)
		}

		// The filter is one deepObject parameter, a property per field
		// (D106), after the operation's other query parameters.
		if endpoint.Filter != nil {
			parameters = append(parameters, filterOpenAPIParameter(endpoint.Filter, scalarExamples, scalarDescriptions, scalarMap, schema, dependencies))
		}

		// A page's cursor and limit follow the operation's own (D60).
		if endpoint.Page != nil {
			parameters = append(parameters, pageOpenAPIParameters(endpoint.Page)...)
		}

		// An @idempotent operation takes the key of the request (D140).
		if endpoint.Idempotent != nil {
			parameters = append(parameters, idempotencyOpenAPIParameter(endpoint))
		}

		// A share link's token, where a link alone is let in (#1360).
		if opensToLinks && endpoint.Operation.AdmitsLink() {
			parameters = append(parameters, shareLinkOpenAPIParameter())
		}

		// A @subscribable GET operation accepts Last-Event-ID for SSE resume (#696).
		if endpoint.Subscribable != nil {
			parameters = append(parameters, map[string]interface{}{
				"name":        "Last-Event-ID",
				"in":          "header",
				"required":    false,
				"description": "Opaque SSE event ID from a previous stream to resume without resending unchanged state.",
				"schema":      map[string]interface{}{"type": "string"},
			})
		}

		if len(parameters) > 0 {
			operation["parameters"] = parameters
		}

		if endpoint.HasFileUpload && endpoint.HasInput {
			properties := make(map[string]interface{})
			required := []string{}

			properties["data"] = map[string]interface{}{
				"type":        "string",
				"format":      "json",
				"description": fmt.Sprintf("JSON string containing the %s fields (excluding file fields)", endpoint.InputType),
			}
			required = append(required, "data")

			for _, fileField := range endpoint.FileUploadFields {
				fieldDescription := fmt.Sprintf("File upload for %s", fileField.Name)
				if fileField.Category != "" {
					fieldDescription = fmt.Sprintf("%s file upload", fileField.Category)
				}
				if len(fileField.AllowedTypes) > 0 {
					fieldDescription = fmt.Sprintf("%s (allowed types: %s)", fieldDescription, strings.Join(fileField.AllowedTypes, ", "))
				}
				if len(fileField.AllowedExtensions) > 0 {
					fieldDescription = fmt.Sprintf("%s (allowed extensions: %s)", fieldDescription, strings.Join(fileField.AllowedExtensions, ", "))
				}
				if fileField.MaxSize > 0 {
					fieldDescription = fmt.Sprintf("%s, max size: %d bytes", fieldDescription, fileField.MaxSize)
				}

				properties[fileField.Name] = map[string]interface{}{
					"type":        "string",
					"format":      "binary",
					"description": fieldDescription,
				}

				if fileField.Required {
					required = append(required, fileField.Name)
				}
			}

			schemaObj := map[string]interface{}{
				"type":       "object",
				"properties": properties,
			}
			if len(required) > 0 {
				schemaObj["required"] = required
			}

			multipart := map[string]interface{}{
				"schema": schemaObj,
			}
			// A part's allowed media types are its encoding (D81).
			if encoding := multipartEncoding(endpoint.FileUploadFields); encoding != nil {
				multipart["encoding"] = encoding
			}
			operation["requestBody"] = map[string]interface{}{
				"required": true,
				"content": map[string]interface{}{
					"multipart/form-data": multipart,
				},
			}
		} else if endpoint.HasInput {
			operation["requestBody"] = map[string]interface{}{
				"required": true,
				"content": map[string]interface{}{
					"application/json": map[string]interface{}{
						"schema": map[string]interface{}{
							"$ref": fmt.Sprintf("#/components/schemas/%s", endpoint.InputType),
						},
					},
				},
			}
		} else if len(endpoint.ScalarArgs) > 0 && endpoint.ArgumentsInBody() {
			properties := make(map[string]interface{})
			required := []string{}

			// A body argument is described as a field of an input type is.
			for _, arg := range endpoint.ScalarArgs {
				typeRef := ir.TypeRef{Name: arg.Type, IsArray: arg.IsArray, IsArrayOfArrays: arg.IsArrayOfArrays, IsMap: arg.IsMap}
				if arg.Required {
					required = append(required, arg.Name)
				}
				property := openAPIFieldSchema(typeRef, arg.Required, openAPIBounds{
					min: arg.ValidateMin, max: arg.ValidateMax,
					minLength: arg.ValidateMinLength, maxLength: arg.ValidateMaxLength,
					pattern: arg.ValidatePattern,
					listMin: arg.ValidateListMin, listMax: arg.ValidateListMax,
					dimensions: arg.ValidateDimensions,
					in:         arg.ValidateIn,
				}, scalarExamples, scalarDescriptions, scalarMap, schema, dependencies)
				openAPIParameterKeys(property, arg, keys)
				properties[arg.Name] = property
			}

			schemaObj := map[string]interface{}{
				"type":       "object",
				"properties": properties,
			}
			if len(required) > 0 {
				schemaObj["required"] = required
			}

			operation["requestBody"] = map[string]interface{}{
				"required": true,
				"content": map[string]interface{}{
					"application/json": map[string]interface{}{
						"schema": schemaObj,
					},
				},
			}
		}

		responseSchema := codegen.WrapJSONSchemaArray(
			typeToOpenAPISchema(endpoint.OutputType, scalarExamples, scalarDescriptions, scalarMap),
			endpoint.OutputArrayDepth(),
		)
		if endpoint.OutputIsMap {
			// A map is an object whose values are the output at its list
			// levels.
			responseSchema = map[string]interface{}{
				"type":                 "object",
				"additionalProperties": responseSchema,
			}
		}
		if endpoint.Page != nil {
			// The list is the page's items (D60).
			responseSchema = pageOpenAPISchema(responseSchema)
		}
		// The envelope of every 2xx JSON response: {data, meta}, meta the
		// request's id alone (D60, amended).
		envelopeSchema := map[string]interface{}{
			"type":     "object",
			"required": []string{"data", "meta"},
			"properties": map[string]interface{}{
				"data": responseSchema,
				"meta": map[string]interface{}{"$ref": "#/components/schemas/ResponseMeta"},
			},
		}

		success := map[string]interface{}{
			"description": "Successful response",
			"content": map[string]interface{}{
				"application/json": map[string]interface{}{
					"schema": envelopeSchema,
				},
			},
		}
		if endpoint.FileDownload != nil {
			success = fileDownloadResponse(endpoint.FileDownload)
		}
		if endpoint.BinaryStream != nil {
			success = binaryStreamResponse(endpoint.BinaryStream)
		}
		if endpoint.Exports() {
			success = exportResponse(endpoint.BinaryStream.ContentType, typeToOpenAPISchema(endpoint.OutputType, scalarExamples, scalarDescriptions, scalarMap))
		}
		if endpoint.Subscribable != nil {
			content := success["content"].(map[string]interface{})
			content["text/event-stream"] = map[string]interface{}{
				"schema": responseSchema,
			}
			subExt := map[string]interface{}{
				"mode":                endpoint.Subscribable.EffectiveMode(),
				"maxStreamsPerCaller": endpoint.Subscribable.EffectiveMaxStreamsPerCaller(),
				"minIntervalMs":       endpoint.Subscribable.EffectiveMinIntervalMs(),
				"maxLifetimeSeconds":  endpoint.Subscribable.EffectiveMaxLifetimeSeconds(),
			}
			if endpoint.Subscribable.CursorField != "" {
				subExt["cursorField"] = endpoint.Subscribable.CursorField
			}
			if endpoint.Subscribable.IsDelta() || endpoint.Subscribable.MaxBackfillRows != nil {
				subExt["maxBackfillRows"] = endpoint.Subscribable.EffectiveMaxBackfillRows()
			}
			if endpoint.Subscribable.RetentionWindowSeconds != nil {
				subExt["retentionWindowSeconds"] = *endpoint.Subscribable.RetentionWindowSeconds
			}
			if rerun := endpoint.Subscribable.EffectiveRerunIntervalSeconds(); rerun > 0 {
				subExt["rerunIntervalSeconds"] = rerun
			}
			operation["x-superschematic-subscribable"] = subExt
		}
		operation["responses"] = map[string]interface{}{
			"200": success,
			"400": problemResponse("The request is not valid. `detail` says why."),
			"500": problemResponse("The request failed on the server."),
		}
		if endpoint.FileDownload != nil && strings.EqualFold(endpoint.Method, "GET") {
			operation["responses"].(map[string]interface{})["304"] = fileNotModifiedResponse()
		}

		// A user model operation declares the errors the identity runtime
		// answers it with (D50), beside the 400 and 500 of every route.
		if endpoint.IdentityOperation != "" {
			addIdentityErrorResponses(operation["responses"].(map[string]interface{}), endpoint.IdentityOperation)
		}
		// A behavior operation, or a create @tableOperation carrying behavior
		// create parameters (#729), declares the refusals the behaviors' core
		// answers with (D103).
		if endpoint.BehaviorOperation() != nil || (endpoint.TableOperation() != nil && len(endpoint.TableOperation().Behaviors) > 0) {
			addBehaviorErrorResponses(operation["responses"].(map[string]interface{}))
		}
		// An operation on a table whose @audience lists levels declares the
		// 403 of a caller who holds a lower one (#1324).
		addAudienceErrorResponses(operation["responses"].(map[string]interface{}), endpoint, schema, dependencies)
		// A graph operation declares the refusals of the graph's engine and
		// of its route (D138).
		if graph := endpoint.GraphOperation(); graph != nil {
			addGraphErrorResponses(operation["responses"].(map[string]interface{}), graph.Operation)
		}
		// A row feature operation declares the 404 and per-operation 422
		// refusals of References and Attachments (#723).
		if rf := endpoint.RowFeatureOperation(); rf != nil {
			addRowFeatureErrorResponses(operation["responses"].(map[string]interface{}), rf.Operation)
		}
		// Under approval register answers 202 with the same envelope when
		// the user waits for approval and starts no session (D81).
		if endpoint.IdentityOperation == ir.IdentityOpRegister && endpoint.OutputType == ir.IdentityRegisterResultType {
			success["description"] = "The user is active, signed in as login signs them in"
			operation["responses"].(map[string]interface{})["202"] = map[string]interface{}{
				"description": "The user waits for an administrator's approval: pending is true and no session started",
				"content":     success["content"],
			}
		}
		// An @idempotent operation declares what its key is refused with,
		// and the header that marks a repeat's answer on each success it
		// declares (D140).
		if endpoint.Idempotent != nil {
			addIdempotencyResponses(operation["responses"].(map[string]interface{}), endpoint.Idempotent.Own)
		}

		if security := operationSecurity(endpoint); security != nil {
			operation["security"] = security
		}
		if endpoint.ServiceCallers != nil && len(endpoint.ServiceCallers.From) > 0 {
			operation[OpenAPIServiceCallersKey] = endpoint.ServiceCallers.From
		}

		switch strings.ToLower(endpoint.Method) {
		case "get":
			pathItem["get"] = operation
		case "post":
			pathItem["post"] = operation
		case "put":
			pathItem["put"] = operation
		case "patch":
			pathItem["patch"] = operation
		case "delete":
			pathItem["delete"] = operation
		}
	}

	return paths
}

// openAPIComponents is what building a document's components has done:
// the names it has visited, and the object type each object component was
// built from, whose fields addOpenAPIFieldReferences reads.
type openAPIComponents struct {
	visited map[string]bool
	types   map[string]*ir.TypeDef
}

func newOpenAPIComponents() *openAPIComponents {
	return &openAPIComponents{visited: make(map[string]bool), types: make(map[string]*ir.TypeDef)}
}

// buildOpenAPISchemas builds the components/schemas section from the types
// referenced by endpoints, recursing through field types, and returns what
// it built them from.
func buildOpenAPISchemas(endpoints []EndpointInfo, scalarExamples, scalarDescriptions, scalarMap map[string]string, schema *ir.Schema, dependencies map[string]*ir.Schema) (map[string]interface{}, *openAPIComponents) {
	schemas := make(map[string]interface{})
	built := newOpenAPIComponents()

	schemas[problemDetailsSchemaName] = problemDetailsSchema()

	schemas["ResponseMeta"] = map[string]interface{}{
		"type":     "object",
		"required": []string{"requestId"},
		"properties": map[string]interface{}{
			"requestId": map[string]interface{}{
				"type":        "string",
				"description": "Unique identifier for the request",
			},
		},
	}

	for _, endpoint := range endpoints {
		if endpoint.InputType != "" {
			addSchemaFromIR(schemas, endpoint.InputType, schema, dependencies, scalarExamples, scalarDescriptions, scalarMap, built)
		}
		if endpoint.OutputType != "" {
			addSchemaFromIR(schemas, endpoint.OutputType, schema, dependencies, scalarExamples, scalarDescriptions, scalarMap, built)
		}
		for _, param := range append(append(endpoint.PathParams, endpoint.QueryParams...), endpoint.ScalarArgs...) {
			if param.Type != "" {
				addSchemaFromIR(schemas, param.Type, schema, dependencies, scalarExamples, scalarDescriptions, scalarMap, built)
			}
		}
		// A filter's field of an enum references its component (D106),
		// which the item's own field has already added.
		if endpoint.Filter != nil {
			for _, field := range endpoint.Filter.Fields {
				addSchemaFromIR(schemas, field.Value.Type, schema, dependencies, scalarExamples, scalarDescriptions, scalarMap, built)
			}
		}
	}

	return schemas, built
}

// componentOwner is the schema that declares the type, enum or union
// typeName names, read from schema: the first of ir.LookupScopes that
// declares it, the order a reference's target is found in (D61, amended;
// D66). Nil when none does.
func componentOwner(schema *ir.Schema, dependencies map[string]*ir.Schema, typeName string) *ir.Schema {
	for _, scope := range ir.LookupScopes(schema, dependencies, typeName) {
		if s := scope.Schema; s.Types[typeName] != nil || s.Enums[typeName] != nil || s.Unions[typeName] != nil {
			return s
		}
	}
	return nil
}

// addSchemaFromIR recursively adds a type and its dependencies to the
// OpenAPI schemas: the declaration componentOwner finds, so a name two
// dependencies declare is built from one of them on every run, the one a
// reference to it resolves to. built records the object type each object
// component comes from.
func addSchemaFromIR(schemas map[string]interface{}, typeName string, schema *ir.Schema, dependencies map[string]*ir.Schema, scalarExamples, scalarDescriptions, scalarMap map[string]string, built *openAPIComponents) {
	if built.visited[typeName] {
		return
	}
	built.visited[typeName] = true

	if _, isScalar := scalarMap[typeName]; isScalar {
		return
	}

	owner := componentOwner(schema, dependencies, typeName)
	switch {
	case owner == nil:
	case owner.Types[typeName] != nil:
		built.types[typeName] = owner.Types[typeName]
		schemas[typeName] = openAPITypeSchema(owner.Types[typeName], schemas, owner, dependencies, scalarExamples, scalarDescriptions, scalarMap, built)
	case owner.Enums[typeName] != nil:
		schemas[typeName] = openAPIEnumSchema(owner.Enums[typeName])
	default:
		schemas[typeName] = openAPIUnionSchema(owner.Unions[typeName], schemas, owner, dependencies, scalarExamples, scalarDescriptions, scalarMap, built)
	}
}

func openAPIUnionSchema(
	unionDef *ir.UnionDef,
	schemas map[string]interface{},
	schema *ir.Schema,
	dependencies map[string]*ir.Schema,
	scalarExamples map[string]string,
	scalarDescriptions map[string]string,
	scalarMap map[string]string,
	built *openAPIComponents,
) map[string]interface{} {
	oneOf := make([]map[string]interface{}, 0, len(unionDef.Types))
	for _, memberType := range unionDef.Types {
		oneOf = append(oneOf, map[string]interface{}{
			"$ref": fmt.Sprintf("#/components/schemas/%s", memberType),
		})
		addSchemaFromIR(
			schemas,
			memberType,
			schema,
			dependencies,
			scalarExamples,
			scalarDescriptions,
			scalarMap,
			built,
		)
	}

	result := map[string]interface{}{"oneOf": oneOf}
	if doc := codegen.DocText(unionDef.Description, unionDef.Comment); doc != "" {
		result["description"] = doc
	}
	for _, union := range codegen.ExtractUnions(schema) {
		if union.Name != unionDef.Name || union.Discriminator == "" {
			continue
		}
		discriminator := map[string]interface{}{"propertyName": union.Discriminator}
		mapping := make(map[string]string, len(union.Members))
		for _, member := range union.Members {
			if member.DiscriminatorValue != "" {
				mapping[member.DiscriminatorValue] = fmt.Sprintf("#/components/schemas/%s", member.Name)
			}
		}
		if len(mapping) > 0 {
			discriminator["mapping"] = mapping
		}
		result["discriminator"] = discriminator
		break
	}
	return result
}

func openAPITypeSchema(typeDef *ir.TypeDef, schemas map[string]interface{}, schema *ir.Schema, dependencies map[string]*ir.Schema, scalarExamples, scalarDescriptions, scalarMap map[string]string, built *openAPIComponents) map[string]interface{} {
	properties := make(map[string]interface{})
	required := []string{}

	for _, field := range typeDef.Fields {
		fieldSchema := openAPIFieldSchema(field.TypeRef, field.Required, openAPIBounds{
			min: field.ValidateMin, max: field.ValidateMax,
			minLength: field.ValidateMinLength, maxLength: field.ValidateMaxLength,
			pattern: field.ValidatePattern,
			listMin: field.ValidateListMin, listMax: field.ValidateListMax,
			dimensions: field.ValidateDimensions,
			in:         field.ValidateIn,
		}, scalarExamples, scalarDescriptions, scalarMap, schema, dependencies)
		if field.RequiredNull {
			fieldSchema = openAPINullOnlySchema()
		}

		if doc := codegen.DocText(field.Description, field.Comment); doc != "" {
			fieldSchema["description"] = doc
		}
		if document := codegen.NewRichTextInfo(field); document != nil {
			fieldSchema = document.OpenAPISchema(codegen.DocText(field.Description, field.Comment))
			if !field.Required {
				fieldSchema["nullable"] = true
			}
		}
		// A value a behavior computes at a read (#812): a response holds
		// it, and no request sets it.
		if field.Computed != "" {
			fieldSchema["readOnly"] = true
		}

		properties[field.Name] = fieldSchema

		// A writer leaves an @omitEmpty list or map out when it is empty,
		// so a document without the key is valid: the key is not required.
		if field.Required && !field.OmitEmpty {
			required = append(required, field.Name)
		}

		if !field.RequiredNull && !field.HasIn() {
			addSchemaFromIR(schemas, field.TypeRef.Name, schema, dependencies, scalarExamples, scalarDescriptions, scalarMap, built)
		}
	}

	schemaObj := map[string]interface{}{
		"type":       "object",
		"properties": properties,
	}
	if typeDef.StrictJSON {
		// @strictJSON: an undeclared key is invalid.
		schemaObj["additionalProperties"] = false
	}
	if len(required) > 0 {
		schemaObj["required"] = required
	}
	if doc := codegen.DocText(typeDef.Description, typeDef.Comment); doc != "" {
		schemaObj["description"] = doc
	}

	return schemaObj
}

// openAPIBounds are the Validate<> bounds of a field of a type or of a body
// argument.
type openAPIBounds struct {
	min, max             *float64
	minLength, maxLength *int
	pattern              string
	listMin, listMax     *int
	// dimensions is an Embedding.Vector's length (D84): each vector, an
	// array, holds exactly that many items.
	dimensions *int
	// in are the members of its enum that the value may hold.
	in []string
}

// openAPIFieldSchema is the schema of a field of a type, of a body argument
// or of a query parameter: its type, nullable when optional. A query
// parameter is never null and passes required true. A scalar's own
// constraints and the field's bounds apply to each value: the field, the
// items of an array, the values of a map. listMin and listMax bound the
// array itself, the outer one of an array of arrays; a map has none. A
// required array without listMin may be empty; only listMin >= 1 forbids [].
// A part of an enum is written in place, since the enum's component lists
// every member.
func openAPIFieldSchema(typeRef ir.TypeRef, required bool, bounds openAPIBounds, scalarExamples, scalarDescriptions, scalarMap map[string]string, schema *ir.Schema, dependencies map[string]*ir.Schema) map[string]interface{} {
	if bounds.in != nil {
		part := enumPartSchema(bounds.in)
		if !required {
			// OpenAPI 3.0 takes a null that the flag allows and the enum lists.
			part["enum"], part["nullable"] = append(part["enum"].([]interface{}), nil), true
		}
		return part
	}
	fieldSchema := typeRefToOpenAPISchema(typeRef, !required, scalarExamples, scalarDescriptions, scalarMap, schema, dependencies)
	valueSchema := openAPIConstraintTarget(fieldSchema, typeRef)
	applyOpenAPIScalarConstraints(valueSchema, typeRef.Name, schema, dependencies)
	applyOpenAPIValidationConstraints(valueSchema, bounds.min, bounds.max, bounds.minLength, bounds.maxLength, bounds.pattern, nil, nil)
	if bounds.dimensions != nil {
		applyOpenAPIValidationConstraints(valueSchema, nil, nil, nil, nil, "", bounds.dimensions, bounds.dimensions)
	}
	if typeRef.IsArray && !typeRef.IsMap {
		applyOpenAPIValidationConstraints(fieldSchema, nil, nil, nil, nil, "", bounds.listMin, bounds.listMax)
	}
	return fieldSchema
}

// applyOpenAPIScalarConstraints copies a scalar's format, pattern, length
// and range bounds onto schemaObject. The scalar may be defined in the schema
// or in a dependency; when several carry it, the definition with the most
// constraints wins. A name that is not a scalar leaves schemaObject alone.
func applyOpenAPIScalarConstraints(
	schemaObject map[string]interface{},
	typeName string,
	schema *ir.Schema,
	dependencies map[string]*ir.Schema,
) {
	var best ScalarJSONSchemaInfo
	var bestDef *ir.ScalarDef
	score := -1
	candidates := make([]*ir.Schema, 0, len(dependencies)+1)
	candidates = append(candidates, schema)
	for _, name := range sortedSchemaNames(dependencies) {
		candidates = append(candidates, dependencies[name])
	}
	for _, candidateSchema := range candidates {
		if candidateSchema == nil {
			continue
		}
		candidate, ok := extractScalarJSONSchemaInfo(candidateSchema)[typeName]
		if !ok {
			continue
		}
		candidateScore := candidate.constraints()
		if candidateScore > score {
			best, bestDef, score = candidate, candidateSchema.Scalars[typeName], candidateScore
		}
	}
	if score < 0 {
		return
	}
	if best.Format != "" {
		schemaObject["format"] = best.Format
	}
	if best.Pattern != "" {
		schemaObject["pattern"] = best.Pattern
	}
	if best.MinLength != nil {
		schemaObject["minLength"] = *best.MinLength
	}
	if best.MaxLength != nil {
		schemaObject["maxLength"] = *best.MaxLength
	}
	if best.Minimum != nil {
		schemaObject["minimum"] = *best.Minimum
	}
	if best.Maximum != nil {
		schemaObject["maximum"] = *best.Maximum
	}
	if valueSchema := scalarMapValueOpenAPISchema(bestDef); valueSchema != nil {
		schemaObject["additionalProperties"] = valueSchema
	}
	if itemSchema := scalarArrayItemsOpenAPISchema(bestDef); itemSchema != nil {
		schemaObject["items"] = itemSchema
	}
}

// scalarArrayItemsOpenAPISchema returns the item schema of an array scalar
// whose elements are one primitive ([]float32 in Go, list[float] in Python,
// number[] in TypeScript, Vec<f32> in Rust; Embedding.Vector), or nil.
func scalarArrayItemsOpenAPISchema(scalarDef *ir.ScalarDef) map[string]interface{} {
	if scalarDef == nil || scalarDef.TypeMappings["json_schema"] != ir.JSONSchemaArrayType {
		return nil
	}
	goType := strings.ReplaceAll(scalarDef.TypeMappings["go"], " ", "")
	pythonType := strings.ReplaceAll(scalarDef.TypeMappings["python"], " ", "")
	typeScriptType := strings.ReplaceAll(scalarDef.TypeMappings["typescript"], " ", "")
	rustType := strings.ReplaceAll(scalarDef.TypeMappings["rust"], " ", "")
	elemType := ""
	switch {
	case strings.HasPrefix(goType, "[]"):
		elemType = strings.TrimPrefix(goType, "[]")
	case strings.HasPrefix(strings.ToLower(pythonType), "list[") && strings.HasSuffix(pythonType, "]"):
		elemType = pythonType[len("list[") : len(pythonType)-1]
	case strings.HasSuffix(typeScriptType, "[]"):
		elemType = strings.TrimSuffix(typeScriptType, "[]")
	case strings.HasPrefix(rustType, "Vec<") && strings.HasSuffix(rustType, ">"):
		elemType = strings.TrimSuffix(strings.TrimPrefix(rustType, "Vec<"), ">")
	}
	return openAPIPrimitiveSchema(elemType)
}

// scalarMapValueOpenAPISchema returns the value schema of an object scalar
// that is a string-keyed map of one primitive (map[string]string in Go,
// Dict[str, str] in Python, Record<string, string> in TypeScript), or nil.
func scalarMapValueOpenAPISchema(scalarDef *ir.ScalarDef) map[string]interface{} {
	if scalarDef == nil || scalarDef.TypeMappings["json_schema"] != "object" {
		return nil
	}
	goType := strings.ReplaceAll(scalarDef.TypeMappings["go"], " ", "")
	pythonType := strings.ReplaceAll(scalarDef.TypeMappings["python"], " ", "")
	typeScriptType := strings.ReplaceAll(scalarDef.TypeMappings["typescript"], " ", "")
	valueType := ""
	switch {
	case strings.HasPrefix(goType, "map[string]"):
		valueType = strings.TrimPrefix(goType, "map[string]")
	case strings.HasPrefix(pythonType, "Dict[str,") && strings.HasSuffix(pythonType, "]"):
		valueType = strings.TrimSuffix(strings.TrimPrefix(pythonType, "Dict[str,"), "]")
	case strings.HasPrefix(typeScriptType, "Record<string,") && strings.HasSuffix(typeScriptType, ">"):
		valueType = strings.TrimSuffix(strings.TrimPrefix(typeScriptType, "Record<string,"), ">")
	}
	return openAPIPrimitiveSchema(valueType)
}

// openAPIPrimitiveSchema returns the schema of a language primitive named in
// a scalar's type mapping, or nil when the name is not one.
func openAPIPrimitiveSchema(typeName string) map[string]interface{} {
	switch strings.ToLower(typeName) {
	case "string", "str":
		return map[string]interface{}{"type": "string"}
	case "bool", "boolean":
		return map[string]interface{}{"type": "boolean"}
	case "float", "float32", "float64", "number", "f32", "f64":
		return map[string]interface{}{"type": "number"}
	case "int", "int32", "int64", "integer", "i32", "i64":
		return map[string]interface{}{"type": "integer"}
	default:
		return nil
	}
}

// sortedSchemaNames returns the dependency names in order, so a tie between
// two definitions of one scalar resolves the same way on every run.
func sortedSchemaNames(schemas map[string]*ir.Schema) []string {
	names := make([]string, 0, len(schemas))
	for name := range schemas {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// openAPIConstraintTarget returns the schema object that receives scalar
// and field validation constraints: the value schema inside a map, then
// inside every array level, so each innermost element of an array of
// arrays. typeRefToOpenAPISchema wraps arrays first, then maps, so this
// unwraps in reverse.
func openAPIConstraintTarget(fieldSchema map[string]interface{}, typeRef ir.TypeRef) map[string]interface{} {
	target := fieldSchema
	if typeRef.IsMap {
		if additional, ok := fieldSchema["additionalProperties"].(map[string]interface{}); ok {
			target = additional
		}
	}
	for level := 0; level < typeRef.ArrayDepth(); level++ {
		items, ok := target["items"].(map[string]interface{})
		if !ok {
			break
		}
		target = items
	}
	return target
}

func openAPIEnumSchema(enumDef *ir.EnumDef) map[string]interface{} {
	enumValues := []string{}
	for _, value := range enumDef.Values {
		serialized := value.SerializedAs
		if serialized == "" {
			serialized = value.Name
		}
		enumValues = append(enumValues, serialized)
	}

	schemaObj := map[string]interface{}{
		"type": "string",
		"enum": enumValues,
	}
	if doc := codegen.DocText(enumDef.Description, enumDef.Comment); doc != "" {
		schemaObj["description"] = doc
	}

	return schemaObj
}

// typeRefToOpenAPISchema converts a TypeRef to an OpenAPI schema, wrapping
// array and map containers around the base type schema: one array level
// for T[], two for T[][]. nullable applies to the outermost container: the
// IR carries nullability at field level, not element level, and the inner
// lists of an array of arrays are never null.
func typeRefToOpenAPISchema(typeRef ir.TypeRef, nullable bool, scalarExamples, scalarDescriptions, scalarMap map[string]string, schema *ir.Schema, dependencies map[string]*ir.Schema) map[string]interface{} {
	valueSchema := codegen.WrapJSONSchemaArray(
		typeToOpenAPISchema(typeRef.Name, scalarExamples, scalarDescriptions, scalarMap),
		typeRef.ArrayDepth(),
	)

	if typeRef.IsMap {
		valueSchema = map[string]interface{}{
			"type":                 "object",
			"additionalProperties": valueSchema,
		}
	}

	if nullable {
		valueSchema = nullableOpenAPISchema(valueSchema, openAPIRefType(typeRef.Name, schema, dependencies))
	}
	return valueSchema
}

// nullableOpenAPISchema returns a schema that accepts JSON null in addition
// to what schema accepts. An inline schema takes the OpenAPI 3.0 nullable
// flag, which 3.0.3 defines as adding null to the type declared in the same
// schema object. That rules out a bare $ref (3.0 ignores its sibling keys)
// and an allOf wrapper (no type, so the flag is a no-op, and allOf still
// requires the referenced schema, which rejects null). The 3.0 encoding that
// keeps the referenced constraints and admits null is a oneOf whose second
// branch admits nothing but null: type plus nullable make null legal and
// enum [null] excludes everything else. refType is the referenced
// component's JSON type, so the null branch is typed like the value it
// stands in for.
func nullableOpenAPISchema(schema map[string]interface{}, refType string) map[string]interface{} {
	if _, isRef := schema["$ref"]; !isRef {
		schema["nullable"] = true
		return schema
	}
	return map[string]interface{}{
		"oneOf": []interface{}{
			schema,
			map[string]interface{}{
				"type":     refType,
				"nullable": true,
				"enum":     []interface{}{nil},
			},
		},
	}
}

// enumPartSchema is the schema of a value that may hold these members of its
// enum.
func enumPartSchema(members []string) map[string]interface{} {
	values := make([]interface{}, len(members))
	for i, member := range members {
		values[i] = member
	}
	return map[string]interface{}{"type": "string", "enum": values}
}

// openAPIRefType is the JSON type of the component typeName references,
// as componentOwner finds it: string for enums, object for types and
// unions.
func openAPIRefType(typeName string, schema *ir.Schema, dependencies map[string]*ir.Schema) string {
	if owner := componentOwner(schema, dependencies, typeName); owner != nil && owner.Enums[typeName] != nil {
		return "string"
	}
	return "object"
}

// typeToOpenAPISchema converts a schema type name to an OpenAPI schema.
// Scalars and primitives become inline schemas; everything else becomes a
// component reference.
func typeToOpenAPISchema(typeName string, scalarExamples, scalarDescriptions, scalarMap map[string]string) map[string]interface{} {
	primitive, isScalar := scalarMap[typeName]
	if !isScalar {
		return map[string]interface{}{
			"$ref": fmt.Sprintf("#/components/schemas/%s", typeName),
		}
	}

	schema := make(map[string]interface{})
	switch primitive {
	case "string":
		schema["type"] = "string"
	case "number":
		schema["type"] = "number"
		schema["format"] = "double"
	case "integer":
		schema["type"] = "integer"
		schema["format"] = "int64"
	case "boolean":
		schema["type"] = "boolean"
	case "object":
		schema["type"] = "object"
	case "array":
		// An array scalar (Embedding.Vector). OpenAPI 3.0 requires items;
		// applyOpenAPIScalarConstraints narrows them from the type mappings.
		schema["type"] = "array"
		schema["items"] = map[string]interface{}{}
	case "any":
		// An empty Schema Object accepts every JSON value, null included.
	default:
		schema["type"] = "string"
	}

	if example, ok := scalarExamples[typeName]; ok {
		if schemaType, _ := schema["type"].(string); schemaType == "object" || schemaType == "array" || primitive == "any" {
			var parsedExample interface{}
			if err := json.Unmarshal([]byte(example), &parsedExample); err == nil {
				schema["example"] = parsedExample
			} else {
				schema["example"] = example
			}
		} else {
			schema["example"] = example
		}
	}

	if desc, ok := scalarDescriptions[typeName]; ok {
		schema["description"] = desc
	}

	return schema
}

// openAPINullOnlySchema is a required-null field's schema (D130). OpenAPI
// 3.0.3 has no null type: a nullable string whose only enum value is null
// admits null and nothing else.
func openAPINullOnlySchema() map[string]interface{} {
	return map[string]interface{}{
		"type":     "string",
		"nullable": true,
		"enum":     []interface{}{nil},
	}
}
