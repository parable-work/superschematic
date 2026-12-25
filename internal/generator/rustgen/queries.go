package rustgen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// ORMQuery is a declared query (@query, D86) as orm.rs types it for Postgres
// and SQLite.
type ORMQuery struct {
	Name         string
	Fn           string
	Doc          string
	ParamsType   string
	RowType      string
	Returns      string
	RunsPostgres bool
	RunsSQLite   bool
	Page         *ORMQueryPage
}

// ORMQueryPage is a paged query's cursor key type and fields.
type ORMQueryPage struct {
	KeyType string
	Key     []ORMMember
}

// ResultType is the Rust return type inside Result<..., orm::Error>.
func (q ORMQuery) ResultType() string {
	switch {
	case q.Page != nil:
		return "QueryPage<" + q.RowType + ", " + q.Page.KeyType + ">"
	case q.Returns == ir.QueryReturnsOne:
		return q.RowType
	case q.Returns == ir.QueryReturnsOptional:
		return "Option<" + q.RowType + ">"
	}
	return "Vec<" + q.RowType + ">"
}

// RunnerFn is the Repositories helper method name for an unpaged query.
func (q ORMQuery) RunnerFn() string {
	switch q.Returns {
	case ir.QueryReturnsOne:
		return "query_one"
	case ir.QueryReturnsOptional:
		return "query_optional"
	}
	return "query_many"
}

// HasPostgresQueries reports whether any declared query runs on Postgres.
func (o *ORMInfo) HasPostgresQueries() bool {
	for _, q := range o.Queries {
		if q.RunsPostgres {
			return true
		}
	}
	return false
}

// HasSQLiteQueries reports whether any declared query runs on SQLite.
func (o *ORMInfo) HasSQLiteQueries() bool {
	for _, q := range o.Queries {
		if q.RunsSQLite {
			return true
		}
	}
	return false
}

// HasPagedQueries reports whether any declared query is paged (requiring
// Serialize/Deserialize for its PageKey structs).
func (o *ORMInfo) HasPagedQueries() bool {
	for _, q := range o.Queries {
		if q.Page != nil {
			return true
		}
	}
	return false
}

// JSON definition types embedded in ormDefinition.Queries, deserialized by
// runtime/http/rust/src/orm/queries.rs.

type ormQuery struct {
	Name     string               `json:"name"`
	Text     string               `json:"text"`
	Params   []ormQueryField      `json:"params,omitempty"`
	Row      []ormQueryField      `json:"row,omitempty"`
	OrderBy  *ormQueryOrder       `json:"orderBy,omitempty"`
	Page     *ormQueryPage        `json:"page,omitempty"`
	Returns  string               `json:"returns,omitempty"`
	Audience []ormAudience        `json:"audience,omitempty"`
	Tenant   []ormQueryTenantMark `json:"tenant,omitempty"`
}

// ormQueryTenantMark is orm::queries::QueryTenantMark (#923).
type ormQueryTenantMark struct {
	Alias  string `json:"alias"`
	Table  string `json:"table"`
	Column string `json:"column"`
	Probe  string `json:"probe,omitempty"`
}

type ormQueryField struct {
	Name          string `json:"name"`
	Column        string `json:"column"`
	JSON          bool   `json:"json,omitempty"`
	List          bool   `json:"list,omitempty"`
	UUID          bool   `json:"uuid,omitempty"`
	Timestamp     bool   `json:"timestamp,omitempty"`
	Date          bool   `json:"date,omitempty"`
	LocalDateTime bool   `json:"localDateTime,omitempty"`
	Int64         bool   `json:"int64,omitempty"`
	Numeric       bool   `json:"numeric,omitempty"`
	Vector        bool   `json:"vector,omitempty"`
	Point         bool   `json:"point,omitempty"`
	Interval      bool   `json:"interval,omitempty"`
	Boolean       bool   `json:"boolean,omitempty"`
	Required      bool   `json:"required,omitempty"`
}

type ormQueryOrder struct {
	Param   string            `json:"param"`
	Options map[string]string `json:"options,omitempty"`
	Default string            `json:"default,omitempty"`
}

type ormQueryPage struct {
	First   string                       `json:"first,omitempty"`
	After   string                       `json:"after,omitempty"`
	Key     []string                     `json:"key,omitempty"`
	Options map[string]ormQueryPageOrder `json:"options,omitempty"`
}

type ormQueryPageOrder struct {
	First string   `json:"first"`
	After string   `json:"after"`
	Key   []string `json:"key"`
}

func rustQueryField(f sqlutil.QueryField, column string) ormQueryField {
	cl := f.Class
	upperSQL := strings.ToUpper(cl.SQLType)
	return ormQueryField{
		Name:          f.Name,
		Column:        column,
		JSON:          cl.JSON || cl.AnyJSON,
		List:          cl.List,
		UUID:          cl.UUIDLike && !cl.JSON,
		Timestamp:     cl.DateTimeLike && !cl.JSON,
		Date:          cl.DateLike && !cl.DateTimeLike && !cl.JSON,
		LocalDateTime: cl.LocalDateTimeLike && !cl.JSON,
		Int64:         cl.IntLike && !cl.JSON,
		Numeric:       !cl.JSON && (strings.HasPrefix(upperSQL, "NUMERIC") || strings.HasPrefix(upperSQL, "DECIMAL")),
		Vector:        cl.Vector,
		Point:         cl.Point,
		Interval:      cl.Interval,
		Boolean:       cl.BoolLike && !cl.JSON,
		Required:      !f.Nullable,
	}
}

