package tsreader

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/registry"
)

// Imported refinements keep their own scope. Here the private alias C in
// the shared module and the class's parameter C are distinct declarations.
func TestBehaviorSchemaImportsAndInheritance(t *testing.T) {
	dir := writeBehaviorClasses(t, map[string]string{
		"shared.ts": `
import type { JsonSchema as Refine, Names } from "@superschematic/db";
type C = Refine<string, { minLength: 1 }>;
export type Field = Names<C, "field">;
export type Label = C;
`,
		"exports.ts": `export type { Field as Column, Label } from "./shared";`,
		"review.behavior.ts": `
import { declaresBehavior } from "@superschematic/db";
import type { Column as Field, Label } from "./exports";

interface Root {
  /** The original field. */
  source: Field;
  note?: Label;
}
interface Left extends Root { next: Field; }
interface Right extends Root { previous: Field; }
interface Config extends Left, Right { target: Field; }

interface Item {
  title?: Label;
  active: boolean;
}
interface Result extends Item {
  /** The public title. */
  title: Label;
  changed?: boolean;
}

/** A review. */
@declaresBehavior()
export abstract class Review<C extends Config> {
  /** Reads a review. */
  abstract read(): Result;
}
`,
	})
	classes, err := ReadBehaviorClasses(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(classes) != 1 {
		t.Fatalf("read %d classes, want 1", len(classes))
	}
	decl := classes[0].Declaration
	want := `{"additionalProperties":false,"properties":{"next":{"minLength":1,"type":"string"},"note":{"minLength":1,"type":"string"},"previous":{"minLength":1,"type":"string"},"source":{"description":"The original field.","minLength":1,"type":"string"},"target":{"minLength":1,"type":"string"}},"required":["source","next","previous","target"],"type":"object"}`
	if got := string(decl.ConfigSchema); got != want {
		t.Errorf("config = %s, want %s", got, want)
	}
	var refs []registry.BehaviorReference
	for _, path := range []string{"source", "next", "previous", "target"} {
		refs = append(refs, registry.BehaviorReference{Path: path, Kind: registry.ReferenceField})
	}
	if !slices.Equal(decl.References, refs) {
		t.Errorf("references = %+v, want %+v", decl.References, refs)
	}
	if len(decl.Operations) != 1 {
		t.Fatalf("read %d operations, want 1", len(decl.Operations))
	}
	want = `{"additionalProperties":false,"properties":{"active":{"type":"boolean"},"changed":{"type":"boolean"},"title":{"description":"The public title.","minLength":1,"type":"string"}},"required":["title","active"],"type":"object"}`
	if got := string(decl.Operations[0].ResultSchema); got != want {
		t.Errorf("result = %s, want %s", got, want)
	}
}

func TestBehaviorSchemaInvalidBases(t *testing.T) {
	for _, tc := range []struct {
		name, shared, declarations, file string
		line                             int
		want                             string
	}{
		{"imported base", `export interface Base { field: string }`,
			"import type { Base } from './shared';\ninterface Config extends Base {}",
			"sample.behavior.ts", 3, "interface declared in the same file"},
		{"alias base", "", "type Base = { field: string };\ninterface Config extends Base {}",
			"sample.behavior.ts", 3, "interface declared in the same file"},
		{"generic base", "", "interface Base<T> { field: T }\ninterface Config extends Base<string> {}",
			"sample.behavior.ts", 3, "interface Base of a behavior's schema takes no type parameter"},
		{"generic config", "", "interface Template<T> { field: T }\ntype Config = Template<string>;",
			"sample.behavior.ts", 3, "interface Template of a behavior's schema takes no type parameter"},
		{"inherited method", "", "interface Base {\n  read(): string;\n}\ninterface Config extends Base {}",
			"sample.behavior.ts", 3, "a property or an index signature"},
		{"computed property", "", "interface Config { ['key']: string }",
			"sample.behavior.ts", 2, "needs an identifier, string or numeric literal"},
		{"computed inherited property", "", "interface Base { ['key']: string }\ninterface Config extends Base {}",
			"sample.behavior.ts", 2, "needs an identifier, string or numeric literal"},
		{"cycle", "export interface Config extends Base {}\ninterface Base extends Config {}",
			`import type { Config } from "./shared";`,
			"shared.ts", 2, "interface Config of a behavior's schema extends itself"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeBehaviorClasses(t, map[string]string{
				"shared.ts": tc.shared,
				"sample.behavior.ts": `import { declaresBehavior } from "@superschematic/db";
` + tc.declarations + `
/** A sample. */
@declaresBehavior()
export abstract class Sample<C extends Config> {}
`,
			})
			_, err := ReadBehaviorClasses(dir, nil)
			errs, ok := err.(SchemaErrorList)
			if !ok || len(errs) != 1 || filepath.Base(errs[0].File) != tc.file || errs[0].Line != tc.line || errs[0].Col < 1 || !strings.Contains(errs[0].Msg, tc.want) {
				t.Fatalf("error %v, want %s:%d containing %q", err, tc.file, tc.line, tc.want)
			}
		})
	}
}
