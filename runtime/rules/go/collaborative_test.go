package rules

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

// TestHeldInDraft: what follows a constraint's refusal of a command's unit
// (#697, #1348). TestRichHostGoServer (internal/generator) runs the same
// on real databases.
func TestHeldInDraft(t *testing.T) {
	table := &Table{Uses: []Use{{ID: "Collaborative", Behavior: "Collaborative"}, {ID: "status", Behavior: "Workflow"}}}
	refused := fmt.Errorf("rules: %w", &ConstraintError{Message: "title is taken", Err: errors.New("driver")})
	run := func(use, operation, params string) Command {
		return Command{Action: Action{Kind: ActionOperation, UseID: use, Operation: operation, Params: json.RawMessage(params)}}
	}
	for _, operation := range []string{"applyUpdate", "editDocument", "annotate", "removeAnnotation"} {
		given := run("Collaborative", operation, `{"field":"body"}`)
		held, err := heldInDraft(table, given, refused)
		if err != nil {
			t.Fatalf("%s: %v, want it run again", operation, err)
		}
		if got, want := string(held.Action.Params), `{"_deferCommitReason":{"code":"db_constraint","message":"title is taken"},"field":"body"}`; got != want {
			t.Errorf("%s runs again with %s, want %s", operation, got, want)
		}
		if string(given.Action.Params) != `{"field":"body"}` {
			t.Errorf("%s: the caller's parameters became %s", operation, given.Action.Params)
		}
		if _, err := heldInDraft(table, held, refused); err != refused {
			t.Errorf("%s put off already: %v, want the store's error", operation, err)
		}
	}
	_, err := heldInDraft(table, run("Collaborative", "commit", `{}`), refused)
	refusal, ok := AsRefusal(err)
	if !ok || refusal.Code != CodeVetoed || refusal.Status != 422 {
		t.Errorf("a commit = %v, want an invalid draft", err)
	}
	for name, command := range map[string]Command{
		"another behavior's operation": run("status", "applyUpdate", `{}`),
		"an operation that only reads": run("Collaborative", "readDraft", `{}`),
		"an update":                    {Action: Action{Kind: ActionUpdate}},
	} {
		if _, err := heldInDraft(table, command, refused); err != refused {
			t.Errorf("%s: %v, want the store's error", name, err)
		}
	}
	if _, err := heldInDraft(table, run("Collaborative", "annotate", `{}`), ErrBusy); err != ErrBusy {
		t.Errorf("a busy database: %v, want its error", err)
	}
}
