package generator

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/servergen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// planWorkerd plans a composed self-hosted `workerd` bundle under
// `<output-root>/workerd/<stack>/<environment>/` for every resolved
// environment on the `workerd` target (#1086) that runs something in one:
// an environment whose servers are all on managed hosts, say, has none.
func (r run) planWorkerd(stackName string, envs []*ir.ResolvedEnvironment, tsPlans []*servergen.TypeScriptServer) ([]*servergen.WorkerdBundle, error) {
	tsByName := map[string]*servergen.TypeScriptServer{}
	for _, s := range tsPlans {
		tsByName[s.Name] = s
	}

	var bundles []*servergen.WorkerdBundle
	for _, env := range envs {
		if env.Target != "workerd" {
			continue
		}
		in, err := r.workerdInput(stackName, env, tsByName)
		if err != nil {
			return nil, err
		}
		if len(in.Servers)+len(in.Jobs)+len(in.Workers) == 0 && in.Site == nil {
			continue
		}
		bundle, err := servergen.PlanWorkerd(in)
		if err != nil {
			return nil, err
		}
		bundles = append(bundles, bundle)
		if err := r.noteWorkerdRefusals(env); err != nil {
			return nil, err
		}
	}
	return bundles, nil
}

// noteWorkerdRefusals says which callers the servers of env's bundle refuse:
// each deployable outside the bundle whose service tokens nothing in it can
// verify.
func (r run) noteWorkerdRefusals(env *ir.ResolvedEnvironment) error {
	for _, d := range env.Deployables {
		if servergen.OffWorkerd(env, d) {
			continue
		}
		for _, b := range d.Bindings {
			if b.CallersOf == "" {
				continue
			}
			callers, err := workerdCallersOf(env, d, b)
			if err != nil {
				return err
			}
			for _, name := range callers.refused {
				r.Logf("  - environment %s: %s, in the workerd bundle, refuses the service credential of %s, which runs outside it: the bundle holds the keys of its own callers alone\n", env.Environment, d.Name, name)
			}
		}
	}
	return nil
}

