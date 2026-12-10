package local_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// A bucket in a directory on the local target (#1088): a bucket's settings
// place it on local.directory, a directory under the environment's state
// directory, which the provisioner creates and each process opens with its
// runtime's local provider, with no storage emulator.

// directoryStack is the shop stack whose Dev places shop-media on
// local.directory.
func directoryStack() *ir.Stack {
	s := rustOrdersStack()
	s.Name = "directory-stack"
	for _, env := range s.Environments {
		if env.Name == "Dev" {
			env.Settings = append(env.Settings, &ir.DeployableSettings{Of: stacktest.Of(stacktest.ShopMedia), Platform: local.DirectoryPlatform})
		}
	}
	return s
}

// directoryShop is the acme shop with shop-orders in Rust listing
// shop-media beside shop-api, so a Go server and a Rust server, job and
// worker each have a bucket edge.
func directoryShop() []stack.Service {
	services := rustOrdersShop()
	for i := range services {
		if services[i].Name == stacktest.ShopOrders.Name {
			services[i].Buckets = []ir.ServiceRef{stacktest.ShopMedia}
		}
	}
	return services
}

// TestBucketInADirectoryLowers: shop-media on local.directory lowers to a
// directory node under the state directory and no storage container, and
// every bucket edge, Go's and Rust's, a server's, a job's and a worker's,
// goes through a directory connector and derives the bucket's name, the
// local provider and a reference to the directory's root output. Only the
// Rust deployables build with bucket-local.
func TestBucketInADirectoryLowers(t *testing.T) {
	env := resolve(t, assemble(t), directoryStack(), directoryShop(), "Dev")
	media := env.Deployable("shop-media")
	if media == nil || media.Platform != local.DirectoryPlatform {
		t.Fatalf("shop-media is %+v, want it on %s", media, local.DirectoryPlatform)
	}
	var directories []string
	for _, res := range env.Resources.Resources {
		switch {
		case res.Type == local.TypeDirectory:
			directories = append(directories, res.ID)
			if got := res.Properties["dir"]; got != "buckets/shop-media" {
				t.Errorf("%s's dir = %v, want buckets/shop-media", res.ID, got)
			}
		case res.Type == local.TypeBucket, res.ID == local.StorageContainer:
			t.Errorf("a directory's environment holds %s (%s)", res.ID, res.Type)
		}
	}
	if !slices.Equal(directories, []string{"shop-media.directory"}) {
		t.Errorf("directory nodes = %v, want shop-media.directory", directories)
	}
	want := map[string]string{
		"shop-api":                   local.DirectoryConnector,
		"Orders":                     local.DirectoryConnector,
		stacktest.ShipOrdersJob:      local.JobDirectoryConnector,
		stacktest.FulfilOrdersWorker: local.WorkerDirectoryConnector,
	}
	for from, connector := range want {
		edge := "bucket:" + from + "->shop-media"
		i := slices.IndexFunc(env.Edges, func(e *ir.Edge) bool { return e.ID == edge })
		if i < 0 || env.Edges[i].Connector != connector {
			t.Errorf("%s is not connected by %s", edge, connector)
		}
		d := env.Deployable(from)
		var media *ir.Binding
		for _, b := range d.Bindings {
			if b.Field == "SHOP_MEDIA_BUCKET" {
				media = b
			}
		}
		if media == nil {
			t.Fatalf("%s has no SHOP_MEDIA_BUCKET binding", from)
		}
		vars, err := ir.DerivedVariables(media.Field, media.Value)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]any{}
		for _, v := range vars {
			got[v.Name] = v.Value
		}
		wantVars := map[string]any{
			"SHOP_MEDIA_BUCKET_NAME":     "shop-media",
			"SHOP_MEDIA_BUCKET_PROVIDER": "local",
			"SHOP_MEDIA_BUCKET_ROOT":     ir.Output{Resource: "shop-media.directory", Name: "root"},
		}
		if !equalJSON(t, got, wantVars) {
			t.Errorf("%s's bucket variables are %v, want %v", from, got, wantVars)
		}
		features, err := local.RustFeatures(*d)
		if err != nil {
			t.Fatal(err)
		}
		if rust := d.Language == registry.APILanguageRust; rust != slices.Equal(features, []string{"bucket-local"}) {
			t.Errorf("%s, in %s, builds with features %v", from, d.Language, features)
		}
	}
}

