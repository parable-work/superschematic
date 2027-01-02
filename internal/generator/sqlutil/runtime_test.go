package sqlutil

import (
	"slices"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestRuntimeQueueNames(t *testing.T) {
	table := func(queue string) *ir.TypeDef {
		return &ir.TypeDef{
			Searchable: &ir.SearchableDef{Queue: queue},
			Audience:   &ir.AudienceDef{Queue: queue},
			Mentions:   &ir.MentionsDef{Queue: queue},
		}
	}
	db := &ir.Schema{Types: map[string]*ir.TypeDef{
		"Skip": nil, "A": table("Z"), "B": table("A"), "C": table("Z"), "D": table(""),
		ir.SearchIndexTypeName: {SearchEnvironment: true},
	}}
	p := RuntimeParts(db)
	if !p.Search || !p.SearchEnvironment {
		t.Fatal("database search settings were lost")
	}
	for _, queues := range [][]string{p.SearchQueues, p.AudienceQueues, p.MentionQueues} {
		if !slices.Equal(queues, []string{"A", "Z"}) {
			t.Fatalf("queue names = %v", queues)
		}
	}
	q := RuntimeQueues{
		Notifier: "Dispatch", Agents: "Agents", RunRequests: "Runs", Imports: "Import", MCPTasks: "Tasks", MCPDeliveries: "Deliveries",
		Search: p.SearchQueues, Audience: []string{"Audience"}, Mentions: []string{"Mention"},
	}
	all := map[string]bool{}
	q.AddTo(all)
	want := map[string]string{
		"Dispatch": RuntimeNotifier, "Agents": RuntimeAgents, "Runs": RuntimeRunRequests, "Import": RuntimeImports,
		"Tasks": RuntimeMCPTasks, "Deliveries": RuntimeMCPDeliveries, "A": RuntimeSearch, "Z": RuntimeSearch,
		"Audience": RuntimeAudience, "Mention": RuntimeMentions,
	}
	if len(all) != len(want) || q.RuntimeOf("") != "" || q.RuntimeOf("unknown") != "" {
		t.Fatalf("unexpected queue membership: %v", all)
	}
	for name, handler := range want {
		if got := q.RuntimeOf(name); got != handler || !all[name] {
			t.Fatalf("%s: got %q, want %q and membership", name, got, handler)
		}
	}
}
