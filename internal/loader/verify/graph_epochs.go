package verify

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/graphdesc"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// maxEpoch is the largest schema epoch, and the largest integer a number
// literal holds exactly: 2^53 - 1.
const maxEpoch = 1<<53 - 1

// graphKind is what the epoch step rules read of one member kind.
type graphKind struct {
	// roles are the columns history and pins find a row by, which no
	// transform names.
	roles map[string]bool
	// columns are every column of the kind's table.
	columns map[string]bool
}

// checkGraphEpochSteps holds a root's @versionGraph epochs to the rules
// they are read by (checkGraphEpochs). It reads the members as declared,
// before the expansion adds their role columns.
func checkGraphEpochSteps(schema *ir.Schema, td *ir.TypeDef, members []string, r *Result) {
	if len(td.VersionGraph.Epochs) == 0 {
		return
	}
	kinds := map[string]graphKind{}
	for _, name := range members {
		kinds[codegen.ToSnakeCase(name)] = graphKindOf(schema, td, schema.Types[name])
	}
	checkGraphEpochs(td.VersionGraph.Epochs, td.VersionGraph.SchemaEpoch, kinds, func(format string, args ...any) {
		r.errorf(td.Owner, "%s: @versionGraph %s", td.Name, fmt.Sprintf(format, args...))
	})
}

// graphKindOf is the kind member declares in the graph of root, as its
// descriptor will have it (graphdesc).
func graphKindOf(schema *ir.Schema, root, member *ir.TypeDef) graphKind {
	kind := graphKind{roles: map[string]bool{graphdesc.VersionColumn: true}, columns: map[string]bool{}}
	for _, column := range memberColumns {
		kind.roles[column] = true
	}
	for _, fd := range member.Fields {
		if fd.TypeRef.IsArray && sqlutil.IsTableRelation(schema, fd) {
			continue
		}
		column := sqlutil.ColumnNameIn(schema, fd)
		if fd.Key || fd.Name == "updatedBy" || relatesTo(fd, root.Name) {
			kind.roles[column] = true
		}
		kind.columns[column] = true
	}
	maps.Copy(kind.columns, kind.roles)
	return kind
}

// checkGraphEpochs reports each fault of a graph's epoch steps. Its rules
// are the version-graph core's (parse_steps in
// runtime/versiongraph/rust/src/upgrade.rs), which this module does not
// link, and the core's vectors hold it to them; and two that read the
// schema: a column a step leaves on a row is a column of its member, and a
// number is one the TypeScript reader holds exactly.
func checkGraphEpochs(steps []ir.GraphEpochStep, schemaEpoch int64, kinds map[string]graphKind, report func(format string, args ...any)) {
	// left holds, by kind, each column a transform wrote and no later one
	// took away, with the transform that wrote it last.
	left := map[string]map[string]string{}
	faults := 0
	fault := func(format string, args ...any) {
		faults++
		report(format, args...)
	}
	for i, step := range steps {
		at := fmt.Sprintf("epochs[%d]", i)
		switch {
		case step.Epoch < 1 || step.Epoch > maxEpoch:
			fault("%s.epoch must be an integer from 1 to %d, and is %d", at, int64(maxEpoch), step.Epoch)
		case step.Epoch > schemaEpoch:
			fault("%s.epoch %d is above schemaEpoch %d; a step is at the epoch whose rows it makes, so raise schemaEpoch with it", at, step.Epoch, schemaEpoch)
		case i > 0 && step.Epoch <= steps[i-1].Epoch:
			fault("%s.epoch %d follows epoch %d; the steps are listed in rising epoch order, each epoch once", at, step.Epoch, steps[i-1].Epoch)
		}
		if len(step.Kinds) == 0 {
			fault("%s.kinds names no kind; an epoch whose older rows read as they are has no step", at)
		}
		for _, name := range slices.Sorted(maps.Keys(step.Kinds)) {
			at := at + ".kinds." + name
			kind, ok := kinds[name]
			if !ok {
				fault("%s: the graph has no kind %q; its kinds are %s", at, name, strings.Join(slices.Sorted(maps.Keys(kinds)), ", "))
				continue
			}
			transforms := step.Kinds[name]
			if len(transforms) == 0 {
				fault("%s lists no transform", at)
			}
			if left[name] == nil {
				left[name] = map[string]string{}
			}
			for j, transform := range transforms {
				checkGraphEpochTransform(fmt.Sprintf("%s[%d]", at, j), name, transform, kind, left[name], fault)
			}
		}
	}
	if faults > 0 {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(left)) {
		for _, column := range slices.Sorted(maps.Keys(left[name])) {
			if !kinds[name].columns[column] {
				fault("%s writes column %q, which no later transform renames or drops, and which %s does not have; its columns are %s", left[name][column], column, name, strings.Join(contentColumns(kinds[name]), ", "))
			}
		}
	}
}

