package importer

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/schema/go/validate"
)

// line is what a record gives an importer's fields.
type line struct {
	// values are its values by field, as JSON.
	values map[string]json.RawMessage
	// blank are the fields it gives nothing for though they are never
	// null.
	blank map[string]bool
	// errors are of the fields it gives what they cannot hold.
	errors validate.ValidationErrors
	// words are the line's own, which no result repeats.
	words []string
}

var (
	wholeText  = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	numberCell = regexp.MustCompile(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?$`)
)

func isNull(value json.RawMessage) bool { return value == nil || string(value) == "null" }

// lineOf reads a record: each of its columns that sets a field, as the kind
// of value the field holds.
func lineOf(p *importerPlan, columns map[string]string, header []string, read record) (*line, error) {
	out := &line{values: map[string]json.RawMessage{}, blank: map[string]bool{}, errors: validate.NewValidationErrors()}
	set := func(column string, value func(f *field) (json.RawMessage, string, string)) {
		to, sets := columns[column]
		if !sets {
			return
		}
		for n := range p.Fields {
			f := &p.Fields[n]
			if f.Name != to {
				continue
			}
			held, validator, message := value(f)
			switch {
			case validator != "":
				out.errors.AddFieldError(f.Name, validator, message)
			case holdsNul(held):
				out.errors.AddFieldError(f.Name, "text", "holds a NUL character")
			case isNull(held) && !f.Nullable:
				out.blank[f.Name] = true
			case isNull(held):
				out.values[f.Name] = json.RawMessage("null")
			default:
				out.values[f.Name] = held
			}
			return
		}
	}
	if read.O != nil {
		var members map[string]json.RawMessage
		if err := json.Unmarshal(read.O, &members); err != nil {
			return nil, err
		}
		for name, raw := range members {
			wordsOf(raw, &out.words)
			set(name, func(*field) (json.RawMessage, string, string) { return raw, "", "" })
		}
		return out, nil
	}
	for n, cell := range read.C {
		if n >= len(header) {
			break
		}
		if text := strings.TrimSpace(cell); text != "" {
			out.words = append(out.words, text)
		}
		set(header[n], func(f *field) (json.RawMessage, string, string) { return cellOf(f.Kind, cell) })
	}
	return out, nil
}

// cellOf is a CSV cell as the JSON of a kind of field, nil for an empty one,
// or the rule it breaks.
func cellOf(kind, cell string) (value json.RawMessage, validator, message string) {
	text := strings.TrimSpace(cell)
	if cell == "" || (kind != "text" && text == "") {
		return nil, "", ""
	}
	switch kind {
	case "number":
		if wholeText.MatchString(text) {
			return json.RawMessage(text), "", ""
		}
		number, err := strconv.ParseFloat(text, 64)
		if !numberCell.MatchString(text) || err != nil {
			return nil, "number", "is not a number"
		}
		return json.RawMessage(numberText(number)), "", ""
	case "boolean":
		switch strings.ToLower(text) {
		case "true", "1":
			return json.RawMessage("true"), "", ""
		case "false", "0":
			return json.RawMessage("false"), "", ""
		}
		return nil, "boolean", "is neither true nor false"
	case "json":
		if !json.Valid([]byte(text)) {
			return nil, "json", "is not JSON"
		}
		return json.RawMessage(text), "", ""
	}
	return json.RawMessage(quoted(cell)), "", ""
}

// body is a JSON object of the line's values for names.
func (l *line) body(names []string) (json.RawMessage, error) {
	members := map[string]json.RawMessage{}
	for _, name := range names {
		if value, set := l.values[name]; set {
			members[name] = value
		}
	}
	return json.Marshal(members)
}

func holdsNul(raw json.RawMessage) bool {
	if !bytes.Contains(raw, []byte(`\u0000`)) && !bytes.Contains(raw, []byte{0}) {
		return false
	}
	var walk func(value any) bool
	walk = func(value any) bool {
		switch held := value.(type) {
		case string:
			return strings.ContainsRune(held, 0)
		case []any:
			for _, item := range held {
				if walk(item) {
					return true
				}
			}
		case map[string]any:
			for name, item := range held {
				if strings.ContainsRune(name, 0) || walk(item) {
					return true
				}
			}
		}
		return false
	}
	return walk(decoded(raw))
}

func decoded(raw json.RawMessage) any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	_ = dec.Decode(&value)
	return value
}

// wordsOf adds every text and number raw holds, as a message would write it.
func wordsOf(raw json.RawMessage, out *[]string) {
	var walk func(value any)
	walk = func(value any) {
		switch held := value.(type) {
		case string:
			if text := strings.TrimSpace(held); text != "" {
				*out = append(*out, text)
			}
		case json.Number:
			*out = append(*out, held.String())
			if number, err := held.Float64(); err == nil && !math.IsInf(number, 0) {
				*out = append(*out, numberText(number))
			}
		case []any:
			for _, item := range held {
				walk(item)
			}
		case map[string]any:
			for name, item := range held {
				if name != "" {
					*out = append(*out, name)
				}
				walk(item)
			}
		}
	}
	walk(decoded(raw))
}

// repeats reports whether text repeats one of words, apart from the letters
// and digits around it.
func repeats(text string, words []string) bool {
	within := strings.ToLower(text)
	letter := func(r rune) bool { return r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsNumber(r)) }
	for _, word := range words {
		sought := strings.ToLower(word)
		if sought == "" {
			continue
		}
		for from := 0; ; {
			at := strings.Index(within[from:], sought)
			if at < 0 {
				break
			}
			at += from
			before, _ := utf8.DecodeLastRuneInString(within[:at])
			after, _ := utf8.DecodeRuneInString(within[at+len(sought):])
			if !letter(before) && !letter(after) {
				return true
			}
			_, size := utf8.DecodeRuneInString(within[at:])
			from = at + size
		}
	}
	return false
}

// answered is the answer to a line's error, held rather than sent.
type answered struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (a *answered) Header() http.Header { return a.header }

func (a *answered) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
}

func (a *answered) Write(p []byte) (int, error) {
	a.WriteHeader(http.StatusOK)
	return a.body.Write(p)
}

type fieldError struct {
	Validator string `json:"validator"`
	Message   string `json:"message"`
}

// problemBody is what a result keeps of a refusal's body.
type problemBody struct {
	Code   string                  `json:"code"`
	Detail string                  `json:"detail"`
	Errors map[string][]fieldError `json:"errors"`
}

// problemOf is how the operation's route would answer err.
func (i *imports[T]) problemOf(ctx context.Context, err error) (int, []byte) {
	answer := &answered{header: http.Header{}}
	r, made := http.NewRequestWithContext(ctx, http.MethodPost, "http://import.invalid/", nil)
	if made != nil {
		return http.StatusInternalServerError, nil
	}
	if refusal, ok := err.(*Refusal); ok {
		response.LoggedInputRefusal(answer, r, refusal.Input)
	} else {
		i.Respond(answer, r, err)
	}
	return answer.status, answer.body.Bytes()
}

var memberPath = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\[[0-9]+\])*`)

// plainDetail is what a line of a status is refused for, when its own words
// are not to be kept.
func plainDetail(status int) string {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "The person who started the import may not do this"
	case http.StatusNotFound:
		return "A row the line names is not there"
	case http.StatusConflict:
		return "The line conflicts with a row that exists"
	}
	return "The line was refused"
}

