package checktest

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// PartFixture is the API whose values may each hold a part of one enum: the
// fields of an input, the arguments of a body, one value of a path and the
// values of a query string.
const PartFixture = "fixture-enum-part-api"

// PartRequest is one request to PartFixture and what every server answers.
type PartRequest struct {
	Name   string `json:"name"`
	Method string `json:"method"`
	Path   string `json:"path"`
	Body   any    `json:"body,omitempty"`
	// Refused maps each refused value to the rule that refuses it. A
	// request without one is answered 200.
	Refused map[string]string `json:"-"`
}

type object = map[string]string

// PartRequests are the requests, each to a server of its own.
var PartRequests = []PartRequest{
	{Name: "an input", Method: "POST", Path: "/api/notices", Body: object{"channel": "email", "again": "push"}},
	{Name: "an input that leaves the optional one out", Method: "POST", Path: "/api/notices", Body: object{"channel": "push"}},
	{Name: "an input with two other members", Method: "POST", Path: "/api/notices", Body: object{"channel": "letter", "again": "email"}, Refused: object{"channel": "in", "again": "in"}},
	{Name: "an input with no member", Method: "POST", Path: "/api/notices", Body: object{"channel": "fax", "again": "email"}, Refused: object{"channel": "enum", "again": "in"}},
	{Name: "a body's arguments", Method: "POST", Path: "/api/notices/tell", Body: object{"channel": "push", "again": "push"}},
	{Name: "a body's argument with another member", Method: "POST", Path: "/api/notices/tell", Body: object{"channel": "letter"}, Refused: object{"channel": "in"}},
	{Name: "a body's optional argument with another member", Method: "POST", Path: "/api/notices/tell", Body: object{"channel": "email", "again": "email"}, Refused: object{"again": "in"}},
	{Name: "a path and a query string", Method: "GET", Path: "/api/notices/by/push?must=email&again=push"},
	{Name: "a path with another member", Method: "GET", Path: "/api/notices/by/letter?must=email", Refused: object{"channel": "in"}},
	{Name: "a required query value with another member", Method: "GET", Path: "/api/notices/by/push?must=letter", Refused: object{"must": "in"}},
	{Name: "an optional query value with another member", Method: "GET", Path: "/api/notices/by/push?must=push&again=email", Refused: object{"again": "in"}},
	{Name: "a GET operation's arguments", Method: "GET", Path: "/api/notices/last?channel=email"},
	{Name: "a GET operation's argument with another member", Method: "GET", Path: "/api/notices/last?channel=letter", Refused: object{"channel": "in"}},
	{Name: "a GET operation's optional argument with another member", Method: "GET", Path: "/api/notices/last?channel=email&again=letter", Refused: object{"again": "in"}},
}

// partMessages are what a server says of each value's part.
var partMessages = map[string][]string{
	"channel": {"must be one of: email, push"},
	"must":    {"must be one of: push, email"},
	"again":   {"must be one of: push"},
}

// SetPartRequests writes the requests for a generated server's own test,
// which reads them from $PART_REQUESTS and writes the answers, a list of
// {name, status, body}, to $PART_ANSWERS, the path it returns.
func SetPartRequests(t *testing.T) (answers string) {
	t.Helper()
	dir := t.TempDir()
	raw, err := json.Marshal(PartRequests)
	if err != nil {
		t.Fatal(err)
	}
	requests := filepath.Join(dir, "requests.json")
	if err := os.WriteFile(requests, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	answers = filepath.Join(dir, "answers.json")
	t.Setenv("PART_REQUESTS", requests)
	t.Setenv("PART_ANSWERS", answers)
	return answers
}

// CheckPartAnswers holds a server's answers to the requests' own.
func CheckPartAnswers(t *testing.T, answers string) {
	t.Helper()
	raw, err := os.ReadFile(answers)
	if err != nil {
		t.Fatal(err)
	}
	var got []struct {
		Name   string         `json:"name"`
		Status int            `json:"status"`
		Body   map[string]any `json:"body"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(PartRequests) {
		t.Fatalf("%d answers to %d requests", len(got), len(PartRequests))
	}
	for i, request := range PartRequests {
		answer, status := got[i], 200
		if len(request.Refused) > 0 {
			status = 400
		}
		if answer.Name != request.Name || answer.Status != status {
			t.Errorf("%s: answered %d to %q, want %d: %v", request.Name, answer.Status, answer.Name, status, answer.Body)
			continue
		}
		refused := refusedValues(answer.Body)
		if !slices.Equal(slices.Sorted(maps.Keys(refused)), slices.Sorted(maps.Keys(request.Refused))) {
			t.Errorf("%s: refused %v, want %v", request.Name, refused, request.Refused)
			continue
		}
		for name, rule := range request.Refused {
			want := fmt.Sprintf("[map[message:%s validator:in]]", partMessages[name][0])
			if text := fmt.Sprint(refused[name]); rule == "in" && text != want {
				t.Errorf("%s: %s is refused with %s, want %s", request.Name, name, text, want)
			} else if first, _ := refused[name].([]any); rule != "in" && (len(first) != 1 || first[0].(map[string]any)["validator"] != rule) {
				t.Errorf("%s: %s is refused with %s, want the one rule %s", request.Name, name, text, rule)
			}
		}
	}
}

// refusedValues are a problem's errors by the value's name, in the form that
// it names several in, errors, and in the one that it names a parameter in,
// details.
func refusedValues(body map[string]any) map[string]any {
	if errors, ok := body["errors"].(map[string]any); ok {
		return errors
	}
	details, _ := body["details"].(map[string]any)
	if errors, ok := details["errors"].(map[string]any); ok {
		return errors
	}
	if name, ok := details["parameter"].(string); ok {
		return map[string]any{name: details["errors"]}
	}
	return nil
}
