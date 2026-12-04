package tasks

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStripJSComments(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{
			name: "line comment",
			in:   "// shop-api\nconst x = 1; // also shop-api\nconst y = 2;",
			want: "\nconst x = 1; \nconst y = 2;",
		},
		{
			name: "line comment crlf and eof",
			in:   "const a = 1;// shop-api\r\nconst b = 2;// trailing",
			want: "const a = 1;\r\nconst b = 2;",
		},
		{
			name: "block comment",
			in:   "const a = /* shop-api */ 1;",
			want: "const a =   1;",
		},
		{
			name: "multiline jsdoc comment",
			in:   "/**\n * Talks to @acme/shop-api.\n */\nexport class Product {}\n",
			want: " \nexport class Product {}\n",
		},
		{
			name: "word boundary across block comment",
			in:   "foo/*c*/bar",
			want: "foo bar",
		},
		{
			name: "word boundary across line comment",
			in:   "foo//comment\nbar",
			want: "foo\nbar",
		},
		{
			name: "glob string does not open block comment",
			in:   "const globs = [\"schemas/**/*.ts\"];\nimport { ShopDb } from \"@acme/shop-db\";\n",
			want: "const globs = [\"schemas/**/*.ts\"];\nimport { ShopDb } from \"@acme/shop-db\";\n",
		},
		{
			name: "single-quoted url preserved",
			in:   "const url = 'https://shop-db.example.com/v1'; // shop-api\n",
			want: "const url = 'https://shop-db.example.com/v1'; \n",
		},
		{
			name: "escaped quotes and backslashes in strings",
			in:   "const a = \"x\\\"//shop-db\";\nconst b = \"trail\\\\\" // shop-api\nconst c = 'y\\'/*shop-db*/';",
			want: "const a = \"x\\\"//shop-db\";\nconst b = \"trail\\\\\" \nconst c = 'y\\'/*shop-db*/';",
		},
		{
			name: "unterminated string stops at newline",
			in:   "const broken = \"oops\n// shop-api\nconst ok = \"shop-db\";",
			want: "const broken = \"oops\n\nconst ok = \"shop-db\";",
		},
		{
			name: "template literal keeps text and strips expression comments",
			in:   "const u = `https://shop-db/${/* shop-api */ shopApi}/v1`;",
			want: "const u = `https://shop-db/${  shopApi}/v1`;",
		},
		{
			name: "nested template literal and object braces inside expression",
			in:   "const s = `a ${fn({ k: `b ${/* shop-api */ shopDb} // kept` }) /* shop-api */} c`;",
			want: "const s = `a ${fn({ k: `b ${  shopDb} // kept` })  } c`;",
		},
		{
			name: "escaped interpolation inside template literal",
			in:   "const s = `\\${/* shop-db */}`;\n// shop-api\n",
			want: "const s = `\\${/* shop-db */}`;\n\n",
		},
		{
			name: "regex literal with escaped slashes and star",
			in:   "const re = /https?:\\/\\/shop-db\\/*/; // shop-api\nconst ok = 1;",
			want: "const re = /https?:\\/\\/shop-db\\/*/; \nconst ok = 1;",
		},
		{
			name: "regex literal with slash and star inside character class",
			in:   "return /a[/*]b/g; /* shop-api */",
			want: "return /a[/*]b/g;  ",
		},
		{
			name: "regex after export default vs division after property access",
			in:   "export default /https?:\\/\\/shop-db/;\nconst v = obj.return / 2; // shop-api\n",
			want: "export default /https?:\\/\\/shop-db/;\nconst v = obj.return / 2; \n",
		},
		{
			name: "division does not open regex literal",
			in:   "const x = a / b; // shop-api\nconst y = (a + b) / c; // shop-api\nconst z = i++ / 2; // shop-api\n",
			want: "const x = a / b; \nconst y = (a + b) / c; \nconst z = i++ / 2; \n",
		},
		{
			name: "jsx closing tag does not open regex literal",
			in:   "const el = <div>shop-db</div>; // shop-api\nconst f = <>shop-db</>; // shop-api\n",
			want: "const el = <div>shop-db</div>; \nconst f = <>shop-db</>; \n",
		},
		{
			name: "triple-slash directives preserved at start of line",
			in:   "/// <reference path=\"../shop-db/index.ts\" />\n  \t/// <reference types=\"@acme/shop-db\" />\n// normal comment shop-api\nconst x = 1; /// inline shop-api\n",
			want: "/// <reference path=\"../shop-db/index.ts\" />\n  \t/// <reference types=\"@acme/shop-db\" />\n\nconst x = 1; \n",
		},
		{
			name: "triple-slash directive after utf8 bom",
			in:   "\xEF\xBB\xBF/// <reference path=\"../shop-db/index.ts\" />\n// shop-api\n",
			want: "\xEF\xBB\xBF/// <reference path=\"../shop-db/index.ts\" />\n\n",
		},
		{
			name: "slash-star-slash does not close block comment",
			in:   "/*/ shop-api */const ok = 1;",
			want: " const ok = 1;",
		},
		{
			name: "empty block comment preserves word boundary",
			in:   "foo/**/bar",
			want: "foo bar",
		},
		{
			name: "unterminated block comment strips cleanly to eof",
			in:   "const x = 1; /* shop-api never closes",
			want: "const x = 1;  ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := []byte(tc.in)
			snapshot := append([]byte(nil), orig...)
			got := stripJSComments(orig)
			require.Equal(t, tc.want, string(got))
			require.Equal(t, snapshot, orig, "input slice must not be mutated")
		})
	}
}

