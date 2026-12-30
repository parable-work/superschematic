package writer

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestMCPEventsKeepTheirCaller: the events of an @mcpEvents class that
// extends Authenticated are still a caller's once written in each format and
// read back. The TypeScript writer dropped the base, so an event of the
// written class that names no permission was anyone's to read.
func TestMCPEventsKeepTheirCaller(t *testing.T) {
	db, err := loader.LoadService(tsFixtures + "/fixture-mcp-durable-db")
	if err != nil {
		t.Fatal(err)
	}
	dependency := loader.WithDependencyLoader(func(name string) (*ir.Schema, error) {
		if name != db.Name {
			return nil, fmt.Errorf("no service %s", name)
		}
		return db, nil
	})
	schema, err := loader.LoadService(tsFixtures+"/fixture-mcp-durable-api", dependency)
	if err != nil {
		t.Fatal(err)
	}
	events := func(s *ir.Schema) *ir.OperationSet {
		for _, set := range s.OperationSets {
			if set.IsMCPEvents() {
				return set
			}
		}
		t.Fatal("the fixture has no @mcpEvents class")
		return nil
	}
	// An event of the class that names no permission has its caller from the
	// base alone.
	for _, op := range events(schema).Operations {
		if !op.Auth {
			t.Fatalf("%s takes no caller, so the fixture proves nothing", op.Name)
		}
		op.Permissions = nil
	}
	want := normalizeIR(t, schema)
	for _, format := range []Format{FormatTS, FormatJSON, FormatYAML} {
		t.Run(string(format), func(t *testing.T) {
			dir := t.TempDir()
			if _, err := WriteService(schema, format, dir); err != nil {
				t.Fatalf("WriteService: %v", err)
			}
			config := `{"name": "fixture-mcp-durable-api", "kind": "API", "dependencies": [{"name": "fixture-mcp-durable-db", "kind": "DB"}], "outputs": {}}`
			if err := os.WriteFile(filepath.Join(dir, "schema.config.json"), []byte(config+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if format == FormatTS {
				if source := writtenSource(t, schema, format); !strings.Contains(source, "@mcpEvents(Ticket)\nexport class TicketEvents extends Authenticated {") {
					t.Errorf("the written class has lost its base:\n%s", source)
				}
				writeTSProject(t, dir, schema)
			}
			reloaded, err := loader.LoadService(dir, dependency)
			if err != nil {
				dumpService(t, dir)
				t.Fatalf("reloading %s output: %v", format, err)
			}
			for _, op := range events(reloaded).Operations {
				if !op.Auth {
					t.Errorf("%s is anyone's to read after %s", op.Name, format)
				}
			}
			if got := normalizeIR(t, reloaded); got != want {
				t.Errorf("IR mismatch after writing %s: %s", format, plBuildFirstDifference(want, got))
			}
		})
	}
}
