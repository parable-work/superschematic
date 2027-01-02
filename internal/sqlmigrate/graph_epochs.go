package sqlmigrate

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// The schema declares a version graph's epoch steps (@versionGraph epochs,
// #1254): how a row committed before a schema epoch reads at it. A plan
// advises and writes none: it knows which columns moved from one version to
// the next, and not what a value now means, nor the steps older commits
// still need.

// kindOf is the name a graph's epoch steps call the rows of member table t
// by, which is its kind in the graph's descriptor.
func kindOf(t *Table) string {
	return codegen.ToSnakeCase(t.Origin)
}

// replay is the name a column of kind goes by once every step of g above
// epoch has run on a row that holds it as column, "" when one drops it, and
// the epoch of the last step that changed it, 0 for none.
func (g *Graph) replay(kind, column string, epoch int64) (string, int64) {
	var at int64
	for _, step := range g.EpochSteps {
		if step.Epoch <= epoch {
			continue
		}
		for _, t := range step.Kinds[kind] {
			switch {
			case t.Rename != nil && t.Rename.From == column:
				column, at = t.Rename.To, step.Epoch
			case t.Drop != nil && t.Drop.Column == column:
				return "", step.Epoch
			}
		}
	}
	return column, at
}

// written is the epoch of the last step of g above epoch that fills column
// of kind or renames another to it, or 0.
func (g *Graph) written(kind, column string, epoch int64) int64 {
	var at int64
	for _, step := range g.EpochSteps {
		if step.Epoch <= epoch {
			continue
		}
		for _, t := range step.Kinds[kind] {
			if t.Fill != nil && t.Fill.Column == column || t.Rename != nil && t.Rename.To == column {
				at = step.Epoch
			}
		}
	}
	return at
}

// epochStepNote says how a commit from before the plan reads a column of
// member table tt it renames, drops (after is nil) or adds required (before is
// nil): through the epoch step the new version declares, or through none, and
// then which one to declare. It is empty for a change that leaves the row's
// columns as they are, and for a table that is a member in one version only.
// From a model read from a database, whose commits are of an epoch it does not
// know, a step at any epoch may read them.
func (d *differ) epochStepNote(from, to *Graph, tt *Table, before, after *Column) string {
	if from == nil || to == nil || tt == nil {
		return ""
	}
	if before != nil && after != nil && before.Name != after.Name && graphRole(d.to, tt, after) {
		// A step drops what a role column of the new version held under another
		// name: it may not name the role column.
		after = nil
	}
	kind, deployed := kindOf(tt), []int64{int64(from.SchemaEpoch)}
	if from.epochUnknown {
		deployed = []int64{0}
		for _, step := range to.EpochSteps {
			deployed = append(deployed, step.Epoch)
		}
	}
	// becomes is the epoch of the step that leaves before's value in the
	// column named name, or in none for "", or 0 when no step does.
	becomes := func(name string) int64 {
		for _, epoch := range deployed {
			if now, at := to.replay(kind, before.Name, epoch); now == name {
				return at
			}
		}
		return 0
	}
	var change, transform string
	switch {
	case after == nil:
		if at := becomes(""); at > 0 {
			return fmt.Sprintf(" The graph's epoch step at %d drops %s from their rows.", at, before.Name)
		}
		change, transform = "drops "+before.Name, fmt.Sprintf("drop: { column: %q }", before.Name)
	case before == nil:
		if after.Nullable || after.Generated != "" {
			return ""
		}
		if at := to.written(kind, after.Name, deployed[0]); at > 0 {
			return fmt.Sprintf(" The graph's epoch step at %d gives their rows %s.", at, after.Name)
		}
		change, transform = "gives them "+after.Name, fmt.Sprintf("fill: { column: %q, value: ... }", after.Name)
	case before.Name != after.Name:
		if at := becomes(after.Name); at > 0 {
			return fmt.Sprintf(" The graph's epoch step at %d renames %s to %s in their rows.", at, before.Name, after.Name)
		}
		if at := becomes(""); at > 0 {
			return fmt.Sprintf(" The graph's epoch step at %d drops %s from their rows, so they read without it.", at, before.Name)
		}
		change, transform = fmt.Sprintf("renames %s to %s", before.Name, after.Name), fmt.Sprintf("rename: { from: %q, to: %q }", before.Name, after.Name)
	default:
		return ""
	}
	note := fmt.Sprintf(" No epoch step %s, and without one they may not read: ", change)
	if from.epochUnknown {
		return note + fmt.Sprintf("declare { %s } for %s in the graph's @versionGraph epochs, in a step above the epoch they were made at.", transform, kind)
	}
	raise, epoch := "", int64(to.SchemaEpoch)
	if epoch <= deployed[0] {
		epoch = deployed[0] + 1
		raise = fmt.Sprintf("raise schemaEpoch to %d and ", epoch)
	}
	declare := fmt.Sprintf("declare { epoch: %d, kinds: { %s: [{ %s }] } } in the graph's @versionGraph epochs", epoch, kind, transform)
	if stepAt(to.EpochSteps, epoch) != nil {
		declare = fmt.Sprintf("add { %s } to the transforms of %s in the graph's epoch step at %d", transform, kind, epoch)
	}
	return note + raise + declare + "."
}

