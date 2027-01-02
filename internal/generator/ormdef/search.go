package ormdef

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// Searchable is the search index and its source columns (D155).
// The pieces let emitters preserve their historical SQLite JSON field order.
type Searchable struct {
	SearchIndex
	SearchColumns
	SQLiteIndex
	SearchTenant
}

// searchIndexAlias is the alias a search names the index by, which
// Document's expression qualifies its columns with.
const searchIndexAlias = "si"

// SearchIndex describes the weighted Postgres document.
type SearchIndex struct {
	// Index is the index table, quoted, and Document the expression of an
	// index row's weighed words over it as searchIndexAlias.
	Index    string `json:"index"`
	Document string `json:"document"`
	// Queue is the @queue class whose worker re-indexes rows written to this
	// table (D155), woken after ORM writes that affect at least one row.
	Queue string `json:"queue,omitempty"`
	// Config is the text search configuration the index's words are in
	// on Postgres, when it is not simple: search_unaccent, which folds
	// diacritics (#740).
	Config string `json:"config,omitempty"`
}

// SQLiteIndex gives the FTS5 replacement and optional audience predicate.
type SQLiteIndex struct {
	// FTS is the FTS5 table of the index's words on SQLite, quoted, which
	// a search there matches and ranks in place of Document (D186).
	FTS string `json:"fts,omitempty"`
	// IndexAudience is how the index's audience is compared on SQLite.
	IndexAudience *SearchIndexAudience `json:"indexAudience,omitempty"`
}

// SearchColumns selects the source values for an index entry.
type SearchColumns struct {
	// Table is the table, quoted; Key its key column, quoted, KeyType the
	// key column's SQL type, and UUID whether its wire form is base62.
	Table   string `json:"table"`
	Key     string `json:"key"`
	KeyType string `json:"keyType"`
	UUID    bool   `json:"uuid,omitempty"`
	// Title, Body and Scope are the columns an index row's title, body
	// and scope are of, quoted; a RichText field in the body is the
	// expression of its document's plain text (#1348).
	Title string   `json:"title"`
	Body  []string `json:"body,omitempty"`
	Scope string   `json:"scope,omitempty"`
	// DeletedAt is a soft-deleting table's column, quoted.
	DeletedAt string `json:"deletedAt,omitempty"`
	// Audience are an @audience table's resolved columns, quoted.
	Audience *SearchAudience `json:"audience,omitempty"`
	// Comments is the table's Comments messages sub-table, and Files its
	// attachments sub-table, when the declaration indexes them.
	Comments *SearchComments `json:"comments,omitempty"`
	Files    *SearchFiles    `json:"files,omitempty"`
}

// SearchTenant describes a scoped search index. Only TypeScript needs its column name.
type SearchTenant struct {
	TenantScoped bool   `json:"tenantScoped,omitempty"`
	TenantColumn string `json:"tenantColumn,omitempty"`
}

type SearchAudience struct {
	Effective string `json:"effective"`
	Agents    string `json:"agents"`
	// Members, Public and Links are the table's (sqlutil.AudienceModel,
	// #1360).
	Members bool `json:"members,omitempty"`
	Public  bool `json:"public,omitempty"`
	Links   bool `json:"links,omitempty"`
}

// SearchIndexAudience is how a search compares the index's copied
// audience with a caller's ids on SQLite (sqlutil.SQLiteAudienceContains),
// absent on Postgres, whose array overlap the runtime writes (D186).
type SearchIndexAudience struct {
	Contains    string `json:"contains"`
	Placeholder string `json:"placeholder"`
}

type SearchComments struct {
	Table string `json:"table"`
	Row   string `json:"row"`
	Body  string `json:"body"`
	State string `json:"state"`
	Order string `json:"order"`
}

type SearchFiles struct {
	Table string `json:"table"`
	Row   string `json:"row"`
	Text  string `json:"text"`
	State string `json:"state"`
}

