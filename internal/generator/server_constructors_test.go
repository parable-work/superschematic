package generator

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
)

// An absent or up-to-date implementation only clears its own API. The
// next implementation may still lack the constructor its entrypoint calls.
func TestCheckConstructorsContinuesToTheNextAPI(t *testing.T) {
	for _, tc := range []struct {
		kind, language, first, second string
	}{
		{"jobs", APILanguageGo, "NewJobs", "createJobs"},
		{"workers", APILanguageGo, "NewWorkers", "createWorkers"},
		{"derivers", APILanguageGo, "NewDerivers", "createDerivers"},
		{"derivers", APILanguageRust, "create_derivers", "createDerivers"},
	} {
		t.Run(tc.language+"/"+tc.kind, func(t *testing.T) {
			root := t.TempDir()
			n := naming.Default()
			r := run{Options: Options{RepositoryRoot: root, OutputRoot: filepath.Join(root, "dist"), Naming: n}}
			var deployments []*ir.ResolvedDeployable
			var services []stack.Service
			for i, api := range []string{"first-api", "second-api"} {
				lang := tc.language
				if i == 1 {
					lang = APILanguageTypeScript
				}
				d := &ir.ResolvedDeployable{Language: lang}
				s := stack.Service{Name: api, Kind: ir.SchemaKindAPI}
				switch tc.kind {
				case "jobs":
					d.Job = &ir.ResolvedJob{API: api, Name: "Sweep"}
					s.Jobs = []ir.Job{{Name: "Sweep"}}
				case "workers":
					d.Worker = &ir.ResolvedWorker{API: api, Name: "Write", Queue: "Changes"}
					s.Workers = []ir.Worker{{Name: "Write", Queue: "Changes"}}
				case "derivers":
					d.Deriver = &ir.ResolvedDeriver{API: api, Name: "Balance"}
					s.Derivers = []ir.Deriver{{Name: "Balance"}}
				}
				deployments = append(deployments, d)
				services = append(services, s)
			}
			check := r.checkJobs
			switch tc.kind {
			case "workers":
				check = r.checkWorkers
			case "derivers":
				check = r.checkDerivers
			}
			tsFile := filepath.Join(n.TypeScriptImplementationDir(root, "second-api"), "index.ts")
			writeFile(t, tsFile, "export const other = 1;")
			wantMissing := func() {
				t.Helper()
				err := check("app", deployments, services, nil, nil, nil)
				if err == nil || !strings.Contains(err.Error(), "second-api") || !strings.Contains(err.Error(), tc.second) {
					t.Errorf("got %v, want second-api missing %s", err, tc.second)
				}
			}
			wantMissing()
			var firstFile, base, constructor string
			if tc.language == APILanguageGo {
				firstFile = filepath.Join(n.GoImplementationDir(root, "first-api"), "impl.go")
				base = "package first\n"
				constructor = "func " + tc.first + "() {}\n"
			} else {
				dir := n.RustImplementationDir(root, "first-api")
				writeFile(t, filepath.Join(dir, rustrestgen.ImplementationManifest), "[package]\n")
				firstFile = filepath.Join(dir, rustrestgen.ImplementationLib)
				constructor = "pub async fn " + tc.first + "() {}\n"
			}
			writeFile(t, firstFile, base)
			err := check("app", deployments, services, nil, nil, nil)
			if err == nil || !strings.Contains(err.Error(), "first-api") || !strings.Contains(err.Error(), tc.first) {
				t.Errorf("got %v, want first-api missing %s", err, tc.first)
			}
			writeFile(t, firstFile, base+constructor)
			wantMissing()
			writeFile(t, tsFile, "export const "+tc.second+" = () => ({});")
			if err := check("app", deployments, services, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}
