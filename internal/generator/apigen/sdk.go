package apigen

import (
	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// SDKDescription is the operation's published description. An explicit
// @docs block takes precedence over the source comment, as in OpenAPI.
func (e EndpointInfo) SDKDescription() string {
	if e.Docs != nil {
		return e.Docs.Description
	}
	return e.Description
}

// HasEncryptedBody reports whether a client encrypts the request body.
func (e EndpointInfo) HasEncryptedBody() bool {
	return e.Encrypted && EncryptedBodyMethod(e.Method)
}

// SubscribeDecodesRow reports whether the server sends one row per
// subscription item, even when the ordinary response is a page or list.
func (e EndpointInfo) SubscribeDecodesRow() bool {
	return e.Subscribable.IsDelta() && (e.Page != nil || (e.OutputArrayDepth() == 1 && !e.OutputIsMap))
}

// SendsText reports whether a query item can contain commas, surrounding
// spaces or an empty string, which a comma-separated list cannot represent.
func (p Param) SendsText() bool {
	return !p.IsInt && !p.IsFloat && !p.IsBool &&
		p.Type != codegen.PrimitiveNumber && p.Type != codegen.PrimitiveBoolean
}

// QueryBounds returns the validation rules for a page's cursor and limit.
func (p *PageInfo) QueryBounds() (cursor, limit ir.ValueRules) {
	maxLength := ir.PageCursorMaxLength
	minLimit, maxLimit := 1.0, float64(p.MaxLimit)
	return ir.ValueRules{ValidateMaxLength: &maxLength, ValidatePattern: ir.PageCursorPattern},
		ir.ValueRules{ValidateMin: &minLimit, ValidateMax: &maxLimit}
}

// EndpointsByHandler indexes the API's operations by their OpenAPI id.
// The pointers refer to the original endpoints, whose slices can be large.
func (o *APIOutput) EndpointsByHandler() map[string]*EndpointInfo {
	byHandler := make(map[string]*EndpointInfo, len(o.Endpoints))
	for i := range o.Endpoints {
		ep := &o.Endpoints[i]
		byHandler[ep.HandlerName] = ep
	}
	return byHandler
}
