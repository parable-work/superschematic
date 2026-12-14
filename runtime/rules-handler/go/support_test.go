package ruleshandler

// What the package's tests share: the checkout's paths, a SQLite store in
// memory or in a file of the test's own, and the comparison of two JSON
// values the TypeScript library's tests make (test/support.ts's same).

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/uuid"
)

// checkout is the checkout's root.
var checkout = func() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}()

// openStore is the development layout over SQLite: a file, or ":memory:",
// closed when the test ends.
func openStore(t testing.TB, path string) *SqliteStore {
	t.Helper()
	layout, err := LayoutOf("")
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenSqlite(context.Background(), path, layout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// fresh gives each request a request id and a fresh version 4 UUID.
func fresh() (string, string) {
	return uuid.NewString(), uuid.NewString()
}

// decoded is a JSON value decoded with its numbers' text; nil text is null.
func decoded(t testing.TB, text []byte) any {
	t.Helper()
	if len(bytes.TrimSpace(text)) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(text))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	return value
}

// same says whether two JSON values are one value: numbers by value,
// objects by member whatever their order, arrays in order.
func same(expected, actual any) bool {
	switch e := expected.(type) {
	case []any:
		a, ok := actual.([]any)
		if !ok || len(a) != len(e) {
			return false
		}
		for n := range e {
			if !same(e[n], a[n]) {
				return false
			}
		}
		return true
	case map[string]any:
		a, ok := actual.(map[string]any)
		if !ok || len(a) != len(e) {
			return false
		}
		for name, value := range e {
			held, ok := a[name]
			if !ok || !same(value, held) {
				return false
			}
		}
		return true
	case json.Number:
		a, ok := actual.(json.Number)
		if !ok {
			return false
		}
		x, okx := new(big.Rat).SetString(string(e))
		y, oky := new(big.Rat).SetString(string(a))
		return okx && oky && x.Cmp(y) == 0
	default:
		return expected == actual
	}
}

// sameJSON is same over two JSON texts.
func sameJSON(t testing.TB, expected, actual []byte) bool {
	t.Helper()
	return same(decoded(t, expected), decoded(t, actual))
}

// text is a value's JSON text, for a test's message.
func text(t testing.TB, value any) string {
	t.Helper()
	out, err := encode(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
