package crosstable

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

/*
One search index per environment (#740): a search across the databases of
an environment ranks one index table, the environment's, which the stack's
search database holds (@stack({ search }), outputs.sql.search.environmentIndex).

Each source database (outputs.sql.search.environment) keeps its own index
as D155 builds it, and its worker copies each index row into the
environment's index after its commit (IndexEnvironmentSearch): the row as
its database's index row holds it, where it came from (the database, the
table, the key and the object, "row"), its reach, and a version. Its
tables' triggers enqueue every write of a row (a delete, a soft delete, a
change of key, an audience), and its grants table's trigger every write of
a grant, so every change reaches the copy once the worker drains.

- The copy of a row runs in a transaction of the source database: it takes
  the database's grants lock shared, and an advisory lock of the row, reads
  the row's index row and nextval of the sequence search_environment_version,
  computes the row's reach, and writes the environment row, an upsert that
  takes effect only over a lower version, before it commits. A row that is
  gone becomes a tombstone at its version: no text, no embedding, an empty
  audience and no reach, which no search finds and which holds off a late
  write.
- A row's reach is what its database's grants reach it by, each grant that
  is not revoked and not ended by its date: "<grant>" on the grant's own
  target, "<grant>:<Type>:<path>" on a row one of its role's paths reaches,
  and "<grant>:<Type>:*" on every row of a type the role reaches whole.
- The copy of a grant takes the grants lock exclusive, removes the grant's
  entries from every row of its database, and, for a grant that is not
  revoked or ended, adds them to the rows its target and its paths reach.

SearchEnvironment ranks the environment's index with the query a database's
search runs (rankIndex), ordered by rank, then database, table and key: its
pages and total are exact, and access is checked inside the query, on the
copied audience and on the reach, whose entries a caller's grants name (an
agent run's narrowed paths, D194, name only those).
*/

// EnvironmentObjectRow is the object of an environment index row that indexes
// a record with its conversation and files.
const EnvironmentObjectRow = "row"

// SearchEnvironmentSequence is the sequence of a source database whose nextval
// versions each copy into the environment's search index.
const SearchEnvironmentSequence = "search_environment_version"

// environmentGrantPage is the most rows a grant's copy reads of one path at a
// time.
const environmentGrantPage = 1000

// EnvironmentIndex is the search database: its Host, which statements run on
// as the system, and its index definition (defaults to
// Host.Definitions().Environment when nil).
type EnvironmentIndex struct {
	Host       Host
	Definition *EnvironmentSearch
}

// StaticSource wraps static cross-table definitions as a Host for
// SearchEnvironment (#740), so a server can include sibling source databases'
// @searchable table metadata without opening a connection pool to them.
func StaticSource(defs *Definitions) Host {
	return staticSource{defs: defs}
}

type staticSource struct {
	defs *Definitions
}

func (s staticSource) Definitions() *Definitions { return s.defs }
func (staticSource) Query(context.Context, string, ...any) ([]Row, error) {
	return nil, fmt.Errorf("crosstable: static environment search source does not execute queries")
}
func (staticSource) Exec(context.Context, string, ...any) (int64, error) {
	return 0, fmt.Errorf("crosstable: static environment search source does not execute statements")
}
func (staticSource) Transaction(context.Context, func(Host) error) error {
	return fmt.Errorf("crosstable: static environment search source does not open transactions")
}
func (staticSource) As(ctx context.Context, _ access.Principal) context.Context { return ctx }
func (staticSource) System(ctx context.Context) context.Context                 { return ctx }
func (staticSource) Conditions(context.Context, string, *[]any, int) []string   { return nil }
func (staticSource) Grants() Grants                                             { return nil }

func (i EnvironmentIndex) resolve(what string) (*EnvironmentSearch, error) {
	if i.Host == nil {
		return nil, fmt.Errorf("%s: the environment's search index has no host", what)
	}
	if i.Definition != nil {
		return i.Definition, nil
	}
	if defs := i.Host.Definitions(); defs != nil && defs.Environment != nil {
		return defs.Environment, nil
	}
	return nil, fmt.Errorf("%s: the search database holds no environment search index definition", what)
}

// EnvironmentCopy is a source database as its worker copies it: its name in
// the stack, and the environment's index.
type EnvironmentCopy struct {
	Database string
	Index    EnvironmentIndex
}

