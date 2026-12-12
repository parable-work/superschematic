package rustutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// hostile is text that ends a Rust literal or comment early when it is
// written as it is: quotes, backslashes, every line break, a tab, the line
// and paragraph separators, a block comment's close and open, a backtick,
// ${, an apostrophe, three quotes, braces, "#, NUL, BEL, DEL and the
// codepoints that change the direction text flows, which rustc refuses
// unescaped in a literal or a comment.
const hostile = "q\" bs\\ cr\rcompile_error!(\"cr\"); crlf\r\ncompile_error!(\"crlf\"); lf\ncompile_error!(\"lf\"); tab\t ls  ps  close*/ open/* tick` dollar${x} apos' triple\"\"\" brace{x}{} {{}} hash\"# \"## nul\x00 bell\x07 del\x7f lre‪ rlo‮ lri⁦ pdi⁩ trailing\\"

func TestEscapeHelpers(t *testing.T) {
	if got := Escape(`a"b`); got != `a\"b` {
		t.Errorf("Escape = %s", got)
	}
	if got := EscapeFormat(`{x} "q"`); got != `{{x}} \"q\"` {
		t.Errorf("EscapeFormat = %s", got)
	}
	if got := Quote("rlo‮"); got != `"rlo\u{202e}"` {
		t.Errorf("Quote of an override = %s", got)
	}
	if got := RawString(`a"#b`); got != `r##"a"#b"##` {
		t.Errorf("RawString = %s", got)
	}
	if got := RawStringHashes(`{"k":1}`, 3); got != `r###"{"k":1}"###` {
		t.Errorf("RawStringHashes = %s", got)
	}
	if got := RawString("cr\r"); got != `"cr\r"` {
		t.Errorf("RawString of a carriage return = %s, want the quoted literal", got)
	}
	for _, plain := range []string{"plain text", "multi\nline", "*/ and /* stay"} {
		if got := DocText(plain); got != plain {
			t.Errorf("DocText(%q) = %q, want it unchanged", plain, got)
		}
	}
	if got := DocText("a\r\nb\rc‮d"); got != "a\nb\nc\\u{202e}d" {
		t.Errorf("DocText = %q", got)
	}
	if got := DocLine("a\r\nb\nc"); got != "a b c" {
		t.Errorf("DocLine = %q", got)
	}
}

// TestEscapedHostileTextCompiles builds, with warnings denied, a crate that
// holds hostile in a string literal (Quote, Escape), a raw string
// (RawString), a format string (EscapeFormat) and doc and line comments
// (DocText, DocLine, SplitLines), and runs it: each literal's value is
// hostile and no text left its comment.
func TestEscapedHostileTextCompiles(t *testing.T) {
	rustc, err := exec.LookPath("rustc")
	if err != nil {
		t.Skip("rustc not available")
	}
	var src strings.Builder
	src.WriteString("#![deny(warnings)]\n")
	for _, line := range SplitLines(hostile) {
		src.WriteString("/// " + line + "\n")
	}
	src.WriteString("fn main() {\n")
	src.WriteString("    // " + DocLine(hostile) + "\n")
	src.WriteString("    let quoted: &str = " + Quote(hostile) + ";\n")
	src.WriteString("    let escaped: &str = \"" + Escape(hostile) + "\";\n")
	src.WriteString("    let raw: &str = " + RawString(hostile) + ";\n")
	src.WriteString("    let raw_plain: &str = " + RawString("a \"# \\d \"## b") + ";\n")
	src.WriteString("    let formatted = format!(\"" + EscapeFormat(hostile) + "{}\", \"\");\n")
	src.WriteString("    assert_eq!(quoted, " + Quote(hostile) + ");\n")
	src.WriteString("    assert_eq!(escaped, quoted);\n")
	src.WriteString("    assert_eq!(raw, quoted);\n")
	src.WriteString("    assert_eq!(formatted, quoted);\n")
	src.WriteString("    assert_eq!(raw_plain, \"a \\\"# \\\\d \\\"## b\");\n")
	// The bytes of hostile, which no escape of this test wrote.
	src.WriteString("    assert_eq!(quoted.as_bytes(), &[")
	for i, b := range []byte(hostile) {
		if i > 0 {
			src.WriteString(", ")
		}
		src.WriteString(strconv.Itoa(int(b)))
	}
	src.WriteString("]);\n}\n")
	for i, line := range strings.Split(src.String(), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "compile_error!") {
			t.Errorf("line %d: text left its comment: %q", i+1, line)
		}
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "hostile.rs")
	if err := os.WriteFile(file, []byte(src.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "hostile")
	if out, err := exec.Command(rustc, "--edition", "2021", "-o", binary, file).CombinedOutput(); err != nil {
		t.Fatalf("rustc refused the escaped text: %v\n%s\n%s", err, out, src.String())
	}
	if out, err := exec.Command(binary).CombinedOutput(); err != nil {
		t.Fatalf("the escaped text has another value: %v\n%s", err, out)
	}
}
