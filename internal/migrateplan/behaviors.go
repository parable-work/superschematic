package migrateplan

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/ir"
)

// BehaviorImpact accompanies a migration for review. It stays outside the
// runner's sealed plan: changing a rule can leave the SQL model identical.
type BehaviorImpact struct {
	Service string           `json:"service"`
	AsOfMs  *int64           `json:"asOfMs,omitempty"`
	Changes []BehaviorChange `json:"changes"`
}

// BehaviorChange addresses a use as the rules core does. Before and After
// are the canonical configurations, absent only when the use is absent.
type BehaviorChange struct {
	Table     string           `json:"table"`
	Use       string           `json:"use"`
	Behavior  string           `json:"behavior"`
	Change    string           `json:"change"`
	Before    json.RawMessage  `json:"before,omitempty"`
	After     json.RawMessage  `json:"after,omitempty"`
	Deadlines []DeadlineChange `json:"deadlines,omitempty"`
}

// DeadlineChange separates the rollout's effect on pending timers from
// what an operator might choose to recompute later.
type DeadlineChange struct {
	Name         string           `json:"name"`
	OldAfterMs   *int64           `json:"oldAfterMs,omitempty"`
	NewAfterMs   *int64           `json:"newAfterMs,omitempty"`
	Policy       string           `json:"policy"`
	Review       string           `json:"review"`
	Pending      *int             `json:"pending,omitempty"`
	IfRecomputed *TimerProjection `json:"ifRecomputed,omitempty"`
}

// TimerProjection counts the result of applying the new duration to the
// stored base times in a snapshot. DueImmediately includes already due rows.
type TimerProjection struct {
	WouldChange    int `json:"wouldChange"`
	DueImmediately int `json:"dueImmediately"`
	NewlyDue       int `json:"newlyDue"`
}

// TimerSnapshot is an offline export of the previous version's pending
// Timers deadlines, with timestamps in epoch milliseconds. An explicit []
// distinguishes a measured zero from no measurement.
type TimerSnapshot struct {
	Service string         `json:"service"`
	AsOfMs  *int64         `json:"asOfMs"`
	Pending []PendingTimer `json:"pending"`
}

// PendingTimer identifies one unfired, uncancelled deadline by its row key.
type PendingTimer struct {
	Table    string `json:"table"`
	Row      string `json:"row"`
	Deadline string `json:"deadline"`
	BaseAt   *int64 `json:"baseAt"`
	DueAt    *int64 `json:"dueAt"`
}

// BehaviorBaseline recovers the rules absent from a recorded SQL model.
// Checking the model catches mismatched documents, but two rule sets can
// have the same model, so the caller must supply the published documents.
// The sources their formulas give are not checked (#1314): they are what
// the database serves, whatever a check would say of them now.
func BehaviorBaseline(sources []Source, from *sqlmigrate.Model, env Env) (*ir.Schema, error) {
	if from == nil {
		return nil, fmt.Errorf("previous documents require a recorded model in from")
	}
	env.Service = from.Service
	env.checkFormulas = false
	env.recorded = from
	schema, err := Load(sources, from.Dialect, env)
	if err != nil {
		return nil, err
	}
	model, err := Model(schema, from.Dialect, env)
	if err != nil {
		return nil, err
	}
	if got, want := hashOf(model), hashOf(from); got != want {
		return nil, fmt.Errorf("previous documents resolve to model %s, expected the recorded model %s", got, want)
	}
	return schema, nil
}

type useKey struct {
	table, use, behavior string
}

func behaviorUses(schema *ir.Schema, renamed map[string]string) map[useKey]json.RawMessage {
	uses := map[useKey]json.RawMessage{}
	if schema == nil {
		return uses
	}
	for _, td := range schema.Types {
		for _, ref := range td.TableBehaviors() {
			table := sqlutil.TableName(td)
			config := ref.Config
			if len(config) == 0 {
				config = json.RawMessage("{}")
			}
			uses[useKey{cmp.Or(renamed[table], table), ref.UseID(), ref.Name}] = config
		}
	}
	return uses
}

// CompareBehaviors compares the resolved table uses, including parts of
// bundles and lowered General documents. A nil previous schema means an
// empty database, never a model whose documents are missing.
func CompareBehaviors(from, to *ir.Schema, renames []sqlmigrate.Rename, snapshot *TimerSnapshot) (*BehaviorImpact, error) {
	renamed := map[string]string{}
	for _, r := range renames {
		if !strings.Contains(r.From, ".") {
			renamed[r.From] = r.To
		}
	}
	before, after := behaviorUses(from, renamed), behaviorUses(to, nil)
	report := &BehaviorImpact{Service: to.Name, Changes: []BehaviorChange{}}
	var pending map[timerKey][]PendingTimer
	if snapshot != nil {
		var err error
		if pending, err = snapshot.index(to.Name, renamed); err != nil {
			return nil, fmt.Errorf("timer snapshot: %w", err)
		}
		report.AsOfMs = snapshot.AsOfMs
	}
	all := maps.Clone(before)
	maps.Copy(all, after)
	for _, k := range slices.SortedFunc(maps.Keys(all), func(a, b useKey) int {
		return cmp.Or(strings.Compare(a.table, b.table), strings.Compare(a.use, b.use), strings.Compare(a.behavior, b.behavior))
	}) {
		old, next := before[k], after[k]
		if bytes.Equal(old, next) && snapshot == nil {
			continue
		}
		change := BehaviorChange{Table: k.table, Use: k.use, Behavior: k.behavior, Before: old, After: next}
		if k.behavior == "Timers" {
			if err := change.compareDeadlines(pending, report.AsOfMs); err != nil {
				return nil, fmt.Errorf("%s.%s: %w", k.table, k.use, err)
			}
		}
		switch {
		case bytes.Equal(old, next):
			continue
		case old == nil:
			change.Change = "added"
		case next == nil:
			change.Change = "removed"
		default:
			change.Change = "changed"
		}
		report.Changes = append(report.Changes, change)
	}
	// Every deadline from the previous schema has consumed its rows.
	if len(pending) > 0 {
		var unknown []string
		for key := range pending {
			unknown = append(unknown, key.table+"."+key.deadline)
		}
		slices.Sort(unknown)
		return nil, fmt.Errorf("timer snapshot: unknown previous deadline %s", unknown[0])
	}
	return report, nil
}

