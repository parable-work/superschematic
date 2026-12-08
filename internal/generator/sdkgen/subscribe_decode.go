package sdkgen

import ir "github.com/parable-work/superschematic/ir"

// DecodesDeltaPageRow reports whether the subscribe method of a delta
// subscription of a page decodes each result as a single row: the server
// sends the page's rows one per item frame and never the page (#927), so
// the page's decoder would read a row as a page with no items.
func (e EndpointInfo) DecodesDeltaPageRow() bool {
	return e.Subscribable != nil && e.Subscribable.Mode == ir.SubscribableModeDelta && e.Page != nil && e.HasOutputParser
}
