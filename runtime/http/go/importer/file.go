package importer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

// A file is CSV (RFC 4180: a header row, then a record a row, a cell quoted
// when it holds a comma, a quote or a line end) or NDJSON (an object a
// line, as a generated export writes them), in UTF-8, with or without a
// byte order mark. fileReader takes it a chunk at a time and hands out its
// records, so no more than a record and a part of the file is held at once,
// and refuses a file it cannot read, one with a byte of another encoding,
// and one past the importer's limits, naming the line. A record it can tell
// apart and not read, one of too many cells or that is no JSON object, is a
// record with why: its line is refused, and the ones after it go on.
//
// A part is what the worker reads: a line of the file's header, then a line
// a record, with the number the record's first line has in the file. The
// TypeScript and Rust runtimes write and read the same parts, and
// testdata/import_files_parity.json holds the files the three are tested
// with.

// fileLimits are what a file may hold.
type fileLimits struct {
	MaxBytes     int64 `json:"maxBytes"`
	MaxLines     int   `json:"maxLines"`
	MaxLineBytes int   `json:"maxLineBytes"`
}

// maxColumns is the most columns a file may name.
const maxColumns = 1000

// record is a record of the file: its line, and its cells in the header's
// order, the object it is, or why it is refused.
type record struct {
	N int             `json:"n"`
	C []string        `json:"c,omitempty"`
	O json.RawMessage `json:"o,omitempty"`
	E string          `json:"e,omitempty"`
}

// fileError is why a file is refused: a rule and a message, at the input's
// file member.
type fileError struct{ validator, message string }

func (e *fileError) Error() string { return e.message }

func refuseFile(validator, format string, args ...any) error {
	return &fileError{validator, fmt.Sprintf(format, args...)}
}

const (
	formatCSV    = "csv"
	formatNDJSON = "ndjson"
)

// formatOf is the format a file's name says, or "".
func formatOf(fileName string) string {
	name := strings.ToLower(fileName)
	switch {
	case strings.HasSuffix(name, ".csv"):
		return formatCSV
	case strings.HasSuffix(name, ".ndjson"), strings.HasSuffix(name, ".jsonl"):
		return formatNDJSON
	}
	return ""
}

var byteOrderMark = []byte{0xef, 0xbb, 0xbf}

// Where the reader is in a CSV record: at a cell's start, in a bare cell,
// in a quoted one, past a quote in one, or past a closing quote's carriage
// return, which only a line end follows.
const (
	atStart = iota
	atBare
	atQuoted
	atQuote
	atReturn
)

// fileReader reads a file a chunk at a time.
type fileReader struct {
	format string
	limits fileLimits

	// columns are a CSV file's columns, once its header is read; for
	// NDJSON, each member its objects name, in the order met.
	columns []string
	named   map[string]bool
	// lines is how many records the file holds, its header aside, and
	// bytes how many bytes.
	lines int
	bytes int64

	held []byte
	at   int
	// line is the line the next byte is on, and began the one the record
	// began on.
	line, began int
	header      bool
	// mark is how much of a byte order mark the file has begun with.
	mark  int
	ended bool
}

func newFileReader(format string, limits fileLimits) *fileReader {
	return &fileReader{format: format, limits: limits, columns: []string{}, named: map[string]bool{}, line: 1, began: 1}
}

// read takes the next bytes, and hands each record that ends in them to
// take.
func (r *fileReader) read(chunk []byte, take func(record) error) error {
	r.bytes += int64(len(chunk))
	if r.bytes > r.limits.MaxBytes {
		return refuseFile("uploadMaxBytes", "file is over the %d bytes allowed", r.limits.MaxBytes)
	}
	for _, b := range chunk {
		// A byte order mark says how the file is written, and is none of
		// it.
		if r.mark < len(byteOrderMark) {
			if b == byteOrderMark[r.mark] {
				r.mark++
				continue
			}
			if err := r.unmark(); err != nil {
				return err
			}
		}
		if b == '\n' && r.at != atQuoted {
			if err := r.end(take); err != nil {
				return err
			}
			r.line++
			r.began = r.line
		} else if err := r.keep(b); err != nil {
			return err
		}
	}
	return nil
}

// unmark keeps the bytes that began as a byte order mark does.
func (r *fileReader) unmark() error {
	held := byteOrderMark[:r.mark]
	r.mark = len(byteOrderMark)
	for _, b := range held {
		if err := r.keep(b); err != nil {
			return err
		}
	}
	return nil
}

