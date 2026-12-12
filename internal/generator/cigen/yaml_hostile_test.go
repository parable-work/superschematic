package cigen

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// hostileYAML are values that end, break or reinterpret a YAML scalar if
// written as they are: quotes, a backslash, line breaks, a tab, control
// characters, DEL, a C1 control, a byte-order mark, the line and paragraph
// separators, a comment, a mapping, a flow indicator and a template
// expression (#1223).
var hostileYAML = []string{
	`it's "quoted" \ here`,
	"line\nbreak",
	"carriage\rreturn",
	"tab\there",
	"nul\x00 bell\x07 esc\x1b del\x7f",
	"c1\u0085 bom\ufeff",
	"ls\u2028 ps\u2029",
	"a # comment",
	"key: value",
	"[flow, list]",
	"${{ secrets.TOKEN }}",
}

// TestScalarReadsBackAsItself: every value scalar writes reads back from
// YAML as itself.
func TestScalarReadsBackAsItself(t *testing.T) {
	for _, in := range hostileYAML {
		var got map[string]string
		doc := "k: " + scalar(in) + "\n"
		if err := yaml.Unmarshal([]byte(doc), &got); err != nil {
			t.Errorf("scalar(%q) = %s, which is no YAML: %v", in, scalar(in), err)
			continue
		}
		if got["k"] != in {
			t.Errorf("scalar(%q) = %s, which reads back as %q", in, scalar(in), got["k"])
		}
	}
}

// TestStepRunReadsBackAsItself: a step's run reads back as itself, with
// the line break a literal block ends with when it is written as one, and
// a run the block would not hold as it is, as a line with a carriage
// return or a first line that starts with a space, is double-quoted.
func TestStepRunReadsBackAsItself(t *testing.T) {
	for _, run := range []string{
		"echo one\necho two",
		"echo 'a # b'\necho \"$X\"",
		"echo one\recho two\necho three",
		"  indented\necho two",
		"echo ls\u2028\necho two",
		"echo nul\x01\necho two",
	} {
		w := &yamlWriter{}
		w.line(0, "steps:")
		step{name: "run", run: run}.write(w)
		var got struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		}
		if err := yaml.Unmarshal(w.bytes(), &got); err != nil {
			t.Errorf("a step running %q is no YAML: %v\n%s", run, err, w.bytes())
			continue
		}
		want := run
		if strings.Contains(string(w.bytes()), "run: |") {
			want += "\n"
		}
		if len(got.Steps) != 1 || got.Steps[0].Run != want {
			t.Errorf("a step running %q reads back as %+v:\n%s", run, got.Steps, w.bytes())
		}
	}
}
