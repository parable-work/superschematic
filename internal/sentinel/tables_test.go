package sentinel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
)

// TestEmitTables: the declarations of a schema's generated tables are
// written beside its sentinel and re-exported from its index once, a
// second write changes nothing, and a schema that generates none loses the
// file and the re-export while its other exports stay (#1031).
func TestEmitTables(t *testing.T) {
	dir := t.TempDir()
	cfg := &schemaconfig.SchemaConfig{Name: "web-db", Kind: ir.SchemaKindDB}
	if _, err := EmitService(dir, cfg, nil, nil); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(dir, "src", "index.ts")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	content := []byte(TablesMarker + "\nexport abstract class DocRef {}\n")

	changed, err := EmitTables(dir, content)
	if err != nil || !changed {
		t.Fatalf("first EmitTables: changed %v, err %v", changed, err)
	}
	written, err := os.ReadFile(filepath.Join(dir, "src", "tables.generated.ts"))
	if err != nil || string(written) != string(content) {
		t.Fatalf("tables.generated.ts holds %q (%v)", written, err)
	}
	listed, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	if want := string(before) + "export * from \"./tables.generated\";\n"; string(listed) != want {
		t.Fatalf("index.ts is\n%s\nwant\n%s", listed, want)
	}

	if changed, err := EmitTables(dir, content); err != nil || changed {
		t.Fatalf("second EmitTables: changed %v, err %v", changed, err)
	}

	changed, err = EmitTables(dir, nil)
	if err != nil || !changed {
		t.Fatalf("EmitTables with none: changed %v, err %v", changed, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "src", "tables.generated.ts")); !os.IsNotExist(err) {
		t.Errorf("tables.generated.ts is still there: %v", err)
	}
	after, err := os.ReadFile(index)
	if err != nil || string(after) != string(before) {
		t.Errorf("index.ts is\n%s\nwant it as the sentinel left it\n%s (%v)", after, before, err)
	}
	if changed, err := EmitTables(dir, nil); err != nil || changed {
		t.Errorf("EmitTables with none, again: changed %v, err %v", changed, err)
	}

	// A file of that name the project wrote itself, and its re-export,
	// stay: the build removes what it wrote alone.
	own := "export abstract class Mine {}\n"
	tables := filepath.Join(dir, "src", "tables.generated.ts")
	if err := os.WriteFile(tables, []byte(own), 0o644); err != nil {
		t.Fatal(err)
	}
	withExport := string(before) + "export * from \"./tables.generated\";\n"
	if err := os.WriteFile(index, []byte(withExport), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := EmitTables(dir, nil); err != nil || changed {
		t.Errorf("EmitTables with none, over the project's own file: changed %v, err %v", changed, err)
	}
	if kept, err := os.ReadFile(tables); err != nil || string(kept) != own {
		t.Errorf("the project's own tables.generated.ts is %q (%v)", kept, err)
	}
	if kept, err := os.ReadFile(index); err != nil || string(kept) != withExport {
		t.Errorf("index.ts is\n%s\nwant its re-export kept (%v)", kept, err)
	}
}

// TestOwnIndexLeavesOutTheManagedLines: what OwnIndex returns is what the
// project wrote of an index, whether the re-exports are there yet or not,
// and nothing for an index superschematic created.
func TestOwnIndexLeavesOutTheManagedLines(t *testing.T) {
	for _, tc := range []struct{ name, index, own string }{
		{"no index", "", ""},
		{"a file with no final newline", "export const one = 1;", "export const one = 1;"},
		{"a file with both lines", "export * from './service.generated';\nexport const one = 1;\n  export * from \"./tables.generated\";\n", "export const one = 1;"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, filepath.FromSlash(IndexFile))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.index != "" {
				if err := os.WriteFile(path, []byte(tc.index), 0o644); err != nil {
					t.Fatal(err)
				}
				if own := string(OwnIndex([]byte(tc.index))); own != tc.own {
					t.Errorf("before the lines are there, OwnIndex = %q, want %q", own, tc.own)
				}
			}
			if _, err := ensureIndexExport(dir); err != nil {
				t.Fatal(err)
			}
			if _, err := EmitTables(dir, []byte(TablesMarker+"\nexport {};\n")); err != nil {
				t.Fatal(err)
			}
			written, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(written), "./service.generated") || !strings.Contains(string(written), "./tables.generated") {
				t.Errorf("index.ts lacks a managed line:\n%s", written)
			}
			if own := string(OwnIndex(written)); own != tc.own {
				t.Errorf("once the lines are there, OwnIndex = %q, want %q", own, tc.own)
			}
			for _, file := range []string{GeneratedFile, TablesFile} {
				if Lists([]byte(tc.own), file) || !Lists(written, file) {
					t.Errorf("Lists(%s) tells no index with the line from one without", file)
				}
			}
		})
	}
}
