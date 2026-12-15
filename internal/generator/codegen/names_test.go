package codegen

import "testing"

func TestNameAllocator(t *testing.T) {
	isKeyword := func(name string) bool { return name == "type" || name == "type_2" }
	a := NewNameAllocator("_", isKeyword, "handle")
	for _, c := range []struct{ want, got string }{
		{"handle", "handle_2"},
		{"handle", "handle_3"},
		{"orders", "orders"},
		{"orders", "orders_2"},
		{"type", "type_3"},
	} {
		if got := a.Take(c.want); got != c.got {
			t.Errorf("Take(%q) = %q, want %q", c.want, got, c.got)
		}
	}
	if !a.Taken("orders_2") || a.Taken("orders_3") {
		t.Errorf("Taken does not report what Take handed out")
	}
	camel := NewNameAllocator("", nil)
	if got := camel.Take("shop"); got != "shop" {
		t.Errorf("Take(shop) = %q", got)
	}
	if got := camel.Take("shop"); got != "shop2" {
		t.Errorf("second Take(shop) = %q, want shop2", got)
	}
}

func TestUniqueImportAlias(t *testing.T) {
	used := map[string]struct{}{"orders": {}}
	if got := UniqueImportAlias("orders", used); got != "orders2" {
		t.Errorf("UniqueImportAlias(orders) = %q, want orders2", got)
	}
	if got := UniqueImportAlias("", used); got != "dep" {
		t.Errorf("UniqueImportAlias(\"\") = %q, want dep", got)
	}
	if _, ok := used["orders2"]; !ok {
		t.Errorf("UniqueImportAlias does not reserve what it returns")
	}
}
