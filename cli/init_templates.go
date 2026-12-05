package cli

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/sentinel"
	"github.com/parable-work/superschematic/internal/stackinit"
	ir "github.com/parable-work/superschematic/ir"
)

// Scenario templates for `superschematic init --template <name>` (D71, #648).
const (
	initTemplateEmpty     = "empty"
	initTemplateAPIDB     = "api-db"
	initTemplateAPIAuth   = "api-auth"
	initTemplateAPIWorker = "api-worker"
	initTemplateFullStack = "full-stack"
)

// initTemplateNames returns every valid --template name, sorted deterministically.
func initTemplateNames() []string {
	names := []string{
		initTemplateAPIAuth,
		initTemplateAPIDB,
		initTemplateAPIWorker,
		initTemplateEmpty,
		initTemplateFullStack,
	}
	slices.Sort(names)
	return names
}

// parseInitTemplate validates --template, accepting any case. An empty value
// defaults to "empty", which preserves the bare schemas root behavior.
func parseInitTemplate(value string) (string, error) {
	tmpl := strings.ToLower(strings.TrimSpace(value))
	if tmpl == "" {
		return initTemplateEmpty, nil
	}
	valid := initTemplateNames()
	if slices.Contains(valid, tmpl) {
		return tmpl, nil
	}
	return "", fmt.Errorf("--template %q: want one of %s", value, strings.Join(valid, ", "))
}

// initTemplateLanguage validates --language for a template. Only templates
// that scaffold an API service accept --language; omitted defaults to GO.
func initTemplateLanguage(tmpl, value string, set bool) (string, error) {
	if !set && value == "" {
		if tmpl == initTemplateEmpty {
			return "", nil
		}
		return registry.APILanguageGo, nil
	}
	if tmpl == initTemplateEmpty {
		return "", fmt.Errorf("--language applies only to a template with an API service, not %s", tmpl)
	}
	lang := strings.ToUpper(strings.TrimSpace(value))
	switch lang {
	case registry.APILanguageGo, registry.APILanguageTypeScript, registry.APILanguageRust:
		return lang, nil
	}
	return "", fmt.Errorf("--language %q: want go, typescript or rust", value)
}

// initTemplateService is one service a scenario template writes under
// <schemas-root>/services/<Name>/.
type initTemplateService struct {
	Name  string
	Kind  ir.SchemaKind
	Files []stackinit.File
}

// templateServicePrefix derives a valid service-name prefix from the project
// directory, falling back to the npm scope and then "app".
func templateServicePrefix(npmScope, schemasRoot string) string {
	candidates := []string{
		initProject(schemasRoot),
		naming.Slug(strings.TrimPrefix(npmScope, "@")),
	}
	for _, cand := range candidates {
		if cand != "" && checkServiceName(cand+"-db") == nil {
			return cand
		}
	}
	return "app"
}

