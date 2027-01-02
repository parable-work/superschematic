package ormdef

import (
	"fmt"

	ir "github.com/parable-work/superschematic/ir"
)

// CalendarSource describes a date on a row or on one of its Recurrence
// occurrences (D152). Emitters that use SQL identifiers resolve the row
// fields in their own projections.
type CalendarSource struct {
	Name        string               `json:"name"`
	Kind        string               `json:"kind"`
	Title       string               `json:"title"`
	Color       string               `json:"color,omitempty"`
	Field       string               `json:"field,omitempty"`
	End         string               `json:"end,omitempty"`
	Owner       string               `json:"owner,omitempty"`
	Permission  string               `json:"permission,omitempty"`
	Occurrences *CalendarOccurrences `json:"occurrences,omitempty"`
}

// CalendarOccurrences records the Recurrence table and its columns for the
// row's key, an occurrence's key, wall due, due instant and state.
type CalendarOccurrences struct {
	Table string `json:"table"`
	Row   string `json:"row"`
	Key   string `json:"key"`
	Due   string `json:"due"`
	DueAt string `json:"dueAt"`
	State string `json:"state"`
}

// CalendarSources returns the named sources in their declaration order.
func (m *Model) CalendarSources(td *ir.TypeDef) ([]CalendarSource, error) {
	if td == nil {
		return nil, nil
	}
	var out []CalendarSource
	for i, source := range td.CalendarSources {
		entry := CalendarSource{
			Name:  ir.CalendarSourceName(td, i),
			Kind:  source.Kind,
			Title: source.Title,
			Color: source.Color,
			Field: source.Field,
			End:   source.End,
			Owner: source.Owner,
			// Permission is the schema's (#601).
			Permission: source.Permission,
		}
		if source.Occurrences {
			occurrences, err := m.occurrences(td)
			if err != nil {
				return nil, err
			}
			entry.Occurrences = occurrences
		}
		out = append(out, entry)
	}
	return out, nil
}

// The Go runtime receives SQL identifiers. TypeScript and Rust receive
// the raw names and quote them at query time.
func (model *Model) occurrences(td *ir.TypeDef) (*CalendarOccurrences, error) {
	schema := model.Schema
	var sub *ir.TypeDef
	for _, name := range model.Names {
		if schema.Types[name] == nil {
			continue
		}
		if m := schema.Types[name].BehaviorTable; m != nil && m.Row == td.Name && m.Use == "Recurrence" && m.Table == "occurrences" {
			sub = schema.Types[name]
		}
	}
	if sub == nil {
		return nil, fmt.Errorf("%s: table %s's @calendarSource dates occurrences, and it keeps no Recurrence occurrences", model.Generator, td.Name)
	}
	t := model.Tables[sub.Name]
	if t == nil {
		return nil, fmt.Errorf("%s: %s's occurrences are the type %s, which is no table of the schema", model.Generator, td.Name, sub.Name)
	}
	out := &CalendarOccurrences{Table: t.Name}
	if model.Generator == Go {
		out.Table = t.Quoted
	}
	for _, c := range t.Columns {
		if c.Def == nil {
			continue
		}
		name := c.Name
		if model.Generator == Go {
			name = c.Quoted
		}
		switch c.Def.Name {
		case sub.BehaviorTable.RowField:
			out.Row = name
		case "key":
			out.Key = name
		case "due":
			out.Due = name
		case "dueAt":
			out.DueAt = name
		case "state":
			out.State = name
		}
	}
	if out.Row == "" || out.Key == "" || out.DueAt == "" || out.State == "" {
		return nil, fmt.Errorf("%s: %s's occurrences table %s lacks a column the calendar reads", model.Generator, td.Name, t.Name)
	}
	return out, nil
}
