package migrateplan

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/registry"
)

// bpSearchable makes the type named typeName of doc @searchable by the
// field title, with an indexing queue of its own.
func bpSearchable(t *testing.T, doc, typeName, title, queue string) string {
	t.Helper()
	at := `"` + typeName + `": {"name": "` + typeName + `", "role": "DBTable"`
	require.Contains(t, doc, at)
	return strings.Replace(doc, at, `"`+queue+`": {"name": "`+queue+`", "role": "EmbeddedStruct", "queue": {}, "fields": []}, `+
		at+`, "searchable": {"title": "`+title+`", "queue": "`+queue+`"}`, 1)
}

func bpTables(model *sqlmigrate.Model) []string {
	var out []string
	for _, table := range model.Tables {
		out = append(out, table.Name)
	}
	return out
}

// bpIndexes are the index, and the FTS5 table on SQLite, that the layout's
// features name for typeName.
func bpIndexes(t *testing.T, p bpPlanned, typeName string) (index, fts string) {
	t.Helper()
	var layout struct {
		Features struct {
			Searchables map[string]struct{ Index, Fts string }
		}
	}
	require.NoError(t, json.Unmarshal(p.Layout, &layout))
	searchable := layout.Features.Searchables[typeName]
	require.NotEmpty(t, searchable.Index, string(p.Layout))
	return searchable.Index, searchable.Fts
}

// TestBesideSearchIndex: a published service with @searchable types beside a
// compiled one with some keeps a search index of its own, which the layout
// names, and everything that hangs on the index moves with it.
func TestBesideSearchIndex(t *testing.T) {
	bpDialects(t, func(t *testing.T, dialect sqlmigrate.Dialect) {
		pages := bpPages("")
		pages[0] = bpSearchable(t, pages[0], "Page", "title", "PageIndexing")
		compiled := bpPlan(t, dialect, nil, nil, pages...)
		beside := bpBeside(compiled.model, pages...)
		record := func(more ...string) string {
			return bpSearchable(t, bpRecord(`, "audience": {"owner": "owner", "inheritFrom": "page"}`,
				append([]string{bpField("label", "string"), bpRelation("page", "Page", "")}, more...)...), "Record", "label", "RecordIndexing")
		}
		published := bpPlan(t, dialect, nil, beside, record())
		assert.Contains(t, bpTables(published.model), "published_search_index")
		assert.NotContains(t, bpTables(published.model), "search_index")
		index, fts := bpIndexes(t, published, "Record")
		assert.Equal(t, "published_search_index", index)
		if dialect == sqlmigrate.SQLite {
			assert.Equal(t, "published_search_index_fts", fts)
		}
		// A copy of the index's table on SQLite runs its words' piece again.
		next := bpPlan(t, dialect, published.model, beside, record(bpField("note", "string")))
		assert.Contains(t, string(bpPlan(t, dialect, next.model, beside, record(bpField("note", "string"))).Plan), `"steps":[]`)

		row := func(table, source, key, title string) string {
			id := bpRec1
			return `INSERT INTO ` + table + ` (id, source_table, source_key, title, agents, indexed_at) VALUES ('` + id + `', '` + source + `', '` + key + `', '` + title + `', 'follow-role', '2026-12-30T00:00:00Z')`
		}
		var before, after []string
		steps := []bpStep{
			bpApply("compiled", compiled.Plan),
			bpInto(&before, bpCatalog(dialect)),
			bpExec(`INSERT INTO page (id, title, owner, audience) VALUES ('` + bpTop + `', 'top', '` + bpAnn + `', 'private')`),
			bpApply("published", published.Plan),
			bpInto(&after, bpCatalog(dialect)),
			bpExec(`INSERT INTO record (id, owner, label, page_id) VALUES ('` + bpRec1 + `', '` + bpBob + `', 'one', '` + bpTop + `')`),
			bpQuery(`SELECT source_table || ' ' || source_key FROM record_indexing_queue`, "Record "+bpRec1),
			bpQuery(`SELECT source_table || ' ' || source_key FROM page_indexing_queue`, "Page "+bpTop),
			bpExec(row("search_index", "Page", bpTop, "walnut"), row("published_search_index", "Record", bpRec1, "walnut")),
		}
		if dialect == sqlmigrate.SQLite {
			steps = append(steps,
				bpQuery(`SELECT source_table FROM search_index_fts WHERE search_index_fts MATCH 'walnut'`, "Page"),
				bpQuery(`SELECT source_table FROM published_search_index_fts WHERE published_search_index_fts MATCH 'walnut'`, "Record"),
			)
		}
		// A change of the page's audience reaches the record's index row.
		audience := strings.Replace(bpAudienceOf(dialect, "published_search_index"), "effective_audience", "audience", -1)
		steps = append(steps,
			bpExec(`UPDATE page SET owner = '`+bpLow+`'`),
			bpQuery(audience, bpLow),
			bpApply("next", next.Plan),
			bpExec(`DELETE FROM record`),
			bpQuery(`SELECT CAST(count(*) AS TEXT) FROM published_search_index`, "0"),
			bpQuery(`SELECT CAST(count(*) AS TEXT) FROM search_index`, "1"),
		)
		bpRun(t, dialect, steps...)
		assert.Subset(t, after, before)
	})
}