func (r *fileReader) keep(b byte) error {
	if b == 0 {
		return refuseFile("importText", "line %d is not UTF-8 text", r.line)
	}
	if r.format == formatCSV {
		if err := r.step(b); err != nil {
			return err
		}
	}
	if b == '\n' {
		r.line++
	}
	if len(r.held) == r.limits.MaxLineBytes {
		return refuseFile("importMaxLineBytes", "line %d is over the %d bytes allowed", r.began, r.limits.MaxLineBytes)
	}
	r.held = append(r.held, b)
	return nil
}

// close ends the file, and hands its last record to take.
func (r *fileReader) close(take func(record) error) error {
	if r.mark < len(byteOrderMark) {
		if err := r.unmark(); err != nil {
			return err
		}
	}
	if r.at == atQuoted {
		return refuseFile("importCsv", "line %d opens a quote that is not closed", r.began)
	}
	if err := r.end(take); err != nil {
		return err
	}
	if r.format == formatCSV && !r.header {
		return refuseFile("importHeader", "the file has no header row")
	}
	return nil
}

func (r *fileReader) step(b byte) error {
	switch r.at {
	case atStart:
		switch b {
		case '"':
			r.at = atQuoted
		case ',':
		default:
			r.at = atBare
		}
	case atBare:
		if b == ',' {
			r.at = atStart
		}
	case atQuoted:
		if b == '"' {
			r.at = atQuote
		}
	case atQuote:
		switch b {
		case '"':
			r.at = atQuoted
		case ',':
			r.at = atStart
		case '\r':
			r.at = atReturn
		default:
			return refuseFile("importCsv", "line %d has text after a closing quote", r.began)
		}
	default:
		return refuseFile("importCsv", "line %d has text after a closing quote", r.began)
	}
	return nil
}

// end is the end of a record.
func (r *fileReader) end(take func(record) error) error {
	text, n := r.held, r.began
	r.held, r.at = r.held[:0], atStart
	text = bytes.TrimSuffix(text, []byte{'\r'})
	if !utf8.Valid(text) {
		return refuseFile("importText", "line %d is not UTF-8 text", n)
	}
	if len(text) == 0 || (r.format == formatNDJSON && len(bytes.TrimSpace(text)) == 0) {
		return nil
	}
	if r.format == formatCSV && !r.header {
		r.header = true
		return r.names(cellsOf(string(text)))
	}
	var read *record
	if r.format == formatCSV {
		cells := cellsOf(string(text))
		read = &record{N: n, C: cells}
		if len(cells) != len(r.columns) {
			read = &record{N: n, E: fmt.Sprintf("the line has %d cells, and the header %d", len(cells), len(r.columns))}
		}
	} else {
		var err error
		if read, err = r.object(n, text); err != nil || read == nil {
			return err
		}
	}
	if r.lines++; r.lines > r.limits.MaxLines {
		return refuseFile("importMaxLines", "file holds more than the %d lines allowed", r.limits.MaxLines)
	}
	return take(*read)
}

func (r *fileReader) names(cells []string) error {
	if len(cells) > maxColumns {
		return refuseFile("importHeader", "the header names more than the %d columns allowed", maxColumns)
	}
	for i, cell := range cells {
		name := strings.TrimSpace(cell)
		if name == "" {
			return refuseFile("importHeader", "column %d of the header has no name", i+1)
		}
		if r.named[name] {
			return refuseFile("importHeader", "the header names %s twice", quoted(name))
		}
		r.named[name] = true
		r.columns = append(r.columns, name)
	}
	return nil
}

func (r *fileReader) object(n int, text []byte) (*record, error) {
	names, members, ok := membersOf(text)
	if r.ended {
		return nil, refuseFile("importEnd", "line %d follows the line that ends the file", n)
	}
	if !ok {
		return &record{N: n, E: "the line is no JSON object"}, nil
	}
	if len(names) == 1 && names[0] == "$error" {
		return nil, refuseFile("importEnd", "the file ends in an error: the export that wrote it did not finish")
	}
	if len(names) == 1 && names[0] == "$end" {
		var end struct {
			Rows any `json:"rows"`
		}
		_ = json.Unmarshal(members["$end"], &end)
		rows, isNumber := end.Rows.(float64)
		if !isNumber || rows != float64(r.lines) {
			said := "an unknown number of"
			if isNumber {
				said = numberText(rows)
			}
			return nil, refuseFile("importEnd", "the file says it holds %s rows, and holds %d", said, r.lines)
		}
		r.ended = true
		return nil, nil
	}
	for _, name := range names {
		if r.named[name] {
			continue
		}
		if len(r.columns) == maxColumns {
			return nil, refuseFile("importHeader", "the file names more than the %d columns allowed", maxColumns)
		}
		r.named[name] = true
		r.columns = append(r.columns, name)
	}
	return &record{N: n, O: bytes.Clone(text)}, nil
}

