package tenancy_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

const membersDBSchema = `import { Contact, Identity } from "superscalar";
import { AutoGenerate, User, key, tenant, tenantMembers, unique } from "@superschematic/db";

@tenant({ hostField: "host" })
export abstract class Workspace {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  host: string;
  name: string;
}

@tenantMembers()
export abstract class WorkspaceMember {}

export abstract class Account implements User<{ login: "email"; name: "name" }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  email: Contact.Email;
  name: string;
}
`

// membersAPISchema is the API of #1123: a view of the members table, and
// a list, a create and an update of its rows. extra is added to the end.
func membersAPISchema(extra string) string {
	return `import { Identity, Temporal } from "superscalar";
import { Authenticated, HttpMethod, paginated, requirePermission, rest, source, tableOperation } from "@superschematic/api";
import { Nullable } from "@superschematic/schema";
import { WorkspaceMember } from "@schemas/members-db";

@source(WorkspaceMember)
export class MemberView {
  id: Identity.UUID;
  userId: Identity.UUID;
  createdAt: Temporal.DateTime;
  revokedAt: Nullable<Temporal.DateTime>;
}

@source(WorkspaceMember)
export class AddMemberInput {
  userId: Identity.UUID;
}

@source(WorkspaceMember)
export class EndMemberInput {
  revokedAt?: Nullable<Temporal.DateTime>;
}

export class Members extends Authenticated {
  @rest(HttpMethod.GET, "members")
  @requirePermission(["users.read"])
  @paginated({ defaultLimit: 100, maxLimit: 500 })
  @tableOperation()
  listMembers(): MemberView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "members")
  @requirePermission(["users.write"])
  @tableOperation()
  addMember(input: AddMemberInput): MemberView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "members/{id}")
  @requirePermission(["users.write"])
  @tableOperation()
  endMember(id: Identity.UUID, input: EndMemberInput): MemberView {
    throw new Error("schema declaration only");
  }
` + extra + `}
`
}

// stageMembersServices writes the DB and the API of #1123 as TypeScript
// source, the API's view of the members table importing the DB's class.
func stageMembersServices(t *testing.T, apiSchema string) (dbDir, apiDir string) {
	t.Helper()
	root := t.TempDir()
	dbDir, apiDir = filepath.Join(root, "members-db"), filepath.Join(root, "members-api")
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	path := func(rel string) string { return filepath.ToSlash(filepath.Join(repoRoot, rel)) }
	tsconfig := `{
  "compilerOptions": {
    "target": "ES2022",
    "module": "ESNext",
    "moduleResolution": "Bundler",
    "strict": true,
    "strictPropertyInitialization": false,
    "experimentalDecorators": true,
    "skipLibCheck": true,
    "noEmit": true,
    "baseUrl": ".",
    "paths": {
      "@superschematic/api": ["` + path("packages/api/src/index.ts") + `"],
      "@superschematic/db": ["` + path("packages/db/src/index.ts") + `"],
      "@superschematic/schema": ["` + path("packages/schema/src/index.ts") + `"],
      "@superschematic/schema-config": ["` + path("packages/schema-config/src/index.ts") + `"],
      "superscalar": ["` + path("third_party/superscalar/bindings/typescript/src/index.ts") + `"],
      "@schemas/members-db": ["` + filepath.ToSlash(filepath.Join(dbDir, "src/index.ts")) + `"]
    }
  },
  "include": ["src/**/*.ts"]
}`
	writeJSON(t, filepath.Join(dbDir, "package.json"), `{"name":"@schemas/members-db","private":true}`)
	writeJSON(t, filepath.Join(dbDir, "tsconfig.json"), tsconfig)
	writeJSON(t, filepath.Join(dbDir, "schema.config.json"), `{
  "name": "members-db",
  "kind": "DB",
  "tenancy": { "table": "Workspace", "defaultScoped": true },
  "outputs": { "types": { "go": { "enabled": true } } }
}`)
	writeJSON(t, filepath.Join(dbDir, "src", "index.ts"), `export * from "./models.schema";`+"\n")
	writeJSON(t, filepath.Join(dbDir, "src", "models.schema.ts"), membersDBSchema)
	writeJSON(t, filepath.Join(apiDir, "tsconfig.json"), tsconfig)
	writeJSON(t, filepath.Join(apiDir, "schema.config.json"), `{
  "name": "members-api",
  "kind": "API",
  "authDb": "members-db",
  "dependencies": [{ "name": "members-db", "kind": "DB" }],
  "tenancy": { "resolve": "host" },
  "outputs": { "api": { "enabled": true, "language": "TYPESCRIPT" }, "types": { "typescript": { "enabled": true } } }
}`)
	writeJSON(t, filepath.Join(apiDir, "src", "index.ts"), `export * from "./api.schema";`+"\n")
	writeJSON(t, filepath.Join(apiDir, "src", "api.schema.ts"), apiSchema)
	return dbDir, apiDir
}

