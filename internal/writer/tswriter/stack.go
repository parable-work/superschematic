package tswriter

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The Stack kind's declarations (docs/stack-model.md, section 4.1): each
// @stack, @server, @database and @environment class is written with its
// decorator, the argument the reader evaluates back to the declaration. A
// service handle is the service's sentinel, imported from its package, and
// a declared deployable is its class. An environment's order has no
// property: the reader numbers the classes by their place, which
// sortedTypes gives them.

// emitStackDeclarations renders the declarations def carries. A class
// takes one; the reader refuses a second, so the writer does not.
func (e *emitter) emitStackDeclarations(def *ir.TypeDef) {
	if s := def.Stack; s != nil {
		var parts []string
		if len(s.Deploy) > 0 {
			parts = append(parts, "deploy: "+e.handles(s.Deploy))
		}
		if len(s.Expose) > 0 {
			refs := make([]string, len(s.Expose))
			for i, ref := range s.Expose {
				refs[i] = e.deployableRef(fmt.Sprintf("type %s: @stack expose[%d]", def.Name, i), ref)
				if ref.App != "" && ref.Service != nil {
					// An app is exposed beside its API's handle (D78).
					refs[i] = objectLiteral([]string{"of: " + refs[i], "app: " + quote(ref.App)})
				}
			}
			parts = append(parts, "expose: ["+strings.Join(refs, ", ")+"]")
		}
		if len(s.Origins) > 0 {
			// A site and the APIs its origin serves (D91).
			origins := make([]string, 0, len(s.Origins))
			for _, origin := range s.Origins {
				if origin == nil {
					continue
				}
				members := []string{"site: " + e.handle(origin.Site)}
				if len(origin.APIs) > 0 {
					members = append(members, "apis: "+e.handles(origin.APIs))
				}
				origins = append(origins, objectLiteral(members))
			}
			parts = append(parts, "origins: ["+strings.Join(origins, ", ")+"]")
		}
		if len(s.Images) > 0 {
			// What the stack adds to its deployables' images (D144).
			images := make([]string, 0, len(s.Images))
			for i, image := range s.Images {
				if image != nil {
					images = append(images, e.imageLiteral(fmt.Sprintf("type %s: @stack images[%d]", def.Name, i), image))
				}
			}
			parts = append(parts, "images: ["+strings.Join(images, ", ")+"]")
		}
		if s.Search != nil {
			// The database that holds the environment's search index (#740).
			parts = append(parts, "search: "+e.handle(*s.Search))
		}
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("stack"), objectLiteral(parts))
	}
	if s := def.Server; s != nil {
		fmt.Fprintf(&e.body, "@%s({ serves: %s })\n", e.use("server"), e.handles(s.Serves))
	}
	if d := def.Database; d != nil {
		fmt.Fprintf(&e.body, "@%s({ hosts: %s })\n", e.use("database"), e.handles(d.Hosts))
	}
	if env := def.Environment; env != nil {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("environment"), e.environmentLiteral(def.Name, env))
	}
}

// imageLiteral renders one images element (D144): of, a job's, a worker's,
// a deriver's or an app's name beside its API's handle, as a settings
// element names one, then packages and extend.
func (e *emitter) imageLiteral(owner string, image *ir.DeployableImage) string {
	parts := []string{"of: " + e.deployableRef(owner+" of", image.Of)}
	if image.Of.Job != "" {
		parts = append(parts, "job: "+quote(image.Of.Job))
	}
	if image.Of.Worker != "" {
		parts = append(parts, "worker: "+quote(image.Of.Worker))
	}
	if image.Of.Deriver != "" {
		parts = append(parts, "deriver: "+quote(image.Of.Deriver))
	}
	if image.Of.App != "" {
		parts = append(parts, "app: "+quote(image.Of.App))
	}
	if len(image.Packages) > 0 {
		parts = append(parts, "packages: "+stringListLiteral(image.Packages))
	}
	if image.Extend != "" {
		parts = append(parts, "extend: "+quote(image.Extend))
	}
	return objectLiteral(parts)
}

