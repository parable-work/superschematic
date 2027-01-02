package sqlutil

import (
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// RuntimeFacts describes the declarations in one database, before a server
// selects the parts its runtime supports. An incomplete set of declarations
// is meaningful here. For example, Go can build inbound without a runs queue.
type RuntimeFacts struct {
	Dispatch, Requests, RunRequests                         *ir.TypeDef
	PushDevices, Conversations, Messages, ChannelIdentities bool
	Calendar, Files, Search, SearchEnvironment              bool
	SearchQueues, AudienceQueues, MentionQueues             []string
	Grants, UserRoles, AccessLog, Teams, ShareLinks         bool
	Restrictions, ImportWork                                *ir.TypeDef
	MCPParts
}

// MCPParts keeps the table definitions for the SQL names, field overrides
// and tenant columns needed by durable MCP stores.
type MCPParts struct {
	Tasks, Work, Log, Subscriptions, Deliveries *ir.TypeDef
}

// MCPPartsOf also serves Go, whose MCP stores are separate from Wire.
func MCPPartsOf(db *ir.Schema) MCPParts {
	return MCPParts{
		Tasks:         db.MCPTasksPart(ir.MCPTasksPartTasks),
		Work:          db.MCPTasksPart(ir.MCPTasksPartWork),
		Log:           db.MCPEventsPart(ir.MCPEventsPartLog),
		Subscriptions: db.MCPEventsPart(ir.MCPEventsPartSubscriptions),
		Deliveries:    db.MCPEventsPart(ir.MCPEventsPartDeliveries),
	}
}

// RuntimeParts collects table facts and unique, sorted queue names. Use
// the IR's part lookups for declarations where the selected class matters.
func RuntimeParts(db *ir.Schema) RuntimeFacts {
	if db == nil {
		return RuntimeFacts{}
	}
	p := RuntimeFacts{
		Dispatch:     db.NotifierTable(ir.NotifierDispatch),
		Requests:     db.AgentsTable(ir.AgentRequests),
		RunRequests:  db.RunRequestsQueue(),
		Restrictions: db.ModerationTable(ir.ModerationRestrictions),
		ImportWork:   db.ImportsPart(ir.ImportsPartWork),
		MCPParts:     MCPPartsOf(db),
	}
	for _, td := range db.Types {
		if td == nil {
			continue
		}
		p.PushDevices = p.PushDevices || td.Notifier != nil && td.Notifier.Part == ir.NotifierPushDevices
		p.Conversations = p.Conversations || td.Conversations != nil && td.Conversations.Part == ir.ConversationsPart
		p.Messages = p.Messages || td.Conversations != nil && td.Conversations.Part == ir.MessagesPart
		p.ChannelIdentities = p.ChannelIdentities || td.ChannelIdentities != nil
		p.Calendar = p.Calendar || len(td.CalendarSources) > 0
		p.Files = p.Files || td.Attachments != nil
		p.Grants = p.Grants || td.AccessGrants != nil
		p.UserRoles = p.UserRoles || td.UserRole != nil
		p.AccessLog = p.AccessLog || td.AccessLog != nil
		p.Teams = p.Teams || td.TeamMembers != nil
		p.ShareLinks = p.ShareLinks || td.ShareLinks != nil
		if td.Searchable != nil {
			p.Search = true
			if td.Searchable.Queue != "" {
				p.SearchQueues = append(p.SearchQueues, td.Searchable.Queue)
			}
		}
		if td.Audience != nil && td.Audience.Queue != "" {
			p.AudienceQueues = append(p.AudienceQueues, td.Audience.Queue)
		}
		if td.Mentions != nil && td.Mentions.Queue != "" {
			p.MentionQueues = append(p.MentionQueues, td.Mentions.Queue)
		}
	}
	p.SearchEnvironment = p.Search && db.SearchesEnvironment()
	slices.Sort(p.SearchQueues)
	p.SearchQueues = slices.Compact(p.SearchQueues)
	slices.Sort(p.AudienceQueues)
	p.AudienceQueues = slices.Compact(p.AudienceQueues)
	slices.Sort(p.MentionQueues)
	p.MentionQueues = slices.Compact(p.MentionQueues)
	return p
}

// InboundTables reports the three tables used by Go and Rust for inbound.
func (p RuntimeFacts) InboundTables() bool {
	return p.Conversations && p.Messages && p.ChannelIdentities
}

// RuntimeQueues lists the queues a server wires after applying its language
// and provider requirements. The zero value leaves every queue to the app.
type RuntimeQueues struct {
	Notifier, Agents, RunRequests, Imports, MCPTasks, MCPDeliveries string
	Search, Audience, Mentions                                      []string
}

// Handler names shared by the server generators. A generator maps the few
// differing worker names to its template vocabulary at the boundary.
const (
	RuntimeNotifier      = "notifier"
	RuntimeAgents        = "agents"
	RuntimeRunRequests   = "runRequests"
	RuntimeSearch        = "search"
	RuntimeAudience      = "audience"
	RuntimeMentions      = "mentions"
	RuntimeImports       = "imports"
	RuntimeMCPTasks      = "mcpTasks"
	RuntimeMCPDeliveries = "mcpDeliveries"
)

// RuntimeOf returns the handler for queue, or "" for an application worker.
func (q RuntimeQueues) RuntimeOf(queue string) string {
	switch {
	case queue == "":
		return ""
	case queue == q.Notifier:
		return RuntimeNotifier
	case queue == q.Agents:
		return RuntimeAgents
	case queue == q.RunRequests:
		return RuntimeRunRequests
	case slices.Contains(q.Search, queue):
		return RuntimeSearch
	case slices.Contains(q.Audience, queue):
		return RuntimeAudience
	case slices.Contains(q.Mentions, queue):
		return RuntimeMentions
	case queue == q.Imports:
		return RuntimeImports
	case queue == q.MCPTasks:
		return RuntimeMCPTasks
	case queue == q.MCPDeliveries:
		return RuntimeMCPDeliveries
	}
	return ""
}

// AddTo collects queue names for the server's worker implementation check.
func (q RuntimeQueues) AddTo(out map[string]bool) {
	for _, names := range [][]string{
		{q.Notifier, q.Agents, q.RunRequests, q.Imports, q.MCPTasks, q.MCPDeliveries},
		q.Search, q.Audience, q.Mentions,
	} {
		for _, name := range names {
			if name != "" {
				out[name] = true
			}
		}
	}
}
