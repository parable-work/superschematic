package mcptools

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
)

// TestPtServersEmptyBody: a tool sends {} when its call gives no member of a
// body the route requires, and only where no member is required (#1360).
func TestPtServersEmptyBody(t *testing.T) {
	id, limit := ToolArgument{Key: "id", In: "path", Name: "id"}, ToolArgument{Key: "limit", In: "body", Name: "limit"}
	for name, c := range map[string]struct {
		input     bool
		arguments []ToolArgument
		required  []string
		want      bool
	}{
		"every member optional": {true, []ToolArgument{id, limit}, []string{"id"}, true},
		"a member required":     {true, []ToolArgument{id, limit}, []string{"id", "limit"}, false},
		"an optional body":      {false, []ToolArgument{id, limit}, []string{"id"}, false},
		"no body argument":      {true, []ToolArgument{id}, []string{"id"}, false},
	} {
		api := &apigen.APIOutput{Endpoints: []apigen.EndpointInfo{{HandlerName: "Subtree", InputRequired: c.input}}}
		if got := emptyBodyOf(api, "Subtree", c.arguments, c.required); got != c.want {
			t.Errorf("%s: %t, want %t", name, got, c.want)
		}
	}
}