func (r run) workerdInput(stackName string, env *ir.ResolvedEnvironment, tsByName map[string]*servergen.TypeScriptServer) (servergen.WorkerdInput, error) {
	dir := servergen.WorkerdDir(r.Options.OutputRoot, stackName, env.Environment)
	in := servergen.WorkerdInput{
		Stack:       stackName,
		Environment: env.Environment,
		Dir:         dir,
		Mode:        "single",
		Port:        8080,
		ClusterPort: 7000,
		Naming:      r.Options.Naming,
		Vars:        map[string]string{},
	}
	if env.Values != nil {
		if mode, ok := env.Values["mode"].(string); ok && mode != "" {
			in.Mode = mode
		}
		if im, ok := env.Values["isolateMode"].(string); ok && im != "" {
			in.IsolateMode = im
		}
		if cd, ok := env.Values["compatibilityDate"].(string); ok && cd != "" {
			in.CompatibilityDate = cd
		}
		if port, ok := workerdIntValue(env.Values["port"]); ok && port > 0 {
			in.Port = port
		}
		if cl, ok := env.Values["cluster"].(map[string]any); ok {
			if cp, ok := workerdIntValue(cl["port"]); ok && cp > 0 {
				in.ClusterPort = cp
			}
		}
		if tel, ok := env.Values["telemetry"].(map[string]any); ok {
			if ep, ok := tel["endpoint"].(string); ok && ep != "" {
				in.Vars["OTEL_EXPORTER_OTLP_ENDPOINT"] = ep
			}
			if sr, ok := tel["sampleRatio"].(float64); ok {
				in.Vars["OTEL_TRACES_SAMPLER_ARG"] = strconv.FormatFloat(sr, 'f', -1, 64)
			}
		}
	}

	edgesByID := map[string]*ir.Edge{}
	for _, e := range env.Edges {
		edgesByID[e.ID] = e
	}
	serviceToDeployable := map[string]string{}
	for _, d := range env.Deployables {
		if d.Kind == ir.DeployableServer {
			for _, svc := range d.Services {
				serviceToDeployable[svc.Name] = d.Name
			}
		}
	}

	seenD1 := map[string]bool{}
	seenR2 := map[string]bool{}
	seenMS := map[string]bool{}
	seenSecrets := map[string]bool{}

	for _, d := range env.Deployables {
		if servergen.OffWorkerd(env, d) {
			continue
		}
		var modules []string
		if ts := tsByName[d.Name]; ts != nil {
			modules = ts.BundleModuleFiles()
			if ts.NodeCompat() {
				in.NodeCompat = true
			}
		}
		switch d.Kind {
		case ir.DeployableServer:
			if d.Language != APILanguageTypeScript {
				continue
			}
			routePrefix, _ := d.Settings["routePrefix"].(string)
			services := make([]string, len(d.Services))
			for i, s := range d.Services {
				services[i] = s.Name
			}
			srvIn := servergen.WorkerdServerInput{
				Deployable:  d.Name,
				ModuleRel:   fmt.Sprintf("../../../server/%s/%s/fetch.ts", stackName, d.Name),
				RoutePrefix: routePrefix,
				Exposed:     d.Exposed,
				Services:    services,
				Vars:        map[string]string{},
				Modules:     modules,
			}
			for _, b := range d.Bindings {
				switch b.Source {
				case ir.BindingLiteral, ir.BindingPeer:
					if s, ok := b.Value.(string); ok {
						srvIn.Vars[b.Field] = s
					}
				case ir.BindingSecret:
					if b.Secret != "" {
						srvIn.Secrets = append(srvIn.Secrets, servergen.WorkerdSecretInput{
							Binding:    b.Field,
							SecretName: b.Secret,
						})
					}
				case ir.BindingDerived:
					if b.CallersOf != "" {
						callers, err := workerdCallersOf(env, d, b)
						if err != nil {
							return in, err
						}
						maps.Copy(srvIn.Vars, callers.vars)
						srvIn.VerifiesCalls = srvIn.VerifiesCalls || callers.inBundle
						continue
					}
					e := edgesByID[b.Edge]
					if e == nil {
						continue
					}
					switch e.Kind {
					case ir.EdgeSQL:
						target := env.Deployable(e.To)
						if target != nil && target.Dialect == "sqlite" {
							srvIn.D1Databases = append(srvIn.D1Databases, servergen.WorkerdD1Input{
								Binding:      b.Field,
								DatabaseName: e.Service.Name,
								DatabaseID:   servergen.WorkerdD1ID(stackName, env.Environment, e.Service.Name),
							})
							srvIn.Vars[b.Field+"_D1_BINDING"] = b.Field
							srvIn.Vars[b.Field+"_D1_DATABASE"] = e.Service.Name
						} else {
							urls, err := workerdPostgresURLs(env, d, b)
							if err != nil {
								return in, err
							}
							srvIn.PostgresURLs = append(srvIn.PostgresURLs, urls...)
						}
					case ir.EdgeBucket:
						bucketName := strings.ToLower(e.Service.Name)
						srvIn.R2Buckets = append(srvIn.R2Buckets, servergen.WorkerdR2Input{
							Binding:    b.Field,
							BucketName: bucketName,
						})
						srvIn.Vars[b.Field+"_NAME"] = bucketName
						srvIn.Vars[b.Field+"_BINDING"] = b.Field
					case ir.EdgeMemoryStore:
						srvIn.MemoryStores = append(srvIn.MemoryStores, servergen.WorkerdMemoryStoreInput{
							Binding: b.Field,
							Store:   e.Service.Name,
						})
						srvIn.Vars[b.Field+"_STORE"] = e.Service.Name
						srvIn.Vars[b.Field+"_DURABLE_OBJECT_BINDING"] = b.Field
						srvIn.Vars[b.Field+"_DURABLE_OBJECT_CLASS_NAME"] = "MemoryStoreObject"
						srvIn.Vars[b.Field+"_DURABLE_OBJECT_SCRIPT_NAME"] = "workerd-composed"
					case ir.EdgeHTTP:
						call, vars, err := workerdCall(env, d, b, e)
						if err != nil {
							return in, err
						}
						maps.Copy(srvIn.Vars, vars)
						if call != nil {
							srvIn.Calls = append(srvIn.Calls, *call)
							srvIn.SignsCalls = srvIn.SignsCalls || workerdVerifies(env.Deployable(e.To), e.Service.Name)
						}
					}
				}
			}
			slices.SortFunc(srvIn.D1Databases, func(a, b servergen.WorkerdD1Input) int { return strings.Compare(a.Binding, b.Binding) })
			slices.SortFunc(srvIn.R2Buckets, func(a, b servergen.WorkerdR2Input) int { return strings.Compare(a.Binding, b.Binding) })
			slices.SortFunc(srvIn.MemoryStores, func(a, b servergen.WorkerdMemoryStoreInput) int { return strings.Compare(a.Binding, b.Binding) })
			slices.SortFunc(srvIn.Secrets, func(a, b servergen.WorkerdSecretInput) int { return strings.Compare(a.Binding, b.Binding) })
			slices.SortFunc(srvIn.PostgresURLs, func(a, b servergen.WorkerdSecretInput) int { return strings.Compare(a.Binding, b.Binding) })
			slices.SortFunc(srvIn.Calls, func(a, b servergen.WorkerdServiceCall) int { return strings.Compare(a.Binding, b.Binding) })
			in.Servers = append(in.Servers, srvIn)
		case ir.DeployableJob:
			if d.Language != APILanguageTypeScript || d.Job == nil {
				continue
			}
			in.Jobs = append(in.Jobs, servergen.WorkerdJobInput{
				Deployable: d.Name,
				ModuleRel:  fmt.Sprintf("../../../server/%s/%s/scheduled.ts", stackName, d.Name),
				Schedule:   d.Job.Schedule,
				ClassName:  "JobRun_" + workerdPascalName(d.Name),
				Modules:    modules,
			})
		case ir.DeployableWorker:
			if d.Language != APILanguageTypeScript || d.Worker == nil {
				continue
			}
			if d.Worker.Instances == 0 && !d.Worker.Scales() {
				continue
			}
			in.Workers = append(in.Workers, servergen.WorkerdWorkerInput{
				Deployable: d.Name,
				ModuleRel:  fmt.Sprintf("../../../server/%s/%s/drain.ts", stackName, d.Name),
				Schedule:   "* * * * *",
				ClassName:  "QueueWake_" + workerdPascalName(d.Name),
				Modules:    modules,
			})
		case ir.DeployableDatabase:
			if d.Dialect == "postgres" {
				in.NodeCompat = true
			}
		case ir.DeployableSite:
			if d.Site == nil {
				continue
			}
			apisCfg := map[string]any{}
			var origins []servergen.WorkerdSiteOrigin
			for _, b := range d.Bindings {
				val, _ := b.Value.(map[string]any)
				if u, ok := val["url"].(string); ok {
					apisCfg[b.Field] = map[string]any{"url": u}
				}
				if d.Site.OriginAPI(b.Field) != nil {
					origins = append(origins, servergen.WorkerdSiteOrigin{
						Service:    b.Field,
						Path:       ir.SiteDevAPIPrefix + b.Field,
						Deployable: serviceToDeployable[b.Field],
					})
				}
			}
			cfgBytes, err := json.Marshal(map[string]any{"apis": apisCfg})
			if err != nil {
				return in, err
			}
			in.Site = &servergen.WorkerdSiteInput{
				Deployable: d.Name,
				Dir:        d.Site.Dir,
				Output:     d.Site.Output,
				Fallback:   d.Site.Fallback,
				ConfigJSON: string(cfgBytes),
				Origin:     origins,
			}
		}

		// Collect bindings from TS code deployables.
		if !d.Kind.RunsCode() || d.Language != APILanguageTypeScript {
			continue
		}
		for _, b := range d.Bindings {
			switch b.Source {
			case ir.BindingLiteral, ir.BindingPeer:
				if s, ok := b.Value.(string); ok {
					in.Vars[b.Field] = s
				}
			case ir.BindingSecret:
				if b.Secret != "" && !seenSecrets[b.Field] {
					seenSecrets[b.Field] = true
					in.Secrets = append(in.Secrets, servergen.WorkerdSecretInput{
						Binding:    b.Field,
						SecretName: b.Secret,
					})
				}
			case ir.BindingDerived:
				if b.CallersOf != "" {
					callers, err := workerdCallersOf(env, d, b)
					if err != nil {
						return in, err
					}
					maps.Copy(in.Vars, callers.vars)
					in.ServiceKeys = in.ServiceKeys || callers.inBundle
					continue
				}
				e := edgesByID[b.Edge]
				if e == nil {
					continue
				}
				switch e.Kind {
				case ir.EdgeSQL:
					target := env.Deployable(e.To)
					if target != nil && target.Dialect == "sqlite" {
						if !seenD1[b.Field] {
							seenD1[b.Field] = true
							in.D1Databases = append(in.D1Databases, servergen.WorkerdD1Input{
								Binding:      b.Field,
								DatabaseName: e.Service.Name,
								DatabaseID:   servergen.WorkerdD1ID(stackName, env.Environment, e.Service.Name),
							})
							in.Vars[b.Field+"_D1_BINDING"] = b.Field
							in.Vars[b.Field+"_D1_DATABASE"] = e.Service.Name
						}
					} else {
						in.NodeCompat = true
						urls, err := workerdPostgresURLs(env, d, b)
						if err != nil {
							return in, err
						}
						for _, url := range urls {
							if !slices.Contains(in.PostgresURLs, url) {
								in.PostgresURLs = append(in.PostgresURLs, url)
							}
						}
					}
				case ir.EdgeBucket:
					if !seenR2[b.Field] {
						seenR2[b.Field] = true
						bucketName := strings.ToLower(e.Service.Name)
						in.R2Buckets = append(in.R2Buckets, servergen.WorkerdR2Input{
							Binding:    b.Field,
							BucketName: bucketName,
						})
						in.Vars[b.Field+"_NAME"] = bucketName
						in.Vars[b.Field+"_BINDING"] = b.Field
					}
				case ir.EdgeMemoryStore:
					if !seenMS[b.Field] {
						seenMS[b.Field] = true
						in.MemoryStores = append(in.MemoryStores, servergen.WorkerdMemoryStoreInput{
							Binding: b.Field,
							Store:   e.Service.Name,
						})
						in.Vars[b.Field+"_STORE"] = e.Service.Name
						in.Vars[b.Field+"_DURABLE_OBJECT_BINDING"] = b.Field
						in.Vars[b.Field+"_DURABLE_OBJECT_CLASS_NAME"] = "MemoryStoreObject"
						in.Vars[b.Field+"_DURABLE_OBJECT_SCRIPT_NAME"] = "workerd-composed"
					}
				case ir.EdgeHTTP:
					// The callers of one API have the same values, so one
					// set of variables holds them all.
					call, vars, err := workerdCall(env, d, b, e)
					if err != nil {
						return in, err
					}
					maps.Copy(in.Vars, vars)
					if call != nil && !slices.Contains(in.Calls, *call) {
						in.Calls = append(in.Calls, *call)
					}
				}
			}
		}
	}
	slices.SortFunc(in.D1Databases, func(a, b servergen.WorkerdD1Input) int { return strings.Compare(a.Binding, b.Binding) })
	slices.SortFunc(in.R2Buckets, func(a, b servergen.WorkerdR2Input) int { return strings.Compare(a.Binding, b.Binding) })
	slices.SortFunc(in.MemoryStores, func(a, b servergen.WorkerdMemoryStoreInput) int { return strings.Compare(a.Binding, b.Binding) })
	slices.SortFunc(in.Secrets, func(a, b servergen.WorkerdSecretInput) int { return strings.Compare(a.Binding, b.Binding) })
	slices.SortFunc(in.Calls, func(a, b servergen.WorkerdServiceCall) int { return strings.Compare(a.Binding, b.Binding) })
	slices.SortFunc(in.PostgresURLs, func(a, b servergen.WorkerdSecretInput) int { return strings.Compare(a.Binding, b.Binding) })
	// extensions/workerd gives the environment's pods one Service, public
	// when a server is exposed or it has a site.
	if k8s, _ := env.Values["kubernetes"].(map[string]any); k8s != nil {
		in.PublicPort = in.Site != nil || slices.ContainsFunc(in.Servers, func(s servergen.WorkerdServerInput) bool { return s.Exposed })
	}
	// Keep Vars deterministic (PlanWorkerd sorts on marshal).
	_ = maps.Keys(in.Vars)
	return in, nil
}

