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
// service name), outputs.sql.viewOwner, sourceSchema and behaviorWake,
// and the naming's
// metadata key prefix, history actor setting and [sql] table, its
// projection_timestamptz included. The clock is
// left to the caller.
// `migrate plan` resolves models with the same options, so a plan and
// create.sql agree.
func SQLOptions(cfg *schemaconfig.SchemaConfig, outputs *registry.Outputs, deps map[string]*ir.Schema, n naming.Naming) sqlgen.Options {
	n = n.OrDefault()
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

		BehaviorWakeSchema: outputs.SQLBehaviorWakeSchema(),
	}
}
