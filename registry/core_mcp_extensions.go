package registry

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	ir "github.com/parable-work/superschematic/ir"
)

// mcpExtensionDecorators returns the decorators for MCP Tasks (SEP-2663) and
// MCP Events (SEP-3415):
//   - @mcpTasks("<part>") on DB classes (@superschematic/db): "tasks", "work"
//   - @mcpEvents("<part>") on DB classes (@superschematic/db): "log", "subscriptions", "deliveries"
//   - @mcpEvents(Table) on API operation sets (@superschematic/api)
//   - @mcpEvent({...}) on API operations inside an @mcpEvents set (@superschematic/api)
func mcpExtensionDecorators() []DecoratorSpec {
	return []DecoratorSpec{
		{
			Name: "mcpTasks", Packages: []string{pkgDB}, Target: TargetType,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.MCPTasks != nil {
					return fmt.Errorf("a class takes one @mcpTasks")
				}
				shape := fmt.Sprintf("@mcpTasks(part), part one of %s", strings.Join(ir.MCPTasksParts, ", "))
				if len(args) != 1 {
					return fmt.Errorf("@mcpTasks on %s takes one argument: %s", n.Type.Name, shape)
				}
				part, ok := args[0].(string)
				if !ok || !ir.IsMCPTasksPart(part) {
					return ArgErrorf(0, "@mcpTasks on %s: %v is no part of MCP Tasks: %s", n.Type.Name, args[0], shape)
				}
				n.Type.MCPTasks = &ir.MCPTasksDef{Part: part}
				return nil
			},
		},
		{
			Name: "mcpEvents", Packages: []string{pkgDB}, Target: TargetType,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.MCPEvents != nil {
					return fmt.Errorf("a class takes one @mcpEvents")
				}
				shape := fmt.Sprintf("@mcpEvents(part), part one of %s", strings.Join(ir.AllMCPEventsParts, ", "))
				if len(args) != 1 {
					return fmt.Errorf("@mcpEvents on %s takes one argument: %s", n.Type.Name, shape)
				}
				part, ok := args[0].(string)
				if !ok || !ir.IsMCPEventsPart(part) {
					return ArgErrorf(0, "@mcpEvents on %s: %v is no part of MCP Events: %s", n.Type.Name, args[0], shape)
				}
				n.Type.MCPEvents = &ir.MCPEventsDef{Part: part}
				return nil
			},
		},
		{
			Name: "mcpEvents", Packages: []string{pkgAPI}, Target: TargetOperationSet,
			Kinds: []string{string(ir.SchemaKindAPI)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.OperationSet.MCPEvents != nil {
					return fmt.Errorf("operation set %s has more than one @mcpEvents decorator", n.OperationSet.Name)
				}
				if len(args) != 1 {
					return fmt.Errorf("@mcpEvents on %s takes one argument: a DB table class", n.OperationSet.Name)
				}
				table, err := DecodeClassRef(args[0])
				if err != nil {
					return ArgErrorf(0, "@mcpEvents on %s: argument must be a database table class: %v", n.OperationSet.Name, err)
				}
				n.OperationSet.MCPEvents = &ir.MCPEventsSetConfig{Table: table}
				return nil
			},
		},
		{
			Name: "mcpEvent", Packages: []string{pkgAPI}, Target: TargetOperation,
			Kinds: []string{string(ir.SchemaKindAPI)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Field.MCPEvent != nil {
					return fmt.Errorf("operation %s has more than one @mcpEvent decorator", n.Field.Name)
				}
				cfg, err := parseMCPEventConfig(args)
				if err != nil {
					return err
				}
				n.Field.MCPEvent = cfg
				return nil
			},
		},
	}
}

