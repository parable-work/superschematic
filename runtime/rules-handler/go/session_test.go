package ruleshandler

// rules-dev's store session (rules-dev/tests/store.rs's
// the_same_requests_answer_alike_over_memory_and_over_sqlite), each request
// with the context it ran with there, through this host over SQLite in
// memory and in a file: every answer is the one
// runtime/engine/testdata/rules-dev/session.json records, which
// superschematic-rules-handler-wasm's tests/session.rs holds to the Rust
// host's answers and the TypeScript library's test/session.test.ts to its
// own.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

type session struct {
	Caller Caller `json:"caller"`
	Now    int64  `json:"now"`
	Steps  []struct {
		Request json.RawMessage `json:"request"`
		Context struct {
			Request string `json:"request"`
			ID      string `json:"id"`
		} `json:"context"`
		Answer json.RawMessage `json:"answer"`
	} `json:"steps"`
}

func readSession(t *testing.T) session {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(checkout, "runtime/engine/testdata/rules-dev/session.json"))
	if err != nil {
		t.Fatal(err)
	}
	var s session
	if err := json.Unmarshal(text, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSessionIsTheOneRulesDevRuns(t *testing.T) {
	s := readSession(t)
	if len(s.Steps) < 26 {
		t.Fatalf("the session has %d steps, fewer than 26", len(s.Steps))
	}
	var refused [][2]any
	for n, step := range s.Steps {
		var answer struct {
			Refused *Refusal `json:"refused"`
		}
		if err := json.Unmarshal(step.Answer, &answer); err != nil {
			t.Fatal(err)
		}
		if answer.Refused != nil {
			refused = append(refused, [2]any{n, answer.Refused.Code})
		}
	}
	want := [][2]any{
		{5, "conflict"},
		{9, "invalid_instance"},
		{13, "forbidden"},
		{20, "not_found"},
		{22, "conflict"},
		{25, "not_found"},
		{38, "invalid_instance"},
		{41, "invalid_instance"},
		{45, "not_found"},
		{46, "invalid_schema"},
	}
	if !reflect.DeepEqual(refused, want) {
		t.Fatalf("refused steps %v, want %v", refused, want)
	}
}

func TestSessionAnswersAsTheRustHost(t *testing.T) {
	s := readSession(t)
	for _, over := range []struct{ name, path string }{
		{"SQLite in memory", ":memory:"},
		{"a SQLite file", filepath.Join(t.TempDir(), "session.db")},
	} {
		t.Run(over.name, func(t *testing.T) {
			store := openStore(t, over.path)
			for n, step := range s.Steps {
				outcome, err := Serve(context.Background(), store, step.Request, Context{
					Caller:  s.Caller,
					Now:     s.Now,
					Request: step.Context.Request,
					ID:      step.Context.ID,
				}, ServeOptions{})
				if err != nil {
					t.Fatalf("step %d: %v", n, err)
				}
				var answer any
				if outcome.OK() {
					answer = map[string]json.RawMessage{"ok": outcome.Response}
				} else {
					answer = map[string]*Refusal{"refused": outcome.Refused}
				}
				actual := text(t, answer)
				if !sameJSON(t, step.Answer, []byte(actual)) {
					t.Errorf("step %d:\n  expected %s\n  actual   %s", n, step.Answer, actual)
				}
			}
		})
	}
}