func TestStripYAMLComments(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{
			name: "full-line and trailing comments",
			in:   "# full-line shop-api\nname: shop # trailing shop-api\n  # indented shop-api\nkind: General\t# tab shop-api\n",
			want: "\nname: shop \n  \nkind: General\t\n",
		},
		{
			name: "quoted hashes preserved",
			in:   "$ref: \"#/defs/shop-db\"\na: \"foo # shop-db\" # shop-api\nb: 'foo # shop-db' # shop-api\n",
			want: "$ref: \"#/defs/shop-db\"\na: \"foo # shop-db\" \nb: 'foo # shop-db' \n",
		},
		{
			name: "yaml escaped quotes inside strings",
			in:   "a: 'it''s # shop-db' # shop-api\nb: \"say \\\"hi\\\" # shop-db\" # shop-api\n",
			want: "a: 'it''s # shop-db' \nb: \"say \\\"hi\\\" # shop-db\" \n",
		},
		{
			name: "multiline quoted strings",
			in:   "a: \"line1\n  # shop-db\"\n# shop-api\nb: 'line1\n  # shop-db'\n# shop-api\n",
			want: "a: \"line1\n  # shop-db\"\n\nb: 'line1\n  # shop-db'\n\n",
		},
		{
			name: "apostrophe in plain scalar does not start quote",
			in:   "desc: don't break shop-db # shop-api\nnext: ok # shop-api\n",
			want: "desc: don't break shop-db \nnext: ok \n",
		},
		{
			name: "hash without preceding whitespace preserved",
			in:   "ref: foo#shop-db\ncolor: #fff\n",
			want: "ref: foo#shop-db\ncolor: \n",
		},
		{
			name: "literal block scalar preserves hashes across blank lines",
			in:   "desc: |\n  # shop-db\n\n  # still shop-db\n# comment shop-api\nnext: ok # shop-api\n",
			want: "desc: |\n  # shop-db\n\n  # still shop-db\n\nnext: ok \n",
		},
		{
			name: "folded block scalar with chomping and header comment",
			in:   "notes: >- # ignore shop-api\n  first line\n  # shop-db\nother: val # ignore shop-api\n",
			want: "notes: >- \n  first line\n  # shop-db\nother: val \n",
		},
		{
			name: "nested and sequence block scalars",
			in:   "steps:\n  - run: |\n      # shop-db\n    name: a # shop-api\n  - |2\n      # shop-db\n  - plain # shop-api\n",
			want: "steps:\n  - run: |\n      # shop-db\n    name: a \n  - |2\n      # shop-db\n  - plain \n",
		},
		{
			name: "non-block-scalar pipes and greater-than",
			in:   "expr: a > b # shop-api\npipe: foo | bar # shop-api\nflow: [a, |, b] # shop-api\n",
			want: "expr: a > b \npipe: foo | bar \nflow: [a, |, b] \n",
		},
		{
			name: "empty block scalar exits on next key",
			in:   "empty: |\nnext: ok # shop-api\n",
			want: "empty: |\nnext: ok \n",
		},
		{
			name: "root block scalar exits on document end marker",
			in:   "--- |\n# shop-db\n...\n# shop-api\n",
			want: "--- |\n# shop-db\n...\n\n",
		},
		{
			name: "crlf block scalar and flow quotes",
			in:   "refs: [\"#/defs/shop-db\", '#/defs/other'] # shop-api\r\ndesc: |\r\n  # shop-db\r\nnext: ok # shop-api\r\n",
			want: "refs: [\"#/defs/shop-db\", '#/defs/other'] \r\ndesc: |\r\n  # shop-db\r\nnext: ok \r\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := []byte(tc.in)
			snapshot := append([]byte(nil), orig...)
			got := stripHashComments(orig, true)
			require.Equal(t, tc.want, string(got))
			require.Equal(t, snapshot, orig, "input slice must not be mutated")
		})
	}
}