// TestBesideSearchIndexKeepsItsTable: the index's table is chosen once,
// beside a compiled service that has an index and beside one that may add
// its own later. A database whose index is search_index keeps it, and with
// no beside that is its table.
func TestBesideSearchIndexKeepsItsTable(t *testing.T) {
	plain := bpPages("")
	searched := slices.Clone(plain)
	searched[0] = bpSearchable(t, plain[0], "Page", "title", "PageIndexing")
	record := bpSearchable(t, bpRecord("", bpField("label", "string")), "Record", "label", "RecordIndexing")
	withIndex := bpPlan(t, sqlmigrate.SQLite, nil, nil, searched...)
	without := bpPlan(t, sqlmigrate.SQLite, withIndex.model, nil, plain...)

	for _, beside := range []map[string]any{bpBeside(withIndex.model, searched...), bpBeside(without.model, plain...), bpBeside(nil, plain...)} {
		first := bpPlan(t, sqlmigrate.SQLite, nil, beside, record)
		for _, beside := range []map[string]any{beside, bpBeside(without.model, plain...), nil} {
			again := bpPlan(t, sqlmigrate.SQLite, first.model, beside, record)
			assert.Contains(t, string(again.Plan), `"steps":[]`)
			index, fts := bpIndexes(t, again, "Record")
			assert.Equal(t, "published_search_index published_search_index_fts", index+" "+fts)
		}
	}
	alone := bpPlan(t, sqlmigrate.SQLite, nil, nil, record)
	for _, beside := range []map[string]any{bpBeside(without.model, plain...), nil} {
		again := bpPlan(t, sqlmigrate.SQLite, alone.model, beside, record)
		assert.Contains(t, string(again.Plan), `"steps":[]`)
		index, fts := bpIndexes(t, again, "Record")
		assert.Equal(t, "search_index search_index_fts", index+" "+fts)
	}
}

// TestBesideSearchOptions: what a search's options make in a Postgres
// database has one name there, and two services would both create and drop
// it.
func TestBesideSearchOptions(t *testing.T) {
	pages := bpPages("")
	pages[0] = bpSearchable(t, pages[0], "Page", "title", "PageIndexing")
	record := bpSearchable(t, bpRecord("", bpField("label", "string")), "Record", "label", "RecordIndexing")
	for name, c := range map[string]struct {
		search registry.SQLSearchConfig
		object string
	}{
		"foldDiacritics": {registry.SQLSearchConfig{FoldDiacritics: true}, "the text search configuration search_unaccent"},
		"environment":    {registry.SQLSearchConfig{Environment: true}, "the sequence search_environment_version"},
	} {
		t.Run(name, func(t *testing.T) {
			env := Env{SQL: &SQLConfig{Search: &c.search}}
			_, model, err := Documents(sources(pages...), sqlmigrate.Postgres, env)
			require.NoError(t, err)
			env.Beside = &BesideService{Documents: sources(pages...), Model: model}
			_, _, err = Documents(sources(record), sqlmigrate.Postgres, env)
			assert.EqualError(t, err, "the published service records-db has sql.search."+name+" on, and so has pages-db, the compiled service in this database: both would keep "+c.object+"; leave it off for the published one")
			env.SQL = nil
			_, published, err := Documents(sources(record), sqlmigrate.Postgres, env)
			require.NoError(t, err)
			assert.Contains(t, bpTables(published), "published_search_index")
		})
	}
}

// TestBesideBehaviorImpact: the previous documents of a publish load beside
// the compiled service as the new ones do.
func TestBesideBehaviorImpact(t *testing.T) {
	pages := bpPages("")
	pages[0] = bpSearchable(t, pages[0], "Page", "title", "PageIndexing")
	compiled := bpPlan(t, sqlmigrate.SQLite, nil, nil, pages...)
	record := func(ms, label string) string {
		doc := bpRecord(`, "audience": {"owner": "owner", "inheritFrom": "page"}`+
			bpUse("Timers", `{"deadlines": {"respond": {"start": {"create": true}, "afterMs": `+ms+`}}}`), bpField(label, "string"), bpRelation("page", "Page", ""))
		return bpSearchable(t, doc, "Record", label, "RecordIndexing")
	}
	first := bpPlan(t, sqlmigrate.SQLite, nil, bpBeside(compiled.model, pages...), record("1000", "label"))
	request := func(previous string) (*Response, error) {
		from, err := first.model.CanonicalJSON()
		require.NoError(t, err)
		model, err := compiled.model.CanonicalJSON()
		require.NoError(t, err)
		return Answer(&Request{Dialect: sqlmigrate.SQLite, From: from, Documents: bpRaw([]string{record("2000", "label")}), Beside: &Beside{Documents: bpRaw(pages), Model: model},
			BehaviorImpact: true, FromDocuments: bpRaw([]string{previous})}, Env{})
	}
	response, err := request(record("1000", "label"))
	require.NoError(t, err)
	require.Len(t, response.BehaviorImpact.Changes, 1)
	assert.Equal(t, "Timers", response.BehaviorImpact.Changes[0].Use)
	_, err = request(record("1000", "title"))
	assert.ErrorContains(t, err, "expected the recorded model")
}