// workerdCall is the service binding of deployable d's http edge e to another
// server of the bundle, and the variables of the edge's binding b, which its
// client reads. An API that d serves itself has the variables alone: its
// client hands each call to the server's own app. A server elsewhere has
// neither, since the bundle holds no isolate of it.
func workerdCall(env *ir.ResolvedEnvironment, d *ir.ResolvedDeployable, b *ir.Binding, e *ir.Edge) (*servergen.WorkerdServiceCall, map[string]string, error) {
	target := env.Deployable(e.To)
	if target == nil || target.Kind != ir.DeployableServer || target.Language != APILanguageTypeScript || servergen.OffWorkerd(env, target) {
		return nil, nil, nil
	}
	vars, _, err := workerdLiterals(b.Field, b.Value)
	if err != nil {
		return nil, nil, fmt.Errorf("environment %s: %s: binding %s: %w", env.Environment, d.Name, b.Field, err)
	}
	if e.To == d.Name {
		return nil, vars, nil
	}
	return &servergen.WorkerdServiceCall{Binding: b.Field, TargetDeployable: e.To}, vars, nil
}

// workerdLiterals are the variables of a derived binding's value, and whether
// it holds each: one that references what a deploy creates has no value the
// bundle's configuration could.
func workerdLiterals(field string, value any) (vars map[string]string, whole bool, err error) {
	derived, err := ir.DerivedVariables(field, value)
	if err != nil {
		return nil, false, err
	}
	vars, whole = map[string]string{}, true
	for _, v := range derived {
		if s, ok := v.Value.(string); ok {
			vars[v.Name] = s
		} else {
			whole = false
		}
	}
	return vars, whole, nil
}