// contentColumns are the kind's columns a transform may name, sorted.
func contentColumns(kind graphKind) []string {
	var out []string
	for _, column := range slices.Sorted(maps.Keys(kind.columns)) {
		if !kind.roles[column] {
			out = append(out, column)
		}
	}
	return out
}

// checkGraphEpochTransform checks one transform of a kind and replays what
// it does to a row's column names in left.
func checkGraphEpochTransform(at, name string, t ir.GraphEpochTransform, kind graphKind, left map[string]string, fault func(format string, args ...any)) {
	set := 0
	for _, is := range []bool{t.Rename != nil, t.Drop != nil, t.Fill != nil, t.Map != nil} {
		if is {
			set++
		}
	}
	if set != 1 {
		fault("%s must be an object of one member: rename, drop, fill or map", at)
		return
	}
	column := func(at, column string) {
		switch {
		case column == "":
			fault("%s must name a column", at)
		case kind.roles[column]:
			fault("%s: %q is a role column of %s; history and commits find a row by its role columns, so no transform names one", at, column, name)
		}
	}
	switch {
	case t.Rename != nil:
		at += ".rename"
		column(at+".from", t.Rename.From)
		column(at+".to", t.Rename.To)
		if t.Rename.From == t.Rename.To && t.Rename.From != "" {
			fault("%s renames %q to itself", at, t.Rename.From)
		}
		delete(left, t.Rename.From)
		left[t.Rename.To] = at + ".to"
	case t.Drop != nil:
		column(at+".drop.column", t.Drop.Column)
		delete(left, t.Drop.Column)
	case t.Fill != nil:
		at += ".fill"
		column(at+".column", t.Fill.Column)
		if t.Fill.Value == nil {
			fault("%s.value must not be null, which a row without the column already reads as", at)
		}
		checkGraphEpochValue(at+".value", t.Fill.Value, fault)
		left[t.Fill.Column] = at + ".column"
	case t.Map != nil:
		at += ".map"
		column(at+".column", t.Map.Column)
		if len(t.Map.Values) == 0 {
			fault("%s.values must be a non-empty list of [old, new] pairs", at)
		}
		seen := map[string]bool{}
		for i, pair := range t.Map.Values {
			at := fmt.Sprintf("%s.values[%d]", at, i)
			if len(pair) != 2 {
				fault("%s must be an [old, new] pair", at)
				continue
			}
			checkGraphEpochValue(at+"[0]", pair[0], fault)
			checkGraphEpochValue(at+"[1]", pair[1], fault)
			old, err := json.Marshal(pair[0])
			if err != nil {
				fault("%s[0] is not a JSON value: %v", at, err)
				continue
			}
			if seen[string(old)] {
				fault("%s maps %s, which an earlier pair maps", at, old)
			}
			seen[string(old)] = true
		}
	}
}

// checkGraphEpochValue refuses a number, in a value at any depth, past the
// integers every reader of the schema holds exactly.
func checkGraphEpochValue(at string, value any, fault func(format string, args ...any)) {
	switch v := value.(type) {
	case float64:
		if math.Abs(v) > maxEpoch {
			fault("%s is past 2^53 - 1, where a number literal loses digits", at)
		}
	case []any:
		for i, item := range v {
			checkGraphEpochValue(fmt.Sprintf("%s[%d]", at, i), item, fault)
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			checkGraphEpochValue(at+"."+key, v[key], fault)
		}
	}
}