// EnvironmentSearchRequest is a search of the environment: a search's request,
// and the databases it keeps to.
type EnvironmentSearchRequest struct {
	Q string
	// Databases keeps to these databases by name; every source when nil.
	Databases []string
	// Tables keeps to these tables by type name; every @searchable table
	// the caller may read when nil.
	Tables []string
	// Scope keeps to the rows whose scope is one of these values.
	Scope []string
	// Limit is the most hits of the page (20 unless set, at most 100), and
	// Offset the hits before it (at most 10000).
	Limit, Offset int
	// Vector is a query embedding, of EnvironmentSearchOptions.Embeddings'
	// model.
	Vector []float64
}

// EnvironmentSearchHit is one hit of the environment's search: a search's hit,
// and the database its row is of.
type EnvironmentSearchHit struct {
	Database string        `json:"database"`
	Table    string        `json:"table"`
	Key      string        `json:"key"`
	Title    string        `json:"title"`
	Matched  string        `json:"matched"`
	Snippet  []SnippetPart `json:"snippet"`
	Place    int           `json:"place"`
}

// EnvironmentSearchResult is a page of the environment's hits.
type EnvironmentSearchResult struct {
	Items    []EnvironmentSearchHit `json:"items"`
	Total    int                    `json:"total"`
	More     bool                   `json:"more"`
	Reranked bool                   `json:"reranked"`
}

// EnvironmentSearchOptions is what the environment's search takes beside the
// index and the sources.
type EnvironmentSearchOptions struct {
	// Permissions is the permission each table's rows need, by database
	// name and then by type name.
	Permissions map[string]map[string]string
	// Embeddings re-rank, off when nil.
	Embeddings *Embeddings
}

// EnvironmentReindexOptions is what ReindexEnvironmentSearch takes beside the
// source host and copy target.
type EnvironmentReindexOptions struct {
	Tables []string
	Batch  int
}

func grantsLock(database string) string {
	return "search_environment:" + database + ":grants"
}

func rowLock(database, table, key string) string {
	return "search_environment:" + database + ":" + table + ":" + key
}

func idKey(id string) string {
	return rowrefs.UUIDFromDB(id)
}

func nullableString(row Row, column string) any {
	if row[column] == nil {
		return nil
	}
	return text(row, column)
}

func stringArrayOrNil(value any) any {
	if value == nil {
		return nil
	}
	switch v := value.(type) {
	case []string:
		if v == nil {
			return nil
		}
		out := make([]string, len(v))
		copy(out, v)
		return out
	case []any:
		out := make([]string, len(v))
		for i, item := range v {
			switch s := item.(type) {
			case string:
				out[i] = s
			case []byte:
				out[i] = string(s)
			default:
				out[i] = fmt.Sprint(s)
			}
		}
		return out
	}
	return nil
}

func floatArrayOrNil(value any) any {
	if value == nil {
		return nil
	}
	switch v := value.(type) {
	case []float64:
		if v == nil {
			return nil
		}
		out := make([]float64, len(v))
		copy(out, v)
		return out
	case []float32:
		if v == nil {
			return nil
		}
		out := make([]float64, len(v))
		for i, x := range v {
			out[i] = float64(x)
		}
		return out
	case []any:
		out := make([]float64, len(v))
		for i, item := range v {
			switch x := item.(type) {
			case float64:
				out[i] = x
			case float32:
				out[i] = float64(x)
			case int64:
				out[i] = float64(x)
			case int32:
				out[i] = float64(x)
			case int:
				out[i] = float64(x)
			}
		}
		return out
	}
	return nil
}

// grantReachEntries are the entries of one caller grant's reach: its target,
// and each of its paths (which for a narrowed agent run are only its narrowed
// paths).
func grantReachEntries(grant access.GrantReach) []string {
	id := idKey(grant.ID)
	out := []string{id}
	for _, table := range slices.Sorted(maps.Keys(grant.Reaches)) {
		for _, path := range grant.Reaches[table] {
			out = append(out, id+":"+table+":"+path)
		}
	}
	return out
}

// Path predicates share the indexed row lookup. Bound each SELECT well
// below PostgreSQL's output column limit, even for a large grant set.
const reachBatchSize = 128

type reachBatch struct {
	sql     string
	args    []any
	matches []reachMatch
}

type reachMatch struct {
	column  string
	entries []string
}

type rowReach struct {
	all     []string
	targets map[string][]string
	batches []reachBatch
}