// environmentLiteral renders @environment's argument: the target's values
// sit under the target's name.
func (e *emitter) environmentLiteral(name string, env *ir.EnvironmentDecl) string {
	var parts []string
	if env.Target != "" {
		parts = append(parts, "target: "+quote(env.Target))
	}
	if len(env.Values) > 0 {
		if env.Target == "" {
			e.failf("type %s: an environment's values with no target have no TypeScript form; @environment holds them under its target's name", name)
		} else {
			parts = append(parts, propertyName(env.Target)+": "+valueLiteral(env.Values))
		}
	}
	if env.Domain != "" {
		parts = append(parts, "domain: "+quote(env.Domain))
	}
	if dns := env.DNS; dns != nil {
		parts = append(parts, "dns: "+valueLiteral(map[string]any{dns.Platform: dns.Values}))
	}
	if len(env.Settings) > 0 {
		elements := make([]string, 0, len(env.Settings))
		for i, settings := range env.Settings {
			if settings != nil {
				elements = append(elements, e.settingsLiteral(fmt.Sprintf("type %s: @environment settings[%d]", name, i), settings))
			}
		}
		parts = append(parts, "settings: ["+strings.Join(elements, ", ")+"]")
	}
	if len(env.Parameters) > 0 {
		parts = append(parts, "parameters: "+stringListLiteral(env.Parameters))
	}
	return objectLiteral(parts)
}

// settingsLiteral renders one settings element: of, a job's, a worker's,
// a deriver's or an app's name beside its API's handle, platform, a job's
// schedule, timeZone, enabled and onDeploy, a worker's and a deriver's
// instances, concurrency and enabled, a deriver's models and
// dailyCostCapMicros (#651), an app's enabled, a server's externalCallers
// (#1409), env, and the platform settings in every other key.
func (e *emitter) settingsLiteral(owner string, settings *ir.DeployableSettings) string {
	parts := []string{"of: " + e.deployableRef(owner+" of", settings.Of)}
	if settings.Of.Job != "" {
		parts = append(parts, "job: "+quote(settings.Of.Job))
	}
	if settings.Of.Worker != "" {
		parts = append(parts, "worker: "+quote(settings.Of.Worker))
	}
	if settings.Of.Deriver != "" {
		parts = append(parts, "deriver: "+quote(settings.Of.Deriver))
	}
	if settings.Of.App != "" {
		parts = append(parts, "app: "+quote(settings.Of.App))
	}
	if settings.Platform != "" {
		parts = append(parts, "platform: "+quote(settings.Platform))
	}
	if settings.Schedule != "" {
		parts = append(parts, "schedule: "+quote(settings.Schedule))
	}
	if settings.TimeZone != "" {
		parts = append(parts, "timeZone: "+quote(settings.TimeZone))
	}
	if settings.Enabled != nil {
		parts = append(parts, fmt.Sprintf("enabled: %t", *settings.Enabled))
	}
	if settings.OnDeploy != nil {
		parts = append(parts, fmt.Sprintf("onDeploy: %t", *settings.OnDeploy))
	}
	if settings.Instances != nil {
		parts = append(parts, fmt.Sprintf("instances: %d", *settings.Instances))
	}
	if settings.Concurrency != nil {
		parts = append(parts, fmt.Sprintf("concurrency: %d", *settings.Concurrency))
	}
	if settings.MaxInstances != nil {
		parts = append(parts, fmt.Sprintf("maxInstances: %d", *settings.MaxInstances))
	}
	if settings.Mode != "" {
		parts = append(parts, "mode: "+quote(settings.Mode))
	}
	if settings.Idle != "" {
		parts = append(parts, "idle: "+quote(settings.Idle))
	}
	if settings.Tick != "" {
		parts = append(parts, "tick: "+quote(settings.Tick))
	}
	if len(settings.Models) > 0 {
		models := make([]string, 0, len(settings.Models))
		for _, label := range slices.Sorted(maps.Keys(settings.Models)) {
			models = append(models, propertyName(label)+": "+quote(settings.Models[label]))
		}
		parts = append(parts, "models: "+objectLiteral(models))
	}
	if settings.DailyCostCapMicros != nil {
		parts = append(parts, fmt.Sprintf("dailyCostCapMicros: %d", *settings.DailyCostCapMicros))
	}
	if len(settings.ExternalCallers) > 0 {
		callers := make([]string, len(settings.ExternalCallers))
		for i, c := range settings.ExternalCallers {
			callers[i] = e.externalCallerLiteral(c)
		}
		parts = append(parts, "externalCallers: ["+strings.Join(callers, ", ")+"]")
	}
	for _, key := range slices.Sorted(maps.Keys(settings.Values)) {
		switch key {
		case "of", "job", "worker", "deriver", "app", "platform", "env", "externalCallers", "schedule", "timeZone", "enabled", "onDeploy", "instances", "concurrency":
			e.failf("%s: a platform setting named %q has no TypeScript form; the element's own key takes it", owner, key)
			continue
		}
		parts = append(parts, propertyName(key)+": "+valueLiteral(settings.Values[key]))
	}
	if len(settings.Env) > 0 {
		env := make([]string, 0, len(settings.Env))
		for _, field := range slices.Sorted(maps.Keys(settings.Env)) {
			value := settings.Env[field]
			if value.Parameter != "" {
				env = append(env, propertyName(field)+": { parameter: "+quote(value.Parameter)+" }")
				continue
			}
			env = append(env, propertyName(field)+": "+valueLiteral(value.Value))
		}
		parts = append(parts, "env: "+objectLiteral(env))
	}
	return objectLiteral(parts)
}

