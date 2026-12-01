package tsreader

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// queryConstantFiles are a DB service whose report's SQL is built from
// string constants (D95): a nested template of constants in a file the
// schema file imports, a quoted constant there too, and one of the schema
// file's own.
func queryConstantFiles(sql string, extra map[string]string) map[string]string {
	files := map[string]string{
		"src/filters.ts": "const RANGE = `li.\"date\" BETWEEN :start AND :end`;\n" +
			"export const FILTER = `${RANGE}\n  AND li.amount > 0`;\n" +
			"export const LIVE = 'li.removed_at IS NULL';\n",
		"src/reports.schema.ts": `import { query } from "@superschematic/db";
import { FILTER, LIVE } from "./filters";

const FROM = "FROM line_item li";

export abstract class TotalsParams {
  start: string;
  end: string;
}

export abstract class TotalsRow {
  total: number;
}

@query<TotalsParams, TotalsRow>({
  sql: ` + sql + `,
})
export abstract class Totals {}
`,
	}
	for name, text := range extra {
		files[name] = text
	}
	return files
}

// TestQuerySQLInterpolatesStringConstants: a template literal's ${...} is
// a string constant, read through its const's initializer, in the file or
// one it imports, a template of constants among them; the SQL is the text
// with each in place, which the lock hashes (D95). A const naming such a
// template is SQL too.
func TestQuerySQLInterpolatesStringConstants(t *testing.T) {
	want := "SELECT SUM(li.amount) AS total FROM line_item li WHERE li.\"date\" BETWEEN :start AND :end\n  AND li.amount > 0 AND li.removed_at IS NULL"
	for name, sql := range map[string]string{
		"a template":     "`SELECT SUM(li.amount) AS total ${FROM} WHERE ${FILTER} AND ${LIVE}`",
		"a const of one": "TOTALS",
	} {
		t.Run(name, func(t *testing.T) {
			dir := decoratorTestService(t, "DB", queryConstantFiles(sql, map[string]string{
				"src/totals.ts": "import { FILTER, LIVE } from \"./filters\";\nconst FROM = \"FROM line_item li\";\n" +
					"export const TOTALS = `SELECT SUM(li.amount) AS total ${FROM} WHERE ${FILTER} AND ${LIVE}`;\n",
			}))
			if name == "a const of one" {
				writeServiceFile(t, dir, "src/reports.schema.ts", func(text string) string {
					return strings.Replace(text, "import { FILTER, LIVE } from \"./filters\";", "import { TOTALS } from \"./totals\";", 1)
				})
			}
			schema, _, err := LoadService(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := schema.Types["Totals"].Query.SQL; got != want {
				t.Fatalf("sql = %q\nwant %q", got, want)
			}
		})
	}
}

// TestQuerySQLInterpolatesNumberConstants: a template literal's ${...} also
// accepts finite numeric constants (positive integers, negative integers, -0
// normalized to "0", decimals, imported constants, nested templates combining
// strings and numbers, and numeric enum members), uniformly across @query and
// @rawSql (#672).
func TestQuerySQLInterpolatesNumberConstants(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sql   string
		extra string
		files map[string]string
		want  string
	}{
		{
			name:  "positive integer const",
			sql:   "`SELECT 1 AS total LIMIT ${LIMIT}`",
			extra: "const LIMIT = 10;\n",
			want:  "SELECT 1 AS total LIMIT 10",
		},
		{
			name:  "negative integer and decimal consts",
			sql:   "`SELECT ${OFFSET} AS total WHERE amount > ${RATE} AND delta > ${DELTA}`",
			extra: "const OFFSET = -5;\nconst RATE = 0.25;\nconst DELTA = -12.5;\n",
			want:  "SELECT -5 AS total WHERE amount > 0.25 AND delta > -12.5",
		},
		{
			name:  "negative zero normalizes to 0",
			sql:   "`SELECT ${ZERO} AS total`",
			extra: "const ZERO = -0;\n",
			want:  "SELECT 0 AS total",
		},
		{
			name:  "imported numeric constant and mixed template",
			sql:   "`SELECT SUM(li.amount) AS total ${FROM} WHERE ${PAGED_FILTER} OFFSET ${OFFSET}`",
			extra: "import { OFFSET, PAGED_FILTER } from \"./limits\";\n",
			files: map[string]string{
				"src/limits.ts": "import { LIVE } from \"./filters\";\n" +
					"const PAGE_LIMIT = 25;\n" +
					"export const OFFSET = 100;\n" +
					"export const PAGED_FILTER = `${LIVE} LIMIT ${PAGE_LIMIT}`;\n",
			},
			want: "SELECT SUM(li.amount) AS total FROM line_item li WHERE li.removed_at IS NULL LIMIT 25 OFFSET 100",
		},
		{
			name:  "numeric enum member",
			sql:   "`SELECT 1 AS total LIMIT ${Limits.Default}`",
			extra: "enum Limits { Default = 50 }\n",
			want:  "SELECT 1 AS total LIMIT 50",
		},
		{
			name:  "const of template interpolating number",
			sql:   "LIMITED",
			extra: "const LIMIT = 10;\nconst LIMITED = `SELECT 1 AS total LIMIT ${LIMIT}`;\n",
			want:  "SELECT 1 AS total LIMIT 10",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := decoratorTestService(t, "DB", queryConstantFiles(tc.sql, tc.files))
			if tc.extra != "" {
				writeServiceFile(t, dir, "src/reports.schema.ts", func(text string) string {
					return strings.Replace(text, "const FROM", tc.extra+"const FROM", 1)
				})
			}
			schema, _, err := LoadService(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := schema.Types["Totals"].Query.SQL; got != tc.want {
				t.Fatalf("sql = %q\nwant %q", got, tc.want)
			}
		})
	}

	t.Run("rawSql template literal", func(t *testing.T) {
		dir := decoratorTestService(t, "DB", map[string]string{
			"src/view.schema.ts": `import { rawSql } from "@superschematic/db";

const MAX_ROWS = 100;

@rawSql({
  id: "recent_lines",
  up: ` + "`CREATE OR REPLACE VIEW recent_lines AS SELECT 1 LIMIT ${MAX_ROWS}`" + `,
})
export abstract class LineItem {
  id: string;
}
`,
		})
		schema, _, err := LoadService(dir)
		if err != nil {
			t.Fatal(err)
		}
		raw := schema.Types["LineItem"].RawSQL
		if len(raw) != 1 || raw[0].Up != "CREATE OR REPLACE VIEW recent_lines AS SELECT 1 LIMIT 100" {
			t.Fatalf("rawSql = %+v", raw)
		}
	})
}

