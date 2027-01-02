package servergen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	ir "github.com/parable-work/superschematic/ir"
)

// TestEmbeddedCrateWithABucket (#1088): a binary keeps each bucket its
// APIs list in a directory under its data directory. The library creates
// the directory as it starts and sets the bucket field's root to it under
// the data directory, as it sets a database field's to its file, opens the
// bucket through the HTTP runtime's bucket::open, a content bucket as the
// ContentBucket over it, and puts it in each API's Deps; Cargo.toml turns
// on the runtime's bucket-local and not gcs. A bucket whose field binds no
// directory, or binds one outside the data directory, is refused.
func TestEmbeddedCrateWithABucket(t *testing.T) {
	makeInput := func(dir string, bound []servergen.EmbeddedVariable) servergen.EmbeddedInput {
		paths := rustFakePaths(dir)
		paths.MigrateRust = filepath.Join(dir, "runtime", "migrate", "rust")
		return servergen.EmbeddedInput{
			Stack:       "shop-stack",
			Environment: "Desktop",
			Dir:         dir,
			OutputRoot:  dir,
			Port:        4170,
			Paths:       paths,
			Bound:       bound,
			Servers: []servergen.EmbeddedServerInput{{
				Name: "Warehouse",
				APIs: []servergen.RustAPIInput{{
					Output: &rustrestgen.APIOutput{
						SchemaName:   "rs-catalog",
						CrateName:    naming.Default().RustAPICrate("rs-catalog"),
						HasEnvConfig: true,
						Deps: &rustrestgen.DepsInfo{
							Buckets: []rustrestgen.DepsBucket{
								{Service: "rs-media", Field: "media"},
								{Service: "rs-blobs", Field: "blobs", ContentAddressed: true, MaxBytes: 1 << 20},
							},
						},
					},
					Routes: &apigen.APIOutput{SchemaName: "rs-catalog"},
					Config: &envgen.ConfigOutput{
						SchemaName: "rs-catalog",
						Derived: []envgen.DerivedField{
							{Key: "RS_MEDIA_BUCKET", Kind: ir.EdgeBucket, Service: "rs-media"},
							{Key: "RS_BLOBS_BUCKET", Kind: ir.EdgeBucket, Service: "rs-blobs"},
						},
					},
					Implementation: servergen.RustImplementation{
						Crate: "rs-catalog-implementation",
						Lib:   "rs_catalog_implementation",
					},
				}},
			}},
		}
	}
	bound := func(name, dir string) []servergen.EmbeddedVariable {
		return []servergen.EmbeddedVariable{
			{Name: "RS_BLOBS_BUCKET_NAME", Value: "rs-blobs", Server: "Warehouse"},
			{Name: "RS_BLOBS_BUCKET_PROVIDER", Value: "local", Server: "Warehouse"},
			{Name: "RS_BLOBS_BUCKET_ROOT", Value: "buckets/rs-blobs", Server: "Warehouse"},
			{Name: "RS_MEDIA_BUCKET_NAME", Value: name, Server: "Warehouse"},
			{Name: "RS_MEDIA_BUCKET_PROVIDER", Value: "local", Server: "Warehouse"},
			{Name: "RS_MEDIA_BUCKET_ROOT", Value: dir, Server: "Warehouse"},
		}
	}

	dir := t.TempDir()
	c, err := servergen.PlanEmbedded(makeInput(dir, bound("rs-media", "buckets/rs-media")))
	if err != nil {
		t.Fatalf("PlanEmbedded: %v", err)
	}
	if err := servergen.WriteEmbedded(c, dir); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(dir, servergen.RustManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(manifest), `"bucket-local"`) || strings.Contains(string(manifest), `"gcs"`) || strings.Contains(string(manifest), "[features]") {
		t.Errorf("Cargo.toml does not turn on bucket-local alone:\n%s", manifest)
	}
	libBytes, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(servergen.EmbeddedLibFile)))
	if err != nil {
		t.Fatal(err)
	}
	lib := string(libBytes)
	for _, want := range []string{
		"use superschematic_http_runtime::bucket::{self, Bucket, ContentBucket};",
		`bind_directory(
        &data,
        "RS_BLOBS_BUCKET_ROOT",
        "buckets/rs-blobs",
    )?;`,
		`bind_directory(
        &data,
        "RS_MEDIA_BUCKET_ROOT",
        "buckets/rs-media",
    )?;`,
		"let rs_blobs_bucket = open_bucket(\n        \"rs-blobs\",\n        \"RS_BLOBS_BUCKET\",\n        &rs_catalog_config.rs_blobs_bucket,\n    )?;",
		"let rs_media_bucket = open_bucket(\n        \"rs-media\",\n        \"RS_MEDIA_BUCKET\",\n        &rs_catalog_config.rs_media_bucket,\n    )?;",
		"media: Arc::clone(&rs_media_bucket),",
		"blobs: ContentBucket::new(Arc::clone(&rs_blobs_bucket), 1048576),",
		`("RS_MEDIA_BUCKET_PROVIDER", "local"),`,
	} {
		if !strings.Contains(lib, want) {
			t.Errorf("lib.rs lacks %q:\n%s", want, lib)
		}
	}
	if strings.Contains(lib, `("RS_MEDIA_BUCKET_ROOT"`) {
		t.Errorf("lib.rs carries the bucket's root as it is, not under the data directory:\n%s", lib)
	}
	if rustfmt, err := exec.LookPath("rustfmt"); err == nil {
		for _, file := range []string{servergen.EmbeddedLibFile, servergen.RustMainFile} {
			source := filepath.Join(dir, filepath.FromSlash(file))
			if diff, err := exec.Command(rustfmt, "--edition", "2021", "--check", source).CombinedOutput(); err != nil {
				t.Errorf("rustfmt lays out %s otherwise: %v\n%s", source, err, diff)
			}
		}
	}

	for _, tc := range []struct {
		name  string
		bound []servergen.EmbeddedVariable
		want  string
	}{
		{"no directory", bound("rs-media", "buckets/rs-media")[:5], "binds no directory of bucket rs-media to RS_MEDIA_BUCKET_ROOT"},
		{"an absolute directory", bound("rs-media", "/srv/media"), `names bucket rs-media's directory "/srv/media", which is no directory under the data directory`},
		{"a directory above the data directory", bound("rs-media", "../media"), `names bucket rs-media's directory "../media"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := servergen.PlanEmbedded(makeInput(t.TempDir(), tc.bound))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("PlanEmbedded: %v, want %q", err, tc.want)
			}
		})
	}
}
