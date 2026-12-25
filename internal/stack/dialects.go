package stack

import (
	"maps"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// checkDatabaseDialects refuses a server, job or worker whose generated
// Deps could not reach its database where the environment places it
// (docs/stack-model.md, section 18.6, D64):
//   - a TypeScript one's Deps.db is the client of its database's first
//     dialect, a pg Pool for postgres and a SqlDatabase for sqlite, so its
//     database must resolve to that dialect;
//   - a Rust one's is too (D116), a pool for postgres and the runtime's
//     SQLite file for sqlite, with the repositories of that dialect;
//   - a Go server's, job's and worker's Deps.DB is the ORM of their
//     database's first dialect too (D116), over a pool or the SQLite file,
//     and a Go worker claims its queue on that dialect (#717).
//
// A TypeScript one's Deps.orm is its database's repositories on that
// dialect too (D116), and a TypeScript API over the user model keeps its
// users on a SQLite file as on Postgres, beside the repositories: on a
// platform that runs no identity store over the database's platform, a
// Worker's over D1, checkIdentityDatabases refuses it (D50, D92).
//
// It runs after deriveEdges, on each sql edge.
func (r *resolver) checkDatabaseDialects() {
	for _, id := range slices.Sorted(maps.Keys(r.edges)) {
		e := r.edges[id]
		if e.res.Kind != ir.EdgeSQL || e.to == nil || e.to.res.Dialect == "" {
			continue
		}
		from, db := e.from.res, e.res.Service.Name
		dbSvc := r.services[db]
		first, placed := firstDialect(dbSvc), e.to.res.Dialect
		// When the environment explicitly selects a dialect for the DB deployable
		// (or the calling service is an imported prebuilt binary), any dialect
		// the DB service declares is valid; placeDatabase already verified that
		// the DB service declares placed.
		if e.to.settings.dialect != "" || r.isImportedDeployable(e.from) {
			continue
		}
		switch from.Language {
		case registry.APILanguageTypeScript:
			if placed != first {
				r.fail(CodeUnrealizable, "%s %s is a TypeScript %s on %s, whose DB service lists %s first, and environment %s places %s on %s, a %s database; a TypeScript API's Deps.db is the client of its database's first dialect (D64)",
					from.Kind, from.Name, from.Kind, db, first, r.envName(), db, e.to.res.Name, placed)
			}
		case registry.APILanguageRust:
			if placed != first {
				r.fail(CodeUnrealizable, "%s %s is a Rust %s on %s, whose DB service lists %s first, and environment %s places %s on %s, a %s database; a Rust API's Deps.db is the client of its database's first dialect (D64, D116)",
					from.Kind, from.Name, from.Kind, db, first, r.envName(), db, e.to.res.Name, placed)
			}
		case "", registry.APILanguageGo:
			if placed != first {
				r.fail(CodeUnrealizable, "%s %s is a %s %s on %s, whose DB service lists %s first, and environment %s places %s on %s, a %s database; a Go API's Deps.DB is the ORM of its database's first dialect (D64, D116)",
					from.Kind, from.Name, registry.APILanguageGo, from.Kind, db, first, r.envName(), db, e.to.res.Name, placed)
			}
		}
	}
}

func (r *resolver) isImportedDeployable(d *deployable) bool {
	if d == nil {
		return false
	}
	for _, ref := range d.res.Services {
		if svc := r.services[ref.Name]; svc != nil && svc.Import != "" {
			return true
		}
	}
	return false
}