// Searchable resolves a source table and its comment and attachment sub-tables.
func (model *Model) Searchable(td *ir.TypeDef) (*Searchable, error) {
	if td == nil || td.Searchable == nil {
		return nil, nil
	}
	s := td.Searchable
	schema, byType := model.Schema, model.Tables
	table, index := byType[td.Name], byType[ir.SearchIndexTypeName]
	if table == nil || index == nil {
		return nil, fmt.Errorf("%s: @searchable on %s: the table or the search index has no table", model.Generator, td.Name)
	}
	out := &Searchable{
		SearchIndex: SearchIndex{
			Index:    index.Quoted,
			Document: ir.SearchDocumentIn(schema.SearchConfig(), searchIndexAlias),
			Queue:    s.Queue,
			Config:   searchConfigOf(schema),
		},
	}
	out.Table = table.Quoted
	out.Key, out.KeyType, out.UUID = Key(table)
	// Runtime-loaded Rust schemas can carry the scope on the type alone.
	out.TenantScoped = table.TenantScoped || index.TenantScoped || (model.Generator == Rust && td.TenantScoped)
	if out.TenantScoped && model.Generator == TypeScript {
		out.TenantColumn = table.TenantColumn
		if out.TenantColumn == "" {
			out.TenantColumn = index.TenantColumn
		}
	}
	var err error
	if out.Title, err = model.Quoted(td.Name, s.Title); err != nil {
		return nil, err
	}
	if out.Body, err = sqlutil.SearchBody(td, table, false); err != nil {
		return nil, err
	}
	if s.Scope != "" {
		if out.Scope, err = model.Quoted(td.Name, s.Scope); err != nil {
			return nil, err
		}
	}
	if c, err := model.Column(td.Name, sqlutil.AuditDeletedAt); err == nil && c.Audit == sqlutil.AuditDeletedAt {
		out.DeletedAt = c.Quoted
	}
	if td.Audience != nil {
		a := &SearchAudience{Members: td.Audience.Members(), Public: td.Audience.Public, Links: td.Audience.Links != ""}
		if a.Effective, err = model.Quoted(td.Name, ir.EffectiveAudienceField); err != nil {
			return nil, err
		}
		if a.Agents, err = model.Quoted(td.Name, ir.EffectiveAgentsField); err != nil {
			return nil, err
		}
		out.Audience = a
	}
	if s.IndexesComments() {
		for _, name := range model.Names {
			if schema.Types[name] == nil {
				continue
			}
			m := schema.Types[name].BehaviorTable
			if m == nil || m.Row != td.Name || m.Behavior != "Comments" || m.Table != "messages" || byType[name] == nil {
				continue
			}
			c := &SearchComments{Table: byType[name].Quoted}
			for _, col := range []struct {
				field string
				into  *string
			}{
				{m.RowField, &c.Row},
				{"body", &c.Body},
				{"state", &c.State},
				{"message", &c.Order},
			} {
				if *col.into, err = model.Quoted(name, col.field); err != nil {
					return nil, err
				}
			}
			out.Comments = c
		}
	}
	if s.IndexesAttachments() && td.Attachments != nil {
		name := ir.AttachmentsTypeName(td.Name)
		if sub := schema.Types[name]; sub != nil && sub.RowTable != nil && byType[name] != nil {
			f := &SearchFiles{Table: byType[name].Quoted}
			for _, col := range []struct {
				field string
				into  *string
			}{
				{sub.RowTable.RowField, &f.Row},
				{ir.AttExtractedField, &f.Text},
				{ir.AttStateField, &f.State},
			} {
				if *col.into, err = model.Quoted(name, col.field); err != nil {
					return nil, err
				}
			}
			out.Files = f
		}
	}
	return out, nil
}

// SQLite resolves the FTS5 projection without mutating the Postgres definition.
func (s *Searchable) SQLite(body []string, generator Generator) *Searchable {
	if s == nil {
		return nil
	}
	out := *s
	out.Document = ""
	out.Config = ""
	out.FTS = sqlutil.QuoteIdentifier(sqlutil.SearchFTSTable(sqlutil.Unquote(out.Index)))
	out.KeyType = "text"
	out.Body = body
	if generator != Rust {
		out.IndexAudience = &SearchIndexAudience{Contains: sqlutil.SQLiteAudienceContains, Placeholder: sqlutil.SQLiteAudiencePlaceholder}
	}
	return &out
}

// searchConfigOf is the schema's search index's text search configuration
// when it is not simple (#740), "" when it is.
func searchConfigOf(schema *ir.Schema) string {
	if config := schema.SearchConfig(); config != ir.SearchTextConfig {
		return config
	}
	return ""
}

// EnvironmentSearch describes the index shared by a search database.
type EnvironmentSearch struct {
	// Index is the index table, quoted, and Document the expression of a
	// row's weighed words over it as searchIndexAlias.
	Index    string `json:"index"`
	Document string `json:"document"`
	// Config is the text search configuration its words are in, when it
	// is not simple: search_unaccent, which folds diacritics.
	Config string `json:"config,omitempty"`
	SearchTenant
}

func (m *Model) EnvironmentSearch() (*EnvironmentSearch, error) {
	td := m.Schema.EnvironmentSearchIndex()
	if td == nil {
		return nil, nil
	}
	index := m.Tables[td.Name]
	if index == nil {
		return nil, fmt.Errorf("%s: the environment's search index %s has no table", m.Generator, td.Name)
	}
	config := ir.SearchTextConfig
	if td.SearchFolds {
		config = ir.SearchFoldedConfig
	}
	out := &EnvironmentSearch{Index: index.Quoted, Document: ir.SearchDocumentIn(config, searchIndexAlias)}
	if config != ir.SearchTextConfig {
		out.Config = config
	}
	if index.TenantScoped {
		out.TenantScoped = true
		if m.Generator == TypeScript {
			out.TenantColumn = index.TenantColumn
		}
	}
	return out, nil
}