// externalCallerLiteral renders a caller from outside the stack (#1409).
func (e *emitter) externalCallerLiteral(c *ir.ExternalCaller) string {
	parts := []string{"name: " + quote(c.Name)}
	if c.To != nil {
		parts = append(parts, "to: "+e.handle(*c.To))
	}
	parts = append(parts, "issuer: "+quote(c.Issuer), "subject: "+quote(c.Subject))
	if c.Audience != "" {
		parts = append(parts, "audience: "+quote(c.Audience))
	}
	if len(c.Serves) > 0 {
		parts = append(parts, "serves: "+e.handles(c.Serves))
	}
	if c.JWKSURL != "" {
		parts = append(parts, "jwksUrl: "+quote(c.JWKSURL))
	}
	if len(c.Algorithms) > 0 {
		algorithms := make([]string, len(c.Algorithms))
		for i, alg := range c.Algorithms {
			algorithms[i] = quote(alg)
		}
		parts = append(parts, "algorithms: ["+strings.Join(algorithms, ", ")+"]")
	}
	if c.SubjectClaim != "" {
		parts = append(parts, "subjectClaim: "+quote(c.SubjectClaim))
	}
	return objectLiteral(parts)
}

// handles renders a list of service handles.
func (e *emitter) handles(refs []ir.ServiceRef) string {
	out := make([]string, len(refs))
	for i, ref := range refs {
		out[i] = e.handle(ref)
	}
	return "[" + strings.Join(out, ", ") + "]"
}

// handle renders a service handle as the service's sentinel, which carries
// its kind, imported from its package as the reader resolves it.
func (e *emitter) handle(ref ir.ServiceRef) string {
	symbol := tsutil.ToClassName(ref.Name)
	e.importSymbol(naming.Active().NpmServicePackage(ref.Name), symbol)
	return symbol
}

// deployableRef renders a handle, or a declared deployable's class.
func (e *emitter) deployableRef(owner string, ref ir.DeployableRef) string {
	switch {
	case ref.Service != nil && ref.Deployable != "":
		e.failf("%s names both service %s and deployable %s", owner, ref.Service.Name, ref.Deployable)
	case ref.Service != nil:
		return e.handle(*ref.Service)
	case ref.Job != "":
		e.failf("%s names job %s of no API service; the TypeScript form writes a job beside its API's handle", owner, ref.Job)
	case ref.Worker != "":
		e.failf("%s names worker %s of no API service; the TypeScript form writes a worker beside its API's handle", owner, ref.Worker)
	case ref.Deriver != "":
		e.failf("%s names deriver %s of no API service; the TypeScript form writes a deriver beside its API's handle", owner, ref.Deriver)
	case ref.App != "":
		e.failf("%s names app %s of no API service; the TypeScript form writes an app beside its API's handle", owner, ref.App)
	case ref.Deployable != "":
		return e.ident(ref.Deployable, "deployable")
	default:
		e.failf("%s names no service and no deployable", owner)
	}
	return ""
}

// objectLiteral renders an object literal's properties on one line.
func objectLiteral(parts []string) string {
	if len(parts) == 0 {
		return "{}"
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// propertyName renders an object literal's key, quoted when it is not an
// identifier.
func propertyName(key string) string {
	if identifierPattern.MatchString(key) {
		return key
	}
	return quote(key)
}