// initTemplateServices returns the services a template writes under services/,
// or nil for "empty".
func initTemplateServices(tmpl, apiLanguage string, names naming.Naming, schemasRoot string) []initTemplateService {
	if tmpl == initTemplateEmpty {
		return nil
	}
	prefix := templateServicePrefix(names.NpmScope, schemasRoot)
	dbName := prefix + "-db"
	apiName := prefix + "-api"
	webName := prefix + "-web"

	switch tmpl {
	case initTemplateAPIDB:
		return []initTemplateService{
			templateDBService(dbName, apiLanguage, false, names, templateAPIDBSchema(names), []string{"Item"}),
			templateAPIService(apiName, dbName, apiLanguage, false, false, names, templateAPIDBAPISchema(dbName, names), []string{"CreateItemInput", "ItemView", "Items", "UpdateItemInput"}, sentinel.HandleTypes{}),
		}
	case initTemplateAPIAuth:
		return []initTemplateService{
			templateDBService(dbName, apiLanguage, false, names, templateAuthDBSchema(names), []string{"Item", "Role", "User"}),
			templateAPIService(apiName, dbName, apiLanguage, true, false, names, templateAuthAPISchema(dbName, names), []string{"Account", "AccountAdmin", "CreateItemInput", "ItemView", "Items", "UpdateItemInput"}, sentinel.HandleTypes{}),
		}
	case initTemplateAPIWorker:
		return []initTemplateService{
			templateDBService(dbName, apiLanguage, false, names, templateWorkerDBSchema(names), []string{"Item", "ItemQueued"}),
			templateAPIService(apiName, dbName, apiLanguage, false, false, names, templateWorkerAPISchema(dbName, names), []string{"CreateItemInput", "ItemView", "Items", "ProcessItems", "ProcessRequest"}, sentinel.HandleTypes{Workers: []string{"ProcessItems"}}),
		}
	case initTemplateFullStack:
		return []initTemplateService{
			templateDBService(dbName, apiLanguage, true, names, templateAuthDBSchema(names), []string{"Item", "Role", "User"}),
			templateAPIService(apiName, dbName, apiLanguage, true, true, names, templateAuthAPISchema(dbName, names), []string{"Account", "AccountAdmin", "CreateItemInput", "ItemView", "Items", "UpdateItemInput"}, sentinel.HandleTypes{}),
			templateSiteService(webName, apiName, names),
		}
	}
	return nil
}

func templateServicePackageJSON(name string, names naming.Naming) []byte {
	pkg, _ := json.MarshalIndent(map[string]any{"name": names.NpmServicePackage(name), "private": true}, "", "  ")
	return append(pkg, '\n')
}

func templateServiceIndex(name string, exports []string) []byte {
	var b strings.Builder
	if len(exports) > 0 {
		fmt.Fprintf(&b, "export { %s } from \"./%s.schema\";\n", strings.Join(exports, ", "), name)
	}
	b.WriteString("export * from \"./service.generated\";\n")
	return []byte(b.String())
}

func templateDBService(name, apiLanguage string, withSite bool, names naming.Naming, schema []byte, exports []string) initTemplateService {
	return initTemplateService{
		Name: name,
		Kind: ir.SchemaKindDB,
		Files: []stackinit.File{
			{Path: "schema.config.ts", Content: templateDBConfig(name, apiLanguage, withSite, names)},
			{Path: "package.json", Content: templateServicePackageJSON(name, names)},
			{Path: "tsconfig.json", Content: []byte(newServiceTSConfig)},
			{Path: "src/index.ts", Content: templateServiceIndex(name, exports)},
			{Path: "src/" + name + ".schema.ts", Content: schema},
			{Path: sentinel.GeneratedFile, Content: []byte(sentinel.HandleContent(name, ir.SchemaKindDB, names, sentinel.HandleTypes{}))},
		},
	}
}

func templateAPIService(name, dbName, apiLanguage string, withAuth, withSite bool, names naming.Naming, schema []byte, exports []string, handleTypes sentinel.HandleTypes) initTemplateService {
	return initTemplateService{
		Name: name,
		Kind: ir.SchemaKindAPI,
		Files: []stackinit.File{
			{Path: "schema.config.ts", Content: templateAPIConfig(name, dbName, apiLanguage, withAuth, withSite, names)},
			{Path: "package.json", Content: templateServicePackageJSON(name, names)},
			{Path: "tsconfig.json", Content: []byte(newServiceTSConfig)},
			{Path: "src/index.ts", Content: templateServiceIndex(name, exports)},
			{Path: "src/" + name + ".schema.ts", Content: schema},
			{Path: sentinel.GeneratedFile, Content: []byte(sentinel.HandleContent(name, ir.SchemaKindAPI, names, handleTypes))},
		},
	}
}

func templateSiteService(name, apiName string, names naming.Naming) initTemplateService {
	return initTemplateService{
		Name: name,
		Kind: ir.SchemaKindSite,
		Files: []stackinit.File{
			{Path: "schema.config.ts", Content: templateSiteConfig(name, apiName, names)},
			{Path: "package.json", Content: templateServicePackageJSON(name, names)},
			{Path: "tsconfig.json", Content: []byte(newServiceTSConfig)},
			{Path: "src/index.ts", Content: templateServiceIndex(name, nil)},
			{Path: sentinel.GeneratedFile, Content: []byte(sentinel.HandleContent(name, ir.SchemaKindSite, names, sentinel.HandleTypes{}))},
		},
	}
}