// stepAt is the step at epoch, or nil.
func stepAt(steps []ir.GraphEpochStep, epoch int64) *ir.GraphEpochStep {
	i := slices.IndexFunc(steps, func(s ir.GraphEpochStep) bool { return s.Epoch == epoch })
	if i < 0 {
		return nil
	}
	return &steps[i]
}

// sameTransforms reports whether two lists of transforms are the same
// document.
func sameTransforms(a, b []ir.GraphEpochTransform) bool {
	if len(a) != len(b) {
		return false
	}
	before, err := json.Marshal(a)
	if err != nil {
		return false
	}
	after, err := json.Marshal(b)
	return err == nil && string(before) == string(after)
}

// lateSteps says what each epoch step the plan adds, changes or removes
// behind the deployed schema epoch does to the commits of a member of kind:
// the previous version has written commits at that epoch, which took the
// steps it had for granted. A step above the previous version's epoch is the
// plan's own, and is none. prevKind is what the previous version calls the
// kind.
func lateSteps(from, to *Graph, prevKind, kind string) []string {
	var epochs []int64
	for _, step := range from.EpochSteps {
		epochs = append(epochs, step.Epoch)
	}
	for _, step := range to.EpochSteps {
		if step.Epoch <= int64(from.SchemaEpoch) && stepAt(from.EpochSteps, step.Epoch) == nil {
			epochs = append(epochs, step.Epoch)
		}
	}
	slices.Sort(epochs)
	var out []string
	for _, epoch := range epochs {
		var before, after []ir.GraphEpochTransform
		if step := stepAt(from.EpochSteps, epoch); step != nil {
			before = step.Kinds[prevKind]
		}
		if step := stepAt(to.EpochSteps, epoch); step != nil {
			after = step.Kinds[kind]
		}
		if sameTransforms(before, after) {
			continue
		}
		at := fmt.Sprintf("The epoch step at %d of version graph %s", epoch, to.Name)
		switch {
		case len(before) == 0:
			out = append(out, fmt.Sprintf(
				"%s gains transforms of %s after the graph has reached schemaEpoch %d: a commit of epoch %d or later was made without them, and is refused (schema_epoch) when it holds a row an older commit pinned. Declare them at an epoch above %d instead.",
				at, kind, from.SchemaEpoch, epoch, from.SchemaEpoch))
		case len(after) == 0:
			out = append(out, fmt.Sprintf(
				"%s loses its transforms of %s: commits from before epoch %d read those rows without them, and may not read. Keep a step for as long as a commit from before it is read.",
				at, kind, epoch))
		default:
			out = append(out, fmt.Sprintf(
				"%s changes its transforms of %s after the graph has reached schemaEpoch %d: commits from before epoch %d no longer read as they did. Declare the change as transforms at an epoch above %d instead.",
				at, kind, from.SchemaEpoch, epoch, from.SchemaEpoch))
		}
	}
	return out
}

// graphContentMoves says which columns of member table tt join or leave the
// graph's content while they stay.
func (d *differ) graphContentMoves(ft, tt *Table, fromContent, toContent map[string]bool) string {
	var joins, leaves []string
	for _, tc := range tt.Columns {
		fc := columnNamed(ft, d.renames.prevColumn(tt.Name, tc.Name))
		switch {
		case fc == nil || fromContent[fc.Name] == toContent[tc.Name]:
		case toContent[tc.Name]:
			joins = append(joins, fieldOf(tt, tc))
		default:
			leaves = append(leaves, fieldOf(tt, tc))
		}
	}
	var moves []string
	if len(joins) > 0 {
		moves = append(moves, joinAnd(joins)+" "+verb(len(joins), "joins", "join"))
	}
	if len(leaves) > 0 {
		moves = append(moves, joinAnd(leaves)+" "+verb(len(leaves), "leaves", "leave"))
	}
	return strings.Join(moves, " and ")
}
