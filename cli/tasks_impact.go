package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/tasks/impact"
	"github.com/parable-work/superschematic/ir"
)

func newTasksImpactCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "impact <base-ir> <head-ir>",
		Short: "Report which API operations a change to a compiled schema reaches",
		Long: `Compare two JSON files from build --emit-ir for one API. Print the
operations whose requests, responses or metadata changed, and any gaps
in the analysis. This report is advisory. It never selects or skips tasks.`,
		Example: "  superschematic tasks impact base.json head.json",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			base, err := readImpactSchema(args[0])
			if err != nil {
				return fmt.Errorf("tasks impact: base: %w", err)
			}
			head, err := readImpactSchema(args[1])
			if err != nil {
				return fmt.Errorf("tasks impact: head: %w", err)
			}
			report, err := impact.Compare(base, head)
			if err != nil {
				return fmt.Errorf("tasks impact: %w", err)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		},
	}
}

func readImpactSchema(path string) (*ir.Schema, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// The IR retains raw JSON for extensions. Object key order or indentation
	// in those values must not look like a change to an operation.
	canonical, err := ir.CanonicalJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var schema ir.Schema
	dec := json.NewDecoder(bytes.NewReader(canonical))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&schema); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &schema, nil
}