// TestEvaluateTemplateNumberNonFinite: formatTemplateNumber formats finite
// floats cleanly, normalizes -0 to "0", and refuses NaN and +/-Infinity.
func TestEvaluateTemplateNumberNonFinite(t *testing.T) {
	for _, tc := range []struct {
		name string
		val  float64
		want string
		ok   bool
	}{
		{name: "positive int", val: 10, want: "10", ok: true},
		{name: "negative int", val: -5, want: "-5", ok: true},
		{name: "zero", val: 0, want: "0", ok: true},
		{name: "negative zero", val: math.Copysign(0, -1), want: "0", ok: true},
		{name: "decimal", val: 0.25, want: "0.25", ok: true},
		{name: "large int no exponent", val: 1000000, want: "1000000", ok: true},
		{name: "NaN", val: math.NaN(), ok: false},
		{name: "+Inf", val: math.Inf(1), ok: false},
		{name: "-Inf", val: math.Inf(-1), ok: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := formatTemplateNumber(tc.val)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("formatTemplateNumber(%v) = (%q, %v), want (%q, %v)", tc.val, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// TestQuerySQLRefusesWhatIsNotAConstant: a ${...} that is not a string or
// finite number constant fails the load where it is written, saying what one
// may be: let, var, a call, a boolean, null, an object, an array, a class,
// non-finite numbers, and binary expressions.
func TestQuerySQLRefusesWhatIsNotAConstant(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sql   string
		extra string
		want  string
	}{
		{
			name:  "a let",
			sql:   "`SELECT 1 AS total ${WHERE}`",
			extra: "let WHERE = \"WHERE true\";\n",
			want:  `reports.schema.ts:17:29: ${WHERE} does not evaluate statically ("WHERE" is declared with let; the static walk reads a const's initializer, which no assignment changes: declare it const); a template literal's ${...} names a string or number constant: a const declared with a string, a finite number, or a template literal of such constants, in this file or one it imports`,
		},
		{
			name:  "a var",
			sql:   "`SELECT 1 AS total ${WHERE}`",
			extra: "var WHERE = \"WHERE true\";\n",
			want:  `reports.schema.ts:17:29: ${WHERE} does not evaluate statically ("WHERE" is declared with var; the static walk reads a const's initializer, which no assignment changes: declare it const); a template literal's ${...} names a string or number constant`,
		},
		{
			name:  "a call",
			sql:   "`SELECT 1 AS total ${where()}`",
			extra: "function where(): string { return \"WHERE true\"; }\n",
			want:  `reports.schema.ts:17:29: ${where()} does not evaluate statically (function calls are not statically evaluable (only service({...}) sentinels are)); a template literal's ${...} names a string or number constant`,
		},
		{
			name:  "a boolean",
			sql:   "`SELECT 1 AS total WHERE ${FLAG}`",
			extra: "const FLAG = true;\n",
			want:  `reports.schema.ts:17:35: ${FLAG} is a boolean, not a string or number; a template literal's ${...} names a string or number constant`,
		},
		{
			name:  "null",
			sql:   "`SELECT 1 AS total WHERE ${NONE}`",
			extra: "const NONE = null;\n",
			want:  `reports.schema.ts:17:35: ${NONE} is null, not a string or number; a template literal's ${...} names a string or number constant`,
		},
		{
			name:  "an object",
			sql:   "`SELECT 1 AS total ${OBJ}`",
			extra: "const OBJ = { limit: 10 };\n",
			want:  `reports.schema.ts:17:29: ${OBJ} is an object, not a string or number; a template literal's ${...} names a string or number constant`,
		},
		{
			name:  "an array",
			sql:   "`SELECT 1 AS total ${ARR}`",
			extra: "const ARR = [1, 2];\n",
			want:  `reports.schema.ts:17:29: ${ARR} is an array, not a string or number; a template literal's ${...} names a string or number constant`,
		},
		{
			name: "a class",
			sql:  "`SELECT 1 AS total ${TotalsRow}`",
			want: `reports.schema.ts:16:29: ${TotalsRow} is a class, not a string or number; a template literal's ${...} names a string or number constant`,
		},
		{
			name:  "non-finite Infinity enum member",
			sql:   "`SELECT 1 AS total LIMIT ${Bad.Inf}`",
			extra: "enum Bad { Inf = 1 / 0 }\n",
			want:  `reports.schema.ts:17:35: ${Bad.Inf} is not a finite number; a template literal's ${...} names a string or number constant`,
		},
		{
			name:  "non-finite -Infinity enum member",
			sql:   "`SELECT 1 AS total LIMIT ${Bad.NegInf}`",
			extra: "enum Bad { NegInf = -1 / 0 }\n",
			want:  `reports.schema.ts:17:35: ${Bad.NegInf} is not a finite number; a template literal's ${...} names a string or number constant`,
		},
		{
			name:  "non-finite NaN enum member",
			sql:   "`SELECT 1 AS total LIMIT ${Bad.Nan}`",
			extra: "enum Bad { Nan = 0 / 0 }\n",
			want:  `reports.schema.ts:17:35: ${Bad.Nan} is not a finite number; a template literal's ${...} names a string or number constant`,
		},
		{
			name: "strings joined with +",
			sql:  "\"SELECT 1 AS total \" + FROM",
			want: "reports.schema.ts:16:8: argument must be a literal; join strings with a template literal whose ${...} are string or number constants, as `${FILTER} AND x`, not with an operator",
		},
		{
			name:  "binary expression in template",
			sql:   "`SELECT 1 AS total LIMIT ${LIMIT + 1}`",
			extra: "const LIMIT = 10;\n",
			want:  "reports.schema.ts:17:35: ${LIMIT + 1} does not evaluate statically (argument must be a literal; join strings with a template literal whose ${...} are string or number constants",
		},
		{
			name:  "a constant whose own ${...} is not one, located where it is",
			sql:   "`SELECT 1 AS total ${BROKEN}`",
			extra: "import { BROKEN } from \"./broken\";\n",
			want:  `src/broken.ts:2:32: ${ENABLED} is a boolean, not a string or number`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := decoratorTestService(t, "DB", queryConstantFiles(tc.sql, map[string]string{
				"src/broken.ts": "const ENABLED = true;\nexport const BROKEN = `WHERE ${ENABLED}`;\n",
			}))
			if tc.extra != "" {
				writeServiceFile(t, dir, "src/reports.schema.ts", func(text string) string {
					return strings.Replace(text, "const FROM", tc.extra+"const FROM", 1)
				})
			}
			_, _, err := LoadService(dir)
			if err == nil {
				t.Fatal("the service loaded")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v\nwant it to contain %q", err, tc.want)
			}
		})
	}
}

// writeServiceFile rewrites the file rel of the service at dir through
// edit.
func writeServiceFile(t *testing.T, dir, rel string, edit func(string) string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(rel))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(edit(string(data))), 0o644); err != nil {
		t.Fatal(err)
	}
}
