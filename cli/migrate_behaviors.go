package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/migrateplan"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/ir"
)

// behaviorImpact keeps the review out of the JSON the runner reads. A model
// alone does not tell us whether a Behavior is new or unchanged.
func (f *migratePlanFlags) behaviorImpact(cmd *cobra.Command, before, after *ir.Schema, from *sqlmigrate.Model, renames []sqlmigrate.Rename, env migrateplan.Env) (*migrateplan.BehaviorImpact, error) {
	if f.format == "json" {
		return nil, nil
	}
	if len(f.fromDocuments) > 0 {
		if before != nil {
			return nil, fmt.Errorf("--from-documents needs --from <model.json>; the service directory already supplies the previous schemas")
		}
		sources, err := readDocumentSources(cmd.InOrStdin(), f.fromDocuments)
		if err != nil {
			return nil, fmt.Errorf("--from-documents: %w", err)
		}
		before, err = migrateplan.BehaviorBaseline(sources, from, env)
		if err != nil {
			return nil, fmt.Errorf("--from-documents: %w", err)
		}
	}
	if from != nil && before == nil {
		if f.format == "behaviors" || f.timerSnapshot != "" {
			return nil, fmt.Errorf("the previous SQL model has no Behavior configurations; compare a previous service or give --from <model.json> with --from-documents")
		}
		if _, _, found := after.FindTableBehavior(); found {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "migrate plan: Behavior changes were not compared. Supply the previous schemas with --from-documents alongside --from <model.json> for a review.")
		}
		return nil, nil
	}
	var snapshot *migrateplan.TimerSnapshot
	if f.timerSnapshot != "" {
		data, err := os.ReadFile(f.timerSnapshot)
		if err != nil {
			return nil, fmt.Errorf("--timer-snapshot: %w", err)
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		snapshot = &migrateplan.TimerSnapshot{}
		if err := decoder.Decode(snapshot); err != nil {
			return nil, fmt.Errorf("--timer-snapshot: %w", err)
		}
		if len(bytes.TrimSpace(data[decoder.InputOffset():])) > 0 {
			return nil, fmt.Errorf("--timer-snapshot: expected a single JSON object")
		}
	}
	return migrateplan.CompareBehaviors(before, after, renames, snapshot)
}

// behaviorNotes prints a concise review. Full configurations stay in
// --format behaviors. No untrusted name can introduce a new SQL line.
func behaviorNotes(report *migrateplan.BehaviorImpact, markdown bool) string {
	if report == nil || len(report.Changes) == 0 {
		return ""
	}
	var out strings.Builder
	header, bullet, indent := "-- ", "--   ", "--     "
	if markdown {
		header, bullet, indent = "### ", "- ", "  - "
	}
	fmt.Fprintf(&out, "\n%sBehavior changes (review only)\n", header)
	for _, c := range report.Changes {
		label := c.Table + "." + c.Use
		if c.Use != c.Behavior {
			label += " (" + c.Behavior + ")"
		}
		quoted := strconv.QuoteToASCII(label)
		label = quoted[1 : len(quoted)-1]
		if markdown {
			label = html.EscapeString(label)
		}
		fmt.Fprintf(&out, "%s%s %s\n", bullet, label, c.Change)
		for _, d := range c.Deadlines {
			fmt.Fprintf(&out, "%s%s (%s)", indent, d.Name, d.Policy)
			if d.OldAfterMs != nil && d.NewAfterMs != nil && *d.OldAfterMs != *d.NewAfterMs {
				fmt.Fprintf(&out, " afterMs %d -> %d", *d.OldAfterMs, *d.NewAfterMs)
			}
			fmt.Fprintf(&out, ". %s", d.Review)
			if d.Pending != nil {
				fmt.Fprintf(&out, " %d pending.", *d.Pending)
			}
			if p := d.IfRecomputed; p != nil {
				fmt.Fprintf(&out, " Recomputing would change %d, with %d due immediately (%d newly due).", p.WouldChange, p.DueImmediately, p.NewlyDue)
			}
			out.WriteByte('\n')
		}
	}
	return out.String()
}