type timerKey struct {
	table, deadline string
}

func (s *TimerSnapshot) index(service string, renamed map[string]string) (map[timerKey][]PendingTimer, error) {
	if s.Service != service {
		return nil, fmt.Errorf("service %q, expected %q", s.Service, service)
	}
	if s.AsOfMs == nil || s.Pending == nil {
		return nil, fmt.Errorf("give asOfMs and pending")
	}
	pending := map[timerKey][]PendingTimer{}
	seen := map[[3]string]bool{}
	for i, row := range s.Pending {
		if row.Table == "" || row.Row == "" || row.Deadline == "" || row.BaseAt == nil || row.DueAt == nil {
			return nil, fmt.Errorf("pending[%d] needs table, row, deadline, baseAt and dueAt", i)
		}
		key := timerKey{cmp.Or(renamed[row.Table], row.Table), row.Deadline}
		id := [3]string{key.table, key.deadline, row.Row}
		if seen[id] {
			return nil, fmt.Errorf("duplicate deadline in pending[%d]", i)
		}
		seen[id] = true
		pending[key] = append(pending[key], row)
	}
	return pending, nil
}

type timerConfig struct {
	Status     string                     `json:"status"`
	Permission string                     `json:"permission"`
	Deadlines  map[string]json.RawMessage `json:"deadlines"`
}

type timerRule struct {
	Start json.RawMessage `json:"start"`
	Until json.RawMessage `json:"until"`
	// The loader validates this as a bounded integer. Accept equivalent
	// JSON numeric spellings such as 1e3 just as the loader does.
	AfterMs float64 `json:"afterMs"`
}

func (c *BehaviorChange) compareDeadlines(pending map[timerKey][]PendingTimer, asOf *int64) error {
	var before, after timerConfig
	if c.Before != nil {
		if err := json.Unmarshal(c.Before, &before); err != nil {
			return err
		}
	}
	if c.After != nil {
		if err := json.Unmarshal(c.After, &after); err != nil {
			return err
		}
	}
	names := map[string]json.RawMessage{}
	maps.Copy(names, before.Deadlines)
	maps.Copy(names, after.Deadlines)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		old, next := before.Deadlines[name], after.Deadlines[name]
		key := timerKey{c.Table, name}
		rows := pending[key]
		if old != nil {
			delete(pending, key)
		}
		if bytes.Equal(old, next) && before.Status == after.Status {
			continue
		}
		d := DeadlineChange{Name: name}
		var a, b timerRule
		if old != nil {
			if err := json.Unmarshal(old, &a); err != nil {
				return err
			}
			d.OldAfterMs = new(int64(a.AfterMs))
			if asOf != nil {
				d.Pending = new(len(rows))
			}
		}
		if next != nil {
			if err := json.Unmarshal(next, &b); err != nil {
				return err
			}
			d.NewAfterMs = new(int64(b.AfterMs))
		}
		switch {
		case old == nil:
			d.Policy = "add"
			d.Review = "No automatic backfill. Existing rows reconcile on writes. A create deadline needs a recorded start."
		case c.After == nil:
			d.Policy = "remove"
			d.Review = "Review pending deadlines before dropping the Timers storage."
		case next == nil:
			d.Policy = "remove"
			d.Review = "The next reconciliation or due delivery clears this deadline without firing it."
		case !bytes.Equal(a.Start, b.Start) || !bytes.Equal(a.Until, b.Until) || before.Status != after.Status:
			d.Policy = "review"
			d.Review = "Review current row facts before resetting. Reconciliation may move or cancel this deadline."
		default:
			d.Policy = "preserve"
			d.Review = "Pending deadlines keep their due time until their start changes. New firings use the new rules."
			if a.AfterMs != b.AfterMs {
				if after.Permission == "" {
					d.Review += " No Timers permission is configured, so resetTimer is forbidden."
				} else {
					d.Review += " A separate authorized resetTimer can undo snoozes and make deadlines immediately due. Review late notifications first."
				}
				if asOf != nil {
					p, err := projectTimers(rows, *d.NewAfterMs, *asOf)
					if err != nil {
						return fmt.Errorf("deadline %s: %w", name, err)
					}
					d.IfRecomputed = p
				}
			}
		}
		c.Deadlines = append(c.Deadlines, d)
	}
	return nil
}

// projectTimers uses the stored time, not baseAt + oldAfterMs: an operator
// may have snoozed the deadline since it was armed.
func projectTimers(rows []PendingTimer, afterMs, asOf int64) (*TimerProjection, error) {
	p := &TimerProjection{}
	for _, row := range rows {
		due := *row.BaseAt + afterMs
		if (due < *row.BaseAt) != (afterMs < 0) {
			return nil, fmt.Errorf("recomputed time overflows epoch milliseconds")
		}
		if due != *row.DueAt {
			p.WouldChange++
		}
		if due <= asOf {
			p.DueImmediately++
			if *row.DueAt > asOf {
				p.NewlyDue++
			}
		}
	}
	return p, nil
}
