package ormgen

import (
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// AuditChainRepo describes an @auditChain or chained @accessLog repository for
// audit_chain.tmpl (#925).
type AuditChainRepo struct {
	TypeName      string
	RepoName      string
	TableName     string
	ScopeField    string
	ScopeColumn   string
	UUIDScope     bool
	TenantScoped  bool
	SigningKeyEnv string
	RetentionDays int
	IsAccessLog   bool
}

func auditChainsOf(schema *ir.Schema, tables []sqlutil.TableModel, repositories []Repository) []AuditChainRepo {
	byType := make(map[string]*sqlutil.TableModel, len(tables))
	for i := range tables {
		byType[tables[i].Type] = &tables[i]
	}
	var out []AuditChainRepo
	for _, repo := range repositories {
		td := schema.Types[repo.TypeName]
		if td == nil || !td.IsAuditChained() {
			continue
		}
		tm := byType[repo.TypeName]
		if tm == nil || tm.AuditChain == nil {
			continue
		}
		uuidScope := slices.ContainsFunc(tm.Columns, func(c sqlutil.ColumnModel) bool { return c.Name == tm.AuditChain.ScopeColumn && c.Class.UUIDLike })
		out = append(out, AuditChainRepo{
			UUIDScope:     uuidScope,
			TypeName:      repo.TypeName,
			RepoName:      repo.Name,
			TableName:     repo.TableName,
			ScopeField:    tm.AuditChain.ScopeField,
			ScopeColumn:   tm.AuditChain.ScopeColumn,
			TenantScoped:  repo.TenantScoped,
			SigningKeyEnv: tm.AuditChain.SigningKeyEnv,
			RetentionDays: tm.AuditChain.RetentionDays,
			IsAccessLog:   tm.AuditChain.IsAccessLog,
		})
	}
	slices.SortFunc(out, func(a, b AuditChainRepo) int { return strings.Compare(a.TypeName, b.TypeName) })
	return out
}

// HasAuditChains reports whether the database has any @auditChain or chained
// @accessLog tables.
func (o *ORMOutput) HasAuditChains() bool {
	return len(o.AuditChains) > 0
}

// HasAuditUUIDScopes reports whether an explicit scope needs conversion
// between the compact wire form and PostgreSQL's UUID representation.
func (o *ORMOutput) HasAuditUUIDScopes() bool {
	return slices.ContainsFunc(o.AuditChains, func(c AuditChainRepo) bool { return c.UUIDScope })
}
