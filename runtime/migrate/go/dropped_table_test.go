package migrate

import "testing"

// TestBtDroppedTable names the table a statement drops, as the Rust
// runner's test of the same statements does.
func TestBtDroppedTable(t *testing.T) {
	for statement, want := range map[string]string{
		`DROP TABLE "page"`:                            "page",
		"\n drop\ttable  if exists \"a \"\"b\"\"\";":   `a "b"`,
		"DROP TABLE page;":                             "page",
		"DROP TABLE iffy":                              "iffy",
		`DROP TABLE "page`:                             "",
		"DROP TABLE":                                   "",
		"DROPTABLE page":                               "",
		"DROP TRIGGER page":                            "",
		`INSERT INTO "page" VALUES ('DROP TABLE "x"')`: "",
	} {
		if got := droppedTable(statement); got != want {
			t.Errorf("%s drops %q, want %q", statement, got, want)
		}
	}
}
