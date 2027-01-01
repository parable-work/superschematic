package tasks

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJSScannerCommentsAndTokens(t *testing.T) {
	const directive = "\xef\xbb\xbf  /// <reference types='library' />\r\n"
	const before = "const url = `// ${fn({x: `nested ${"
	const after = "require('a\\'b')}`})} /* literal */`;\r\n"
	src := []byte(directive + before + "/* hidden */" + after + "return /[/*]/; // import('hidden')\n0xFF")
	require.Equal(t, directive+before+" "+after+"return /[/*]/; \n0xFF", string(stripJSComments(src)))
	tokens, refs := tokenizeJS(src)
	require.Equal(t, []string{"library"}, refs)
	require.Equal(t, []jsToken{
		{jsTokIdent, "const"}, {jsTokIdent, "url"}, {jsTokPunct, "="},
		{jsTokIdent, "fn"}, {jsTokPunct, "("}, {jsTokPunct, "{"}, {jsTokIdent, "x"}, {jsTokPunct, ":"},
		{jsTokIdent, "require"}, {jsTokPunct, "("}, {jsTokString, "a'b"}, {jsTokPunct, ")"},
		{jsTokPunct, "}"}, {jsTokPunct, ")"}, {jsTokPunct, ";"},
		{jsTokIdent, "return"}, {jsTokPunct, ";"}, {jsTokIdent, "xFF"},
	}, tokens)
}

func TestJSScannerAmbiguousSlashes(t *testing.T) {
	// The old tokenizer could treat the slash after <, ++, or } as
	// starting a regexp. It saw the line only after comments were gone.
	for _, prefix := range []string{"<p></p>;", "n++ / d;", "{} / d;"} {
		src := []byte(prefix + " // import('hidden')\nimport 'visible'")
		require.Equal(t, prefix+" \nimport 'visible'", string(stripJSComments(src)))
		specs, _ := extractJSRefs(src)
		require.Equal(t, []string{"visible"}, specs, prefix)
	}
}

func TestVitestLoadsSharesJSTokens(t *testing.T) {
	data := []byte(`class Reader { #import(name) {} }
	import './module'
	// import.meta.glob(dynamic)
	import.meta.glob('./assets/*.txt', { /* glob */ query: '?raw' })`)
	source, pattern, unknown := vitestLoads("reader.ts", data)
	require.False(t, unknown)
	require.Equal(t, "./assets/*.txt", pattern)
	specs, _ := extractJSRefTokens(source.tokens, source.refs)
	require.Equal(t, []string{"./module"}, specs)
	_, _, unknown = vitestLoads("reader.ts", append(data, []byte("; import(name)")...))
	require.True(t, unknown)
}
