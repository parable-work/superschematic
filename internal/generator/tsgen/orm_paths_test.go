package tsgen

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// TestAColumnDecodesOneWay: the codec reads a column as an Encrypted<T>
// envelope (D85, #661), a vector or a decimal (D84), JSON text or JSON, and one
// of them alone: an Encrypted<T> column decodes strictly as a ciphertext
// envelope (even when T is a vector or decimal), while any non-encrypted column
// that would take two DB-layer decoders fails generation.
func TestAColumnDecodesOneWay(t *testing.T) {
	field := &ir.FieldDef{Name: "embedding", TypeRef: ir.TypeRef{Name: "string"}}
	column := func(edit func(c *sqlutil.ColumnModel)) sqlutil.ColumnModel {
		c := sqlutil.ColumnModel{Name: "embedding", Quoted: `"embedding"`, Qualified: `"chunk"."embedding"`, Field: "embedding", Def: field, Type: "TEXT", Required: true}
		edit(&c)
		return c
	}
	info := &TypeInfo{Name: "Chunk", Fields: []FieldInfo{{Name: "embedding", TSType: "string"}}}
	for _, tc := range []struct {
		name string
		edit func(c *sqlutil.ColumnModel)
		want string
	}{
		{"an envelope alone", func(c *sqlutil.ColumnModel) { c.Encrypted = true }, ""},
		{"a vector alone", func(c *sqlutil.ColumnModel) { c.Type, c.Class.Vector = "vector(3)", true }, ""},
		{"an encrypted vector decodes only as envelope", func(c *sqlutil.ColumnModel) {
			c.Encrypted, c.EncryptedTypeTag, c.Class.Vector = true, "Embedding.Vector", true
		}, ""},
		{"an encrypted decimal decodes only as envelope", func(c *sqlutil.ColumnModel) {
			c.Encrypted, c.EncryptedTypeTag, c.Class.SQLType = true, "Generic.Decimal", "NUMERIC"
		}, ""},
		{"a vector of JSON text", func(c *sqlutil.ColumnModel) { c.Class.Vector, c.Class.JSON = true, true }, "would decode as a vector and as JSON text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			col, err := ormColumn(column(tc.edit), info, nil, "string", nil)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("err = %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want one that says %q", err, tc.want)
			case tc.want == "" && col.Encrypted && (col.Vector || col.Numeric || col.JSON || col.JSONText):
				t.Fatalf("encrypted column retained DB-layer codec flags: %+v", col)
			}
		})
	}
}
