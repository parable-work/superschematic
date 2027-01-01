package topcoat

import "github.com/parable-work/superschematic/registry"

// Keep the template names local while using the core Rust generator's escaping.
var (
	rustString     = registry.RustQuote
	rustFormatText = registry.RustEscapeFormat
	docText        = registry.RustDocText
)