// TestApplyABucketInADirectory applies Dev with shop-media in a directory
// on a fake machine: the infrastructure step creates the directory under
// the state directory, the Rust crates build with --features bucket-local
// and Go's with no feature, each process gets the directory's absolute
// path as SHOP_MEDIA_BUCKET_ROOT, and Plan says what is missing before and
// nothing to create after. Destroy keeps the directory and its objects;
// Purge removes them.
func TestApplyABucketInADirectory(t *testing.T) {
	f := newFixtureWith(t, directoryStack(), directoryShop(), "Dev")
	f.writeCrate(t, "Orders", binCrate("directory-stack-orders-server", "orders"))
	f.writeCrate(t, fulfilOrders, binCrate("directory-stack-"+fulfilOrders+"-worker", fulfilOrders))
	f.writeCrate(t, shipOrders, binCrate("directory-stack-"+shipOrders+"-job", shipOrders))
	f.runner.rules = append(f.runningContainers("postgres:16-alpine"),
		rule{prefix: migrateStatus, stderr: "superschematic-migrate: service shop-db has no applied model"},
		rule{prefix: "/bin/superschematic-migrate apply", out: "applied 2 steps\n"},
	)
	state, err := local.EnsureStateDir(f.schemasRoot, f.env.Stack, f.env.Environment)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(state, "buckets", "shop-media")
	changes, err := f.prov.Plan(context.Background(), f.req)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(changes, func(c registry.PlannedChange) bool {
		return c.Action == "create" && c.Resource == "shop-media.directory"
	}) {
		t.Errorf("the plan %v does not create shop-media's directory", changes)
	}
	if err := f.applyAll(t); err != nil {
		t.Fatalf("%v\n%s", err, f.out)
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("shop-media's directory: %v, %v; want it created, its owner's alone", info, err)
	}
	if !strings.Contains(f.out.String(), "create bucket shop-media: "+root+", a directory") {
		t.Errorf("the output does not say it created the directory:\n%s", f.out)
	}
	for _, cmd := range f.runner.commands {
		if cmd.Path == "/bin/cargo" && !strings.HasSuffix(strings.Join(cmd.Args, " "), " --features bucket-local") {
			t.Errorf("cargo built %s with %q, want --features bucket-local", cmd.Dir, strings.Join(cmd.Args, " "))
		}
		if cmd.Path == "/bin/docker" && slices.Contains(cmd.Args, local.StorageContainerName(f.env.Stack, f.env.Environment, "")) {
			t.Errorf("a directory's environment ran docker on the storage emulator: %v", cmd.Args)
		}
	}
	started := 0
	for _, p := range f.runner.started {
		if got := envValue(p.cmd.Env, "SHOP_MEDIA_BUCKET_ROOT"); got != "" {
			started++
			if got != root || envValue(p.cmd.Env, "SHOP_MEDIA_BUCKET_PROVIDER") != "local" {
				t.Errorf("%s got SHOP_MEDIA_BUCKET_ROOT=%q, PROVIDER=%q; want %s on local", p.cmd.Dir, got, envValue(p.cmd.Env, "SHOP_MEDIA_BUCKET_PROVIDER"), root)
			}
		}
	}
	if started != 3 { // shop-api, Orders and the worker; the job runs on its schedule
		t.Errorf("%d processes got the bucket's directory, want 3", started)
	}
	outputs, err := f.prov.Outputs(context.Background(), f.req)
	if err != nil {
		t.Fatal(err)
	}
	if got := outputs["shop-media.directory"]["root"]; got != root {
		t.Errorf("shop-media's root output = %v, want %s", got, root)
	}

	changes, err = f.prov.Plan(context.Background(), f.req)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range changes {
		if c.Resource == "shop-media.directory" {
			t.Errorf("a second plan would %s shop-media's directory", c.Action)
		}
	}

	object := filepath.Join(root, "a.txt")
	if err := os.WriteFile(object, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.prov.Destroy(context.Background(), f.req); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(object); err != nil {
		t.Errorf("Destroy removed an object of shop-media: %v", err)
	}
	if err := f.prov.Purge(context.Background(), f.req); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("Purge left shop-media's directory: %v", err)
	}
	if !strings.Contains(f.out.String(), "removed bucket shop-media, the directory "+root) {
		t.Errorf("the output does not say Purge removed the directory:\n%s", f.out)
	}
}

// TestADirectoryRefusesWorkerd: a Worker has no file system, so an
// environment on the workerd runtime that keeps a bucket in a directory is
// refused, naming the bucket and both ways out.
func TestADirectoryRefusesWorkerd(t *testing.T) {
	s := directoryStack()
	for _, env := range s.Environments {
		if env.Name == "Dev" {
			env.Values = map[string]any{"runtime": local.RuntimeWorkerd}
		}
	}
	f := newFixtureWith(t, s, directoryShop(), "Dev")
	_, err := f.prov.Plan(context.Background(), f.req)
	if err == nil || !strings.Contains(err.Error(), "keeps bucket shop-media in a directory (local.directory), but it runs on the workerd runtime") {
		t.Errorf("Plan on workerd: %v", err)
	}
}
