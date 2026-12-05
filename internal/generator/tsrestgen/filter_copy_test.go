package tsrestgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestHandWrittenListFilterCopyHelpers verifies that a hand-written list
// operation (no @tableOperation) whose item is a @source view of a table in
// Deps.Database emits filters.ts with a typed copyTableFilter wrapper, exports
// it from index.ts and package.json when DepsORM is enabled, and omits
// filters.ts when DepsORM is absent.
func TestHandWrittenListFilterCopyHelpers(t *testing.T) {
	fixture := trackerFixture(t, func(schema *ir.Schema) {
		for _, set := range schema.OperationSets {
			if set == nil {
				continue
			}
			for _, op := range set.Operations {
				if op != nil {
					op.TableOperation = nil
				}
			}
		}
	})

	// Without DepsORM, filters.ts must not be generated.
	noORM := generateTracker(t, fixture)
	if noORM.HasFilterCopies() {
		t.Fatalf("expected HasFilterCopies() == false without DepsORM")
	}
	noORMDir := t.TempDir()
	if err := WriteAPI(noORM, noORMDir); err != nil {
		t.Fatalf("WriteAPI (no ORM): %v", err)
	}
	if _, err := os.Stat(filepath.Join(noORMDir, FiltersFile)); err == nil {
		t.Fatalf("expected no %s without DepsORM", FiltersFile)
	}

	// With DepsORM, filters.ts is generated and exported.
	withORM := generateTracker(t, fixture)
	if err := withORM.SetDeps(trackerDeps); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}
	if !withORM.HasFilterCopies() {
		t.Fatalf("expected HasFilterCopies() == true with DepsORM")
	}
	dir := t.TempDir()
	if err := WriteAPI(withORM, dir); err != nil {
		t.Fatalf("WriteAPI (with ORM): %v", err)
	}

	filtersSrc, err := os.ReadFile(filepath.Join(dir, FiltersFile))
	if err != nil {
		t.Fatalf("read %s: %v", FiltersFile, err)
	}
	for _, want := range []string{
		"import { copyTableFilter } from",
		"import type { ",
		"IssueFilter",
		"ListIssuesFilter",
		"export function toListIssuesOrmFilter(filter: ListIssuesFilter): IssueFilter {",
		"return copyTableFilter<IssueFilter>(filter, { teamKey: { path: 'team.key', required: true }, assigneeName: { path: 'assignee.name', required: true }, commentBody: { path: 'comments.body', required: true } });",
		"export function toListNotesOrmFilter(filter: ListNotesFilter): NoteFilter {",
		"return copyTableFilter<NoteFilter>(filter);",
	} {
		if !strings.Contains(string(filtersSrc), want) {
			t.Errorf("%s missing %q:\n%s", FiltersFile, want, filtersSrc)
		}
	}

	indexSrc, err := os.ReadFile(filepath.Join(dir, "index.ts"))
	if err != nil {
		t.Fatalf("read index.ts: %v", err)
	}
	if !strings.Contains(string(indexSrc), "export * from './filters';") {
		t.Errorf("index.ts missing filters re-export:\n%s", indexSrc)
	}

	pkgSrc, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		t.Fatalf("read package.json: %v", err)
	}
	if !strings.Contains(string(pkgSrc), `"./filters"`) {
		t.Errorf("package.json missing ./filters export:\n%s", pkgSrc)
	}
}
