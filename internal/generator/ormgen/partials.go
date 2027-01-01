package ormgen

import "github.com/parable-work/superschematic/internal/generator/sqlutil"

// Postgres uses the same page size for tables and views. SQLite takes
// its limit from the repository model.
const postgresPageLimit = 100

// pageTemplate is the common input to the sort and cursor partials.
// Only tables support a custom default order and reading deleted rows.
type pageTemplate struct {
	TypeName       string
	SortFieldList  string
	QuotedRelation string
	DefaultLimit   int
	HasTableOrder  bool
	Key            Field
	SQL            sqlutil.TableStatements
	Table          *RepositoryOutput
}

func (r RepositoryOutput) PageTemplate() pageTemplate {
	page := pageTemplate{
		TypeName: r.TypeName, SortFieldList: r.SortFieldList(),
		Key: r.PrimaryKeySortField(), SQL: r.SQL, Table: &r,
	}
	if r.SQLiteDialect {
		page.DefaultLimit = r.SQLite.DefaultLimit
		page.HasTableOrder = len(r.SQLite.TableOrder) > 0
	} else {
		page.QuotedRelation = r.Table.Quoted
		page.DefaultLimit = postgresPageLimit
		page.HasTableOrder = len(r.TableOrder) > 0
	}
	return page
}

func (p ProjectionRepository) PageTemplate() pageTemplate {
	return pageTemplate{
		TypeName: p.TypeName, SortFieldList: p.SortFieldList(), QuotedRelation: p.QuotedRelation,
		Key: p.Key, SQL: p.SQL, DefaultLimit: postgresPageLimit,
	}
}

// Postgres emits all plans together in merge.go. SQLite emits one per
// repository, with its own SQL and binding of document operations.
type mergeTemplate struct {
	*sqlutil.MergePlan
	Source interface {
		MergeDocumentsHolder(*sqlutil.MergeDocuments) (Repository, error)
		SearchQueueOf(string) string
	}
	HeldByAccess  bool
	SQLiteDialect bool
}

func (o *ORMOutput) MergeTemplate(plan *sqlutil.MergePlan) mergeTemplate {
	return mergeTemplate{MergePlan: plan, Source: o, HeldByAccess: o.HeldByAccess()}
}

func (r RepositoryOutput) SQLiteMergeTemplate() mergeTemplate {
	return mergeTemplate{MergePlan: r.SQLite.Merge, Source: r, HeldByAccess: r.HeldByAccess, SQLiteDialect: true}
}
