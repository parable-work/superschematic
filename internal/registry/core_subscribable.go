package registry

import (
	"fmt"
	"maps"
	"slices"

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

// subscribableDecorator is @subscribable({ watches?, maxStreamsPerCaller?,
// minIntervalMs?, maxLifetimeSeconds? }) from @superschematic/api, on an API
// operation (#696). Verification checks the HTTP method, derives or validates
// watched tables against the API's database, and validates limits.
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
			return nil, ArgErrorf(0, "@subscribable takes no argument, or an options object: { watches?, maxStreamsPerCaller?, minIntervalMs?, maxLifetimeSeconds? }")
		}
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
			default:
				return nil, ArgErrorf(0, "@subscribable has no option %q; it takes watches, maxStreamsPerCaller, minIntervalMs and maxLifetimeSeconds", key)
			}
		}
		return cfg, nil
	default:
		return nil, fmt.Errorf("@subscribable takes at most one options object, and this has %d", len(args))
	}
}
