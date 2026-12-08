package generator

import "github.com/parable-work/superschematic/internal/generator/sqlutil"

// ormActor is the DB service's system actor, whether an update of a table
// with updatedBy needs an acting user (D87), and the permission a write
// that names its own time needs (#1043, #1044), from its outputs.sql, as
// its ORMs and its version graphs' facades are generated with them.
func (r run) ormActor() sqlutil.Actor {
	system, set := r.Outputs.SystemActor()
	return sqlutil.Actor{
		SystemID:         system.ID,
		SystemName:       system.Name,
		SystemSet:        set,
		RequireUpdatedBy: r.Outputs.RequireUpdatedBy(),
		ImportPermission: r.Outputs.ImportPermission(),
	}
}
