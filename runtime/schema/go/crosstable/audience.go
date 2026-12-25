package crosstable

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

// indexedTable is a table whose rows a search index holds, as the audience
// of its rows is decided: its definition, and the condition that an index
// row is of it or of any of others like it.
type indexedTable struct {
	// source groups the tables one condition of rows names: "" in a
	// database's own index, the database in an environment's.
	source     string
	name       string
	definition Searchable
}

// indexTerms are whom an index row's copied audience is compared with for
// caller, by the table the row is of (#1360): what a null and the members'
// id mean is that table's to say, not the index's, which holds rows of many.
// A table with no @audience is everyone's but a share link's, its rows'
// audiences null.
func indexTerms(definition Searchable, caller access.Principal) access.Terms {
	if a := definition.Audience; a != nil {
		return access.Audience{Members: a.Members, Public: a.Public, Links: a.Links}.For(caller)
	}
	terms := access.Audience{}.For(caller)
	terms.NullRead = caller.Kind != access.KindLink
	return terms
}

// audienceSQL is how a dialect writes the condition: that column holds one
// of ids, each a parameter it appends, and that an index row is of one of
// the tables of source.
type audienceSQL struct {
	holds func(column string, ids []string) string
	of    func(source string, names []string) string
}

// audienceConditions are the conditions of an index row caller may see on
// its copied audience columns (D156, #735, #1360), as the generated ORM's
// audience condition reads a row's: its effective audience admits the caller
// by the terms of the row's own table, and for an agent run its agent access
// is not none. Tables that ask the same of the caller share one condition,
// and with more than one kind each is kept to its tables' rows. FALSE for a
// caller who may see a row of none.
func audienceConditions(effective, agents string, tables []indexedTable, caller access.Principal, w audienceSQL) []string {
	type kind struct {
		terms   access.Terms
		sources []string
		names   map[string][]string
	}
	var kinds []*kind
	refused := false
	for _, table := range tables {
		terms := indexTerms(table.definition, caller)
		if terms.None(false) {
			refused = true
			continue
		}
		at := slices.IndexFunc(kinds, func(k *kind) bool {
			return k.terms.NullRead == terms.NullRead && slices.Equal(k.terms.IDs, terms.IDs)
		})
		if at < 0 {
			at = len(kinds)
			kinds = append(kinds, &kind{terms: terms, names: map[string][]string{}})
		}
		k := kinds[at]
		if _, ok := k.names[table.source]; !ok {
			k.sources = append(k.sources, table.source)
		}
		k.names[table.source] = append(k.names[table.source], table.name)
	}
	if len(kinds) == 0 {
		return []string{"FALSE"}
	}
	admits := func(k *kind) string {
		null := effective + " IS NULL"
		if len(k.terms.IDs) == 0 {
			return null
		}
		holds := w.holds(effective, k.terms.IDs)
		if !k.terms.NullRead {
			return holds
		}
		return "(" + null + " OR " + holds + ")"
	}
	var part string
	if len(kinds) == 1 && !refused {
		part = admits(kinds[0])
	} else {
		branches := make([]string, len(kinds))
		for i, k := range kinds {
			of := make([]string, len(k.sources))
			for j, source := range k.sources {
				of[j] = w.of(source, k.names[source])
			}
			rows := of[0]
			if len(of) > 1 {
				rows = "(" + strings.Join(of, " OR ") + ")"
			}
			branches[i] = "(" + rows + " AND " + admits(k) + ")"
		}
		part = "(" + strings.Join(branches, " OR ") + ")"
	}
	if caller.Kind == access.KindAgent {
		return []string{part + " AND " + agents + " <> 'none'"}
	}
	return []string{part}
}

// postgresAudience writes the conditions for Postgres, whose index holds an
// audience as uuid[].
func postgresAudience(args *[]any) audienceSQL {
	param := func(value any) string {
		*args = append(*args, value)
		return fmt.Sprintf("$%d", len(*args))
	}
	return audienceSQL{
		holds: func(column string, ids []string) string {
			placeholders := make([]string, len(ids))
			for i, id := range ids {
				placeholders[i] = param(id) + "::uuid"
			}
			return column + " && ARRAY[" + strings.Join(placeholders, ", ") + "]::uuid[]"
		},
		of: func(source string, names []string) string {
			rows := "si.source_table = ANY(" + param(names) + "::text[])"
			if source == "" {
				return rows
			}
			return "(si.database = " + param(source) + " AND " + rows + ")"
		},
	}
}

// sqliteAudience writes them for SQLite, whose index holds an audience as a
// JSON array, compared through json_each as formats say.
func sqliteAudience(formats *SearchIndexAudience, args *[]any) audienceSQL {
	contains, placeholder := sqliteAudienceContains, sqliteAudiencePlaceholder
	if formats != nil {
		contains, placeholder = formats.Contains, formats.Placeholder
	}
	list := func(values []string, format string) string {
		placeholders := make([]string, len(values))
		for i, value := range values {
			*args = append(*args, value)
			placeholders[i] = fmt.Sprintf(format, len(*args))
		}
		return strings.Join(placeholders, ", ")
	}
	return audienceSQL{
		holds: func(column string, ids []string) string {
			return fmt.Sprintf(contains, column, list(ids, placeholder))
		},
		of: func(_ string, names []string) string {
			return "si.source_table IN (" + list(names, "?%d") + ")"
		},
	}
}

// indexedTables are the tables names of one database, by their definitions.
func indexedTables(source string, names []string, all map[string]Searchable) []indexedTable {
	out := make([]indexedTable, len(names))
	for i, name := range names {
		out[i] = indexedTable{source: source, name: name, definition: all[name]}
	}
	return out
}
