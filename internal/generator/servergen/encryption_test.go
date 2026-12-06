package servergen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	ir "github.com/parable-work/superschematic/ir"
)

// TestAnEntrypointOpensTheORMWithItsFieldKeys: a server, a job and a
// worker of an API whose database has Encrypted<T> fields open its ORM
// with the keys the API's config holds (D85): in Go, ConnectWithPool
// with WithFieldKeys of the EnvConfig field, and in TypeScript, createOrm
// with fieldKeys, the SecretValue the env config holds the secret in.
func TestAnEntrypointOpensTheORMWithItsFieldKeys(t *testing.T) {
	config := &envgen.ConfigOutput{
		SchemaName: "vault-api",
		EnvConfig:  true,
		Fields:     []envgen.ConfigField{{Key: "VAULT_DB_FIELD_KEYS", GoName: "VaultDbFieldKeys", Secret: true}},
		Derived:    []envgen.DerivedField{{Key: "VAULT_DB_DATABASE", GoName: "VaultDbDatabase", Kind: ir.EdgeSQL, Service: "vault-db"}},
	}

	goAPI := servergen.APIInput{
		Output: &apigen.APIOutput{
			SchemaName: "vault-api",
			ModulePath: "example.com/schemas/api/vault-api",
			EnvConfig:  config,
			Deps:       apigen.DepsInfo{Database: "vault-db", ORMModule: "example.com/schemas/orm/vault-db", FieldKeys: "VaultDbFieldKeys"},
			Jobs:       []apigen.JobInfo{{Name: "SyncItems", Method: "SyncItems"}},
		},
		Implementation: servergen.Implementation{Import: "example.com/schemas/implementation/vault-api"},
	}
	// A database that lists sqlite first opens its file with the same keys
	// (D116, D180).
	goSQLiteAPI := goAPI
	goSQLiteOutput := *goAPI.Output
	goSQLiteOutput.Deps.SQLite = true
	goSQLiteAPI.Output = &goSQLiteOutput
	for _, tc := range []struct {
		name string
		api  servergen.APIInput
		in   func(in *servergen.Input)
		want string
	}{
		{"server", goAPI, func(*servergen.Input) {}, "vaultDb, err := vaultdborm.ConnectWithPool(vaultDbPool, vaultdborm.WithFieldKeys(vaultApiConfig.VaultDbFieldKeys))"},
		{"job", goAPI, func(in *servergen.Input) { in.Job = &servergen.JobInput{Name: "SyncItems"} }, "vaultDb, err := vaultdborm.ConnectWithPool(vaultDbPool, vaultdborm.WithFieldKeys(vaultApiConfig.VaultDbFieldKeys))"},
		{"server on sqlite", goSQLiteAPI, func(*servergen.Input) {}, "vaultDb, err := vaultdborm.OpenSQLite(ctx, vaultDbSQL, vaultdborm.WithFieldKeys(vaultApiConfig.VaultDbFieldKeys))"},
		{"job on sqlite", goSQLiteAPI, func(in *servergen.Input) { in.Job = &servergen.JobInput{Name: "SyncItems"} }, "vaultDb, err := vaultdborm.OpenSQLite(ctx, vaultDbSQL, vaultdborm.WithFieldKeys(vaultApiConfig.VaultDbFieldKeys))"},
	} {
		t.Run("go/"+tc.name, func(t *testing.T) {
			in := servergen.Input{Stack: "vault-stack", Server: "vault-api", Dir: t.TempDir(), APIs: []servergen.APIInput{tc.api}, Naming: naming.Default()}
			tc.in(&in)
			s, err := servergen.Plan(in)
			if err != nil {
				t.Fatal(err)
			}
			if err := servergen.Write(s, in.Dir); err != nil {
				t.Fatal(err)
			}
			main, err := os.ReadFile(filepath.Join(in.Dir, servergen.MainFile))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(main), tc.want) {
				t.Errorf("main.go does not hold %q:\n%s", tc.want, main)
			}
		})
	}

	tsAPI := servergen.TypeScriptAPIInput{
		Output: &tsrestgen.APIOutput{
			SchemaName:   "vault-api",
			PackageName:  "@schemas/vault-api-api",
			HasEnvConfig: true,
			Jobs:         []tsrestgen.JobInfo{{Name: "SyncItems", Method: "syncItems"}},
			Deps: tsrestgen.DepsInfo{
				Database: "vault-db", Dialect: "postgres", DatabaseTypesPackage: "@schemas/vault-db-types",
				ORM: "VaultDbOrm", ORMFieldKeys: "VAULT_DB_FIELD_KEYS",
			},
		},
		Routes:         &apigen.APIOutput{SchemaName: "vault-api"},
		Config:         config,
		Implementation: servergen.TypeScriptImplementation{Package: "@schemas/vault-api-implementation"},
	}
	for _, tc := range []struct {
		name string
		in   func(in *servergen.TypeScriptInput)
		file string
	}{
		{"server", func(*servergen.TypeScriptInput) {}, servergen.TypeScriptMainFile},
		{"job", func(in *servergen.TypeScriptInput) { in.Job = &servergen.JobInput{Name: "SyncItems"} }, servergen.TypeScriptMainFile},
	} {
		t.Run("typescript/"+tc.name, func(t *testing.T) {
			in := servergen.TypeScriptInput{Stack: "vault-stack", Server: "vault-api", Dir: t.TempDir(), APIs: []servergen.TypeScriptAPIInput{tsAPI}}
			tc.in(&in)
			s, err := servergen.PlanTypeScript(in)
			if err != nil {
				t.Fatal(err)
			}
			if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
				t.Fatal(err)
			}
			main, err := os.ReadFile(filepath.Join(in.Dir, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if want := "orm: createVaultDbOrm(vaultDbPool, { fieldKeys: vaultApiConfig.VAULT_DB_FIELD_KEYS }),"; !strings.Contains(string(main), want) {
				t.Errorf("%s does not hold %q:\n%s", tc.file, want, main)
			}
		})
	}

	// SQLite-first database with Encrypted<T> fields: Bun entrypoints and
	// Cloudflare Workers (D1) entrypoints both pass the key secret directly to
	// createOrm (which parses it via WebCrypto in fieldcrypt-web.ts), with no
	// node:crypto import and NodeCompat() == false on Workers (D85, D182, #611).
	sqliteAPI := tsAPI
	sqliteOutput := *tsAPI.Output
	sqliteOutput.Deps.Dialect = "sqlite"
	sqliteOutput.Workers = []tsrestgen.WorkerInfo{{Name: "SyncQueue", Method: "syncQueue", Queue: "VaultEvents", Concurrency: 1}}
	sqliteOutput.Derivers = []tsrestgen.DeriverInfo{{Name: "FillVault", Member: "fillVault", Schemas: []string{"Vault"}, Repositories: []string{"vault"}, Permissions: []string{"vault.derive"}}}
	sqliteAPI.Output = &sqliteOutput
	for _, tc := range []struct {
		name    string
		in      func(in *servergen.TypeScriptInput)
		file    string
		want    string
		workers bool
	}{
		{
			name: "bun-server",
			in:   func(*servergen.TypeScriptInput) {},
			file: servergen.TypeScriptMainFile,
			want: "orm: createVaultDbOrm(vaultDbDatabase, { fieldKeys: vaultApiConfig.VAULT_DB_FIELD_KEYS }),",
		},
		{
			name:    "workers-d1-server",
			in:      func(in *servergen.TypeScriptInput) { in.Workers = true },
			file:    servergen.TypeScriptFetchFile,
			want:    "orm: createVaultDbOrm(vaultDbDatabase, { fieldKeys: vaultApiConfig.VAULT_DB_FIELD_KEYS }),",
			workers: true,
		},
		{
			name: "workers-d1-job",
			in: func(in *servergen.TypeScriptInput) {
				in.Workers = true
				in.Job = &servergen.JobInput{Name: "SyncItems"}
			},
			file:    servergen.TypeScriptScheduledFile,
			want:    "orm: createVaultDbOrm(vaultDbDatabase, { fieldKeys: vaultApiConfig.VAULT_DB_FIELD_KEYS }),",
			workers: true,
		},
		{
			name: "workers-d1-worker",
			in: func(in *servergen.TypeScriptInput) {
				in.Workers = true
				in.Worker = &servergen.WorkerInput{Name: "SyncQueue"}
			},
			file:    servergen.TypeScriptDrainFile,
			want:    "orm: createVaultDbOrm(vaultDbDatabase, { fieldKeys: vaultApiConfig.VAULT_DB_FIELD_KEYS }),",
			workers: true,
		},
		{
			name: "bun-table-deriver",
			in:   func(in *servergen.TypeScriptInput) { in.Deriver = &servergen.DeriverInput{Name: "FillVault"} },
			file: servergen.TypeScriptMainFile,
			want: "const deriving = createVaultDbOrm(vaultDbDatabase, { fieldKeys: vaultApiConfig.VAULT_DB_FIELD_KEYS }).withBehaviorCaller({",
		},
	} {
		t.Run("typescript-sqlite/"+tc.name, func(t *testing.T) {
			in := servergen.TypeScriptInput{Stack: "vault-stack", Server: "vault-api", Dir: t.TempDir(), APIs: []servergen.TypeScriptAPIInput{sqliteAPI}}
			tc.in(&in)
			s, err := servergen.PlanTypeScript(in)
			if err != nil {
				t.Fatalf("PlanTypeScript(%s): %v", tc.name, err)
			}
			if tc.workers && s.NodeCompat() {
				t.Errorf("%s: NodeCompat() = true, want false (WebCrypto needs no node:crypto)", tc.name)
			}
			if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
				t.Fatal(err)
			}
			code, err := os.ReadFile(filepath.Join(in.Dir, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(code), tc.want) {
				t.Errorf("%s does not hold %q:\n%s", tc.file, tc.want, code)
			}
			if strings.Contains(string(code), "parseFieldKeys") {
				t.Errorf("%s unexpectedly wraps fieldKeys in parseFieldKeys:\n%s", tc.file, code)
			}
			if tc.workers {
				if !strings.Contains(string(code), "'VAULT_DB_FIELD_KEYS'") {
					t.Errorf("%s does not await VAULT_DB_FIELD_KEYS secret binding:\n%s", tc.file, code)
				}
			}
		})
	}
}
