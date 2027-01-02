// Command behaviorconfigtypes writes the core behaviors' config schemas as
// Go structs and TypeScript types in the @superschematic/schema package:
//
//	internal/behaviorconfig/types_generated.go
//	packages/schema/src/behavior-config-schemas.ts
//
// Each <Name>ConfigSchema is the behavior's configSchema from
// registry/behaviors/<name>.behavior.json as behaviortypes.TSRenderer
// writes it, readonly as the authoring types are. BehaviorConfigSchemas
// includes the behaviors only a table composes. Its base interface lists
// just the behaviors a General schema composes.
//
// The schema and db packages' behavior-config.typecheck.ts files check
// their hand-written authoring types against these schemas. They allow
// narrower forms such as the names of fields on a particular table.
//
// Run from the repository root: go run ./internal/tools/behaviorconfigtypes
// With -check the command exits 1 when a committed file differs from what
// it would write, which is how CI keeps both in step with the declarations.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/verify"
	"github.com/parable-work/superschematic/registry"
)

const outputPath = "packages/schema/src/behavior-config-schemas.ts"

func main() {
	check := flag.Bool("check", false, "exit 1 when a committed file differs from the generated one")
	flag.Parse()

	root, err := os.Getwd()
	if err != nil {
		fail(err)
	}
	for _, target := range outputs {
		out, err := target.render()
		if err != nil {
			fail(err)
		}
		path := filepath.Join(root, target.path)
		if *check {
			have, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(have, out) {
				fmt.Fprintf(os.Stderr, "%s is out of date; run: go run ./internal/tools/behaviorconfigtypes\n", target.path)
				os.Exit(1)
			}
			continue
		}
		if err := os.WriteFile(path, out, 0o644); err != nil {
			fail(err)
		}
	}
}

var outputs = []struct {
	path   string
	render func() ([]byte, error)
}{
	{outputPath, render},
	{"internal/behaviorconfig/types_generated.go", renderGo},
}

// configBehaviors lists the core behaviors in registry order.
func configBehaviors() []registry.Behavior {
	var out []registry.Behavior
	for _, b := range registry.New(naming.Naming{}).Behaviors() {
		if b.Extension != "" || verify.IsFoldedBehavior(b.Name) {
			continue
		}
		out = append(out, b)
	}
	return out
}

// render returns the file's content.
func render() ([]byte, error) {
	behaviors := configBehaviors()
	r := behaviortypes.TSRenderer{Readonly: true}
	var types, general, tableOnly strings.Builder
	for _, b := range behaviors {
		rendered := "undefined"
		if len(b.ConfigSchema) > 0 {
			decoder := json.NewDecoder(bytes.NewReader(b.ConfigSchema))
			decoder.UseNumber()
			var schema any
			if err := decoder.Decode(&schema); err != nil {
				return nil, fmt.Errorf("behavior %s: configSchema: %w", b.Name, err)
			}
			rendered = r.Render(schema, "")
		}
		fmt.Fprintf(&types, "\n/** %s configSchema. */\nexport type %sConfigSchema = %s;\n", possessive(b.Name), b.Name, rendered)

		members := &general
		if !registry.GeneralSchemaComposes(b) {
			members = &tableOnly
		}
		fmt.Fprintf(members, "  %s: %sConfigSchema;\n", behaviortypes.TSPropertyKey(b.Name), b.Name)
	}

	var b strings.Builder
	b.WriteString(`// @generated; do not edit
// Each core behavior's configSchema from registry/behaviors, including
// table-only behaviors. The schema and db packages check their authoring
// types against these in behavior-config.typecheck.ts.
// Regenerate with:
//   go run ./internal/tools/behaviorconfigtypes
`)
	if r.UsesJSONObject {
		b.WriteString("\n/** A JSON object whose members the schema does not name. */\n")
		fmt.Fprintf(&b, "export type %s = { readonly [key: string]: unknown };\n", behaviortypes.JSONObjectType)
	}
	b.WriteString(types.String())
	b.WriteString("\n/** Config schemas for behaviors a General schema composes. */\nexport interface GeneralBehaviorConfigSchemas {\n")
	b.WriteString(general.String())
	b.WriteString("}\n\n/** All core config schemas, including table-only behaviors. */\nexport interface BehaviorConfigSchemas extends GeneralBehaviorConfigSchemas {\n")
	b.WriteString(tableOnly.String())
	b.WriteString("}\n")
	return []byte(b.String()), nil
}

// possessive writes a name's possessive: Comments', Workflow's.
func possessive(name string) string {
	if strings.HasSuffix(name, "s") {
		return name + "'"
	}
	return name + "'s"
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
