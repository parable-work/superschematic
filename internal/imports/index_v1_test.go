package imports

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// bundleOfIndexes is the canonical bundle of one table with these indexes.
func bundleOfIndexes(t *testing.T, indexes ...ir.IndexDef) (*Bundle, string) {
	t.Helper()
	b, err := UnmarshalBundle([]byte(`{"version": 1, "source": {"npmScope": "@up"}, "services": {"up-db": {
		"schema": {"name": "up-db", "kind": "DB", "types": {"Page": {"name": "Page", "role": "DBTable", "fields": [
			{"name": "name", "typeRef": {"name": "string"}, "required": true}]}}},
		"config": {"name": "up-db", "kind": "DB"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	b.Services["up-db"].Schema.Types["Page"].Indexes = indexes
	data, err := MarshalBundle(b)
	if err != nil {
		t.Fatal(err)
	}
	return b, string(data)
}

func compact(t *testing.T, text string) string {
	t.Helper()
	var out bytes.Buffer
	if err := json.Compact(&out, []byte(text)); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func indented(t *testing.T, text string) string {
	t.Helper()
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(text), "", "  "); err != nil {
		t.Fatal(err)
	}
	return out.String() + "\n"
}

// A bundle that an earlier version of the compiler wrote keeps its digest,
// which its consumers' lock files name, and its indexes over an expression.
func TestAnIndexOverAnExpressionIsAsVersionOneWroteIt(t *testing.T) {
	_, plain := bundleOfIndexes(t, ir.IndexDef{Keys: ir.IndexKeys("name")})
	written := strings.Replace(compact(t, plain), `"indexes":[`, `"indexes":[{"keys":["title","body"],"unique":true,"name":"words","method":"gin","ops":"words_ops",`+
		`"where":"title \u003c\u003e ''","expression":"words(title, '\u0026', body)","concurrently":false,"origin":"search"},`, 1)
	written = indented(t, written)
	b, err := UnmarshalBundle([]byte(written))
	if err != nil {
		t.Fatal(err)
	}
	indexes := b.Services["up-db"].Schema.Types["Page"].Indexes
	want := []ir.IndexKey{{Fields: []string{"title", "body"}, Expression: "words(title, '&', body)"}}
	if len(indexes) != 2 || !reflect.DeepEqual(indexes[0].Keys, want) || !reflect.DeepEqual(indexes[1].Keys, ir.IndexKeys("name")) {
		t.Errorf("the indexes read as %+v", indexes)
	}
	if indexes[0].Ops != "words_ops" || indexes[0].Origin != "search" || indexes[0].Concurrently == nil {
		t.Errorf("the index over an expression reads as %+v", indexes[0])
	}
	again, err := MarshalBundle(b)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != written {
		t.Errorf("the bundle is written as\n%s\nand was\n%s", again, written)
	}
	sum := sha256.Sum256([]byte(written))
	if digest, err := ContentDigest(b); err != nil || digest != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Errorf("digest %s (%v) is not that of the bundle as it was", digest, err)
	}
}

// A key that version 1 has no form for is written as the IR writes it.
func TestABundleKeepsEveryKeyOfAnIndex(t *testing.T) {
	name := ir.IndexKey{Fields: []string{"name"}, Expression: "lower(name)"}
	desc, ops := name, name
	desc.Desc, ops.Ops = true, "text_pattern_ops"
	indexes := []ir.IndexDef{
		{Keys: []ir.IndexKey{{Field: "name"}, name}},
		{Keys: []ir.IndexKey{desc}},
		{Keys: []ir.IndexKey{ops}, Include: []string{"name"}},
		{Keys: ir.IndexKeys("-name")},
		{Keys: []ir.IndexKey{{Fields: []string{}, Expression: "TRUE"}}, Unique: true, Name: "one", IncludeDeleted: true},
	}
	_, text := bundleOfIndexes(t, indexes...)
	b, err := UnmarshalBundle([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if got := b.Services["up-db"].Schema.Types["Page"].Indexes; !reflect.DeepEqual(got, indexes) {
		t.Errorf("the indexes read back as\n%+v\nwant\n%+v", got, indexes)
	}
}

func TestABundleThatIsNoneIsRefused(t *testing.T) {
	for _, text := range []string{``, `[]`, `{"expression": 1`, `{"version": 1, "services": {"up-db": {"schema": {"types": {"Page": {"indexes": [{"expression": "a", "keys": 3}]}}}}}}`} {
		if _, err := UnmarshalBundle([]byte(text)); err == nil {
			t.Errorf("%s is read as a bundle", text)
		}
	}
}
