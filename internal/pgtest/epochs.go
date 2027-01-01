package pgtest

import (
	"fmt"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// The epoch step a test of the generated facades gives the Shelf graph of
// fixture-graph-columns-db, and the heading it maps, a text every language's
// string literal has to escape.
const (
	// GraphEpochsFixture is the service whose graph GraphEpochs are for.
	GraphEpochsFixture = "fixture-graph-columns-db"
	graphEpochsHeading = "Gr\\ains \"#`${x}` \"\"\" </b>"
)

// GraphEpochs are the epoch steps of GraphEpochsFixture's Shelf graph at
// schemaEpoch 1, one of each transform: a section once held its heading as
// title, its parent as above and a draft flag, had no order, and called its
// Grains by a name of its own.
func GraphEpochs() []ir.GraphEpochStep {
	return []ir.GraphEpochStep{{Epoch: 1, Kinds: map[string][]ir.GraphEpochTransform{"section": {
		{Rename: &ir.GraphEpochRename{From: "title", To: "heading_text"}},
		{Rename: &ir.GraphEpochRename{From: "above", To: "parent_section"}},
		{Drop: &ir.GraphEpochDrop{Column: "draft"}},
		{Fill: &ir.GraphEpochFill{Column: "sort_key", Value: "V"}},
		{Map: &ir.GraphEpochMap{Column: "heading_text", Values: [][]any{{graphEpochsHeading, "Grains"}}}},
	}}}}
}

// GraphEpochsSQL makes every commit GraphEpochsFixture's tables hold one
// written before the step of GraphEpochs: its schema epoch is 0, and history
// holds its sections as the table had them then. Live rows stay as they are,
// as a migration leaves them in the new shape.
func GraphEpochsSQL() string {
	return fmt.Sprintf(`UPDATE shelf_commit SET schema_epoch = 0;
UPDATE section_history SET data = (data - 'heading_text' - 'parent_section' - 'sort_key')
  || jsonb_build_object(
    'title', CASE data->>'heading_text' WHEN 'Grains' THEN '%s' ELSE data->>'heading_text' END,
    'above', data->'parent_section',
    'draft', true);
`, strings.ReplaceAll(graphEpochsHeading, "'", "''"))
}