func templateDBConfig(name, apiLanguage string, withSite bool, names naming.Naming) []byte {
	configPkg := names.Specifier("@superschematic/schema-config")
	typeLines := []string{"      [TargetLanguage.Go]: { enabled: true }"}
	if apiLanguage != registry.APILanguageRust || withSite {
		typeLines = append(typeLines, "      [TargetLanguage.TypeScript]: { enabled: true }")
	}
	if apiLanguage == registry.APILanguageRust {
		typeLines = append(typeLines, "      [TargetLanguage.Rust]: { enabled: true }")
	}
	return fmt.Appendf(nil, `import { defineConfig, SchemaKind, TargetLanguage } from %q;

// A database: each plain class of its schema files is a table. Every DB
// has Go types, which its migrations and ORM are generated with.
export default defineConfig({
  name: %q,
  kind: SchemaKind.DB,
  outputs: {
    types: {
%s
    }
  }
});
`, configPkg, name, strings.Join(typeLines, ",\n"))
}

func templateAPIConfig(name, dbName, apiLanguage string, withAuth, withSite bool, names naming.Naming) []byte {
	configPkg := names.Specifier("@superschematic/schema-config")
	dbPkg := names.NpmServicePackage(dbName)
	dbHandle := tsutil.ToClassName(dbName)

	var comment, outputs string
	switch apiLanguage {
	case registry.APILanguageTypeScript:
		comment = "// An API served in TypeScript, with a TypeScript SDK for callers."
		outputs = `  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    api: { enabled: true, language: "TYPESCRIPT" },
    sdk: {
      [TargetLanguage.TypeScript]: { enabled: true }
    }
  }`
	case registry.APILanguageRust:
		if withSite {
			comment = "// An API served in Rust, with Rust and TypeScript SDKs for server and browser callers."
			outputs = `  outputs: {
    types: {
      [TargetLanguage.Rust]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    api: { enabled: true, language: "RUST" },
    sdk: {
      [TargetLanguage.Rust]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true }
    }
  }`
		} else {
			comment = "// An API served in Rust, with a Rust SDK for callers."
			outputs = `  outputs: {
    types: {
      [TargetLanguage.Rust]: { enabled: true }
    },
    api: { enabled: true, language: "RUST" },
    sdk: {
      [TargetLanguage.Rust]: { enabled: true }
    }
  }`
		}
	default:
		comment = "// An API served in Go, with Go and TypeScript SDKs for callers."
		outputs = `  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    api: { enabled: true },
    sdk: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true }
    }
  }`
	}

	var b strings.Builder
	fmt.Fprintf(&b, "import { %s } from %q;\n", dbHandle, dbPkg)
	fmt.Fprintf(&b, "import { defineConfig, SchemaKind, TargetLanguage } from %q;\n\n", configPkg)
	fmt.Fprintf(&b, "%s\nexport default defineConfig({\n", comment)
	fmt.Fprintf(&b, "  name: %q,\n", name)
	b.WriteString("  kind: SchemaKind.API,\n")
	if withAuth {
		b.WriteString("  public: true,\n")
		fmt.Fprintf(&b, "  authDb: %s,\n", dbHandle)
	}
	fmt.Fprintf(&b, "  dependencies: [%s],\n", dbHandle)
	b.WriteString(outputs)
	b.WriteString("\n});\n")
	return []byte(b.String())
}

