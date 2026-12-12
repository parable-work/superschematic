package topcoat

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// hostileLabel is schema text (a title, a label, a description, a field's
// wire name) that ends a Rust literal or comment early when it is written
// as it is.
const hostileLabel = "q\" bs\\ cr\rcompile_error!(\"cr\"); lf\ncompile_error!(\"lf\"); tab\t ls  ps  close*/ tick` ${x} brace{x} apos' \"\"\" nul\x00 bell\x07 del\x7f rlo‮ end\\"

// TestSchemaTextStaysInItsLiteralOrComment builds, with warnings denied, a
// file holding hostileLabel as the crate's templates write schema text: a
// doc comment (doc, doc4), a string literal (rustString) and a format
// string (rustFormatText, and escapeBraces under rustString as the forms
// write a row's label), and runs it: each literal's value is the text.
func TestSchemaTextStaysInItsLiteralOrComment(t *testing.T) {
	format := rustFormatText
	src := doc(hostileLabel) + "\nstruct Labels {\n    " + doc4(hostileLabel) + "\n    _x: u8,\n}\n\nfn main() {\n    let _ = Labels { _x: 0 }._x;\n" +
		"    let text = " + rustString(hostileLabel) + ";\n" +
		"    assert_eq!(format!(\"" + format(hostileLabel) + "\"), text);\n" +
		"    assert_eq!(format!(" + rustString(escapeBraces(hostileLabel)+" {}") + ", 1), format!(\"{text} 1\"));\n" +
		"    assert_eq!(text.as_bytes(), " + byteArray(hostileLabel) + ");\n}\n"
	for i, line := range strings.Split(src, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "compile_error!") {
			t.Errorf("line %d: text left its comment: %q", i+1, line)
		}
	}
	rustc, err := exec.LookPath("rustc")
	if err != nil {
		t.Skip("rustc not available")
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "labels.rs")
	if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "labels")
	if out, err := exec.Command(rustc, "--edition", "2021", "-D", "warnings", "-o", binary, file).CombinedOutput(); err != nil {
		t.Fatalf("rustc refused the schema text: %v\n%s\n%s", err, out, src)
	}
	if out, err := exec.Command(binary).CombinedOutput(); err != nil {
		t.Fatalf("the schema text has another value: %v\n%s", err, out)
	}
}

// byteArray is s's bytes as a Rust array expression.
func byteArray(s string) string {
	var b strings.Builder
	b.WriteString("&[")
	for i, c := range []byte(s) {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(strconv.Itoa(int(c)))
	}
	b.WriteString("]")
	return b.String()
}
