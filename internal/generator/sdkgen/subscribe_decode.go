package sdkgen

import ir "github.com/parable-work/superschematic/ir"

// DecodesDeltaPageRow reports whether the subscribe method of a delta
// subscription of a page decodes each result as a single row: the server
// sends the page's rows one per item frame and never the page (#927), so
// the page's decoder would read a row as a page with no items.
func (e EndpointInfo) DecodesDeltaPageRow() bool {
	return e.Subscribable != nil && e.Subscribable.Mode == ir.SubscribableModeDelta && e.Page != nil && e.HasOutputParser
}

// YieldsDeltaRow reports whether the subscribe method yields one row at a
// time: a delta subscription of a list or of a page, each of whose item
// frames carries one row of the result (#927).
func (e EndpointInfo) YieldsDeltaRow() bool {
	if e.Subscribable == nil || e.Subscribable.Mode != ir.SubscribableModeDelta {
		return false
	}
	return e.Page != nil || (e.OutputIsArray && !e.OutputIsMap && !e.OutputIsArrayOfArrays)
}

// TSSubscribeType is the TypeScript type the subscribe method yields: the
// operation's result, but its row for a delta subscription of a list or a
// page (YieldsDeltaRow), as the Go, Python and Rust SDKs type it (#696).
func (e EndpointInfo) TSSubscribeType() string {
	if e.YieldsDeltaRow() {
		return e.TSItemType()
	}
	return e.TSOutputType()
}
