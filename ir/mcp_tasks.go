package ir

import (
	"fmt"
	"slices"
	"sort"
)

// MCP Tasks extension (SEP-2663, io.modelcontextprotocol/tasks).
//
// An API operation whose @mcp declares task runs asynchronously as a durable
// MCP task when called by a client advertising io.modelcontextprotocol/tasks:
// tools/call validates and enqueues work in one database transaction and
// immediately returns CreateTaskResult (resultType: "task"). Clients poll via
// tasks/get, submit mid-flight elicitation answers via tasks/update, and
// cancel cooperatively via tasks/cancel.
//
// Task state and background work are persisted in two DB classes marked
// @mcpTasks("tasks") (table) and @queue() @mcpTasks("work") (queue), expanded
// by the loader with OriginMCPTasks.

// Execution modes for @mcp({ task: { mode } }).
const (
	// MCPTaskModeOptional returns a task handle when the caller advertises
	// io.modelcontextprotocol/tasks and runs synchronously otherwise.
	MCPTaskModeOptional = "optional"
	// MCPTaskModeRequired always runs the operation as a durable MCP task and
	// refuses callers that do not advertise io.modelcontextprotocol/tasks.
	MCPTaskModeRequired = "required"

	// DefaultMCPTaskPollIntervalMs is the default pollIntervalMs returned in
	// CreateTaskResult and GetTaskResult when omitted.
	DefaultMCPTaskPollIntervalMs = 2000
	// DefaultMCPTaskTTLSeconds is the default retention TTL in seconds (24h)
	// for durable MCP task rows when omitted.
	DefaultMCPTaskTTLSeconds = 86400
)

// MCPTaskModes lists all valid MCP task modes.
var MCPTaskModes = []string{MCPTaskModeOptional, MCPTaskModeRequired}

// MCPTaskConfig is the task option on a visible @mcp operation (SEP-2663).
type MCPTaskConfig struct {
	// Mode is "optional" (default) or "required".
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty" jsonschema:"enum=optional,enum=required"`

	// PollIntervalMs is the suggested client polling interval in milliseconds.
	// Nil means DefaultMCPTaskPollIntervalMs.
	PollIntervalMs *int `json:"pollIntervalMs,omitempty" yaml:"pollIntervalMs,omitempty" jsonschema:"minimum=0"`

	// TTLSeconds is how long task state is retained in seconds after creation.
	// Nil means DefaultMCPTaskTTLSeconds.
	TTLSeconds *int `json:"ttlSeconds,omitempty" yaml:"ttlSeconds,omitempty" jsonschema:"minimum=1"`

	// Cancellable reports whether clients may call tasks/cancel on this task.
	// Nil means true.
	Cancellable *bool `json:"cancellable,omitempty" yaml:"cancellable,omitempty"`
}

// EffectiveMode returns Mode or MCPTaskModeOptional when unset.
func (c *MCPTaskConfig) EffectiveMode() string {
	if c != nil && c.Mode != "" {
		return c.Mode
	}
	return MCPTaskModeOptional
}

// EffectivePollIntervalMs returns PollIntervalMs or DefaultMCPTaskPollIntervalMs.
func (c *MCPTaskConfig) EffectivePollIntervalMs() int {
	if c != nil && c.PollIntervalMs != nil {
		return *c.PollIntervalMs
	}
	return DefaultMCPTaskPollIntervalMs
}

// EffectiveTTLSeconds returns TTLSeconds or DefaultMCPTaskTTLSeconds.
func (c *MCPTaskConfig) EffectiveTTLSeconds() int {
	if c != nil && c.TTLSeconds != nil {
		return *c.TTLSeconds
	}
	return DefaultMCPTaskTTLSeconds
}

// EffectiveCancellable returns Cancellable or true when unset.
func (c *MCPTaskConfig) EffectiveCancellable() bool {
	if c != nil && c.Cancellable != nil {
		return *c.Cancellable
	}
	return true
}

// ValidateMCPTaskConfig checks the shape of an operation's MCPTaskConfig.
func ValidateMCPTaskConfig(cfg *MCPTaskConfig) error {
	if cfg == nil {
		return nil
	}
	if cfg.Mode != "" && !slices.Contains(MCPTaskModes, cfg.Mode) {
		return fmt.Errorf("task.mode %q must be one of %q, %q", cfg.Mode, MCPTaskModeOptional, MCPTaskModeRequired)
	}
	if cfg.PollIntervalMs != nil && *cfg.PollIntervalMs < 0 {
		return fmt.Errorf("task.pollIntervalMs must be >= 0, got %d", *cfg.PollIntervalMs)
	}
	if cfg.TTLSeconds != nil && *cfg.TTLSeconds < 1 {
		return fmt.Errorf("task.ttlSeconds must be >= 1, got %d", *cfg.TTLSeconds)
	}
	return nil
}

// MCPTasksDef marks a DB class that is one of the MCP Tasks extension's
// backing tables (@mcpTasks("<part>")).
type MCPTasksDef struct {
	Part string `json:"part" yaml:"part" jsonschema:"enum=tasks,enum=work"`
}

// DB backing parts for @mcpTasks("<part>").
const (
	// MCPTasksPartTasks is the durable MCP task state table.
	MCPTasksPartTasks = "tasks"
	// MCPTasksPartWork is the transactional @queue for executing and resuming tasks.
	MCPTasksPartWork = "work"
)

// MCPTasksParts lists all required @mcpTasks parts in canonical order.
var MCPTasksParts = []string{MCPTasksPartTasks, MCPTasksPartWork}

// OriginMCPTasks marks fields and indexes added by the loader to @mcpTasks classes.
const OriginMCPTasks = "mcpTasks"

// IsMCPTasksPart reports whether part is a valid @mcpTasks part name.
func IsMCPTasksPart(part string) bool {
	return slices.Contains(MCPTasksParts, part)
}

// UsesMCPTasks reports whether a DB schema declares any @mcpTasks class.
func (s *Schema) UsesMCPTasks() bool {
	if s == nil {
		return false
	}
	names := make([]string, 0, len(s.Types))
	for name := range s.Types {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if td := s.Types[name]; td != nil && td.MCPTasks != nil {
			return true
		}
	}
	return false
}

// MCPTasksPart returns the DB class declaring @mcpTasks(part), or nil.
func (s *Schema) MCPTasksPart(part string) *TypeDef {
	if s == nil {
		return nil
	}
	names := make([]string, 0, len(s.Types))
	for name := range s.Types {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if td := s.Types[name]; td != nil && td.MCPTasks != nil && td.MCPTasks.Part == part {
			return td
		}
	}
	return nil
}

// HasMCPTaskOperations reports whether an API schema has at least one visible
// @mcp operation declaring task support.
func (s *Schema) HasMCPTaskOperations() bool {
	if s == nil {
		return false
	}
	for _, set := range s.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op != nil && op.MCP != nil && !op.MCP.Hidden && op.MCP.Task != nil {
				return true
			}
		}
	}
	return false
}
