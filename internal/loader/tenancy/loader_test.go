package tenancy_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

func writeJSON(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestLoadServiceTenancyEndToEnd verifies the full loader pipeline for a DB
// service with tenancy (defaultScoped, @tenant, @tenantMembers, User,
// UserRole, @tenantGlobal, and @query with :tenant) and a sibling API service
// with host-based tenancy resolution and @publicRoute allowTenantGlobalDb.
func TestLoadServiceTenancyEndToEnd(t *testing.T) {
	root := t.TempDir()
	dbDir := filepath.Join(root, "app-db")
	apiDir := filepath.Join(root, "app-api")

	writeJSON(t, filepath.Join(dbDir, "schema.config.json"), `{
  "name": "app-db",
  "kind": "DB",
  "tenancy": {
    "table": "Workspace",
    "defaultScoped": true
  },
  "outputs": {
    "types": { "go": { "enabled": true } }
  }
}`)
	writeJSON(t, filepath.Join(dbDir, "src", "models.schema.json"), `{
  "name": "app-db",
  "kind": "DB",
  "scalars": {
    "Identity.UUID": { "name": "Identity.UUID", "languagePrimitive": "string" },
    "Contact.Email": { "name": "Contact.Email", "languagePrimitive": "string" }
  },
  "types": {
    "Workspace": {
      "name": "Workspace",
      "role": "DBTable",
      "tenant": { "hostField": "domain" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "domain", "typeRef": { "name": "string" }, "required": true, "unique": true }
      ]
    },
    "WorkspaceMember": {
      "name": "WorkspaceMember",
      "role": "DBTable",
      "tenantMembers": {}
    },
    "Account": {
      "name": "Account",
      "role": "DBTable",
      "user": { "login": "email" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "email", "typeRef": { "name": "Contact.Email" }, "required": true, "unique": true }
      ]
    },
    "Role": {
      "name": "Role",
      "role": "DBTable",
      "userRole": {},
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true, "unique": true },
        { "name": "permissions", "typeRef": { "name": "string", "isArray": true }, "required": true }
      ]
    },
    "Project": {
      "name": "Project",
      "role": "DBTable",
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "GlobalSetting": {
      "name": "GlobalSetting",
      "role": "DBTable",
      "tenantGlobal": true,
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "key", "typeRef": { "name": "string" }, "required": true, "unique": true }
      ]
    },
    "FindProjectParams": {
      "name": "FindProjectParams",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "FindProjectRow": {
      "name": "FindProjectRow",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "FindProject": {
      "name": "FindProject",
      "role": "Query",
      "query": {
        "name": "findProject",
        "params": "FindProjectParams",
        "row": "FindProjectRow",
        "sql": "SELECT p.id, p.name FROM project p WHERE :tenant(p) AND p.name = :name"
      }
    }
  }
}`)

	dbSchema, err := loader.LoadService(dbDir)
	if err != nil {
		t.Fatalf("LoadService(app-db) failed: %v", err)
	}
	if !dbSchema.Types["Project"].TenantScoped {
		t.Error("Project should be TenantScoped via defaultScoped")
	}
	if dbSchema.Types["GlobalSetting"].TenantScoped {
		t.Error("GlobalSetting should remain global")
	}
	if len(dbSchema.Types["WorkspaceMember"].Fields) != 5 {
		t.Errorf("WorkspaceMember fields = %d, want 5", len(dbSchema.Types["WorkspaceMember"].Fields))
	}
	if dbSchema.Scalars["Temporal.DateTime"] == nil || dbSchema.Scalars["Temporal.DateTime"].TypeMappings["sql"] == "" {
		t.Error("Temporal.DateTime scalar added by tenancy.Expand was not hydrated")
	}
	if !dbSchema.Types[ir.IdentityRoleGrantTable].TenantScoped {
		t.Error("UserRoleGrant should be TenantScoped")
	}
	if !dbSchema.Types["Account"].TenantGlobal || !dbSchema.Types[ir.IdentitySessionTable].TenantGlobal {
		t.Error("Account and Session should be TenantGlobal")
	}

	// Sibling API service resolving tenant by host.
	writeJSON(t, filepath.Join(apiDir, "schema.config.json"), `{
  "name": "app-api",
  "kind": "API",
  "authDb": "app-db",
  "dependencies": [
    { "name": "app-db", "kind": "DB" }
  ],
  "tenancy": {
    "resolve": "host"
  },
  "outputs": {
    "types": { "go": { "enabled": true } }
  }
}`)
	writeJSON(t, filepath.Join(apiDir, "src", "ops.schema.json"), `{
  "name": "app-api",
  "kind": "API",
  "operationSets": [
    {
      "name": "HealthOps",
      "operations": [
        {
          "name": "health",
          "httpMethod": "GET",
          "public": true,
          "publicAllowTenantGlobalDb": true,
          "typeRef": { "name": "string" },
          "required": true
        }
      ]
    }
  ]
}`)

	apiSchema, err := loader.LoadService(apiDir)
	if err != nil {
		t.Fatalf("LoadService(app-api) failed: %v", err)
	}
	if apiSchema.Tenancy == nil || apiSchema.Tenancy.Resolve != ir.TenancyResolveHost {
		t.Fatalf("apiSchema.Tenancy = %+v", apiSchema.Tenancy)
	}

	// Removing :tenant(p) from the query must fail LoadService at load time.
	writeJSON(t, filepath.Join(dbDir, "src", "models.schema.json"), `{
  "name": "app-db",
  "kind": "DB",
  "scalars": {
    "Identity.UUID": { "name": "Identity.UUID", "languagePrimitive": "string" }
  },
  "types": {
    "Workspace": {
      "name": "Workspace",
      "role": "DBTable",
      "tenant": { "hostField": "domain" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "domain", "typeRef": { "name": "string" }, "required": true, "unique": true }
      ]
    },
    "Project": {
      "name": "Project",
      "role": "DBTable",
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "FindProjectParams": {
      "name": "FindProjectParams",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "FindProjectRow": {
      "name": "FindProjectRow",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "FindProject": {
      "name": "FindProject",
      "role": "Query",
      "query": {
        "name": "findProject",
        "params": "FindProjectParams",
        "row": "FindProjectRow",
        "sql": "SELECT p.id, p.name FROM project p WHERE p.name = :name"
      }
    }
  }
}`)

	if _, err := loader.LoadService(dbDir); err == nil || !strings.Contains(err.Error(), ":tenant") {
		t.Fatalf("LoadService with unmarked @tenantScoped query = %v, want :tenant error", err)
	}
}