// Plan once for the grants and table of a copy. Only the key changes
// between rows. A path to the same target can satisfy several grants.
func planRowReach(src EnvironmentSource, grants []CopiedGrant, table string, d Searchable) rowReach {
	var plan rowReach
	if src == nil || len(grants) == 0 {
		return plan
	}
	plan.targets = make(map[string][]string)
	type pathTarget struct{ path, table, id string }
	var paths []pathTarget
	entries := make(map[pathTarget][]string)
	for _, grant := range grants {
		gid := idKey(grant.ID)
		if grant.TargetType == table {
			key := idKey(grant.TargetID)
			plan.targets[key] = append(plan.targets[key], gid)
		}
		for _, path := range grant.Reaches[table] {
			entry := gid + ":" + table + ":" + path
			if path == "*" {
				plan.all = append(plan.all, entry)
				continue
			}
			target := pathTarget{path, grant.TargetType, grant.TargetID}
			if _, ok := entries[target]; !ok {
				paths = append(paths, target)
			}
			entries[target] = append(entries[target], entry)
		}
	}
	from := fmt.Sprintf(" FROM %s WHERE %s.%s = $1::%s", d.Table, d.Table, d.Key, d.KeyType)
	if d.DeletedAt != "" {
		from += " AND " + d.Table + "." + d.DeletedAt + " IS NULL"
	}
	for group := range slices.Chunk(paths, reachBatchSize) {
		args := []any{nil} // $1 is each row's key.
		var columns []string
		var matches []reachMatch
		for _, target := range group {
			offset := len(args)
			cond, ok := src.ReachCondition(table, target.path, target.table, target.id, &args, offset)
			if !ok {
				args = args[:offset]
				continue
			}
			column := fmt.Sprintf("reach%d", len(columns))
			columns = append(columns, "("+cond+") AS "+column)
			matches = append(matches, reachMatch{column, entries[target]})
		}
		if len(columns) > 0 {
			sql := "SELECT " + strings.Join(columns, ", ") + from
			plan.batches = append(plan.batches, reachBatch{sql, args[1:], matches})
		}
	}
	return plan
}

