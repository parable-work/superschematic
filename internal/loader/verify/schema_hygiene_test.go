package verify

import (
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestSchemaHygieneWarnings(t *testing.T) {
	f64 := func(v float64) *float64 { return &v }

	t.Run("clean schema emits zero hygiene warnings", func(t *testing.T) {
		schema := ir.NewSchema("clean-db", ir.SchemaKindDB)
		schema.Types["Artifact"] = &ir.TypeDef{
			Name:  "Artifact",
			Owner: "src/artifact.schema.ts",
			Role:  ir.RoleDBTable,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
				{Name: "port", TypeRef: ir.TypeRef{Name: "Network.Port"}, Required: true},
				{Name: "sizeBytes", TypeRef: ir.TypeRef{Name: "File.SizeBytes"}, Required: true},
				{Name: "checksumSha256", TypeRef: ir.TypeRef{Name: "Crypto.SHA256"}, Required: true},
				{Name: "prefixedSha256", TypeRef: ir.TypeRef{Name: "string"}, Required: true, ValueRules: ir.ValueRules{ValidatePattern: "^sha256:[0-9a-f]{64}$"}},
				{Name: "timeoutSeconds", TypeRef: ir.TypeRef{Name: "Temporal.Seconds"}, Required: true, ValueRules: ir.ValueRules{ValidateMin: f64(1), ValidateMax: f64(3600)}},
				{Name: "delayMilliseconds", TypeRef: ir.TypeRef{Name: "Temporal.Milliseconds"}, Required: true, ValueRules: ir.ValueRules{ValidateMin: f64(0), ValidateMax: f64(60000)}},
			},
		}
		r := &Result{}
		checkSchemaHygiene(schema, Input{}, r)
		if len(r.Warnings) != 0 {
			t.Fatalf("expected zero warnings, got %+v", r.Warnings)
		}
	})

	t.Run("suggests narrower built-in scalars for ports, sizes, digests, and durations", func(t *testing.T) {
		schema := ir.NewSchema("hygiene-api", ir.SchemaKindAPI)
		schema.Types["ServiceInput"] = &ir.TypeDef{
			Name:  "ServiceInput",
			Owner: "src/service.schema.ts",
			Role:  ir.RoleAPIInput,
			Fields: []*ir.FieldDef{
				{Name: "listenPort", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true, ValueRules: ir.ValueRules{ValidateMin: f64(1), ValidateMax: f64(65535)}},
				{Name: "fileSizeBytes", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
				{Name: "checksumSha256", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				{Name: "digest", TypeRef: ir.TypeRef{Name: "string"}, Required: true, ValueRules: ir.ValueRules{ValidatePattern: "^[0-9a-f]{64}$"}},
				{Name: "idleTimeoutSeconds", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
				{Name: "backoffMilliseconds", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
				// Inherited fields should not duplicate warnings on subclasses.
				{Name: "inheritedPort", InheritedFrom: "BaseInput", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, ValueRules: ir.ValueRules{ValidateMin: f64(1), ValidateMax: f64(65535)}},
			},
		}
		// @source views mirror DB tables and should not duplicate scalar warnings.
		schema.Types["ServiceView"] = &ir.TypeDef{
			Name:   "ServiceView",
			Owner:  "src/service.schema.ts",
			Role:   ir.RoleAPIView,
			Source: &ir.SourceRef{Target: "hygiene-db.Service"},
			Fields: []*ir.FieldDef{
				{Name: "fileSizeBytes", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
			},
		}
		schema.OperationSets = []*ir.OperationSet{
			{Name: "Services", Operations: []*ir.FieldDef{
				{
					Name:       "checkPort",
					HTTPMethod: "GET",
					RestPath:   "services/{id}/port",
					TypeRef:    ir.TypeRef{Name: "ServiceView"},
					Required:   true,
					Arguments: []*ir.ArgumentDef{
						{Name: "port", TypeRef: ir.TypeRef{Name: "number"}, IsQuery: true, ValueRules: ir.ValueRules{ValidateMin: f64(1), ValidateMax: f64(65535)}},
					},
				},
			}},
		}

		r := &Result{}
		checkSchemaHygiene(schema, Input{}, r)

		var msgs []string
		for _, w := range r.Warnings {
			msgs = append(msgs, w.Msg)
		}
		wantSubstrings := []string{
			"ServiceInput.listenPort: uses Generic.Int64 with min: 1 and max: 65535; prefer the built-in scalar Network.Port",
			"ServiceInput.fileSizeBytes: uses Generic.Int64 for a byte size; consider the built-in scalar File.SizeBytes",
			"ServiceInput.checksumSha256: uses string for a SHA-256 hex digest; consider the built-in scalar Crypto.SHA256",
			"ServiceInput.digest: uses string for a SHA-256 hex digest; consider the built-in scalar Crypto.SHA256",
			"ServiceInput.idleTimeoutSeconds: uses Generic.Int64 for a duration in seconds; consider Temporal.Seconds",
			"ServiceInput.backoffMilliseconds: uses Generic.Int64 for a duration in milliseconds; consider Temporal.Milliseconds",
			"Services.checkPort(port): uses number with min: 1 and max: 65535; prefer the built-in scalar Network.Port",
		}
		for _, want := range wantSubstrings {
			if !slices.ContainsFunc(msgs, func(m string) bool { return strings.Contains(m, want) }) {
				t.Errorf("missing expected warning %q; got:\n%s", want, strings.Join(msgs, "\n"))
			}
		}
		if len(r.Warnings) != len(wantSubstrings) {
			t.Errorf("got %d warnings, want %d:\n%s", len(r.Warnings), len(wantSubstrings), strings.Join(msgs, "\n"))
		}
		if r.Warnings[0].File != "src/service.schema.ts" {
			t.Errorf("expected type Owner file on field warning, got %q", r.Warnings[0].File)
		}
	})

	t.Run("warns on unkeyed @subscribable watches on path-parameterized GET operations", func(t *testing.T) {
		schema := ir.NewSchema("streams-api", ir.SchemaKindAPI)
		schema.OperationSets = []*ir.OperationSet{
			{Name: "Jobs", Operations: []*ir.FieldDef{
				{
					Name:       "getJob",
					HTTPMethod: "GET",
					RestPath:   "jobs/{id}",
					TypeRef:    ir.TypeRef{Name: "string"},
					Required:   true,
					Subscribable: &ir.SubscribableConfig{
						Watches: []string{"Job", "JobEvent"},
						WatchKeys: []ir.SubscribableWatchKey{
							{Table: "Job", Key: "id"},
						},
					},
				},
				// Unparameterized list path should NOT warn on whole-table watch.
				{
					Name:       "listJobs",
					HTTPMethod: "GET",
					RestPath:   "jobs",
					TypeRef:    ir.TypeRef{Name: "string"},
					Required:   true,
					Subscribable: &ir.SubscribableConfig{
						Watches: []string{"Job"},
					},
				},
				// @tableOperation narrows automatically and should NOT warn.
				{
					Name:           "getJobAuto",
					HTTPMethod:     "GET",
					RestPath:       "jobs/{id}/auto",
					TypeRef:        ir.TypeRef{Name: "string"},
					Required:       true,
					TableOperation: &ir.TableOperation{},
					Subscribable: &ir.SubscribableConfig{
						Watches: []string{"Job"},
					},
				},
			}},
		}

		r := &Result{}
		checkSchemaHygiene(schema, Input{}, r)
		if len(r.Warnings) != 1 {
			t.Fatalf("expected 1 warning, got %d: %+v", len(r.Warnings), r.Warnings)
		}
		got := r.Warnings[0].Msg
		if !strings.Contains(got, "Jobs.getJob") || !strings.Contains(got, "watches JobEvent without key or by") {
			t.Fatalf("unexpected warning message: %s", got)
		}
	})
}