func templateSiteConfig(name, apiName string, names naming.Naming) []byte {
	configPkg := names.Specifier("@superschematic/schema-config")
	apiPkg := names.NpmServicePackage(apiName)
	apiHandle := tsutil.ToClassName(apiName)
	return fmt.Appendf(nil, `import { %s } from %q;
import { defineConfig, SchemaKind } from %q;

// A static site wired to %s: its build writes a typed browser client
// under web/%s and scaffolds the site package when missing.
export default defineConfig({
  name: %q,
  kind: SchemaKind.Site,
  calls: [%s],
  site: { build: "build", output: "dist", fallback: "index.html", dev: { command: "dev" } }
});
`, apiHandle, apiPkg, configPkg, apiName, name, name, apiHandle)
}

func templateAPIDBSchema(names naming.Naming) []byte {
	scalarPkg := names.Specifier(names.ScalarNpmPackage)
	schemaPkg := names.Specifier("@superschematic/schema")
	dbPkg := names.Specifier("@superschematic/db")
	return fmt.Appendf(nil, `import { Identity, Temporal } from %q;
import { Nullable, Validate } from %q;
import { AutoGenerate, key } from %q;

// A starter table: rename it, adjust its fields and add tables beside it.
export abstract class Item {
  @key
  id: AutoGenerate<Identity.UUID>;

  name: Validate<string, { minLength: 1; maxLength: 200 }>;

  notes: Nullable<string>;

  createdAt: Temporal.DateTime;
}
`, scalarPkg, schemaPkg, dbPkg)
}

func templateAPIDBAPISchema(dbName string, names naming.Naming) []byte {
	scalarPkg := names.Specifier(names.ScalarNpmPackage)
	schemaPkg := names.Specifier("@superschematic/schema")
	apiPkg := names.Specifier("@superschematic/api")
	dbPkg := names.NpmServicePackage(dbName)
	return fmt.Appendf(nil, `import { Identity, Temporal } from %q;
import { Nullable, Validate } from %q;
import {
  HttpMethod,
  SortBy,
  paginated,
  publicRoute,
  rest,
  source,
  tableOperation
} from %q;
import { Item } from %q;

// An item as the API returns it.
@source(Item)
export abstract class ItemView {
  id: Identity.UUID;
  name: string;
  notes: Nullable<string>;
  createdAt: Temporal.DateTime;
}

// Fields a caller provides when creating an item.
@source(Item)
export abstract class CreateItemInput {
  name: Validate<string, { minLength: 1; maxLength: 200 }>;
  notes: Nullable<string>;
}

// Fields a caller may change on an item.
@source(Item)
export abstract class UpdateItemInput {
  name: Nullable<Validate<string, { minLength: 1; maxLength: 200 }>>;
  notes: Nullable<string>;
}

// Starter CRUD operations over Item, served directly by the build.
export class Items {
  // List items, newest first, a page at a time.
  @rest(HttpMethod.GET, "items")
  @publicRoute
  @paginated({ defaultSort: "-createdAt" })
  @tableOperation()
  listItems(sort: SortBy<ItemView, ["createdAt"]>): ItemView[] {
    throw new Error("schema declaration only");
  }

  // Get one item by id.
  @rest(HttpMethod.GET, "items/{id}")
  @publicRoute
  @tableOperation()
  getItem(id: Identity.UUID): ItemView {
    throw new Error("schema declaration only");
  }

  // Create a new item.
  @rest(HttpMethod.POST, "items")
  @publicRoute
  @tableOperation()
  createItem(input: CreateItemInput): ItemView {
    throw new Error("schema declaration only");
  }

  // Update an item's fields.
  @rest(HttpMethod.PATCH, "items/{id}")
  @publicRoute
  @tableOperation()
  updateItem(id: Identity.UUID, input: UpdateItemInput): ItemView {
    throw new Error("schema declaration only");
  }

  // Delete an item and return the removed row.
  @rest(HttpMethod.DELETE, "items/{id}")
  @publicRoute
  @tableOperation()
  deleteItem(id: Identity.UUID): ItemView {
    throw new Error("schema declaration only");
  }
}
`, scalarPkg, schemaPkg, apiPkg, dbPkg)
}

