package registry

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	ir "github.com/parable-work/superschematic/ir"
)

// notifyChangesDecorator is @notifyChanges({ by? }) from @superschematic/db,
// on a DB table (#696): sqlgen emits a Postgres trigger calling pg_notify on
// ir.SubscriptionNotifyChannel after insert, update, or delete.
func notifyChangesDecorator() DecoratorSpec {
	return DecoratorSpec{
		Name: "notifyChanges", Packages: []string{pkgDB}, Target: TargetType,
		Kinds: []string{string(ir.SchemaKindDB)},
		Apply: func(n Node, args []any, _ Site) error {
			if n.Type.NotifyChanges != nil {
				return fmt.Errorf("type %s has more than one @notifyChanges decorator", n.Type.Name)
			}
			def, err := notifyChangesDef(args)
			if err != nil {
				return err
			}
			n.Type.NotifyChanges = def
			return nil
		},
	}
}

func notifyChangesDef(args []any) (*ir.NotifyChangesDef, error) {
	def := &ir.NotifyChangesDef{}
	switch len(args) {
	case 0:
		return def, nil
	case 1:
		obj, ok := args[0].(map[string]any)
		if !ok {
			return nil, ArgErrorf(0, "@notifyChanges takes no argument, or an options object: { by?: [...] }")
		}
		for _, key := range slices.Sorted(maps.Keys(obj)) {
			switch key {
			case "by":
				list, ok := obj[key].([]any)
				if !ok {
					return nil, ArgErrorf(0, "@notifyChanges: by must be a list of field or relation key names, such as [\"userId\"]")
				}
				for _, entry := range list {
					member, ok := entry.(string)
					if !ok || member == "" {
						return nil, ArgErrorf(0, "@notifyChanges: by entries must be non-empty field or relation key names")
					}
					if slices.Contains(def.By, member) {
						return nil, ArgErrorf(0, "@notifyChanges: by names %q twice", member)
					}
					def.By = append(def.By, member)
				}
			default:
				return nil, ArgErrorf(0, "@notifyChanges has no option %q; it takes by", key)
			}
		}
		return def, nil
	default:
		return nil, fmt.Errorf("@notifyChanges takes at most one options object, and this has %d", len(args))
	}
}

// subscribableDecorator is @subscribable({ watches?, mode?, cursorField?,
// maxBackfillRows?, retentionWindowSeconds?, retentionWindow?,
// maxStreamsPerCaller?, minIntervalMs?, maxLifetimeSeconds? }) from
// @superschematic/api, on an API operation (#696, #927). Verification checks
// the HTTP method, derives or validates watched tables against the API's
// database, and validates limits and delta cursor constraints.
func subscribableDecorator() DecoratorSpec {
	return DecoratorSpec{
		Name: "subscribable", Packages: []string{pkgAPI}, Target: TargetOperation,
		Kinds: []string{string(ir.SchemaKindAPI)},
		Apply: func(n Node, args []any, _ Site) error {
			if n.Field.Subscribable != nil {
				return fmt.Errorf("operation %s has more than one @subscribable decorator", n.Field.Name)
			}
			cfg, err := subscribableConfig(args)
			if err != nil {
				return err
			}
			n.Field.Subscribable = cfg
			return nil
		},
	}
}