// workerdCallers is what the bundle has of an API's callers field.
type workerdCallers struct {
	// vars are the field's variables, over the issuers whose keys the
	// bundle can read. There is always a count of them, which the server's
	// config does not load without.
	vars map[string]string

	// inBundle reports that one of the issuers is a deployable of the
	// bundle, which signs with the bundle's service keys.
	inBundle bool

	// refused are the deployables whose key only a deploy creates: a caller
	// on a managed host, or on a guest provider. The bundle has no key of
	// theirs, so a server refuses the tokens they send.
	refused []string
}

// workerdCallersOf reads the callers field b of server d.
func workerdCallersOf(env *ir.ResolvedEnvironment, d *ir.ResolvedDeployable, b *ir.Binding) (workerdCallers, error) {
	fail := func(err error) (workerdCallers, error) {
		return workerdCallers{}, fmt.Errorf("environment %s: %s: binding %s: %w", env.Environment, d.Name, b.Field, err)
	}
	var out workerdCallers
	value, _ := b.Value.(map[string]any)
	issuers, _ := value["issuers"].([]any)
	kept := []any{}
	for _, issuer := range issuers {
		vars, whole, err := workerdLiterals(b.Field, map[string]any{"issuers": []any{issuer}})
		if err != nil {
			return fail(err)
		}
		if !whole {
			callers, _ := issuer.(map[string]any)["callers"].([]any)
			for _, caller := range callers {
				if name, ok := caller.(map[string]any)["deployable"].(string); ok {
					out.refused = append(out.refused, name)
				}
			}
			continue
		}
		kept = append(kept, issuer)
		out.inBundle = out.inBundle || strings.HasPrefix(vars[b.Field+"_ISSUERS_0_JWKS_URL"], workerdconfig.ServiceKeysOrigin+"/")
	}
	vars, _, err := workerdLiterals(b.Field, map[string]any{"issuers": kept})
	if err != nil {
		return fail(err)
	}
	out.vars = vars
	return out, nil
}