func templateAuthDBSchema(names naming.Naming) []byte {
	scalarPkg := names.Specifier(names.ScalarNpmPackage)
	schemaPkg := names.Specifier("@superschematic/schema")
	dbPkg := names.Specifier("@superschematic/db")
	return fmt.Appendf(nil, `import { Contact, Identity, Temporal } from %q;
import { Nullable, Validate } from %q;
import { AutoGenerate, User as UserTrait, UserRole, key, seedRoles, unique } from %q;

// Shared timestamps inherited by every table.
export abstract class Auditable {
  createdAt: Temporal.DateTime;
  updatedAt: Nullable<Temporal.DateTime>;
}

// A person who signs in with their email and password. The User trait turns
// on the core user model: the build adds Session, UserCredential, UserApiKey
// and UserRoleGrant tables beside it (D50).
export abstract class User extends Auditable implements UserTrait<{ login: "email"; name: "name" }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  email: Contact.Email;

  name: Identity.Name;
}

// A named set of permissions granted to users through UserRoleGrant.
@seedRoles([
  { name: "member", permissions: ["items.write"] }
])
export abstract class Role extends Auditable implements UserRole {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  name: Identity.Slug;

  permissions: string[];
}

// A starter table served by the API's authenticated operations.
export abstract class Item extends Auditable {
  @key
  id: AutoGenerate<Identity.UUID>;

  name: Validate<string, { minLength: 1; maxLength: 200 }>;

  notes: Nullable<string>;
}
`, scalarPkg, schemaPkg, dbPkg)
}

func templateAuthAPISchema(dbName string, names naming.Naming) []byte {
	scalarPkg := names.Specifier(names.ScalarNpmPackage)
	schemaPkg := names.Specifier("@superschematic/schema")
	apiPkg := names.Specifier("@superschematic/api")
	dbPkg := names.NpmServicePackage(dbName)
	return fmt.Appendf(nil, `import { Identity, Temporal } from %q;
import { Nullable, Validate } from %q;
import {
  HttpMethod,
  SortBy,
  auth,
  paginated,
  requirePermission,
  rest,
  source,
  tableOperation,
  userAdministration,
  userSessions
} from %q;
import { Item } from %q;

// Sign-in, registration, sign-out, current-user and password routes served by
// the identity runtime against authDb (D50).
@userSessions({ register: true, defaultRoles: ["member"] })
export class Account {}

// User, role and grant administration routes for staff.
@userAdministration()
export class AccountAdmin {}

// An item as the API returns it.
@source(Item)
export abstract class ItemView {
  id: Identity.UUID;
  name: string;
  notes: Nullable<string>;
  createdAt: Temporal.DateTime;
}

// Fields a caller provides when creating an item.
@source(Item)
export abstract class CreateItemInput {
  name: Validate<string, { minLength: 1; maxLength: 200 }>;
  notes: Nullable<string>;
}

// Fields a caller may change on an item.
@source(Item)
export abstract class UpdateItemInput {
  name: Nullable<Validate<string, { minLength: 1; maxLength: 200 }>>;
  notes: Nullable<string>;
}

// Authenticated CRUD operations over Item, served directly by the build.
export class Items {
  // List items for any signed-in caller, newest first, a page at a time.
  @rest(HttpMethod.GET, "items")
  @auth
  @paginated({ defaultSort: "-createdAt" })
  @tableOperation()
  listItems(sort: SortBy<ItemView, ["createdAt"]>): ItemView[] {
    throw new Error("schema declaration only");
  }

  // Get one item by id for any signed-in caller.
  @rest(HttpMethod.GET, "items/{id}")
  @auth
  @tableOperation()
  getItem(id: Identity.UUID): ItemView {
    throw new Error("schema declaration only");
  }

  // Create a new item (requires items.write).
  @rest(HttpMethod.POST, "items")
  @requirePermission(["items.write"])
  @tableOperation()
  createItem(input: CreateItemInput): ItemView {
    throw new Error("schema declaration only");
  }

  // Update an item's fields (requires items.write).
  @rest(HttpMethod.PATCH, "items/{id}")
  @requirePermission(["items.write"])
  @tableOperation()
  updateItem(id: Identity.UUID, input: UpdateItemInput): ItemView {
    throw new Error("schema declaration only");
  }

  // Delete an item and return the removed row (requires items.write).
  @rest(HttpMethod.DELETE, "items/{id}")
  @requirePermission(["items.write"])
  @tableOperation()
  deleteItem(id: Identity.UUID): ItemView {
    throw new Error("schema declaration only");
  }
}
`, scalarPkg, schemaPkg, apiPkg, dbPkg)
}