func TestStripTOMLComments(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{
			name: "full-line and trailing comments",
			in:   "# shop-api\nname = \"shop\" # shop-api\n  # indented shop-api\n",
			want: "\nname = \"shop\" \n  \n",
		},
		{
			name: "basic and literal strings preserve hashes",
			in:   "a = \"# shop-db\" # shop-api\nb = '# shop-db' # shop-api\nc = 'C:\\path\\' # shop-api\n",
			want: "a = \"# shop-db\" \nb = '# shop-db' \nc = 'C:\\path\\' \n",
		},
		{
			name: "multiline basic and literal strings",
			in:   "a = \"\"\"\n# shop-db\n\"\"\" # shop-api\nb = '''\n\\# shop-db\n''' # shop-api\n",
			want: "a = \"\"\"\n# shop-db\n\"\"\" \nb = '''\n\\# shop-db\n''' \n",
		},
		{
			name: "multiline strings with embedded closing quotes",
			in:   "a = \"\"\"\"# shop-db\"\"\"\" # shop-api\nb = '''''# shop-db''''' # shop-api\n",
			want: "a = \"\"\"\"# shop-db\"\"\"\" \nb = '''''# shop-db''''' \n",
		},
		{
			name: "hash without preceding whitespace preserved",
			in:   "tag = foo#shop-db\n",
			want: "tag = foo#shop-db\n",
		},
		{
			name: "crlf line endings preserved",
			in:   "# shop-api\r\nname = \"# shop-db\" # shop-api\r\n",
			want: "\r\nname = \"# shop-db\" \r\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := []byte(tc.in)
			snapshot := append([]byte(nil), orig...)
			got := stripHashComments(orig, false)
			require.Equal(t, tc.want, string(got))
			require.Equal(t, snapshot, orig, "input slice must not be mutated")
		})
	}
}

func TestCommentFileTypeDispatch(t *testing.T) {
	for _, md := range []string{"README.md", "docs/README.MD", "notes.mdx", "docs/GUIDE.MDX"} {
		require.True(t, isMarkdown(md), md)
	}
	for _, notMD := range []string{"schema.config.ts", "package.json", "notes.txt", "doc.markdown"} {
		require.False(t, isMarkdown(notMD), notMD)
	}

	jsIn := []byte("// shop-api\n/* shop-api */\nshop-db\n")
	for _, p := range []string{
		"a.ts", "a.TS", "a.tsx", "a.mts", "a.cts",
		"a.js", "a.jsx", "a.mjs", "a.cjs", "a.jsonc",
		"tsconfig.json", "dir/tsconfig.test.json", "dir/TSCONFIG.BASE.JSON",
	} {
		got := string(stripComments(p, jsIn))
		require.NotContains(t, got, "shop-api", p)
		require.Contains(t, got, "shop-db", p)
	}

	// Non-tsconfig JSON and unknown extensions pass through unchanged.
	for _, p := range []string{"package.json", "schema.config.json", "notes.txt", "schema.graphql"} {
		require.Equal(t, string(jsIn), string(stripComments(p, jsIn)), p)
	}

	hashIn := []byte("# shop-api\nname: shop-db\n")
	for _, p := range []string{"a.yaml", "a.YAML", "a.yml", "a.YML", "a.toml", "a.TOML"} {
		got := string(stripComments(p, hashIn))
		require.NotContains(t, got, "shop-api", p)
		require.Contains(t, got, "shop-db", p)
	}
}
