package importer

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"
)

// parityPath holds the files the three runtimes read alike.
const parityPath = "../../testdata/import_files_parity.json"

func TestFileReaderParity(t *testing.T) {
	raw, err := os.ReadFile(parityPath)
	if err != nil {
		t.Fatal(err)
	}
	type refusal struct{ Validator, Message string }
	var corpus struct {
		Limits fileLimits
		Files  []struct {
			Name, Format string
			Text         string
			Base64       *string
			Limits       *fileLimits
			Columns      []string
			Records      []json.RawMessage
			Refused      *refusal
		}
	}
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatal(err)
	}
	if len(corpus.Files) == 0 {
		t.Fatal("the corpus holds no file")
	}
	for _, file := range corpus.Files {
		for _, size := range []int{1, 3, 1 << 16} {
			t.Run(fmt.Sprintf("%s, %d bytes at a time", file.Name, size), func(t *testing.T) {
				text := []byte(file.Text)
				if file.Base64 != nil {
					if text, err = base64.StdEncoding.DecodeString(*file.Base64); err != nil {
						t.Fatal(err)
					}
				}
				limits := corpus.Limits
				if file.Limits != nil {
					limits = *file.Limits
				}
				reader := newFileReader(file.Format, limits)
				records := []json.RawMessage{}
				take := func(r record) error {
					line, err := json.Marshal(r)
					records = append(records, line)
					return err
				}
				var err error
				for at := 0; at < len(text) && err == nil; at += size {
					err = reader.read(text[at:min(at+size, len(text))], take)
				}
				if err == nil {
					err = reader.close(take)
				}
				var refused *fileError
				if err != nil && !errors.As(err, &refused) {
					t.Fatal(err)
				}
				if file.Refused != nil {
					if refused == nil || *file.Refused != (refusal{refused.validator, refused.message}) {
						t.Fatalf("refused %v, want %v", refused, *file.Refused)
					}
					return
				}
				if refused != nil {
					t.Fatalf("refused %v", refused)
				}
				if got, want := valuesOf(t, records), valuesOf(t, file.Records); !reflect.DeepEqual(got, want) {
					t.Errorf("records %v, want %v", got, want)
				}
				if !reflect.DeepEqual(reader.columns, file.Columns) && len(reader.columns)+len(file.Columns) > 0 {
					t.Errorf("columns %q, want %q", reader.columns, file.Columns)
				}
				if reader.lines != len(records) {
					t.Errorf("%d lines, want %d", reader.lines, len(records))
				}
			})
		}
	}
}

func valuesOf(t *testing.T, records []json.RawMessage) []any {
	t.Helper()
	values := make([]any, len(records))
	for i, line := range records {
		if err := json.Unmarshal(line, &values[i]); err != nil {
			t.Fatal(err)
		}
	}
	return values
}

func TestParts(t *testing.T) {
	var parts fileParts
	var kept [][]byte
	for n := 2; n < 1303; n++ {
		full, err := parts.add(record{N: n, C: []string{fmt.Sprint(n)}}, []string{"a"})
		if err != nil {
			t.Fatal(err)
		}
		if full != nil {
			kept = append(kept, full)
		}
	}
	kept = append(kept, parts.take())
	if parts.take() != nil {
		t.Error("a part is taken twice")
	}
	n := 2
	for i, want := range []int{500, 500, 301} {
		header, records, err := partOf(kept[i])
		if err != nil {
			t.Fatal(err)
		}
		if len(records) != want || !reflect.DeepEqual(header, []string{"a"}) {
			t.Fatalf("part %d holds %d records under %q, want %d", i, len(records), header, want)
		}
		for _, r := range records {
			if r.N != n || r.C[0] != fmt.Sprint(n) {
				t.Fatalf("record %v, want line %d", r, n)
			}
			n++
		}
	}
}

func TestFormatOf(t *testing.T) {
	for name, want := range map[string]string{"a.CSV": "csv", "b.ndjson": "ndjson", "c.jsonl": "ndjson", "d.xlsx": "", "csv": ""} {
		if got := formatOf(name); got != want {
			t.Errorf("formatOf(%q) = %q, want %q", name, got, want)
		}
	}
}