func parseMCPTaskConfig(value any) (*ir.MCPTaskConfig, error) {
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("@mcp task must be an object literal")
	}
	cfg := &ir.MCPTaskConfig{}
	var ttlSetBy string
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		v := obj[key]
		switch key {
		case "mode":
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("@mcp task.mode must be a string literal")
			}
			cfg.Mode = s
		case "pollIntervalMs":
			n, ok := wholeNumber(v)
			if !ok {
				return nil, fmt.Errorf("@mcp task.pollIntervalMs must be a whole number")
			}
			cfg.PollIntervalMs = &n
		case "ttlSeconds":
			if ttlSetBy != "" {
				return nil, fmt.Errorf("@mcp task: specify only one of ttl or ttlSeconds")
			}
			n, ok := wholeNumber(v)
			if !ok {
				return nil, fmt.Errorf("@mcp task.ttlSeconds must be a whole number")
			}
			cfg.TTLSeconds = &n
			ttlSetBy = key
		case "ttl":
			if ttlSetBy != "" {
				return nil, fmt.Errorf("@mcp task: specify only one of ttl or ttlSeconds")
			}
			secs, ok := parsePositiveDurationSeconds(v)
			if !ok {
				return nil, fmt.Errorf("@mcp task.ttl must be a positive duration string (such as \"24h\" or \"30m\")")
			}
			cfg.TTLSeconds = &secs
			ttlSetBy = key
		case "cancellable":
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("@mcp task.cancellable must be a boolean literal")
			}
			cfg.Cancellable = &b
		default:
			return nil, fmt.Errorf("@mcp task has unknown option %q; it takes mode, pollIntervalMs, ttl, ttlSeconds and cancellable", key)
		}
	}
	if err := ir.ValidateMCPTaskConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func parseMCPEventConfig(args []any) (*ir.MCPEventConfig, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("@mcpEvent takes exactly one config object")
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@mcpEvent config must be an object literal")
	}
	cfg := &ir.MCPEventConfig{}
	var retentionSetBy, webhookTTLSetBy string
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		v := obj[key]
		switch key {
		case "name":
			s, ok := v.(string)
			if !ok {
				return nil, ArgErrorf(0, "@mcpEvent name must be a string literal")
			}
			cfg.Name = s
		case "event":
			s, ok := v.(string)
			if !ok {
				return nil, ArgErrorf(0, "@mcpEvent event must be a string literal")
			}
			cfg.Event = s
		case "description":
			s, ok := v.(string)
			if !ok {
				return nil, ArgErrorf(0, "@mcpEvent description must be a string literal")
			}
			cfg.Description = s
		case "modes":
			list, ok := v.([]any)
			if !ok || len(list) == 0 {
				return nil, ArgErrorf(0, "@mcpEvent modes must be a non-empty list of %q, %q, or %q", ir.MCPEventModePoll, ir.MCPEventModePush, ir.MCPEventModeWebhook)
			}
			for _, entry := range list {
				mode, ok := entry.(string)
				if !ok {
					return nil, ArgErrorf(0, "@mcpEvent modes entries must be strings")
				}
				cfg.Modes = append(cfg.Modes, mode)
			}
		case "retentionSeconds":
			if retentionSetBy != "" {
				return nil, ArgErrorf(0, "@mcpEvent: specify only one of retention or retentionSeconds")
			}
			n, ok := wholeNumber(v)
			if !ok {
				return nil, ArgErrorf(0, "@mcpEvent retentionSeconds must be a whole number")
			}
			cfg.RetentionSeconds = &n
			retentionSetBy = key
		case "retention":
			if retentionSetBy != "" {
				return nil, ArgErrorf(0, "@mcpEvent: specify only one of retention or retentionSeconds")
			}
			secs, ok := parsePositiveDurationSeconds(v)
			if !ok {
				return nil, ArgErrorf(0, "@mcpEvent retention must be a positive duration string (such as \"24h\" or \"30m\")")
			}
			cfg.RetentionSeconds = &secs
			retentionSetBy = key
		case "webhookMaxTtlSeconds":
			if webhookTTLSetBy != "" {
				return nil, ArgErrorf(0, "@mcpEvent: specify only one of webhookMaxTtl or webhookMaxTtlSeconds")
			}
			n, ok := wholeNumber(v)
			if !ok {
				return nil, ArgErrorf(0, "@mcpEvent webhookMaxTtlSeconds must be a whole number")
			}
			cfg.WebhookMaxTTLSeconds = &n
			webhookTTLSetBy = key
		case "webhookMaxTtl":
			if webhookTTLSetBy != "" {
				return nil, ArgErrorf(0, "@mcpEvent: specify only one of webhookMaxTtl or webhookMaxTtlSeconds")
			}
			secs, ok := parsePositiveDurationSeconds(v)
			if !ok {
				return nil, ArgErrorf(0, "@mcpEvent webhookMaxTtl must be a positive duration string (such as \"24h\" or \"1h\")")
			}
			cfg.WebhookMaxTTLSeconds = &secs
			webhookTTLSetBy = key
		default:
			return nil, ArgErrorf(0, "@mcpEvent has unknown option %q; it takes name, event, description, modes, retention, retentionSeconds, webhookMaxTtl and webhookMaxTtlSeconds", key)
		}
	}
	if err := ir.ValidateMCPEventConfig(cfg); err != nil {
		return nil, ArgErrorf(0, "invalid @mcpEvent config: %s", err)
	}
	return cfg, nil
}

func parseSubscribableMCPEvent(value any) (*ir.SubscribableMCPEventConfig, error) {
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("@subscribable: mcpEvent must be an object literal")
	}
	cfg := &ir.SubscribableMCPEventConfig{}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		v := obj[key]
		switch key {
		case "name":
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("@subscribable: mcpEvent.name must be a string literal")
			}
			cfg.Name = s
		case "description":
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("@subscribable: mcpEvent.description must be a string literal")
			}
			cfg.Description = s
		case "modes":
			list, ok := v.([]any)
			if !ok || len(list) == 0 {
				return nil, fmt.Errorf("@subscribable: mcpEvent.modes must be a non-empty list of %q or %q", ir.MCPEventModePoll, ir.MCPEventModePush)
			}
			for _, entry := range list {
				mode, ok := entry.(string)
				if !ok {
					return nil, fmt.Errorf("@subscribable: mcpEvent.modes entries must be strings")
				}
				cfg.Modes = append(cfg.Modes, mode)
			}
		default:
			return nil, fmt.Errorf("@subscribable: mcpEvent has unknown option %q; it takes name, description and modes", key)
		}
	}
	if err := ir.ValidateSubscribableMCPEventConfig(cfg); err != nil {
		return nil, fmt.Errorf("@subscribable: %s", err)
	}
	return cfg, nil
}

func parsePositiveDurationSeconds(value any) (int, bool) {
	s, ok := value.(string)
	if !ok {
		return 0, false
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < time.Second || d%time.Second != 0 {
		return 0, false
	}
	return int(d / time.Second), true
}
