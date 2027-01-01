package gke

import (
	"strings"

	"github.com/parable-work/superschematic/extensions/gcp"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

const cloudSQLSettings = `{
  "type": "object",
  "properties": {
    "tier": {"type": "string", "pattern": "^db-[a-z0-9-]+$"},
    "highAvailability": {"type": "boolean"},
    "version": {"enum": ["POSTGRES_15", "POSTGRES_16", "POSTGRES_17"]},
    "deletionProtection": {"type": "boolean"},
    "diskSize": {"type": "integer", "minimum": 10},
    "existingInstance": {"type": "string", "minLength": 1},
    "existingDatabase": {"type": "string", "minLength": 1},
    "externalMigrations": {
      "type": "boolean",
      "description": "Skip migration planning and execution during stack plan and stack deploy. An external tool or release Job manages this database's schema migrations."
    },
    "migrationSecretName": {
      "type": "string", "minLength": 1,
      "description": "Existing Kubernetes Secret in the environment namespace. Pair with migrationSecretKey to inject DATABASE_URL via secretKeyRef into the GKE migration Job for a direct private IP connection without Cloud SQL IAM authentication."
    },
    "migrationSecretKey": {"type": "string", "minLength": 1, "description": "Key in migrationSecretName containing the Postgres connection URL."},
    "migrationServiceAccountName": {
      "type": "string", "minLength": 1,
      "description": "Kubernetes ServiceAccount for the temporary GKE migration Job pod. Defaults to the first connecting workload's ServiceAccount."
    }
  },
  "additionalProperties": false
}`

func cloudSQLName(ctx registry.PlatformContext) any {
	if inst, ok := ctx.Deployable.Settings["existingInstance"].(string); ok && inst != "" {
		if idx := strings.LastIndex(inst, ":"); idx >= 0 && idx+1 < len(inst) {
			return inst[idx+1:]
		}
		return inst
	}
	return legacyName(ctx.Deployable.Name)
}

func cloudSQLAddress(ctx registry.PlatformContext) any {
	if inst, ok := ctx.Deployable.Settings["existingInstance"].(string); ok && inst != "" {
		return inst
	}
	return ir.Output{Resource: ctx.Deployable.Name + ".instance", Name: "connectionName"}
}

// lowerCloudSQL either adopts a pre-existing shared Cloud SQL instance
// (emitting zero creation resources when existingInstance is set) or delegates
// to gcp.LowerCloudSQL for stack-managed Postgres instances.
func lowerCloudSQL(ctx registry.PlatformContext) (registry.Lowered, error) {
	if inst, ok := ctx.Deployable.Settings["existingInstance"].(string); ok && inst != "" {
		return registry.Lowered{}, nil
	}
	return gcp.LowerCloudSQL(ctx)
}
