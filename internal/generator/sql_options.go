package generator

import (
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// SQLOptions returns the sqlgen options a build passes for the DB service
// cfg configures: its name, its declared dependencies (deps, keyed by
// service name), outputs.sql.viewOwner, sourceSchema, behaviorWake and
// rowRuleViews, and the naming's
// metadata key prefix, history actor setting and [sql] table, its
// projection_timestamptz included. The clock is
// left to the caller.
// `migrate plan` resolves models with the same options, so a plan and
// create.sql agree.
func SQLOptions(cfg *schemaconfig.SchemaConfig, outputs *registry.Outputs, deps map[string]*ir.Schema, n naming.Naming) sqlgen.Options {
	n = n.OrDefault()
	defaultRowRulePerm := outputs.SQLDefaultRowRulePermission()
	if defaultRowRulePerm == "" {
		defaultRowRulePerm = n.SQL.DefaultRowRulePermission
	}
	return sqlgen.Options{
		SchemaName:          cfg.Name,
		Dependencies:        deps,
		ViewOwner:           outputs.SQLViewOwner(),
		ViewOwners:          outputs.SQLViewOwners(),
		SourceSchema:        outputs.SQLSourceSchema(),
		MetadataKeyPrefix:   n.MetadataKeyPrefix,
		HistoryActorSetting: n.HistoryActorSetting,
		DDL:                 sqlutil.DDLPolicyOf(n),
		StateGuardTerminal:  n.SQL.StateGuardTerminal,
		StateGuardRefused:   n.SQL.StateGuardRefused,

		NaiveProjectionTimestamps: n.SQL.ProjectionTimestamptz == naming.SQLTimestamptzNaive,

		BehaviorWakeSchema:       outputs.SQLBehaviorWakeSchema(),
		RowRuleViews:             rowRuleViews(outputs),
		DefaultRowRulePermission: defaultRowRulePerm,
	}
}

// rowRuleViews are outputs.sql.rowRuleViews as sqlgen takes them.
func rowRuleViews(outputs *registry.Outputs) map[string]sqlgen.RowRule {
	views := outputs.SQLRowRuleViews()
	if len(views) == 0 {
		return nil
	}
	out := make(map[string]sqlgen.RowRule, len(views))
	for name, view := range views {
		out[name] = sqlgen.RowRule{By: view.By, OverridePermission: view.OverridePermission}
	}
	return out
}
