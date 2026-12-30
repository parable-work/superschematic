package richtext

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func readCases(t *testing.T, name string, into any) {
	t.Helper()
	text, err := os.ReadFile("../../runtime/schema/testdata/richtext/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(text, into); err != nil {
		t.Fatal(err)
	}
}

// TestCheckAnswersTheSharedCases runs the cases the runtimes of every
// language run (#1348).
func TestCheckAnswersTheSharedCases(t *testing.T) {
	var cases []struct {
		Name     string          `json:"name"`
		Spec     json.RawMessage `json:"spec"`
		Value    json.RawMessage `json:"value"`
		Problems []Problem       `json:"problems"`
	}
	readCases(t, "validate.json", &cases)
	if len(cases) < 60 {
		t.Fatalf("read %d cases", len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			spec, err := ParseSpec(tc.Spec)
			if err != nil {
				t.Fatal(err)
			}
			got := Check(tc.Value, spec)
			if len(got) != len(tc.Problems) || len(got) > 0 && !reflect.DeepEqual(got, tc.Problems) {
				t.Errorf("got  %v\nwant %v", got, tc.Problems)
			}
		})
	}
}

func TestDocumentDerivesTheSharedCases(t *testing.T) {
	var cases []struct {
		Name string          `json:"name"`
		Spec json.RawMessage `json:"spec"`
		Doc  Document        `json:"doc"`
		Text string          `json:"text"`
		Refs []Ref           `json:"refs"`
	}
	readCases(t, "derive.json", &cases)
	if len(cases) < 20 {
		t.Fatalf("read %d cases", len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			spec, err := ParseSpec(tc.Spec)
			if err != nil {
				t.Fatal(err)
			}
			if problems := tc.Doc.Check(spec); len(problems) > 0 && tc.Name != "a custom block another field has" {
				t.Errorf("the case is no document of its field: %v", problems)
			}
			if got := tc.Doc.PlainText(); got != tc.Text {
				t.Errorf("text %q, want %q", got, tc.Text)
			}
			if got := tc.Doc.Refs(spec); !reflect.DeepEqual(got, tc.Refs) {
				t.Errorf("refs %v, want %v", got, tc.Refs)
			}
		})
	}
}

// TestCheckRefusesWhatIsNoText holds the check to the bytes a column is
// given: encoding/json reads half a surrogate pair, and a byte that is no
// UTF-8, as U+FFFD, and Postgres takes neither.
func TestCheckRefusesWhatIsNoText(t *testing.T) {
	for text, ok := range map[string]bool{
		`a\ud83d\ude00b`: true, `\\ud800`: true, `\\\ud83d\ude00`: true, `\n\"\u00e9`: true, `\ufffd`: true, "\ufffd": true,
		`a\ud800`: false, `\udc00a`: false, `\ud800\ud800`: false, `\ud800\n12345`: false, `\\\ud800`: false, `\ud83d\ude00\ude00`: false, "a\xff": false,
	} {
		problems := Check([]byte(`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"`+text+`"}]}]}`), nil)
		if want := []Problem{{Code: NotADocument}}; ok && problems != nil || !ok && !reflect.DeepEqual(problems, want) {
			t.Errorf("%q: %v", text, problems)
		}
	}
}

// TestCheckStopsAtTheNodeLimit has a document no case file would hold.
func TestCheckStopsAtTheNodeLimit(t *testing.T) {
	nodes := strings.Repeat(`{"type":"paragraph"},`, MaxNodes)
	if got := Check([]byte(`{"type":"doc","content":[`+strings.TrimSuffix(nodes, ",")+`]}`), nil); len(got) > 0 {
		t.Errorf("a document of %d nodes: %v", MaxNodes, got)
	}
	got := Check([]byte(`{"type":"doc","content":[`+nodes+`{"type":"nope"},{"type":"nope"}]}`), nil)
	if want := []Problem{{Path: "/content/20000", Code: TooLarge}}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	// A table, its column, each row and each cell are a node each.
	row := `,{"type":"tableRow","content":[{"type":"tableCell"}]}`
	table := `{"type":"doc","content":[{"type":"table","content":[{"type":"tableColumn"}` + strings.Repeat(row, MaxNodes/2-1)
	if got := Check([]byte(table+`]}]}`), nil); len(got) > 0 {
		t.Errorf("a table of %d nodes: %v", MaxNodes, got)
	}
	got = Check([]byte(table+row+`]}]}`), nil)
	if want := []Problem{{Path: "/content/0/content/10000", Code: TooLarge}}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestDocumentKeepsWhatWasWritten holds a round trip through JSON, a column
// and the nodes to the same document.
func TestDocumentKeepsWhatWasWritten(t *testing.T) {
	const text = `{"type":"doc","content":[{"type":"Card","attrs":{"b":1e2,"a":"x"}}]}`
	var row struct {
		Body    Document  `json:"body"`
		Summary *Document `json:"summary,omitempty"`
	}
	if err := json.Unmarshal([]byte(`{"body": `+text+`, "summary": null}`), &row); err != nil {
		t.Fatal(err)
	}
	if string(row.Body) != text || row.Summary != nil {
		t.Errorf("read %s and %v", row.Body, row.Summary)
	}
	value, err := row.Body.Value()
	if err != nil {
		t.Fatal(err)
	}
	var back Document
	if err := back.Scan(value); err != nil || string(back) != text {
		t.Errorf("scanned %s, %v", back, err)
	}
	for _, src := range []any{nil, "null", []byte(" null ")} {
		if err := back.Scan(src); err != nil || back != nil {
			t.Errorf("Scan(%v) is %q, %v, want no document", src, back, err)
		}
	}
	if value, err := Document("null").Value(); err != nil || value != nil {
		t.Errorf("a null is written as %v, %v, want SQL NULL", value, err)
	}

	type card struct {
		A string `json:"a"`
	}
	block, err := Block("Card", card{A: "x"})
	if err != nil {
		t.Fatal(err)
	}
	made, err := New(block, Node{Type: "paragraph", Content: []Node{{Type: "text", Text: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"type":"doc","attrs":{"version":1},"content":[{"type":"Card","attrs":{"a":"x"}},{"type":"paragraph","content":[{"type":"text","text":"hi"}]}]}`; string(made) != want {
		t.Errorf("New wrote %s", made)
	}
	root, err := made.Decode()
	if err != nil {
		t.Fatal(err)
	}
	var read card
	if err := root.Content[0].DecodeAttrs(&read); err != nil || read.A != "x" {
		t.Errorf("DecodeAttrs read %+v, %v", read, err)
	}
}

func TestMessagesSayHowManyAreLeft(t *testing.T) {
	got := Messages(append([]Problem{{Code: NotADocument}}, make([]Problem, 24)...))
	if len(got) != 21 || got[0] != "not_a_document" || got[20] != "and 5 more" {
		t.Errorf("got %q", got)
	}
}

// TestFieldKeepsItsSchema: the converter of the rules core reads the JSON
// Schema a generator wrote.
func TestFieldKeepsItsSchema(t *testing.T) {
	const schema = `{"type":"object","x-rich-text":{"blocks":[{"name":"card"}]}}`
	field := NewField("body", schema)
	field.Schema()[0] = 'x'
	if got := string(field.Schema()); got != schema {
		t.Errorf("the schema is %s", got)
	}
}
