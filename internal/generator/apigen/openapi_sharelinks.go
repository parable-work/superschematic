package apigen

import (
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// OpensToLinks reports whether a request with a share link and no other
// credential reaches an operation of the API beside its public ones (#1360):
// its clients then have a link to send, and its OpenAPI document says where.
func (o *APIOutput) OpensToLinks() bool {
	return o != nil && slices.ContainsFunc(o.Endpoints, func(endpoint EndpointInfo) bool {
		return endpoint.Operation != nil && endpoint.Operation.OpenToLinks
	})
}

// shareLinkOpenAPIParameter is the Share-Link header of an operation a share
// link alone reaches (#1360).
func shareLinkOpenAPIParameter() map[string]interface{} {
	return map[string]interface{}{
		"name":        ir.ShareLinkHeader,
		"in":          "header",
		"required":    false,
		"description": "The token of a share link, with a credential or in place of one: the request then sees the rows the link opens too. A link that is unknown, ended or revoked is refused 403 (code `link_ended`), and one of the level `edit` without a credential 401 (code `sign_in_required`).",
		"schema": map[string]interface{}{
			"type":    "string",
			"pattern": "^" + ir.ShareLinkTokenPrefix + "[A-Za-z0-9_-]{43}$",
		},
	}
}
