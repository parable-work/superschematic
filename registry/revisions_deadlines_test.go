package registry

import (
	"encoding/json"
	"testing"
)

// A table's Revisions arms a deadline only when its config keeps a revision
// for some days (#1360), so a table with no keep has no deadline queue and
// needs no worker.
func TestPvCoreRevisionsArmsDeadlines(t *testing.T) {
	for config, want := range map[string]bool{
		"":                                false,
		`{}`:                              false,
		`{"review": {"permission": "x"}}`: false,
		`{"fold": {"quietMinutes": 5}}`:   false,
		`{"keep": null}`:                  false,
		`{"keep": {"days": 30}}`:          true,
		`{"fold": {"quietMinutes": 5}, "keep": {"days": 30}}`: true,
	} {
		if got := TableArmsDeadlines("Revisions", true, json.RawMessage(config)); got != want {
			t.Errorf("a Revisions with config %q arms a deadline: %v, want %v", config, got, want)
		}
	}
}
