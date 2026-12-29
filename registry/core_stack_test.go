package registry

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// applyStackDecorator validates and applies one Stack decorator to td, as
// the TypeScript walker does with the evaluated argument.
func applyStackDecorator(t *testing.T, name string, td *ir.TypeDef, arg any) error {
	t.Helper()
	spec, ok := New(naming.Naming{}).Decorator(name, TargetType)
	if !ok {
		t.Fatalf("@%s is not registered", name)
	}
	if !spec.AllowsKind(string(ir.SchemaKindStack)) || spec.AllowsKind(string(ir.SchemaKindAPI)) {
		t.Fatalf("@%s must be allowed in Stack schemas only", name)
	}
	if err := spec.ValidateArgs([]any{arg}); err != nil {
		return err
	}
	return spec.Apply(Node{Type: td}, []any{arg}, Site{})
}

func handle(name, kind string) map[string]any { return map[string]any{"name": name, "kind": kind} }

func class(name string) map[string]any { return map[string]any{"class": name} }

// TestStackDecoratorsWriteTheirDeclarations: each decorator writes its
// class's declaration from the value every form gives Apply: a handle as
// {name, kind}, a class as a class reference, an environment's values
// under its target's name and an env value as a literal or a parameter.
func TestStackDecoratorsWriteTheirDeclarations(t *testing.T) {
	shop := &ir.TypeDef{Name: "Shop"}
	if err := applyStackDecorator(t, "stack", shop, map[string]any{
		"deploy": []any{handle("shop-api", "API")},
		"expose": []any{handle("shop-api", "API"), class("Backend")},
	}); err != nil {
		t.Fatal(err)
	}
	api := ir.ServiceRef{Name: "shop-api", Kind: ir.SchemaKindAPI}
	want := &ir.StackDecl{Deploy: []ir.ServiceRef{api}, Expose: []ir.DeployableRef{{Service: &api}, {Deployable: "Backend"}}}
	if !reflect.DeepEqual(shop.Stack, want) {
		t.Errorf("@stack wrote %+v, want %+v", shop.Stack, want)
	}

	backend := &ir.TypeDef{Name: "Backend"}
	if err := applyStackDecorator(t, "server", backend, map[string]any{"serves": []any{handle("shop-api", "API")}}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(backend.Server, &ir.ServerDecl{Serves: []ir.ServiceRef{api}}) {
		t.Errorf("@server wrote %+v", backend.Server)
	}
	data := &ir.TypeDef{Name: "Data"}
	if err := applyStackDecorator(t, "database", data, map[string]any{"hosts": []any{handle("shop-db", "DB")}}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(data.Database, &ir.DatabaseDecl{Hosts: []ir.ServiceRef{{Name: "shop-db", Kind: ir.SchemaKindDB}}}) {
		t.Errorf("@database wrote %+v", data.Database)
	}

	prod := &ir.TypeDef{Name: "Production"}
	if err := applyStackDecorator(t, "environment", prod, map[string]any{
		"target":     "gcp",
		"gcp":        map[string]any{"project": "acme-prod"},
		"domain":     "acme.dev",
		"dns":        map[string]any{"cloudflare": map[string]any{"zone": "acme.dev"}},
		"parameters": []any{"pr"},
		"settings": []any{
			map[string]any{"of": handle("shop-db", "DB"), "tier": "large"},
			map[string]any{"of": class("Backend"), "platform": "gcp.run", "env": map[string]any{
				"LOG_LEVEL": "warn", "MAX": float64(3), "PREVIEW_ID": map[string]any{"parameter": "pr"},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	db := ir.ServiceRef{Name: "shop-db", Kind: ir.SchemaKindDB}
	wantEnv := &ir.EnvironmentDecl{
		Target:     "gcp",
		Values:     map[string]any{"project": "acme-prod"},
		Domain:     "acme.dev",
		DNS:        &ir.DNSPlacement{Platform: "cloudflare", Values: map[string]any{"zone": "acme.dev"}},
		Parameters: []string{"pr"},
		Settings: []*ir.DeployableSettings{
			{Of: ir.DeployableRef{Service: &db}, Values: map[string]any{"tier": "large"}},
			{Of: ir.DeployableRef{Deployable: "Backend"}, Platform: "gcp.run", Env: map[string]ir.EnvValue{
				"LOG_LEVEL": {Value: "warn"}, "MAX": {Value: float64(3)}, "PREVIEW_ID": {Parameter: "pr"},
			}},
		},
	}
	if !reflect.DeepEqual(prod.Environment, wantEnv) {
		t.Errorf("@environment wrote %+v, want %+v", prod.Environment, wantEnv)
	}

	// A job's element names the job beside its API's handle and changes
	// its schedule; its other keys are the job platform's settings (D52).
	staging := &ir.TypeDef{Name: "Staging"}
	if err := applyStackDecorator(t, "environment", staging, map[string]any{"settings": []any{
		map[string]any{"of": handle("shop-orders", "API"), "job": "ShipOrders", "schedule": "0 * * * *", "timeZone": "Europe/Paris", "enabled": false, "onDeploy": true, "cpu": "2"},
	}}); err != nil {
		t.Fatal(err)
	}
	orders := ir.ServiceRef{Name: "shop-orders", Kind: ir.SchemaKindAPI}
	off, on := false, true
	wantJob := &ir.DeployableSettings{
		Of: ir.DeployableRef{Service: &orders, Job: "ShipOrders"}, Schedule: "0 * * * *", TimeZone: "Europe/Paris", Enabled: &off, OnDeploy: &on,
		Values: map[string]any{"cpu": "2"},
	}
	if got := staging.Environment.Settings; len(got) != 1 || !reflect.DeepEqual(got[0], wantJob) {
		t.Errorf("@environment wrote job settings %+v, want %+v", got, wantJob)
	}
	if err := applyStackDecorator(t, "environment", &ir.TypeDef{Name: "E"}, map[string]any{"settings": []any{
		map[string]any{"of": class("Backend"), "job": "ShipOrders"},
	}}); err == nil || !strings.Contains(err.Error(), "job ShipOrders names a job of the API service of names, but of names no service") {
		t.Errorf("a job beside a class: %v", err)
	}

	// The engine's runner is gone with engine types (D103): an element that
	// names one is refused, naming the behavior worker that runs a table's
	// timed work.
	if err := applyStackDecorator(t, "environment", &ir.TypeDef{Name: "E"}, map[string]any{"settings": []any{
		map[string]any{"of": handle("shop-db", "DB"), "runner": true, "enabled": false},
	}}); err == nil || !strings.Contains(err.Error(), "runner names the engine's runner of a DB service whose types composed a behavior with @behavior (D58)") {
		t.Errorf("a runner's element: %v", err)
	}

	// An app is exposed beside its API's handle, and its element names it
	// there and turns it on or off; its other keys are the app platform's
	// settings (D78).
	withApp := &ir.TypeDef{Name: "WithApp"}
	if err := applyStackDecorator(t, "stack", withApp, map[string]any{
		"expose": []any{handle("shop-api", "API"), map[string]any{"of": handle("shop-orders", "API"), "app": "Backoffice"}},
	}); err != nil {
		t.Fatal(err)
	}
	if want := []ir.DeployableRef{{Service: &api}, {Service: &orders, App: "Backoffice"}}; !reflect.DeepEqual(withApp.Stack.Expose, want) {
		t.Errorf("@stack wrote expose %+v, want %+v", withApp.Stack.Expose, want)
	}
	app := &ir.TypeDef{Name: "App"}
	if err := applyStackDecorator(t, "environment", app, map[string]any{"settings": []any{
		map[string]any{"of": handle("shop-orders", "API"), "app": "Backoffice", "enabled": false, "port": float64(3000)},
	}}); err != nil {
		t.Fatal(err)
	}
	wantApp := &ir.DeployableSettings{Of: ir.DeployableRef{Service: &orders, App: "Backoffice"}, Enabled: &off, Values: map[string]any{"port": float64(3000)}}
	if got := app.Environment.Settings; len(got) != 1 || !reflect.DeepEqual(got[0], wantApp) {
		t.Errorf("@environment wrote app settings %+v, want %+v", got, wantApp)
	}
	if err := applyStackDecorator(t, "environment", &ir.TypeDef{Name: "E"}, map[string]any{"settings": []any{
		map[string]any{"of": class("Backend"), "app": "Backoffice"},
	}}); err == nil || !strings.Contains(err.Error(), "app Backoffice names an app of the API service of names, but of names no service") {
		t.Errorf("an app beside a class: %v", err)
	}
	if err := applyStackDecorator(t, "stack", &ir.TypeDef{Name: "S"}, map[string]any{
		"expose": []any{map[string]any{"of": class("Backend"), "app": "Backoffice"}},
	}); err == nil || !strings.Contains(err.Error(), "@stack argument") {
		t.Errorf("an exposed app beside a class: %v", err)
	}

	// A DNS platform with no values and an environment with no target
	// values leave both out, as the data forms do.
	manual := &ir.TypeDef{Name: "Manual"}
	if err := applyStackDecorator(t, "environment", manual, map[string]any{"target": "gcp", "gcp": map[string]any{}, "dns": map[string]any{"manual": map[string]any{}}}); err != nil {
		t.Fatal(err)
	}
	if manual.Environment.Values != nil || !reflect.DeepEqual(manual.Environment.DNS, &ir.DNSPlacement{Platform: "manual"}) {
		t.Errorf("@environment wrote %+v", manual.Environment)
	}
}

// TestStackDecoratorsRefuseWhatTheyCannotDeclare: each refusal names what
// is wrong.
// TestStackDecoratorReadsOrigins: @stack's origins name a site and the
// APIs its origin serves, or none for every API it calls (D91); an origin
// without a site, with an empty list of APIs or with a member it does not
// have is refused.
func TestStackDecoratorReadsOrigins(t *testing.T) {
	shop := &ir.TypeDef{Name: "Shop"}
	if err := applyStackDecorator(t, "stack", shop, map[string]any{
		"deploy": []any{handle("shop-web", "Site")},
		"origins": []any{
			map[string]any{"site": handle("shop-web", "Site"), "apis": []any{handle("shop-api", "API")}},
			map[string]any{"site": handle("shop-admin", "Site")},
		},
	}); err != nil {
		t.Fatal(err)
	}
	want := []*ir.Origin{
		{Site: ir.ServiceRef{Name: "shop-web", Kind: ir.SchemaKindSite}, APIs: []ir.ServiceRef{{Name: "shop-api", Kind: ir.SchemaKindAPI}}},
		{Site: ir.ServiceRef{Name: "shop-admin", Kind: ir.SchemaKindSite}},
	}
	if !reflect.DeepEqual(shop.Stack.Origins, want) {
		t.Errorf("@stack wrote origins %+v, want %+v", shop.Stack.Origins, want)
	}
	for _, arg := range []map[string]any{
		{"origins": []any{map[string]any{"apis": []any{handle("shop-api", "API")}}}},
		{"origins": []any{map[string]any{"site": handle("shop-web", "Site"), "apis": []any{}}}},
		{"origins": []any{map[string]any{"site": handle("shop-web", "Site"), "path": "/api"}}},
	} {
		if err := applyStackDecorator(t, "stack", &ir.TypeDef{Name: "C"}, arg); err == nil || !strings.Contains(err.Error(), "@stack argument") {
			t.Errorf("@stack(%v) = %v, want a refusal of its argument", arg, err)
		}
	}
}

// TestStackDecoratorReadsImages (D144): @stack's images name a deployable
// as a settings element names one, a job, a worker, a deriver or an app
// beside a handle, with the packages its image installs and
// the Dockerfile that extends it. An element with a key it does not have,
// a job beside a class, or no packages in its list is refused, and
// verification refuses a package that is no Debian package's name, a path
// outside the repository and an element that adds nothing.
// TestEnvironmentDecoratorReadsAWorkersMode: a worker's settings element
// takes mode, idle, tick and maxInstances as the worker's own (D145, D53),
// and any other element's key of those names is its platform's setting, as a
// Cloud Run server's maxInstances is. A mode, idle time or tick that cannot
// be read is refused when the schema is verified, in every form.
func TestEnvironmentDecoratorReadsAWorkersMode(t *testing.T) {
	orders := ir.ServiceRef{Name: "shop-orders", Kind: ir.SchemaKindAPI}
	api := ir.ServiceRef{Name: "shop-api", Kind: ir.SchemaKindAPI}
	staging := &ir.TypeDef{Name: "Staging"}
	if err := applyStackDecorator(t, "environment", staging, map[string]any{"settings": []any{
		map[string]any{"of": handle("shop-orders", "API"), "worker": "FulfilOrders", "mode": "drain", "idle": "1m", "tick": "10m", "instances": float64(2), "maxInstances": float64(4), "cpu": "2"},
		map[string]any{"of": handle("shop-api", "API"), "maxInstances": float64(5), "mode": "fast", "idle": "soon", "tick": "every"},
	}}); err != nil {
		t.Fatal(err)
	}
	two, four := 2, 4
	want := []*ir.DeployableSettings{
		{Of: ir.DeployableRef{Service: &orders, Worker: "FulfilOrders"}, Mode: "drain", Idle: "1m", Tick: "10m", Instances: &two, MaxInstances: &four, Values: map[string]any{"cpu": "2"}},
		{Of: ir.DeployableRef{Service: &api}, Values: map[string]any{"maxInstances": float64(5), "mode": "fast", "idle": "soon", "tick": "every"}},
	}
	if got := staging.Environment.Settings; !reflect.DeepEqual(got, want) {
		t.Errorf("@environment wrote %+v and %+v, want %+v and %+v", got[0], got[1], want[0], want[1])
	}
	for _, c := range []struct {
		element map[string]any
		want    string
	}{
		{map[string]any{"mode": float64(3)}, `mode is 3; it is "pool" or "drain"`},
		{map[string]any{"idle": true}, `idle is true; it is a duration such as "30s"`},
		{map[string]any{"tick": float64(15)}, `tick is 15; it is a duration of whole minutes up to 1h`},
		{map[string]any{"maxInstances": 1.5}, "maxInstances is 1.5; it is a whole number, one or more"},
	} {
		element := map[string]any{"of": handle("shop-orders", "API"), "worker": "FulfilOrders"}
		for key, value := range c.element {
			element[key] = value
		}
		err := applyStackDecorator(t, "environment", &ir.TypeDef{Name: "E"}, map[string]any{"settings": []any{element}})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("@environment settings %v = %v, want a refusal saying %q", c.element, err, c.want)
		}
	}
	for name, c := range map[string]struct {
		mode, idle string
		want       string
	}{
		"pool":            {mode: "pool"},
		"drain":           {mode: "drain", idle: "90s"},
		"an unknown mode": {mode: "burst", want: `mode is "burst"; it is "pool"`},
		"no duration":     {mode: "drain", idle: "soon", want: `idle: "soon" is no duration`},
		"a fraction":      {mode: "drain", idle: "1500ms", want: `idle: "1500ms" is not a whole number of seconds`},
		"none":            {mode: "drain", idle: "0s", want: `idle: "0s" is not positive`},
	} {
		err := CheckWorkerMode(c.mode, c.idle)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: CheckWorkerMode(%q, %q) = %v, want %q", name, c.mode, c.idle, err, c.want)
		}
	}
	for name, c := range map[string]struct {
		tick        string
		wantSeconds int
		wantCron    string
		wantErr     string
	}{
		"one minute":      {tick: "1m", wantSeconds: 60, wantCron: "* * * * *"},
		"fifteen minutes": {tick: "15m", wantSeconds: 900, wantCron: "*/15 * * * *"},
		"one hour":        {tick: "1h", wantSeconds: 3600, wantCron: "0 * * * *"},
		"sixty minutes":   {tick: "60m", wantSeconds: 3600, wantCron: "0 * * * *"},
		"seconds":         {tick: "30s", wantErr: "evenly spaced firings"},
		"non-divisor":     {tick: "7m", wantErr: "evenly spaced firings"},
		"over an hour":    {tick: "2h", wantErr: "an hour at most"},
		"not a duration":  {tick: "often", wantErr: "duration of whole minutes"},
	} {
		seconds, cron, err := WorkerTick(c.tick)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%s: WorkerTick(%q) = (%d, %q, %v), want error containing %q", name, c.tick, seconds, cron, err, c.wantErr)
			}
			continue
		}
		if err != nil || seconds != c.wantSeconds || cron != c.wantCron {
			t.Errorf("%s: WorkerTick(%q) = (%d, %q, %v), want (%d, %q, nil)", name, c.tick, seconds, cron, err, c.wantSeconds, c.wantCron)
		}
	}
}

func TestStackDecoratorReadsImages(t *testing.T) {
	api := ir.ServiceRef{Name: "shop-api", Kind: ir.SchemaKindAPI}
	orders := ir.ServiceRef{Name: "shop-orders", Kind: ir.SchemaKindAPI}
	shop := &ir.TypeDef{Name: "Shop"}
	if err := applyStackDecorator(t, "stack", shop, map[string]any{
		"deploy": []any{handle("shop-api", "API")},
		"images": []any{
			map[string]any{"of": handle("shop-api", "API"), "packages": []any{"fonts-liberation", "chromium"}},
			map[string]any{"of": class("Backend"), "extend": "docker/backend.Dockerfile"},
			map[string]any{"of": handle("shop-orders", "API"), "worker": "FulfilOrders", "packages": []any{"tini"}, "extend": "docker/fulfil/Dockerfile"},
			map[string]any{"of": handle("shop-orders", "API"), "job": "ShipOrders", "packages": []any{"tini"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	want := []*ir.DeployableImage{
		{Of: ir.DeployableRef{Service: &api}, Packages: []string{"fonts-liberation", "chromium"}},
		{Of: ir.DeployableRef{Deployable: "Backend"}, Extend: "docker/backend.Dockerfile"},
		{Of: ir.DeployableRef{Service: &orders, Worker: "FulfilOrders"}, Packages: []string{"tini"}, Extend: "docker/fulfil/Dockerfile"},
		{Of: ir.DeployableRef{Service: &orders, Job: "ShipOrders"}, Packages: []string{"tini"}},
	}
	if !reflect.DeepEqual(shop.Stack.Images, want) {
		t.Errorf("@stack wrote images %+v, want %+v", shop.Stack.Images, want)
	}
	for _, c := range []struct {
		element map[string]any
		want    string
	}{
		{map[string]any{"packages": []any{"tini"}}, "@stack argument"},
		{map[string]any{"of": handle("shop-api", "API"), "run": "apt-get install -y chromium"}, "@stack argument"},
		{map[string]any{"of": handle("shop-api", "API"), "packages": []any{}}, "@stack argument"},
		{map[string]any{"of": handle("shop-api", "API"), "packages": "chromium"}, "@stack argument"},
		{map[string]any{"of": class("Backend"), "job": "ShipOrders", "packages": []any{"tini"}}, "job ShipOrders names a job of the API service of names, but of names no service"},
		{map[string]any{"of": handle("shop-db", "DB"), "runner": true, "packages": []any{"tini"}}, "@stack argument"},
	} {
		err := applyStackDecorator(t, "stack", &ir.TypeDef{Name: "C"}, map[string]any{"images": []any{c.element}})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("@stack images %v = %v, want a refusal saying %q", c.element, err, c.want)
		}
	}
	for name, c := range map[string]struct {
		image ir.DeployableImage
		want  string
	}{
		"nothing":             {ir.DeployableImage{}, "names no packages and no Dockerfile to extend with"},
		"a version":           {ir.DeployableImage{Packages: []string{"chromium=120"}}, `package "chromium=120" is no Debian package name`},
		"an upper-case name":  {ir.DeployableImage{Packages: []string{"Chromium"}}, `package "Chromium" is no Debian package name`},
		"one letter":          {ir.DeployableImage{Packages: []string{"x"}}, `package "x" is no Debian package name`},
		"an option":           {ir.DeployableImage{Packages: []string{"-y"}}, `package "-y" is no Debian package name`},
		"a package twice":     {ir.DeployableImage{Packages: []string{"tini", "tini"}}, "package tini is named twice"},
		"an absolute path":    {ir.DeployableImage{Extend: "/Dockerfile"}, `extend is "/Dockerfile"`},
		"a path that climbs":  {ir.DeployableImage{Extend: "docker/../../Dockerfile"}, `extend is "docker/../../Dockerfile"`},
		"a path not cleaned":  {ir.DeployableImage{Extend: "./docker/Dockerfile"}, `extend is "./docker/Dockerfile"`},
		"a Windows separator": {ir.DeployableImage{Extend: `docker\Dockerfile`}, "extend is"},
	} {
		if err := CheckDeployableImage(&c.image); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: CheckDeployableImage = %v, want one saying %q", name, err, c.want)
		}
	}
	for _, image := range []ir.DeployableImage{
		{Packages: []string{"libstdc++6", "fonts-liberation", "python3.12", "g++"}},
		{Extend: "Dockerfile.extend"},
		{Packages: []string{"tini"}, Extend: "docker/shop-api/Dockerfile"},
	} {
		if err := CheckDeployableImage(&image); err != nil {
			t.Errorf("CheckDeployableImage(%+v) = %v", image, err)
		}
	}
}

func TestStackDecoratorsRefuseWhatTheyCannotDeclare(t *testing.T) {
	for _, tc := range []struct {
		name      string
		decorator string
		arg       any
		want      string
	}{
		{"a name in a string where a handle goes", "stack", map[string]any{"deploy": []any{"shop-api"}}, "@stack argument"},
		{"a server that serves nothing", "server", map[string]any{"serves": []any{}}, "@server argument"},
		{"a class where a handle goes", "database", map[string]any{"hosts": []any{class("Data")}}, "@database argument"},
		{"values under another name", "environment", map[string]any{"target": "gcp", "aws": map[string]any{}}, `holds values under "aws", but its target is gcp`},
		{"values without a target", "environment", map[string]any{"gcp": map[string]any{}}, `holds values under "gcp" but names no target`},
		{"two DNS platforms", "environment", map[string]any{"dns": map[string]any{"a": map[string]any{}, "b": map[string]any{}}}, "@environment argument"},
		{"a settings element without of", "environment", map[string]any{"settings": []any{map[string]any{"tier": "large"}}}, "@environment argument"},
		{"an env value that is an object", "environment", map[string]any{"settings": []any{map[string]any{"of": class("B"), "env": map[string]any{"X": map[string]any{"value": 1}}}}}, "@environment argument"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := applyStackDecorator(t, tc.decorator, &ir.TypeDef{Name: "C"}, tc.arg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want one containing %q", err, tc.want)
			}
		})
	}

	td := &ir.TypeDef{Name: "Both"}
	if err := applyStackDecorator(t, "server", td, map[string]any{"serves": []any{handle("a", "API")}}); err != nil {
		t.Fatal(err)
	}
	err := applyStackDecorator(t, "environment", td, map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "class Both is already an @server class") {
		t.Errorf("a second declaration on one class: %v", err)
	}
}

// findings records what a Verify reports.
type findings struct{ errs []string }

func (f *findings) Errorf(file, format string, args ...any) {
	f.errs = append(f.errs, fmt.Sprintf(format, args...))
}
func (f *findings) Warnf(string, string, ...any) {}

// TestVerifyStack: the Stack kind's rules over an assembled schema, which
// hold for every form.
func TestVerifyStack(t *testing.T) {
	spec, _ := New(naming.Naming{}).Kind(string(ir.SchemaKindStack))
	api := ir.ServiceRef{Name: "shop-api", Kind: ir.SchemaKindAPI}
	shopDB := ir.ServiceRef{Name: "shop-db", Kind: ir.SchemaKindDB}
	valid := func() *ir.Schema {
		s := ir.NewSchema("shop-stack", ir.SchemaKindStack)
		s.Types["Shop"] = &ir.TypeDef{Name: "Shop", Stack: &ir.StackDecl{Deploy: []ir.ServiceRef{api}, Expose: []ir.DeployableRef{{Deployable: "Backend"}}}}
		s.Types["Backend"] = &ir.TypeDef{Name: "Backend", Server: &ir.ServerDecl{Serves: []ir.ServiceRef{api}}}
		// An environment with an order and one without, as a data form
		// may write them.
		s.Types["Staging"] = &ir.TypeDef{Name: "Staging", Environment: &ir.EnvironmentDecl{Target: "fake", Settings: []*ir.DeployableSettings{{Of: ir.DeployableRef{Deployable: "Backend"}}}, Order: 1}}
		s.Types["Preview"] = &ir.TypeDef{Name: "Preview", Extends: "Staging", Environment: &ir.EnvironmentDecl{}}
		return s
	}
	var f findings
	spec.Verify(valid(), &f)
	if len(f.errs) > 0 {
		t.Fatalf("a valid stack: %v", f.errs)
	}
	// A memory store's element turns it off (D75).
	off := false
	withStoreOff := valid()
	withStoreOff.Types["Staging"].Environment.Settings = append(withStoreOff.Types["Staging"].Environment.Settings,
		&ir.DeployableSettings{Of: ir.DeployableRef{Service: &ir.ServiceRef{Name: "shop-cache", Kind: ir.SchemaKindMemoryStore}}, Enabled: &off})
	spec.Verify(withStoreOff, &f)
	if len(f.errs) > 0 {
		t.Fatalf("a stack that turns a memory store off: %v", f.errs)
	}

	// An app is exposed, and turned off, beside its API's handle (D78).
	withApp := valid()
	backoffice := ir.DeployableRef{Service: &api, App: "Backoffice"}
	off = false
	withApp.Types["Shop"].Stack.Expose = append(withApp.Types["Shop"].Stack.Expose, backoffice)
	withApp.Types["Staging"].Environment.Settings = append(withApp.Types["Staging"].Environment.Settings, &ir.DeployableSettings{Of: backoffice, Enabled: &off})
	f = findings{}
	spec.Verify(withApp, &f)
	if len(f.errs) > 0 {
		t.Fatalf("a stack with an app: %v", f.errs)
	}

	for _, tc := range []struct {
		name   string
		change func(*ir.Schema)
		want   string
	}{
		{"no @stack class", func(s *ir.Schema) { delete(s.Types, "Shop") }, "declares no @stack class"},
		{"two @stack classes", func(s *ir.Schema) {
			s.Types["Other"] = &ir.TypeDef{Name: "Other", Stack: &ir.StackDecl{}}
		}, "declares @stack on Other and Shop"},
		{"a class that declares nothing", func(s *ir.Schema) { s.Types["Plain"] = &ir.TypeDef{Name: "Plain"} }, "class Plain declares nothing"},
		{"a class with two declarations", func(s *ir.Schema) { s.Types["Backend"].Database = &ir.DatabaseDecl{} }, "class Backend is @server and @database"},
		{"a class with fields", func(s *ir.Schema) {
			s.Types["Staging"].Fields = []*ir.FieldDef{{Name: "region"}}
		}, "class Staging has fields"},
		{"a server that extends", func(s *ir.Schema) { s.Types["Backend"].Extends = "Shop" }, "@server class Backend extends Shop; only an @environment class extends"},
		{"an environment that extends a server", func(s *ir.Schema) { s.Types["Preview"].Extends = "Backend" }, "@environment class Preview extends Backend, which is not an @environment class"},
		{"an expose of a class that is no deployable", func(s *ir.Schema) {
			s.Types["Shop"].Stack.Expose = []ir.DeployableRef{{Deployable: "Staging"}}
		}, "@stack class Shop expose[0] names class Staging, which is not an @server or @database class"},
		{"settings of a class the schema lacks", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0].Of = ir.DeployableRef{Deployable: "Missing"}
		}, "@environment class Staging settings[0] of names class Missing"},
		{"settings of nothing", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0].Of = ir.DeployableRef{}
		}, "names no service and no deployable"},
		{"settings of both", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0].Of = ir.DeployableRef{Service: &api, Deployable: "Backend"}
		}, "names both service shop-api and deployable Backend"},
		{"a schedule on a server", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0].Schedule = "0 * * * *"
		}, "@environment class Staging settings[0] sets schedule, which only a job takes"},
		{"onDeploy on a server", func(s *ir.Schema) {
			on := true
			s.Types["Staging"].Environment.Settings[0].OnDeploy = &on
		}, "@environment class Staging settings[0] sets onDeploy, which only a job takes"},
		{"onDeploy on a worker", func(s *ir.Schema) {
			on := true
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &api, Worker: "FulfilOrders"}, OnDeploy: &on}
		}, "@environment class Staging settings[0] sets onDeploy, which only a job takes"},
		{"a job of a declared server", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0].Of.Job = "ShipOrders"
		}, "names job ShipOrders of deployable Backend; a job belongs to an API service"},
		{"a job's schedule that is no cron", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &api, Job: "ShipOrders"}, Schedule: "every hour"}
		}, `@environment class Staging settings[0] schedule: "every hour" has 2 fields`},
		{"a job's time zone the IANA database lacks", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &api, Job: "ShipOrders"}, TimeZone: "Mars/Olympus"}
		}, `@environment class Staging settings[0] timeZone: "Mars/Olympus" is no IANA time zone`},
		{"an exposed job", func(s *ir.Schema) {
			s.Types["Shop"].Stack.Expose = []ir.DeployableRef{{Service: &api, Job: "ShipOrders"}}
		}, "@stack class Shop expose[0] names job ShipOrders; only a server is exposed"},
		{"instances on a database", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &shopDB}, Instances: new(int)}
		}, "sets instances, which only a worker or a deriver takes"},
		{"tick on a server", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0].Tick = "15m"
		}, "sets tick, which only a worker or a deriver takes"},
		{"a bad tick on a worker", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &api, Worker: "FulfilOrders"}, Tick: "7m"}
		}, `tick is "7m"; a fallback schedule runs evenly spaced firings`},
		{"an external caller of a job", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &api, Job: "ShipOrders"}, ExternalCallers: []*ir.ExternalCaller{{Name: "chronicle", Issuer: ir.GoogleIssuer, Subject: "run@crm.iam.gserviceaccount.com"}}}
		}, "@environment class Staging settings[0] sets externalCallers, which only a server takes"},
		{"two external callers of one name", func(s *ir.Schema) {
			caller := &ir.ExternalCaller{Name: "chronicle", Issuer: ir.GoogleIssuer, Subject: "run@crm.iam.gserviceaccount.com"}
			s.Types["Staging"].Environment.Settings[0].ExternalCallers = []*ir.ExternalCaller{caller, caller}
		}, "@environment class Staging settings[0] externalCallers[1]: name chronicle is another caller's"},
		{"two instances of a deriver", func(s *ir.Schema) {
			two := 2
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &api, Deriver: "TriageTickets"}, Instances: &two}
		}, "@environment class Staging settings[0] instances is 2; a deriver runs zero instances or one"},
		{"a schedule on a deriver", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &api, Deriver: "TriageTickets"}, Schedule: "0 * * * *"}
		}, "sets a schedule or a time zone on deriver TriageTickets, which runs until it is stopped"},
		{"an empty model of a deriver's label", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &api, Deriver: "TriageTickets"}, Models: map[string]string{"standard": ""}}
		}, `@environment class Staging settings[0] models.standard is ""; a model label maps to a provider's model`},
		{"a deriver's cost cap of zero", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &api, Deriver: "TriageTickets"}, DailyCostCapMicros: new(int64)}
		}, "@environment class Staging settings[0] dailyCostCapMicros is 0; it is one or more"},
		{"models on a worker", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &api, Worker: "FulfilOrders"}, Models: map[string]string{"standard": "m"}}
		}, "sets models or dailyCostCapMicros, which only a deriver takes"},
		{"a deriver and a worker", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &api, Deriver: "TriageTickets", Worker: "FulfilOrders"}}
		}, "names deriver TriageTickets and a job or a worker; an element names one"},
		{"an exposed deriver", func(s *ir.Schema) {
			s.Types["Shop"].Stack.Expose = []ir.DeployableRef{{Service: &api, Deriver: "TriageTickets"}}
		}, "@stack class Shop expose[0] names deriver TriageTickets; only a server is exposed"},
		{"enabled on a bucket", func(s *ir.Schema) {
			off := false
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &ir.ServiceRef{Name: "shop-media", Kind: ir.SchemaKindBucket}}, Enabled: &off}
		}, "sets enabled, which only a job takes"},
		{"an app and a worker", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &api, App: "Backoffice", Worker: "FulfilOrders"}}
		}, "names app Backoffice and a job, a worker or a deriver; an element names one"},
		{"an app of a declared deployable", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Deployable: "Backend", App: "Backoffice"}}
		}, "names app Backoffice of deployable Backend; an app belongs to an API service, so name the API's handle"},
		{"instances on an app", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &api, App: "Backoffice"}, Instances: new(int)}
		}, "sets instances, which only a worker or a deriver takes"},
		{"a schedule on an app", func(s *ir.Schema) {
			s.Types["Staging"].Environment.Settings[0] = &ir.DeployableSettings{Of: ir.DeployableRef{Service: &api, App: "Backoffice"}, Schedule: "0 * * * *"}
		}, "sets schedule, which only a job takes"},
		{"two environments with one order", func(s *ir.Schema) { s.Types["Preview"].Environment.Order = 1 }, "@environment classes Preview and Staging both have order 1"},
		{"a negative order", func(s *ir.Schema) { s.Types["Preview"].Environment.Order = -1 }, "@environment class Preview has order -1; an order counts from 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := valid()
			tc.change(s)
			var f findings
			spec.Verify(s, &f)
			if !strings.Contains(strings.Join(f.errs, "\n"), tc.want) {
				t.Errorf("findings = %q, want one containing %q", f.errs, tc.want)
			}
		})
	}
}
