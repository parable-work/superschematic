package stackdeploy

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Both kinds extract the first archive before discovering that the second
// is missing. A failed plan must leave nothing for its caller to clean up.
func TestArtifactPlanCleanup(t *testing.T) {
	for _, k := range []artifactKind{siteArtifact, bundleArtifact} {
		t.Run(string(k), func(t *testing.T) {
			source := t.TempDir()
			if err := os.WriteFile(filepath.Join(source, "index.js"), []byte("export {}"), 0o644); err != nil {
				t.Fatal(err)
			}
			prepared := &Prepared{Dir: t.TempDir()}
			a, err := prepared.keep(source, string(k), "first.tar")
			if err != nil {
				t.Fatal(err)
			}
			first, second := &ir.ResolvedDeployable{Name: "first"}, &ir.ResolvedDeployable{Name: "second"}
			s := &session{
				env: &ir.ResolvedEnvironment{Deployables: []*ir.ResolvedDeployable{first, second}},
				log: io.Discard,
			}
			missing := "no files for site second"
			switch k {
			case siteArtifact:
				first.Kind, second.Kind = ir.DeployableSite, ir.DeployableSite
				prepared.Sites = map[string]*PreparedArtifact{"first": a}
				s.target.Sites = struct{ registry.SitePublisher }{}
			case bundleArtifact:
				first.Kind, second.Kind = ir.DeployableServer, ir.DeployableServer
				first.Artifact, second.Artifact = ir.ArtifactBundle, ir.ArtifactBundle
				prepared.Bundles = map[string]*PreparedArtifact{"first": a}
				s.target.Bundles = struct{ registry.BundlePublisher }{}
				missing = "no bundle for server second"
			}
			src := &Sources{Prepared: prepared}
			temp := t.TempDir()
			t.Setenv("TMPDIR", temp)
			t.Setenv("TMP", temp)
			t.Setenv("TEMP", temp)
			checkClean := func() {
				t.Helper()
				if entries, err := os.ReadDir(temp); err != nil || len(entries) != 0 {
					t.Fatalf("plan left %v in scratch directory: %v", entries, err)
				}
			}

			p, err := s.planDeployArtifacts(t.Context(), k, nil, nil, src)
			if p != nil || err == nil || !strings.HasPrefix(err.Error(), missing) {
				t.Fatalf("missing digest: plan %v, error %v", p, err)
			}
			checkClean()
			p, err = s.planArtifacts(t.Context(), k, nil, nil, src, []string{"first", "second"})
			if p != nil || err == nil || !strings.Contains(err.Error(), "stack prepare") {
				t.Fatalf("missing selected archive: plan %v, error %v", p, err)
			}
			checkClean()

			p, err = s.planDeployArtifacts(t.Context(), k, nil, map[string]string{"second": a.Digest}, src)
			if err != nil {
				t.Fatal(err)
			}
			if p.files["first"] == nil || p.files["first"].Digest != a.Digest || p.files["second"] != nil || p.digests["second"] != a.Digest {
				t.Errorf("prepared and explicit files: %+v", p)
			}
			p.cleanup()
			checkClean()
		})
	}
}