func ormQueryOf(q sqlutil.QueryModel, sqlite bool) ormQuery {
	text := q.Text
	if sqlite {
		text = q.SQLiteText
	}
	out := ormQuery{
		Name: q.Name,
		Text: text,
	}
	if q.Returns == ir.QueryReturnsOne || q.Returns == ir.QueryReturnsOptional {
		out.Returns = q.Returns
	}
	for _, a := range q.Args {
		out.Params = append(out.Params, rustQueryField(a, a.Name))
	}
	for _, rf := range q.RowFields {
		out.Row = append(out.Row, rustQueryField(rf, sqlutil.QuoteIdentifier(rf.Column)))
	}
	if o := q.OrderBy; o != nil {
		ord := &ormQueryOrder{Param: o.Param.Name, Default: o.Default}
		if q.Page == nil {
			ord.Options = make(map[string]string, len(o.Options))
			for _, opt := range o.Options {
				ord.Options[opt.Value] = opt.SQL
			}
		}
		out.OrderBy = ord
	}
	if p := q.Page; p != nil {
		pg := &ormQueryPage{}
		for _, k := range p.Key {
			pg.Key = append(pg.Key, k.Name)
		}
		if len(p.Options) > 0 {
			pg.Options = make(map[string]ormQueryPageOrder, len(p.Options))
			for _, opt := range p.Options {
				first, after := opt.First, opt.After
				if sqlite {
					first, after = opt.SQLiteFirst, opt.SQLiteAfter
				}
				members := make([]string, len(opt.Key))
				for i, k := range opt.Key {
					members[i] = k.Name
				}
				pg.Options[opt.Value] = ormQueryPageOrder{
					First: first,
					After: after,
					Key:   members,
				}
			}
		} else {
			if sqlite {
				pg.First, pg.After = p.SQLiteFirst, p.SQLiteAfter
			} else {
				pg.First, pg.After = p.First, p.After
			}
		}
		out.Page = pg
	}
	for _, m := range q.Audience {
		out.Audience = append(out.Audience, ormAudience{
			Effective: m.Effective,
			Agents:    m.Agents,
			Probe:     m.Probe,
			Members:   m.Members,
			Public:    m.Public,
			Links:     m.Links,
		})
	}
	for _, m := range q.Tenant {
		out.Tenant = append(out.Tenant, ormQueryTenantMark{
			Alias:  m.Alias,
			Table:  m.Table,
			Column: m.Column,
			Probe:  m.Probe,
		})
	}
	return out
}

// rustORMQueries appends each declared query of schema to info and the Postgres
// and SQLite ORM JSON definitions (D86).
func rustORMQueries(
	schema *ir.Schema,
	opts Options,
	info *ORMInfo,
	postgres, sqlite *ormDefinition,
	types map[string]*TypeInfo,
) error {
	models, err := sqlutil.QueriesOf(schema, opts.Dependencies)
	if err != nil {
		return err
	}
	if len(models) == 0 {
		return nil
	}
	for _, q := range models {
		typed := ORMQuery{
			Name:         q.Name,
			Fn:           toRustFieldName(q.Name),
			ParamsType:   q.Params,
			RowType:      q.Row,
			Returns:      q.Returns,
			RunsPostgres: q.RunsOn("postgres"),
			RunsSQLite:   q.RunsOn("sqlite"),
		}
		if td := schema.Types[q.Type]; td != nil {
			typed.Doc = codegen.DocText(td.Description, td.Comment)
		}
		if p := q.Page; p != nil {
			rowInfo := types[q.Row]
			if rowInfo == nil {
				return fmt.Errorf("rustgen: query %s: row type %s not found in generated types", q.Name, q.Row)
			}
			page := &ORMQueryPage{
				KeyType: codegen.ToPascalCase(q.Name) + "PageKey",
			}
			allKey := p.AllKey
			if len(allKey) == 0 {
				allKey = p.Key
			}
			for _, k := range allKey {
				fi := fieldInfoOf(rowInfo, k.Name)
				if fi == nil {
					return fmt.Errorf("rustgen: query %s: page key %s not found on row type %s", q.Name, k.Name, q.Row)
				}
				page.Key = append(page.Key, ORMMember{
					Name:     toRustFieldName(k.Name),
					Rename:   renameOf(k.Name),
					Type:     baseType(fi),
					Optional: k.Nullable || (len(p.Options) > 0 && !p.SharedKey[k.Name]),
				})
			}
			typed.Page = page
		}
		if len(q.Tenant) > 0 {
			info.HasTenancy = true
		}
		info.Queries = append(info.Queries, typed)
		if typed.RunsPostgres {
			postgres.Queries = append(postgres.Queries, ormQueryOf(q, false))
		}
		if opts.SQLite && typed.RunsSQLite {
			sqlite.Queries = append(sqlite.Queries, ormQueryOf(q, true))
		}
	}
	return nil
}