// membersOf reads the members of a JSON object, and their names in order;
// ok is false for text that is none.
func membersOf(text []byte) (names []string, members map[string]json.RawMessage, ok bool) {
	if err := json.Unmarshal(text, &members); err != nil || members == nil {
		return nil, nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(text))
	if _, err := dec.Token(); err != nil {
		return nil, nil, false
	}
	seen := map[string]bool{}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return nil, nil, false
		}
		if name := token.(string); !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, nil, false
		}
	}
	return names, members, true
}

// quoted is text as a JSON string.
func quoted(text string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(text)
	return strings.TrimSuffix(b.String(), "\n")
}

// numberText is a number as JSON writes it.
func numberText(value float64) string {
	if value == math.Trunc(value) && math.Abs(value) < 1e15 {
		return fmt.Sprintf("%d", int64(value))
	}
	raw, _ := json.Marshal(value)
	return string(raw)
}

// cellsOf are a record's cells. Its quotes are whole: the reader checked
// them.
func cellsOf(text string) []string {
	cells := []string{}
	for at := 0; ; at++ {
		if at < len(text) && text[at] == '"' {
			var cell strings.Builder
			at++
			for {
				close := strings.IndexByte(text[at:], '"')
				if close < 0 {
					cell.WriteString(text[at:])
					return append(cells, cell.String())
				}
				cell.WriteString(text[at : at+close])
				at += close + 1
				if at >= len(text) || text[at] != '"' {
					break
				}
				cell.WriteByte('"')
				at++
			}
			cells = append(cells, cell.String())
		} else {
			comma := strings.IndexByte(text[at:], ',')
			if comma < 0 {
				return append(cells, text[at:])
			}
			cells = append(cells, text[at:at+comma])
			at += comma
		}
		if at >= len(text) {
			return cells
		}
	}
}

// The records and the bytes a part holds at most, a record of more bytes
// being one of its own.
const (
	partLines = 500
	partBytes = 1 << 20
)

// partHeader is the first line of a part: the file's columns, empty for
// NDJSON, whose objects name theirs.
type partHeader struct {
	Header []string `json:"header"`
}

// fileParts gathers a file's records into parts.
type fileParts struct {
	held  bytes.Buffer
	lines int
	bytes int
}

// add adds a record, and answers the part it fills.
func (p *fileParts) add(read record, header []string) ([]byte, error) {
	enc := json.NewEncoder(&p.held)
	enc.SetEscapeHTML(false)
	if p.lines == 0 {
		if err := enc.Encode(partHeader{header}); err != nil {
			return nil, err
		}
	}
	before := p.held.Len()
	if err := enc.Encode(read); err != nil {
		return nil, err
	}
	p.lines++
	p.bytes += p.held.Len() - before
	if p.lines >= partLines || p.bytes >= partBytes {
		return p.take(), nil
	}
	return nil, nil
}

// take is the part gathered so far, or nil for none.
func (p *fileParts) take() []byte {
	if p.lines == 0 {
		return nil
	}
	part := bytes.Clone(p.held.Bytes())
	p.held.Reset()
	p.lines, p.bytes = 0, 0
	return part
}

// partOf is a part as the worker reads it.
func partOf(text []byte) (header []string, records []record, err error) {
	dec := json.NewDecoder(bytes.NewReader(text))
	var first partHeader
	if err := dec.Decode(&first); err != nil {
		return nil, nil, fmt.Errorf("importer: read a part: %w", err)
	}
	for dec.More() {
		var next record
		if err := dec.Decode(&next); err != nil {
			return nil, nil, fmt.Errorf("importer: read a part: %w", err)
		}
		records = append(records, next)
	}
	return first.Header, records, nil
}