// workerdVerifies reports whether server d verifies the callers of the API
// named api.
func workerdVerifies(d *ir.ResolvedDeployable, api string) bool {
	return slices.ContainsFunc(d.Bindings, func(b *ir.Binding) bool { return b.CallersOf == api })
}

// workerdPostgresURLs are the variables of a deployable's binding to a
// Postgres database that hold a connection string, each with the secret whose
// value it is: the binding references the database's node, and the node names
// the secret (extensions/workerd's lowerPostgres).
func workerdPostgresURLs(env *ir.ResolvedEnvironment, d *ir.ResolvedDeployable, b *ir.Binding) ([]servergen.WorkerdSecretInput, error) {
	vars, err := ir.DerivedVariables(b.Field, b.Value)
	if err != nil {
		return nil, fmt.Errorf("environment %s: %s: binding %s: %w", env.Environment, d.Name, b.Field, err)
	}
	var out []servergen.WorkerdSecretInput
	for _, v := range vars {
		ref, ok := v.Value.(ir.Output)
		if !ok || env.Resources == nil {
			continue
		}
		for _, node := range env.Resources.Resources {
			if node == nil || node.ID != ref.Resource {
				continue
			}
			if secret, _ := node.Properties["urlSecret"].(string); secret != "" {
				out = append(out, servergen.WorkerdSecretInput{Binding: v.Name, SecretName: secret})
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("environment %s: %s reaches a Postgres database with the binding %s, and no secret holds its connection string", env.Environment, d.Name, b.Field)
	}
	return out, nil
}

func (r run) writeWorkerd(stackName string, bundles []*servergen.WorkerdBundle) error {
	root := filepath.Join(r.Options.OutputRoot, "workerd", stackName)
	if len(bundles) == 0 {
		return os.RemoveAll(root)
	}
	if err := os.RemoveAll(root); err != nil {
		return err
	}
	for _, b := range bundles {
		if err := servergen.WriteWorkerd(b, b.Dir); err != nil {
			return err
		}
	}
	return nil
}

func workerdIntValue(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n == float64(int(n)) {
			return int(n), true
		}
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
	}
	return 0, false
}

func workerdPascalName(s string) string {
	var b strings.Builder
	upper := true
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			if upper && r >= 'a' && r <= 'z' {
				b.WriteRune(r - 'a' + 'A')
			} else {
				b.WriteRune(r)
			}
			upper = false
		default:
			upper = true
		}
	}
	return b.String()
}