// refusalOf is the result of a refused line, without its values, or err
// for a failure that is no line's.
func (i *imports[T]) refusalOf(ctx context.Context, err error, given *line) (result, error) {
	if ctx.Err() != nil || databaseEnded(err) {
		return result{}, err
	}
	status, raw := i.problemOf(ctx, err)
	if status > 499 && strings.HasPrefix(sqlState(err), "23") {
		// A rule of the table's no answer names: the line breaks it however
		// often it is tried.
		status, code, detail := http.StatusConflict, "conflict", brokenLine
		return result{outcome: outcomeRefused, status: &status, code: &code, detail: &detail}, nil
	}
	if status < 400 || status > 499 {
		return result{}, err
	}
	var body problemBody
	if json.Unmarshal(raw, &body) != nil {
		return result{}, err
	}
	out := result{outcome: outcomeRefused, status: &status, detail: &body.Detail}
	if body.Code != "" {
		out.code = &body.Code
	}
	if len(body.Errors) == 0 {
		if repeats(body.Detail, given.words) {
			body.Detail = plainDetail(status)
		}
		return out, nil
	}
	body.Detail = refusedLine
	kept := map[string][]fieldError{}
	for path, rules := range body.Errors {
		at := memberPath.FindString(path)
		if at == "" {
			at = path
		}
		for _, rule := range rules {
			if repeats(rule.Message, given.words) {
				rule.Message = "does not meet this rule"
			}
			kept[at] = append(kept[at], rule)
		}
	}
	errs, err := json.Marshal(kept)
	if err != nil {
		return result{}, err
	}
	text := string(errs)
	out.errors = &text
	return out, nil
}
