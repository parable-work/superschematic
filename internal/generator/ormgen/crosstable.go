package ormgen

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/ormdef"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
)

// The reads across tables in the Go ORM (D152, D155, D187): crosstable.go
// holds the database's calendar sources and search index, the
// definitions the schema runtime's crosstable package reads them by, and
// CrossTables, the crosstable.Host over the database: its pool, its
// access predicate (D180) and its grants. It is written for a database
// with a @calendarSource or a @searchable table. The search definition is
// tsgen's SearchableDefinition, member for member; the calendar's holds
// the columns a source is of, quoted, since a Go read across tables
// reads a table's rows by a statement held to the caller by the
// repository's own predicate, where TypeScript's reads them through the
// repository by its fields.

// CrossTablesModel is what crosstable.go is generated from: the
// definitions as the JSON crosstable.MustParse reads, each "" for none.
// SQLiteSearchable is the search definition on SQLite, for a database
// whose DB service lists the sqlite dialect (D186, #615): Postgres's, its
// words the FTS5 table beside the index in place of the weighed document,
// its key's type SQLite's and its index's audience compared through
// json_each, as tsgen's sqliteSearchable writes it. EnvironmentSearch is
// the environment's search index definition a search database holds (#740),
// and SearchesEnvironment reports a source database whose worker copies its
// index rows into the environment's index.
type CrossTablesModel struct {
	Calendar            string
	Searchable          string
	SQLiteSearchable    string
	EnvironmentSearch   string
	SearchesEnvironment bool
}

// crossTablesOf is the cross-table model of schema's tables, nil for a
// database with no calendar source and no @searchable table; with sqlite,
// it holds the search definition on SQLite too.
func crossTablesOf(definitions *ormdef.Model, sqlite bool) (*CrossTablesModel, error) {
	schema := definitions.Schema
	column := definitions.Column
	model := &CrossTablesModel{}
	calendar := map[string]calendarTableDef{}
	searchable := map[string]*ormdef.Searchable{}
	for _, name := range definitions.Names {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		if len(td.CalendarSources) > 0 {
			t := definitions.Tables[name]
			if t == nil {
				return nil, fmt.Errorf("ormgen: @calendarSource on %s: it has no table", name)
			}
			def := calendarTableDef{Table: t.Quoted, Live: sourceLive(t)}
			def.Key, def.KeyType, def.UUID = ormdef.Key(t)
			sources, err := definitions.CalendarSources(td)
			if err != nil {
				return nil, err
			}
			for _, source := range sources {
				entry := calendarSourceDef{Name: source.Name, Kind: source.Kind, Color: source.Color, Permission: source.Permission}
				title, err := column(name, source.Title)
				if err != nil {
					return nil, err
				}
				entry.Title = title.Quoted
				// A title of an Encrypted<T> field is its envelope, which the
				// read opens under the database's keys (#616).
				if title.Def != nil && title.Def.EncryptedAtRest {
					entry.TitleSealed, entry.TitleField = true, source.Title
				}
				if source.Field != "" {
					field, err := column(name, source.Field)
					if err != nil {
						return nil, err
					}
					entry.Field = field.Quoted
					entry.Timestamp = field.Def != nil && field.Def.TypeRef.Name == "Temporal.DateTime"
				}
				if source.End != "" {
					end, err := column(name, source.End)
					if err != nil {
						return nil, err
					}
					entry.End = end.Quoted
				}
				if source.Owner != "" {
					owner, err := column(name, source.Owner)
					if err != nil {
						if owner, err = column(name, source.Owner+"Id"); err != nil {
							return nil, err
						}
					}
					entry.Owner = owner.Quoted
					entry.OwnerUUID = owner.Filter == sqlutil.FilterUUID
				}
				entry.Occurrences = (*calendarOccurrencesDef)(source.Occurrences)
				def.Sources = append(def.Sources, entry)
			}
			calendar[name] = def
		}
		if td.Searchable != nil {
			def, err := definitions.Searchable(td)
			if err != nil {
				return nil, err
			}
			searchable[name] = def
		}
	}
	envSearch, err := ormdef.JSON(definitions.EnvironmentSearch())
	if err != nil {
		return nil, err
	}
	if len(calendar) == 0 && len(searchable) == 0 && envSearch == "" {
		return nil, nil
	}
	model.EnvironmentSearch = envSearch
	model.SearchesEnvironment = schema.SearchesEnvironment()
	if len(calendar) > 0 {
		data, err := json.Marshal(calendar)
		if err != nil {
			return nil, err
		}
		model.Calendar = string(data)
	}
	if len(searchable) > 0 {
		data, err := json.Marshal(searchable)
		if err != nil {
			return nil, err
		}
		model.Searchable = string(data)
		if sqlite {
			onSQLite := make(map[string]*ormdef.Searchable, len(searchable))
			for _, name := range slices.Sorted(maps.Keys(searchable)) {
				body, err := sqlutil.SearchBody(schema.Types[name], definitions.Tables[name], true)
				if err != nil {
					return nil, err
				}
				onSQLite[name] = searchable[name].SQLite(body, ormdef.Go)
			}
			if data, err = json.Marshal(onSQLite); err != nil {
				return nil, err
			}
			model.SQLiteSearchable = string(data)
		}
	}
	return model, nil
}

// calendarTableDef is crosstable.CalendarTable.
type calendarTableDef struct {
	Table   string              `json:"table"`
	Key     string              `json:"key"`
	KeyType string              `json:"keyType"`
	UUID    bool                `json:"uuid,omitempty"`
	Live    string              `json:"live,omitempty"`
	Sources []calendarSourceDef `json:"sources"`
}

// calendarSourceDef is crosstable.CalendarSource.
type calendarSourceDef struct {
	Name        string                  `json:"name"`
	Kind        string                  `json:"kind"`
	Color       string                  `json:"color,omitempty"`
	Title       string                  `json:"title"`
	Field       string                  `json:"field,omitempty"`
	End         string                  `json:"end,omitempty"`
	Timestamp   bool                    `json:"timestamp,omitempty"`
	Owner       string                  `json:"owner,omitempty"`
	OwnerUUID   bool                    `json:"ownerUuid,omitempty"`
	Permission  string                  `json:"permission,omitempty"`
	TitleSealed bool                    `json:"titleSealed,omitempty"`
	TitleField  string                  `json:"titleField,omitempty"`
	Occurrences *calendarOccurrencesDef `json:"occurrences,omitempty"`
}

// calendarOccurrencesDef omits an empty due column on the Go wire.
type calendarOccurrencesDef struct {
	Table string `json:"table"`
	Row   string `json:"row"`
	Key   string `json:"key"`
	Due   string `json:"due,omitempty"`
	DueAt string `json:"dueAt"`
	State string `json:"state"`
}

// BehaviorsWithoutJSON reports a table that composes behaviors with no
// use, deadline, change or event of its own, whose repository imports
// encoding/json for the behaviors and uses it nowhere: a table the core
// reads and writes for another's behavior, as a Recurrence's relative
// target (D152), which a Go server of fixture-recurrence-db first built
// (D187).
func (r Repository) BehaviorsWithoutJSON() bool {
	return r.HasBehaviors && len(r.Uses) == 0 && r.DeadlineQueue == "" && r.ChangeQueue == "" && r.EventQueue == "" && !r.Versioned && !r.HasJSONUnionCollections
}
