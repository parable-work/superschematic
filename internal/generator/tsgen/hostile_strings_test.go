package tsgen

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// hostileText holds every character a schema's free text can carry that
// ends or changes a TypeScript string literal, template literal or comment
// written without escaping: quotes, a backslash, line terminators (U+2028
// and U+2029 among them), a tab, the close of a block comment, a backquote
// and a substitution, and a Python docstring's quotes.
const hostileText = "q\" b\\ n\n r\r t\t ls\u2028 ps\u2029 c*/ bt` sub${x} s' py\"\"\" end"

// hostileWireValues are the wire values of HostileEnum's members (#1223):
// one per character that ends a literal, and one with all of them.
var hostileWireValues = []string{`a"b`, `a\b`, "a\nb", "a\rb", "a\tb", "a\u2028b", "a\u2029b", "a*/b", "a`b", "a${b}", "a'b", `a"""b`, hostileText}

// hostileSchema declares HostileEnum, whose members' wire values and docs
// are hostileWireValues and hostileText, and HostileNote, a type whose
// field's doc, default and pattern hold hostile text.
func hostileSchema() *ir.Schema {
	schema := ir.NewSchema("hostile-strings", ir.SchemaKindGeneral)
	values := make([]ir.EnumValueDef, len(hostileWireValues))
	for i, wire := range hostileWireValues {
		values[i] = ir.EnumValueDef{Name: "M" + string(rune('A'+i)), SerializedAs: wire, Description: hostileText}
	}
	schema.Enums["HostileEnum"] = &ir.EnumDef{Name: "HostileEnum", Description: hostileText, Values: values}
	note := hostileText
	schema.Types["HostileNote"] = &ir.TypeDef{Name: "HostileNote", Role: ir.RoleEmbeddedStruct, Description: hostileText, Fields: []*ir.FieldDef{
		{Name: "kind", TypeRef: ir.TypeRef{Name: "HostileEnum"}, Required: true, Description: hostileText},
		{Name: "note", TypeRef: ir.TypeRef{Name: "string"}, Description: hostileText, Default: &note, ValueRules: ir.ValueRules{ValidatePattern: "^[\"'`\\\\]*(\\*/|\\$\\{)?$"}},
	}}
	return schema
}

// enumMemberLiteral matches a member of a generated TypeScript enum and
// its value's literal.
var enumMemberLiteral = regexp.MustCompile(`(?m)^  (M[A-Z]) = (.*),$`)

// TestHostileEnumWireValuesAreEscaped: an enum member's wire value is a
// string literal of types/enums.ts that reads back to the value, whatever
// it holds (#1223), and the docs holding hostile text stay in their
// comments: the package type-checks.
func TestHostileEnumWireValuesAreEscaped(t *testing.T) {
	read, _ := writePackage(t, hostileSchema(), "hostile-strings", nil, naming.Naming{})
	enums := read("types/enums.ts")
	matches := enumMemberLiteral.FindAllStringSubmatch(enums, -1)
	if len(matches) != len(hostileWireValues) {
		t.Fatalf("types/enums.ts declares %d members, want %d:\n%s", len(matches), len(hostileWireValues), enums)
	}
	for i, m := range matches {
		var got string
		if err := json.Unmarshal([]byte(m[2]), &got); err != nil {
			t.Errorf("member %s's literal %s does not read as a string: %v", m[1], m[2], err)
			continue
		}
		if got != hostileWireValues[i] {
			t.Errorf("member %s reads %q, want %q", m[1], got, hostileWireValues[i])
		}
		for _, raw := range []string{"\n", "\r", "\u2028", "\u2029"} {
			if strings.Contains(m[2], raw) {
				t.Errorf("member %s's literal holds a raw line terminator %q: %s", m[1], raw, m[2])
			}
		}
	}
	for _, file := range []string{"types/enums.ts", "types/types.ts"} {
		for _, line := range strings.Split(read(file), "\n") {
			trimmed := strings.TrimSpace(line)
			if (strings.HasPrefix(trimmed, "/**") || strings.HasPrefix(trimmed, "*")) && strings.Contains(trimmed, "c*/ bt") {
				t.Errorf("%s holds a description's */ unescaped in a comment: %s", file, line)
			}
		}
	}

	if _, err := exec.LookPath("bun"); err != nil {
		requireOrSkipTSTooling(t, "bun not available: "+err.Error())
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{name: "hostile-strings", schema: hostileSchema(), extra: map[string]string{
		"hostile.check.ts": hostileCheck(),
	}}})
	run := exec.Command(bunPath, "run", "./hostile.check.ts")
	run.Dir = filepath.Join(typesRoot, "hostile-strings")
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("hostile.check.ts failed: %v\n%s", err, out)
	}
}

// hostileCheck is a script that checks, in the generated package, that each
// member of HostileEnum holds its wire value, that the validator takes each
// and that HostileNote's default is the hostile text.
func hostileCheck() string {
	want, _ := json.Marshal(hostileWireValues)
	text, _ := json.Marshal(hostileText)
	return `import { HostileEnum, validateHostileEnum } from './index';

const want: string[] = ` + string(want) + `;
const got = Object.values(HostileEnum) as string[];
if (JSON.stringify(got) !== JSON.stringify(want)) {
  throw new Error('HostileEnum holds ' + JSON.stringify(got) + ', want ' + JSON.stringify(want));
}
for (const value of want) {
  const [ok] = validateHostileEnum(value);
  if (!ok) throw new Error('validateHostileEnum refuses ' + JSON.stringify(value));
}
const text: string = ` + string(text) + `;
if (text.length === 0) throw new Error('no text');
`
}
