package ir

import "testing"

func TestPartTables(t *testing.T) {
	for feature, lookup := range map[string]func(*Schema, string) *TypeDef{
		"agents":        (*Schema).AgentsTable,
		"notifications": (*Schema).NotifierTable,
		"conversations": (*Schema).ConversationsTable,
		"moderation":    (*Schema).ModerationTable,
		"mcp events":    (*Schema).MCPEventsPart,
		"mcp tasks":     (*Schema).MCPTasksPart,
		"imports":       (*Schema).ImportsPart,
		"erasure":       (*Schema).ErasurePart,
	} {
		t.Run(feature, func(t *testing.T) {
			first := &TypeDef{
				Name: "Z", Agents: &AgentsDef{Part: "agents"}, Notifier: &NotifierDef{Part: "notifications"},
				Conversations: &ConversationsDef{Part: "conversations"}, Moderation: &ModerationDef{Part: "moderation"},
				MCPEvents: &MCPEventsDef{Part: "mcp events"}, MCPTasks: &MCPTasksDef{Part: "mcp tasks"},
				Imports: &ImportsDef{Part: "imports"}, Erasure: &ErasureDef{Part: "erasure"},
			}
			second := *first
			second.Name = "A"
			schema := &Schema{Types: map[string]*TypeDef{"0": nil, "1": {}, "a.Z": first, "b.A": &second}}
			if lookup(nil, feature) != nil || lookup(schema, "unknown") != nil {
				t.Fatal("missing part returned a class")
			}
			if lookup(schema, feature) != first {
				t.Fatal("duplicate part did not select the first service-qualified key")
			}
			delete(schema.Types, "a.Z")
			if lookup(schema, feature) != &second {
				t.Fatal("lookup did not reflect a schema edit")
			}
		})
	}
}