func loadMembersAPI(t *testing.T, apiSchema string) (*ir.Schema, error) {
	t.Helper()
	if _, err := os.Stat(filepath.Join("..", "..", "..", "packages", "api", "src", "index.ts")); err != nil {
		t.Skipf("the TypeScript packages are not in this checkout: %v", err)
	}
	dbDir, apiDir := stageMembersServices(t, apiSchema)
	if _, err := loader.LoadService(dbDir); err != nil {
		t.Fatalf("load members-db: %v", err)
	}
	return loader.LoadService(apiDir)
}

// TestAPIViewOfTenantMembersLoads (#1123): an API's views of a database's
// @tenantMembers class, read from TypeScript source, see the fields the
// database's load fills, and a list, a create and an update of its rows
// load with no error, each holding its rows to the request's tenant.
func TestAPIViewOfTenantMembersLoads(t *testing.T) {
	schema, err := loadMembersAPI(t, membersAPISchema(""))
	if err != nil {
		t.Fatalf("load members-api: %v", err)
	}
	found := 0
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			if op.TableOperation == nil {
				continue
			}
			found++
			if op.TableOperation.Tenant != "tenantId" {
				t.Errorf("%s.%s holds its rows to tenant %q, want tenantId", set.Name, op.Name, op.TableOperation.Tenant)
			}
			if len(op.TableOperation.Parents) != 0 {
				t.Errorf("%s.%s has parents %v, want none", set.Name, op.Name, op.TableOperation.Parents)
			}
		}
	}
	if found != 3 {
		t.Fatalf("found %d table operations, want 3", found)
	}
}

// TestAPIViewOfTenantMembersNamesNoTenant (#1123): a membership's tenant is
// the request's, which neither a body nor a path may name.
func TestAPIViewOfTenantMembersNamesNoTenant(t *testing.T) {
	for _, tc := range []struct {
		name, extra, want string
	}{
		{
			name: "a body",
			extra: `
  @rest(HttpMethod.POST, "members/elsewhere")
  @requirePermission(["users.write"])
  @tableOperation()
  addMemberElsewhere(input: AddMemberElsewhereInput): MemberView {
    throw new Error("schema declaration only");
  }
`,
			want: "its body AddMemberElsewhereInput sets tenantId, the tenant of a membership, which is the request's tenant",
		},
		{
			name: "a path",
			extra: `
  @rest(HttpMethod.GET, "workspaces/{tenantId}/members")
  @requirePermission(["users.read"])
  @paginated({ defaultLimit: 100, maxLimit: 500 })
  @tableOperation()
  listWorkspaceMembers(tenantId: Identity.UUID): MemberView[] {
    throw new Error("schema declaration only");
  }
`,
			want: "path parameter tenantId names the tenant of a membership of WorkspaceMember, which is the request's tenant",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := membersAPISchema(tc.extra) + `
@source(WorkspaceMember)
export class AddMemberElsewhereInput {
  tenantId: Identity.UUID;
  userId: Identity.UUID;
}
`
			_, err := loadMembersAPI(t, api)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("load members-api = %v, want an error naming %q", err, tc.want)
			}
		})
	}
}