func templateWorkerDBSchema(names naming.Naming) []byte {
	scalarPkg := names.Specifier(names.ScalarNpmPackage)
	schemaPkg := names.Specifier("@superschematic/schema")
	dbPkg := names.Specifier("@superschematic/db")
	return fmt.Appendf(nil, `import { Identity, Temporal } from %q;
import { Default, Nullable, Validate } from %q;
import { AutoGenerate, key, queue } from %q;

// A starter table whose rows background work processes.
export abstract class Item {
  @key
  id: AutoGenerate<Identity.UUID>;

  name: Validate<string, { minLength: 1; maxLength: 200 }>;

  notes: Nullable<string>;

  processed: Default<boolean, false>;

  createdAt: Temporal.DateTime;
}

// A queue message written in the database transaction for the API's worker to
// drain asynchronously.
@queue()
export abstract class ItemQueued {
  itemId: Identity.UUID;
}
`, scalarPkg, schemaPkg, dbPkg)
}

func templateWorkerAPISchema(dbName string, names naming.Naming) []byte {
	scalarPkg := names.Specifier(names.ScalarNpmPackage)
	schemaPkg := names.Specifier("@superschematic/schema")
	apiPkg := names.Specifier("@superschematic/api")
	dbPkg := names.NpmServicePackage(dbName)
	return fmt.Appendf(nil, `import { Identity, Temporal } from %q;
import { Nullable, Validate } from %q;
import {
  HttpMethod,
  SortBy,
  paginated,
  publicRoute,
  rest,
  source,
  tableOperation,
  worker
} from %q;
import { Item, ItemQueued } from %q;

// An item as the API returns it.
@source(Item)
export abstract class ItemView {
  id: Identity.UUID;
  name: string;
  notes: Nullable<string>;
  processed: boolean;
  createdAt: Temporal.DateTime;
}

// Fields a caller provides when creating an item.
@source(Item)
export abstract class CreateItemInput {
  name: Validate<string, { minLength: 1; maxLength: 200 }>;
  notes: Nullable<string>;
}

// Response from requesting background processing of an item.
export abstract class ProcessRequest {
  itemId: Identity.UUID;
}

// Starter operations over Item, plus a route whose implementation enqueues an
// ItemQueued message in the request's transaction.
export class Items {
  // List items, newest first, a page at a time.
  @rest(HttpMethod.GET, "items")
  @publicRoute
  @paginated({ defaultSort: "-createdAt" })
  @tableOperation()
  listItems(sort: SortBy<ItemView, ["createdAt"]>): ItemView[] {
    throw new Error("schema declaration only");
  }

  // Get one item by id.
  @rest(HttpMethod.GET, "items/{id}")
  @publicRoute
  @tableOperation()
  getItem(id: Identity.UUID): ItemView {
    throw new Error("schema declaration only");
  }

  // Create a new item.
  @rest(HttpMethod.POST, "items")
  @publicRoute
  @tableOperation()
  createItem(input: CreateItemInput): ItemView {
    throw new Error("schema declaration only");
  }

  // Enqueue an ItemQueued message so ProcessItems drains it asynchronously.
  @rest(HttpMethod.POST, "items/{id}/process")
  @publicRoute
  enqueueItem(id: Identity.UUID): ProcessRequest {
    throw new Error("schema declaration only");
  }
}

// Drains ItemQueued messages from the database queue.
@worker({ queue: ItemQueued, concurrency: 4 })
export abstract class ProcessItems {}
`, scalarPkg, schemaPkg, apiPkg, dbPkg)
}