func (plan rowReach) forRow(ctx context.Context, tx Host, d Searchable, key string) ([]string, error) {
	// Direct targets and whole-table grants need no source query. Each
	// remaining path contributes its entries only when its own test is true.
	out := append([]string{}, plan.all...)
	out = append(out, plan.targets[idKey(wireKey(d.UUID, key))]...)
	for _, batch := range plan.batches {
		rows, err := tx.Query(ctx, batch.sql, append([]any{key}, batch.args...)...)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			for _, match := range batch.matches {
				if row[match.column] == true {
					out = append(out, match.entries...)
				}
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func copyRows(ctx context.Context, h Host, copy EnvironmentCopy, envDef *EnvironmentSearch, table string, d Searchable, keys []string, grants []CopiedGrant, tenantID string, filterTenant bool) (map[string]bool, error) {
	copiedKeys := map[string]bool{}
	if len(keys) == 0 {
		return copiedKeys, nil
	}
	target := envDef.Index
	scoped := envDef.TenantScoped || d.TenantScoped
	envTenantCol := envDef.tenantCol()
	if envTenantCol == "" && scoped {
		envTenantCol = d.tenantCol()
	}
	srcTenantCol := d.tenantCol()
	if srcTenantCol == "" && scoped {
		srcTenantCol = envTenantCol
	}

	src, _ := h.(EnvironmentSource)
	live := grants
	if live == nil && src != nil {
		var err error
		live, err = src.CopiedGrants(ctx, "")
		if err != nil {
			return nil, err
		}
	}
	reachPlan := planRowReach(src, live, table, d)
	indexHost := copy.Index.Host
	indexCtx := indexHost.System(ctx)
	upsertSQL := `INSERT INTO ` + target + ` AS e (database, source_table, source_key, object, title, body, comments, files, scope, audience, agents, reach, text_hash, embedding, embedding_model, version, indexed_at)
       VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::text[]::uuid[], $11, $12::text[], $13, $14::float8[], $15, $16, now())
       ON CONFLICT (database, source_table, source_key, object) DO UPDATE SET
         title = EXCLUDED.title, body = EXCLUDED.body, comments = EXCLUDED.comments, files = EXCLUDED.files, scope = EXCLUDED.scope,
         audience = EXCLUDED.audience, agents = EXCLUDED.agents, reach = EXCLUDED.reach, text_hash = EXCLUDED.text_hash,
         embedding = EXCLUDED.embedding, embedding_model = EXCLUDED.embedding_model, version = EXCLUDED.version, indexed_at = EXCLUDED.indexed_at
       WHERE e.version < EXCLUDED.version`
	readSQL := `SELECT v.version, si.title, si.body, si.comments, si.files, si.scope, si.audience::text[] AS audience, si.agents, si.text_hash, si.embedding, si.embedding_model, si.source_key IS NOT NULL AS present
       FROM (SELECT nextval('` + SearchEnvironmentSequence + `') AS version) AS v
       LEFT JOIN ` + d.Index + ` AS si ON si.source_table = $1 AND si.source_key = $2`
	if scoped {
		upsertSQL = `INSERT INTO ` + target + ` AS e (` + envTenantCol + `, database, source_table, source_key, object, title, body, comments, files, scope, audience, agents, reach, text_hash, embedding, embedding_model, version, indexed_at)
       VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::text[]::uuid[], $12, $13::text[], $14, $15::float8[], $16, $17, now())
       ON CONFLICT (` + envTenantCol + `, database, source_table, source_key, object) DO UPDATE SET
         title = EXCLUDED.title, body = EXCLUDED.body, comments = EXCLUDED.comments, files = EXCLUDED.files, scope = EXCLUDED.scope,
         audience = EXCLUDED.audience, agents = EXCLUDED.agents, reach = EXCLUDED.reach, text_hash = EXCLUDED.text_hash,
         embedding = EXCLUDED.embedding, embedding_model = EXCLUDED.embedding_model, version = EXCLUDED.version, indexed_at = EXCLUDED.indexed_at
       WHERE e.version < EXCLUDED.version`
		readSQL = `SELECT v.version, si.` + srcTenantCol + `::text AS _tenant_id, si.title, si.body, si.comments, si.files, si.scope, si.audience::text[] AS audience, si.agents, si.text_hash, si.embedding, si.embedding_model, si.source_key IS NOT NULL AS present
       FROM (SELECT nextval('` + SearchEnvironmentSequence + `') AS version) AS v
       LEFT JOIN ` + d.Index + ` AS si ON si.source_table = $1 AND si.source_key = $2`
		if filterTenant {
			readSQL += ` AND si.` + srcTenantCol + ` = $3`
		}
	}

	seen := map[string]bool{}
	for _, key := range keys {
		if seen[key] {
			continue
		}
		seen[key] = true
		err := h.Transaction(ctx, func(tx Host) error {
			if _, err := tx.Query(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))`, grantsLock(copy.Database)); err != nil {
				return err
			}
			if _, err := tx.Query(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, rowLock(copy.Database, table, key)); err != nil {
				return err
			}
			readArgs := []any{table, key}
			if scoped && filterTenant {
				readArgs = append(readArgs, tenantID)
			}
			read, err := tx.Query(ctx, readSQL, readArgs...)
			if err != nil {
				return err
			}
			if len(read) == 0 {
				return fmt.Errorf("indexEnvironmentSearch: sequence read returned no row for %s:%s", table, key)
			}
			row := read[0]
			present := row["present"] == true
			version := integer(row, "version")
			rowTenant := tenantID
			if scoped && rowTenant == "" {
				rowTenant = text(row, "_tenant_id")
			}
			var args []any
			if present {
				reach, err := reachPlan.forRow(ctx, tx, d, key)
				if err != nil {
					return err
				}
				copiedKeys[key] = true
				args = []any{
					copy.Database, table, key, EnvironmentObjectRow,
					text(row, "title"),
					nullableString(row, "body"),
					nullableString(row, "comments"),
					nullableString(row, "files"),
					nullableString(row, "scope"),
					stringArrayOrNil(row["audience"]),
					text(row, "agents"),
					reach,
					nullableString(row, "text_hash"),
					floatArrayOrNil(row["embedding"]),
					nullableString(row, "embedding_model"),
					version,
				}
			} else {
				// A tombstone: found by no search, it holds off a late write of the row.
				args = []any{
					copy.Database, table, key, EnvironmentObjectRow,
					"", nil, nil, nil, nil,
					[]string{}, "none", []string{},
					nil, nil, nil, version,
				}
			}
			if scoped {
				if rowTenant == "" {
					return ErrMissingTenant
				}
				args = append([]any{rowTenant}, args...)
			}
			_, err = indexHost.Exec(indexCtx, upsertSQL, args...)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return copiedKeys, nil
}

func copyGrant(ctx context.Context, h Host, src EnvironmentSource, copy EnvironmentCopy, envDef *EnvironmentSearch, key string, tenantID string, filterTenant bool) error {
	target := envDef.Index
	scoped := envDef.TenantScoped
	tCol := envDef.tenantCol()
	indexHost := copy.Index.Host
	indexCtx := indexHost.System(ctx)
	id := idKey(key)
	defs := h.Definitions().Searchable
	held := func(d Searchable, value string) string {
		if d.UUID {
			if u := rowrefs.UUIDToDB(value); u != "" {
				return u
			}
		}
		return value
	}
	add := func(table, entry string, keys []string, hasKeys bool) error {
		if hasKeys {
			if len(keys) == 0 {
				return nil
			}
			q := `UPDATE ` + target + ` SET reach = ARRAY(SELECT DISTINCT e FROM unnest(array_append(COALESCE(reach, '{}'), $3)) AS e ORDER BY e)
                 WHERE database = $1 AND source_table = $2 AND object = '` + EnvironmentObjectRow + `' AND text_hash IS NOT NULL AND source_key = ANY($4::text[])`
			qArgs := []any{copy.Database, table, entry, keys}
			if scoped && filterTenant {
				q += ` AND ` + tCol + ` = $5`
				qArgs = append(qArgs, tenantID)
			}
			_, err := indexHost.Exec(indexCtx, q, qArgs...)
			return err
		}
		q := `UPDATE ` + target + ` SET reach = ARRAY(SELECT DISTINCT e FROM unnest(array_append(COALESCE(reach, '{}'), $3)) AS e ORDER BY e)
             WHERE database = $1 AND source_table = $2 AND object = '` + EnvironmentObjectRow + `' AND text_hash IS NOT NULL`
		qArgs := []any{copy.Database, table, entry}
		if scoped && filterTenant {
			q += ` AND ` + tCol + ` = $4`
			qArgs = append(qArgs, tenantID)
		}
		_, err := indexHost.Exec(indexCtx, q, qArgs...)
		return err
	}
	return h.Transaction(ctx, func(tx Host) error {
		if _, err := tx.Query(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, grantsLock(copy.Database)); err != nil {
			return err
		}
		clearSQL := `UPDATE ` + target + ` SET reach = ARRAY(SELECT e FROM unnest(reach) AS e WHERE e <> $2 AND left(e, length($2) + 1) <> $2 || ':' ORDER BY e)
             WHERE database = $1 AND EXISTS (SELECT 1 FROM unnest(reach) AS e WHERE e = $2 OR left(e, length($2) + 1) = $2 || ':')`
		clearArgs := []any{copy.Database, id}
		if scoped && filterTenant {
			clearSQL += ` AND ` + tCol + ` = $3`
			clearArgs = append(clearArgs, tenantID)
		}
		if _, err := indexHost.Exec(indexCtx, clearSQL, clearArgs...); err != nil {
			return err
		}
		loaded, err := src.CopiedGrants(ctx, key)
		if err != nil {
			return err
		}
		if len(loaded) == 0 {
			return nil
		}
		grant := loaded[0]
		gid := idKey(grant.ID)
		if own, ok := defs[grant.TargetType]; ok {
			if err := add(grant.TargetType, gid, []string{held(own, grant.TargetID)}, true); err != nil {
				return err
			}
		}
		for _, table := range slices.Sorted(maps.Keys(grant.Reaches)) {
			d, ok := defs[table]
			if !ok {
				continue
			}
			for _, path := range grant.Reaches[table] {
				entry := gid + ":" + table + ":" + path
				if path == "*" {
					if err := add(table, entry, nil, false); err != nil {
						return err
					}
					continue
				}
				after := ""
				for {
					var args []any
					cond, ok := src.ReachCondition(table, path, grant.TargetType, grant.TargetID, &args, len(args))
					if !ok {
						break
					}
					where := []string{"(" + cond + ")"}
					if d.DeletedAt != "" {
						where = append(where, d.Table+"."+d.DeletedAt+" IS NULL")
					}
					if d.TenantScoped && filterTenant {
						args = append(args, tenantID)
						where = append(where, fmt.Sprintf("%s.%s = $%d", d.Table, d.tenantCol(), len(args)))
					}
					if after != "" {
						args = append(args, after)
						where = append(where, fmt.Sprintf("%s.%s > $%d::%s", d.Table, d.Key, len(args), d.KeyType))
					}
					sql := fmt.Sprintf("SELECT %s.%s::text AS key FROM %s WHERE %s ORDER BY %s.%s LIMIT %d",
						d.Table, d.Key, d.Table, strings.Join(where, " AND "), d.Table, d.Key, environmentGrantPage)
					rows, err := tx.Query(ctx, sql, args...)
					if err != nil {
						return err
					}
					if len(rows) > 0 {
						keys := make([]string, len(rows))
						for i, row := range rows {
							keys[i] = text(row, "key")
						}
						if err := add(table, entry, keys, true); err != nil {
							return err
						}
						after = keys[len(keys)-1]
					}
					if len(rows) < environmentGrantPage {
						break
					}
				}
			}
		}
		return nil
	})
}

// IndexEnvironmentSearch is what the worker of a source database's @searchable
// queue runs for each message when the database's index rows are copied into
// the environment's (#740): IndexSearch, as D155 builds the row's index row,
// then the copy of that row, or of the grant a grants table's message names.
func IndexEnvironmentSearch(ctx context.Context, h Host, copy EnvironmentCopy, message SearchIndexing, options SearchOptions) (Indexed, error) {
	if onSQLite(h) || (copy.Index.Host != nil && onSQLite(copy.Index.Host)) {
		return "", fmt.Errorf("indexEnvironmentSearch: an environment's search index is Postgres's alone (#740); a database on SQLite keeps its own index")
	}
	envDef, err := copy.Index.resolve("indexEnvironmentSearch")
	if err != nil {
		return "", err
	}
	d, isSearchable := h.Definitions().Searchable[message.SourceTable]
	scoped := envDef.TenantScoped || (isSearchable && d.TenantScoped)
	tenantID, filterTenant, err := requireTenant(ctx, h, scoped, true)
	if err != nil {
		return "", err
	}
	sysCtx := h.System(ctx)
	if src, ok := h.(EnvironmentSource); ok {
		if grantsTable := src.GrantsTable(); grantsTable != "" && message.SourceTable == grantsTable {
			if err := copyGrant(sysCtx, h, src, copy, envDef, message.SourceKey, tenantID, filterTenant); err != nil {
				return "", err
			}
			return IndexedGrant, nil
		}
	}
	done, err := IndexSearch(ctx, h, message, options)
	if err != nil || done == IndexedUnknown {
		return done, err
	}
	if _, err := copyRows(sysCtx, h, copy, envDef, message.SourceTable, d, []string{message.SourceKey}, nil, tenantID, filterTenant); err != nil {
		return "", err
	}
	return done, nil
}

// ReindexEnvironmentSearch copies every index row of the source database h, or
// of options.Tables, into the environment's index again (#740), batch rows at
// a time, with the reach of its grants as they stand; then deletes the
// database's rows whose index row is gone, and its tombstones.
func ReindexEnvironmentSearch(ctx context.Context, h Host, copy EnvironmentCopy, options EnvironmentReindexOptions) (int, error) {
	if onSQLite(h) || (copy.Index.Host != nil && onSQLite(copy.Index.Host)) {
		return 0, fmt.Errorf("reindexEnvironmentSearch: an environment's search index is Postgres's alone (#740); a database on SQLite keeps its own index")
	}
	envDef, err := copy.Index.resolve("reindexEnvironmentSearch")
	if err != nil {
		return 0, err
	}
	origCtx := ctx
	sysCtx := h.System(ctx)
	indexHost := copy.Index.Host
	indexCtx := indexHost.System(ctx)
	batch := options.Batch
	if batch <= 0 {
		batch = 500
	}
	grants := []CopiedGrant{}
	if src, ok := h.(EnvironmentSource); ok {
		loaded, err := src.CopiedGrants(sysCtx, "")
		if err != nil {
			return 0, err
		}
		if loaded != nil {
			grants = loaded
		}
	}
	count := 0
	defs := h.Definitions().Searchable
	for _, table := range slices.Sorted(maps.Keys(defs)) {
		if options.Tables != nil && !slices.Contains(options.Tables, table) {
			continue
		}
		d := defs[table]
		scoped := envDef.TenantScoped || d.TenantScoped
		tenantID, filterTenant, err := requireTenant(origCtx, h, scoped, true)
		if err != nil {
			return count, err
		}
		srcTenantCol := d.tenantCol()
		if srcTenantCol == "" && scoped {
			srcTenantCol = envDef.tenantCol()
		}
		envTenantCol := envDef.tenantCol()
		if envTenantCol == "" && scoped {
			envTenantCol = d.tenantCol()
		}
		kept := []string{}
		after := ""
		for {
			where := []string{"source_table = $1"}
			args := []any{table}
			if scoped && filterTenant {
				args = append(args, tenantID)
				where = append(where, fmt.Sprintf("%s = $%d", srcTenantCol, len(args)))
			}
			if after != "" {
				args = append(args, after)
				where = append(where, fmt.Sprintf("source_key > $%d", len(args)))
			}
			sql := fmt.Sprintf("SELECT source_key FROM %s WHERE %s ORDER BY source_key LIMIT %d", d.Index, strings.Join(where, " AND "), batch)
			rows, err := h.Query(sysCtx, sql, args...)
			if err != nil {
				return count, err
			}
			keys := make([]string, len(rows))
			for i, row := range rows {
				keys[i] = text(row, "source_key")
			}
			copiedKeys, err := copyRows(sysCtx, h, copy, envDef, table, d, keys, grants, tenantID, filterTenant)
			if err != nil {
				return count, err
			}
			count += len(copiedKeys)
			kept = append(kept, keys...)
			if len(rows) < batch {
				break
			}
			after = keys[len(keys)-1]
		}
		delSQL := `DELETE FROM ` + envDef.Index + ` WHERE database = $1 AND source_table = $2 AND (text_hash IS NULL OR NOT (source_key = ANY($3::text[])))`
		delArgs := []any{copy.Database, table, kept}
		if scoped && filterTenant {
			delSQL += ` AND ` + envTenantCol + ` = $4`
			delArgs = append(delArgs, tenantID)
		}
		if _, err := indexHost.Exec(indexCtx, delSQL, delArgs...); err != nil {
			return count, err
		}
	}
	return count, nil
}

// SearchEnvironment searches the environment's index as caller (#740): the
// rows of sources' @searchable tables that match request.Q, of those caller
// may read, best first, one page of them, and how many there are. Access is
// checked inside the query: the audience on the copied columns, and a caller
// with grants kept to the rows whose reach holds one of its grants' entries.
func SearchEnvironment(ctx context.Context, index EnvironmentIndex, sources map[string]Host, caller Caller, request EnvironmentSearchRequest, options EnvironmentSearchOptions) (EnvironmentSearchResult, error) {
	empty := EnvironmentSearchResult{Items: []EnvironmentSearchHit{}}
	if index.Host != nil && onSQLite(index.Host) {
		return empty, fmt.Errorf("searchEnvironment: an environment's search index is Postgres's alone (#740); a database on SQLite keeps its own index")
	}
	limit, err := whole("searchEnvironment", request.Limit, 20, 1, maxLimit, request.Limit != 0, "limit")
	if err != nil {
		return empty, err
	}
	offset, err := whole("searchEnvironment", request.Offset, 0, 0, maxOffset, request.Offset != 0, "offset")
	if err != nil {
		return empty, err
	}
	plan := ReadSearchQuery(request.Q)
	if len(plan.All) == 0 && request.Vector == nil {
		return empty, nil
	}
	for _, database := range request.Databases {
		if _, ok := sources[database]; !ok {
			return empty, invalid("searchEnvironment: %s is no database of the environment's search", database)
		}
	}
	known := map[string]bool{}
	type dbKept struct {
		database string
		names    []string
		defs     map[string]Searchable
	}
	var selected []dbKept
	byDB := map[string]map[string]Searchable{}
	for _, database := range slices.Sorted(maps.Keys(sources)) {
		host := sources[database]
		if host == nil || host.Definitions() == nil {
			continue
		}
		all := host.Definitions().Searchable
		for table := range all {
			known[table] = true
		}
		if request.Databases != nil && !slices.Contains(request.Databases, database) {
			continue
		}
		var names []string
		defs := map[string]Searchable{}
		for _, table := range slices.Sorted(maps.Keys(all)) {
			if request.Tables != nil && !slices.Contains(request.Tables, table) {
				continue
			}
			if perms := options.Permissions[database]; perms != nil {
				if permission, ok := perms[table]; ok && !caller.holds(permission) {
					continue
				}
			}
			names = append(names, table)
			defs[table] = all[table]
		}
		if len(names) > 0 {
			selected = append(selected, dbKept{database: database, names: names, defs: defs})
			byDB[database] = defs
		}
	}
	for _, table := range request.Tables {
		if !known[table] {
			return empty, invalid("searchEnvironment: %s is no @searchable table", table)
		}
	}
	if len(selected) == 0 {
		return empty, nil
	}
	envDef, err := index.resolve("searchEnvironment")
	if err != nil {
		return empty, err
	}
	envScoped := envDef.TenantScoped
	envTenantCol := envDef.tenantCol()
	if !envScoped {
		for _, db := range selected {
			for _, def := range db.defs {
				if def.TenantScoped {
					envScoped = true
					if envTenantCol == "" {
						envTenantCol = def.tenantCol()
					}
					break
				}
			}
			if envScoped {
				break
			}
		}
	}
	tenantID, filterTenant, err := requireTenant(ctx, index.Host, envScoped, true)
	if err != nil {
		return empty, err
	}
	config := envDef.Config
	if config == "" {
		config = "simple"
	}
	regconfig := "'" + config + "'::regconfig"

	var args []any
	param := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}
	byVector := len(plan.All) == 0
	query := PostgresQuery(plan, regconfig, param)
	var conditions []string
	switch {
	case !byVector:
		conditions = []string{envDef.Document + " @@ q.q"}
	case len(plan.None) > 0:
		conditions = []string{"NOT (" + envDef.Document + " @@ (" + query + "))"}
	}
	if filterTenant {
		conditions = append(conditions, "si."+envTenantCol+" = "+param(tenantID))
	}
	conditions = append(conditions, "si.object = "+param(EnvironmentObjectRow))
	branches := make([]string, 0, len(selected))
	for _, db := range selected {
		branches = append(branches, fmt.Sprintf("(si.database = %s AND si.source_table = ANY(%s::text[]))", param(db.database), param(db.names)))
	}
	conditions = append(conditions, "("+strings.Join(branches, " OR ")+")")
	// A caller with grants: the rows whose reach holds an entry of one of them.
	if caller.Principal.Grants != nil {
		seen := map[string]bool{}
		var entries []string
		for _, grant := range caller.Principal.Grants {
			for _, entry := range grantReachEntries(grant) {
				if !seen[entry] {
					seen[entry] = true
					entries = append(entries, entry)
				}
			}
		}
		if len(entries) == 0 {
			return empty, nil
		}
		slices.Sort(entries)
		conditions = append(conditions, "si.reach && "+param(entries)+"::text[]")
	}
	var tables []indexedTable
	for _, db := range selected {
		tables = append(tables, indexedTables(db.database, db.names, db.defs)...)
	}
	conditions = append(conditions, audienceConditions("si.audience", "si.agents", tables, caller.Principal, postgresAudience(&args))...)
	if request.Scope != nil {
		conditions = append(conditions, "si.scope = ANY("+param(scopeForms(request.Scope))+"::text[])")
	}
	ranked, err := rankIndex(ctx, index.Host, rankedIndex{
		index:     envDef.Index,
		document:  envDef.Document,
		regconfig: regconfig,
		databases: true,
	}, rankInput{
		conditions: conditions,
		args:       args,
		query:      query,
		byVector:   byVector,
		q:          request.Q,
		vector:     request.Vector,
		embeddings: options.Embeddings,
		limit:      limit,
		offset:     offset,
	}, "searchEnvironment")
	if err != nil {
		return empty, err
	}
	result := EnvironmentSearchResult{Items: make([]EnvironmentSearchHit, 0, len(ranked.rows)), Total: ranked.total, Reranked: ranked.reranked}
	for _, row := range ranked.rows {
		result.Items = append(result.Items, EnvironmentSearchHit{
			Database: row.database,
			Table:    row.table,
			Key:      wireKey(byDB[row.database][row.table].UUID, row.key),
			Title:    row.title,
			Matched:  row.matched,
			Snippet:  row.snippet,
			Place:    row.place,
		})
	}
	result.More = offset+len(result.Items) < result.Total
	return result, nil
}