func subscribableConfig(args []any) (*ir.SubscribableConfig, error) {
	cfg := &ir.SubscribableConfig{}
	switch len(args) {
	case 0:
		return cfg, nil
	case 1:
		obj, ok := args[0].(map[string]any)
		if !ok {
			return nil, ArgErrorf(0, "@subscribable takes no argument, or an options object: { watches?, mode?, cursorField?, maxBackfillRows?, retentionWindowSeconds?, maxStreamsPerCaller?, minIntervalMs?, maxLifetimeSeconds? }")
		}
		var retentionSetBy string
		for _, key := range slices.Sorted(maps.Keys(obj)) {
			value := obj[key]
			switch key {
			case "watches":
				list, ok := value.([]any)
				if !ok || len(list) == 0 {
					return nil, ArgErrorf(0, "@subscribable: watches must be a non-empty list of database table classes, such as [Order]")
				}
				for _, entry := range list {
					class, err := DecodeClassRef(entry)
					if err != nil {
						return nil, ArgErrorf(0, "@subscribable: watches entries must be database table classes: %v", err)
					}
					if slices.Contains(cfg.Watches, class) {
						return nil, ArgErrorf(0, "@subscribable: watches names %s twice", class)
					}
					cfg.Watches = append(cfg.Watches, class)
				}
			case "mode":
				mode, ok := value.(string)
				if !ok || (mode != ir.SubscribableModeSnapshot && mode != ir.SubscribableModeDelta) {
					return nil, ArgErrorf(0, "@subscribable: mode must be %q or %q", ir.SubscribableModeSnapshot, ir.SubscribableModeDelta)
				}
				cfg.Mode = mode
			case "cursorField":
				field, ok := value.(string)
				if !ok || strings.TrimSpace(field) == "" {
					return nil, ArgErrorf(0, "@subscribable: cursorField must be a non-empty field name")
				}
				cfg.CursorField = strings.TrimSpace(field)
			case "maxBackfillRows":
				n, ok := wholeNumber(value)
				if !ok || n < 1 {
					return nil, ArgErrorf(0, "@subscribable: maxBackfillRows must be a whole number of at least 1")
				}
				cfg.MaxBackfillRows = &n
			case "retentionWindowSeconds":
				if retentionSetBy != "" {
					return nil, ArgErrorf(0, "@subscribable: specify only one of retentionWindowSeconds or retentionWindow")
				}
				n, ok := wholeNumber(value)
				if !ok || n < 1 {
					return nil, ArgErrorf(0, "@subscribable: retentionWindowSeconds must be a whole number of at least 1")
				}
				cfg.RetentionWindowSeconds = &n
				retentionSetBy = key
			case "retentionWindow":
				if retentionSetBy != "" {
					return nil, ArgErrorf(0, "@subscribable: specify only one of retentionWindowSeconds or retentionWindow")
				}
				secs, ok := parseRetentionWindowSeconds(value)
				if !ok || secs < 1 {
					return nil, ArgErrorf(0, "@subscribable: retentionWindow must be a positive duration (such as \"1h\" or \"30m\") or whole seconds >= 1")
				}
				cfg.RetentionWindowSeconds = &secs
				retentionSetBy = key
			case "maxStreamsPerCaller":
				n, ok := wholeNumber(value)
				if !ok || n < 1 {
					return nil, ArgErrorf(0, "@subscribable: maxStreamsPerCaller must be a whole number of at least 1")
				}
				cfg.MaxStreamsPerCaller = &n
			case "minIntervalMs":
				n, ok := wholeNumber(value)
				if !ok || n < 0 {
					return nil, ArgErrorf(0, "@subscribable: minIntervalMs must be a whole number of at least 0")
				}
				cfg.MinIntervalMs = &n
			case "maxLifetimeSeconds":
				n, ok := wholeNumber(value)
				if !ok || n < 1 {
					return nil, ArgErrorf(0, "@subscribable: maxLifetimeSeconds must be a whole number of at least 1")
				}
				cfg.MaxLifetimeSeconds = &n
			case "mcpEvent":
				mcpEv, err := parseSubscribableMCPEvent(value)
				if err != nil {
					return nil, ArgErrorf(0, "%s", err)
				}
				cfg.MCPEvent = mcpEv
			default:
				return nil, ArgErrorf(0, "@subscribable has no option %q; it takes watches, mode, cursorField, maxBackfillRows, retentionWindowSeconds, retentionWindow, maxStreamsPerCaller, minIntervalMs, maxLifetimeSeconds and mcpEvent", key)
			}
		}
		if cfg.Mode == ir.SubscribableModeDelta && cfg.CursorField == "" {
			return nil, ArgErrorf(0, "@subscribable: mode %q requires cursorField", ir.SubscribableModeDelta)
		}
		if cfg.Mode == ir.SubscribableModeSnapshot && cfg.CursorField != "" {
			return nil, ArgErrorf(0, "@subscribable: cursorField %q is only valid when mode is %q", cfg.CursorField, ir.SubscribableModeDelta)
		}
		if cfg.MCPEvent != nil && cfg.EffectiveMode() != ir.SubscribableModeDelta {
			return nil, ArgErrorf(0, "@subscribable: mcpEvent requires mode %q", ir.SubscribableModeDelta)
		}
		return cfg, nil
	default:
		return nil, fmt.Errorf("@subscribable takes at most one options object, and this has %d", len(args))
	}
}

func parseRetentionWindowSeconds(value any) (int, bool) {
	if n, ok := wholeNumber(value); ok {
		return n, n >= 1
	}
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
