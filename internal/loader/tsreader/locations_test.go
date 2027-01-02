package tsreader

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
)

// The derived type is walked before its base's file. Both paths for an
// inherited field point to its declaration, not the class that copied it.
func TestSourceLocations(t *testing.T) {
	dir := decoratorTestService(t, "API", map[string]string{
		"src/a.schema.ts": `import { HttpMethod, rest, userSessions } from "@superschematic/api";
import { Base } from "./z.schema";

/** One item. */
export class Item extends Base {
  // A field.
  title: string;
}
export type Envelope = {
  item: Item;
}
export enum State {
  Ready = "ready",
}
export class Catalog {
  /** A method. */
  @rest(HttpMethod.GET, "items")
  list(): Item[] { throw new Error("declaration"); }
}
@userSessions()
export class Account {}
`,
		"src/z.schema.ts": "export class Base {\r\n  /* id */ code: string;\r\n}\r\n",
	})
	_, in, err := LoadService(dir)
	if err != nil {
		t.Fatal(err)
	}
	at := func(file string, line, col int) verify.SourceLocation {
		return verify.SourceLocation{File: filepath.ToSlash(filepath.Join(dir, "src", file+".schema.ts")), Line: line, Col: col}
	}
	for path, want := range map[string]verify.SourceLocation{
		"Base":          at("z", 1, 1),
		"Base.code":     at("z", 2, 12),
		"Item":          at("a", 5, 1),
		"Item.code":     at("z", 2, 12),
		"Item.title":    at("a", 7, 3),
		"Envelope":      at("a", 9, 1),
		"Envelope.item": at("a", 10, 3),
		"State":         at("a", 12, 1),
		"State.Ready":   at("a", 13, 3),
		"Catalog":       at("a", 15, 1),
		"Catalog.list":  at("a", 17, 3),
		"Account":       at("a", 20, 1),
	} {
		if got := in.Locations[path]; got != want {
			t.Errorf("location of %s = %+v, want %+v", path, got, want)
		}
	}
}

// The verifier sees each authored token even though the IR of a generated
// set has no methods and ordinary sets collapse repeated decorators.
func TestOperationClassDiagnosticLocations(t *testing.T) {
	dir := decoratorTestService(t, "API", map[string]string{
		"src/a.schema.ts": `import { Authenticated, HttpMethod, auth, behaviorOperations, rest } from "@superschematic/api";
declare abstract class Item { id: string }
@behaviorOperations(Item)
export class Items extends Authenticated {
  note: string;
  count(): number { return 0; }
}
@auth
@auth
export class Catalog {
  @rest(HttpMethod.GET, "items")
  list(): string[] { return []; }
}
`,
	})
	_, _, err := LoadService(dir)
	var diagnostics SchemaErrorList
	if !errors.As(err, &diagnostics) {
		t.Fatalf("LoadService = %v, want positioned diagnostics", err)
	}
	want := []struct {
		line, col int
		text      string
	}{
		{4, 28, "does not extend Authenticated"},
		{5, 3, "class has no members"},
		{6, 3, "class has no members"},
		{8, 1, "@auth on a class"},
		{9, 1, "@auth on a class"},
	}
	if len(diagnostics) != len(want) {
		t.Fatalf("got %d diagnostics, want %d: %v", len(diagnostics), len(want), err)
	}
	for i, w := range want {
		d := diagnostics[i]
		if filepath.Base(d.File) != "a.schema.ts" || d.Line != w.line || d.Col != w.col || !strings.Contains(d.Msg, w.text) {
			t.Errorf("diagnostic %d = %v, want %d:%d with %q", i, d, w.line, w.col, w.text)
		}
	}
}
