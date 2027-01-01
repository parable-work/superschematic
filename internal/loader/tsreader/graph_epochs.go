package tsreader

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// graphEpochs reads @versionGraph's epochs, the graph's epoch steps, from
// its evaluated value. It refuses what the IR's types cannot hold, naming
// the member (epochs[0].kinds.part[1].map.values); the verification pass
// checks the steps themselves for every form (verify.checkGraphEpochs). An
// empty list is none.
func graphEpochs(value any) ([]ir.GraphEpochStep, error) {
	list, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("epochs must be a list of steps")
	}
	var out []ir.GraphEpochStep
	for i, item := range list {
		at := fmt.Sprintf("epochs[%d]", i)
		members, err := epochMembers(at, item, "epoch", "kinds")
		if err != nil {
			return nil, err
		}
		epoch, ok := members["epoch"].(float64)
		if !ok || epoch != float64(int64(epoch)) {
			return nil, fmt.Errorf("%s.epoch must be an integer literal", at)
		}
		kinds, ok := members["kinds"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s.kinds must be an object of each kind's transforms", at)
		}
		step := ir.GraphEpochStep{Epoch: int64(epoch), Kinds: make(map[string][]ir.GraphEpochTransform, len(kinds))}
		for _, kind := range slices.Sorted(maps.Keys(kinds)) {
			at := at + ".kinds." + kind
			items, ok := kinds[kind].([]any)
			if !ok {
				return nil, fmt.Errorf("%s must be a list of transforms", at)
			}
			transforms := make([]ir.GraphEpochTransform, len(items))
			for j, item := range items {
				if transforms[j], err = graphEpochTransform(fmt.Sprintf("%s[%d]", at, j), item); err != nil {
					return nil, err
				}
			}
			step.Kinds[kind] = transforms
		}
		out = append(out, step)
	}
	return out, nil
}

// epochChangeArgs are each transform's arguments, every one of which
// it takes.
var epochChangeArgs = map[string][]string{
	"rename": {"from", "to"},
	"drop":   {"column"},
	"fill":   {"column", "value"},
	"map":    {"column", "values"},
}

// graphEpochTransform reads one transform, an object whose one member names
// it and holds its arguments.
func graphEpochTransform(at string, value any) (ir.GraphEpochTransform, error) {
	var out ir.GraphEpochTransform
	transform, ok := value.(map[string]any)
	if !ok || len(transform) != 1 {
		return out, fmt.Errorf("%s must be an object of one member: rename, drop, fill or map", at)
	}
	name := slices.Collect(maps.Keys(transform))[0]
	names, ok := epochChangeArgs[name]
	if !ok {
		return out, fmt.Errorf("%s has unknown key %q; a transform is rename, drop, fill or map", at, name)
	}
	at += "." + name
	args, err := epochMembers(at, transform[name], names...)
	if err != nil {
		return out, err
	}
	columns := map[string]string{}
	for _, name := range names {
		if name == "value" || name == "values" {
			continue
		}
		if columns[name], ok = args[name].(string); !ok {
			return out, fmt.Errorf("%s.%s must name a column as a string literal", at, name)
		}
	}
	switch name {
	case "rename":
		out.Rename = &ir.GraphEpochRename{From: columns["from"], To: columns["to"]}
	case "drop":
		out.Drop = &ir.GraphEpochDrop{Column: columns["column"]}
	case "fill":
		out.Fill = &ir.GraphEpochFill{Column: columns["column"], Value: args["value"]}
	case "map":
		out.Map = &ir.GraphEpochMap{Column: columns["column"]}
		pairs, ok := args["values"].([]any)
		if !ok {
			return out, fmt.Errorf("%s.values must be a list of [old, new] pairs", at)
		}
		for i, item := range pairs {
			pair, ok := item.([]any)
			if !ok {
				return out, fmt.Errorf("%s.values[%d] must be an [old, new] pair", at, i)
			}
			out.Map.Values = append(out.Map.Values, pair)
		}
	}
	return out, nil
}

// epochMembers is the object at a path, which has exactly the members
// named.
func epochMembers(at string, value any, names ...string) (map[string]any, error) {
	members, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an object of %s", at, strings.Join(names, " and "))
	}
	for _, name := range names {
		if _, ok := members[name]; !ok {
			return nil, fmt.Errorf("%s has no %s", at, name)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(members)) {
		if !slices.Contains(names, key) {
			return nil, fmt.Errorf("%s has unknown key %q", at, key)
		}
	}
	return members, nil
}
