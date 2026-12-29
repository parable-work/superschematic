package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	ir "github.com/parable-work/superschematic/ir"
)

// pkgStack is the authoring package of the Stack kind's decorators.
const pkgStack = "@superschematic/stack"

// stackGenerator is the Stack kind's one generator: it resolves every
// environment of the stack and writes its environment.json. It is
// registered by generator.RegisterCore, with the other core generators.
const stackGenerator = "stack"

// stackKind is the core Stack kind (docs/stack-model.md, section 4.1). A
// stack names other services through their sentinels and is named by none,
// so it gets no sentinel of its own and its schema files import its
// siblings', which declares membership rather than references to their
// types. Its classes declare; they hold no fields and are no language's
// types, so the kind's one generator writes the resolved environments.
func stackKind() KindSpec {
	return KindSpec{
		Name:       string(ir.SchemaKindStack),
		StructRole: ir.RoleEmbeddedStruct,
		ForbiddenPackages: map[string]bool{
			pkgAPI: true,
			pkgDB:  true,
		},
		Pipeline:                []string{stackGenerator},
		NoSentinel:              true,
		ImportsSiblingSentinels: true,
		Verify:                  verifyStack,
		// Its servers build over every service it deploys, which reads
		// every key a build reads. What else its build reads, the checkout
		// it resolves its environments for and the other stacks its CI
		// builds, is no key of the naming file, and the build cache keys
		// a stack on both.
		NamingKeys: namingKeysBut(buildAllNamingKeys...),
	}
}

// The JSON Schemas of a service handle, as the TypeScript frontend
// evaluates a sentinel and the data forms write it, and of the place that
// takes a handle or a declared deployable's class.
const (
	stackHandleSchema = `{"type":"object","required":["name","kind"],"additionalProperties":false,"properties":{"name":{"type":"string","minLength":1},"kind":{"type":"string","minLength":1},"import":{"type":"string","minLength":1}}}`
	stackRefSchema    = `{"oneOf":[` + stackHandleSchema + `,{"type":"object","required":["class"],"additionalProperties":false,"properties":{"class":{"type":"string","minLength":1}}}]}`
	// stackExposeSchema is what `expose` lists: a handle, a declared
	// deployable's class, or an app beside its API's handle,
	// `{of: <API handle>, app: "<app class>"}` (D78).
	stackExposeSchema = `{"oneOf":[` + stackHandleSchema + `,{"type":"object","required":["class"],"additionalProperties":false,"properties":{"class":{"type":"string","minLength":1}}},{"type":"object","required":["of","app"],"additionalProperties":false,"properties":{"of":` + stackHandleSchema + `,"app":{"type":"string","minLength":1}}}]}`
	// stackOriginSchema is what `origins` lists (D91): a site's handle and
	// the handles of the APIs its origin serves, every API it calls when
	// apis is left out.
	stackOriginSchema = `{"type":"object","required":["site"],"additionalProperties":false,"properties":{"site":` + stackHandleSchema + `,"apis":{"type":"array","minItems":1,"items":` + stackHandleSchema + `}}}`
	// stackImageSchema is what `images` lists (D144): a deployable that
	// runs code, named as a settings element names one, with the packages
	// its image installs and the Dockerfile that extends it.
	stackImageSchema = `{"type":"object","required":["of"],"additionalProperties":false,"properties":{"of":` + stackRefSchema + `,` +
		`"job":{"type":"string","minLength":1},"worker":{"type":"string","minLength":1},"deriver":{"type":"string","minLength":1},"app":{"type":"string","minLength":1},` +
		`"packages":{"type":"array","minItems":1,"items":{"type":"string","minLength":1}},"extend":{"type":"string","minLength":1}}}`
	// stackMemberSchema is one member of @network: a handle, a declared
	// server class, or `{ of: <API handle>, job | worker | deriver | app }`.
	stackMemberSchema = `{"oneOf":[` + stackHandleSchema + `,{"type":"object","required":["class"],"additionalProperties":false,"properties":{"class":{"type":"string","minLength":1}}},` +
		`{"type":"object","required":["of"],"additionalProperties":false,"properties":{"of":` + stackHandleSchema + `,` +
		`"job":{"type":"string","minLength":1},"worker":{"type":"string","minLength":1},"deriver":{"type":"string","minLength":1},"app":{"type":"string","minLength":1}}}]}`
	// stackClassRefSchema matches a class reference (`{"class": "DeviceMesh"}`).
	stackClassRefSchema = `{"type":"object","required":["class"],"additionalProperties":false,"properties":{"class":{"type":"string","minLength":1}}}`
	// stackPeerEnvSchema matches `{ peer: { network: DeviceMesh, peer: "macMini", port: "imessage" } }`.
	stackPeerEnvSchema = `{"type":"object","required":["peer"],"additionalProperties":false,"properties":{"peer":{"type":"object","required":["network","peer","port"],"additionalProperties":false,"properties":{"network":` + stackClassRefSchema + `,"peer":{"type":"string","minLength":1},"port":{"type":"string","minLength":1}}}}}`
)

var (
	stackArgs = json.RawMessage(`{
		"type": "object",
		"additionalProperties": false,
		"properties": {
			"deploy": {"type": "array", "items": ` + stackHandleSchema + `},
			"expose": {"type": "array", "items": ` + stackExposeSchema + `},
			"origins": {"type": "array", "items": ` + stackOriginSchema + `},
			"images": {"type": "array", "items": ` + stackImageSchema + `},
			"search": ` + stackHandleSchema + `
		}
	}`)
	serverArgs = json.RawMessage(`{
		"type": "object",
		"required": ["serves"],
		"additionalProperties": false,
		"properties": {"serves": {"type": "array", "minItems": 1, "items": ` + stackHandleSchema + `}}
	}`)
	databaseArgs = json.RawMessage(`{
		"type": "object",
		"required": ["hosts"],
		"additionalProperties": false,
		"properties": {"hosts": {"type": "array", "minItems": 1, "items": ` + stackHandleSchema + `}}
	}`)
	networkArgs = json.RawMessage(`{
		"type": "object",
		"required": ["members"],
		"additionalProperties": false,
		"properties": {
			"members": {"type": "array", "minItems": 1, "items": ` + stackMemberSchema + `},
			"peers": {"type": "object", "additionalProperties": {
				"type": "object",
				"additionalProperties": false,
				"properties": {
					"description": {"type": "string"},
					"os": {"enum": ["macos", "linux", "windows"]},
					"ssh": {"type": "boolean"},
					"ports": {"type": "object", "additionalProperties": {
						"type": "object",
						"required": ["port", "protocol"],
						"additionalProperties": false,
						"properties": {
							"port": {"type": "integer", "minimum": 1, "maximum": 65535},
							"protocol": {"enum": ["http", "https", "tcp"]}
						}
					}},
					"calls": {"type": "array", "items": ` + stackExposeSchema + `}
				}
			}}
		}
	}`)
	// Every key of @environment's argument other than those named here
	// holds the values of the target the environment names, under the
	// target's name (`gcp: { project, region }`). A settings element's keys
	// other than of, job, worker, deriver, app, platform, env, schedule,
	// timeZone, enabled, onDeploy, instances and concurrency are the
	// platform settings. job names a job of the API of; schedule, timeZone
	// and enabled change that job's schedule (D52), and onDeploy runs it on
	// every deploy (D52, amended). worker names a worker of the API of;
	// enabled, instances and concurrency change how it runs (D53). deriver
	// names a deriver of the API of; enabled, instances and concurrency
	// change how it runs (D74), and models and dailyCostCapMicros map its
	// model labels and cap its cost (#651). app names an app of the API of;
	// enabled turns it on or off (D78). enabled beside a MemoryStore
	// handle turns the store off, which no platform then places (D75).
	environmentArgs = json.RawMessage(`{
		"type": "object",
		"additionalProperties": {"type": "object"},
		"properties": {
			"target": {"type": "string", "minLength": 1},
			"domain": {"type": "string", "minLength": 1},
			"dns": {"type": "object", "minProperties": 1, "maxProperties": 1, "additionalProperties": {"type": "object"}},
			"networks": {"type": "array", "items": {
				"type": "object",
				"required": ["of"],
				"additionalProperties": {"type": "object"},
				"properties": {
					"of": ` + stackClassRefSchema + `,
					"provider": {"type": "string", "minLength": 1},
					"enabled": {"type": "boolean"}
				}
			}},
			"parameters": {"type": "array", "items": {"type": "string", "minLength": 1}},
			"uses": {"type": "object", "additionalProperties": {
				"type": "object",
				"additionalProperties": false,
				"properties": {
					"stack": {"type": "string", "minLength": 1},
					"environment": {"type": "string", "minLength": 1},
					"services": {"type": "array", "items": ` + stackHandleSchema + `},
					"url": {"type": "string", "minLength": 1},
					"audience": {"type": "string", "minLength": 1}
				}
			}},
			"settings": {"type": "array", "items": {
				"type": "object",
				"required": ["of"],
				"properties": {
					"of": ` + stackRefSchema + `,
					"job": {"type": "string", "minLength": 1},
					"worker": {"type": "string", "minLength": 1},
					"deriver": {"type": "string", "minLength": 1},
					"app": {"type": "string", "minLength": 1},
					"instances": {"type": "integer", "minimum": 0},
					"concurrency": {"type": "integer", "minimum": 1},
					"schedule": {"type": "string", "minLength": 1},
					"timeZone": {"type": "string", "minLength": 1},
					"enabled": {"type": "boolean"},
					"onDeploy": {"type": "boolean"},
					"platform": {"type": "string", "minLength": 1},
					"dialect": {"type": "string", "minLength": 1},
					"externalCallers": {"type": "array", "items": {
						"type": "object",
						"required": ["name", "issuer", "subject"],
						"additionalProperties": false,
						"properties": {
							"name": {"type": "string", "minLength": 1},
							"to": ` + stackHandleSchema + `,
							"issuer": {"type": "string", "minLength": 1},
							"subject": {"type": "string", "minLength": 1},
							"audience": {"type": "string", "minLength": 1},
							"serves": {"type": "array", "items": ` + stackHandleSchema + `},
							"jwksUrl": {"type": "string", "minLength": 1},
							"algorithms": {"type": "array", "items": {"type": "string", "minLength": 1}},
							"subjectClaim": {"type": "string", "minLength": 1}
						}
					}},
					"env": {"type": "object", "additionalProperties": {"oneOf": [
						{"type": ["string", "number", "boolean"]},
						{"type": "object", "required": ["parameter"], "additionalProperties": false, "properties": {"parameter": {"type": "string", "minLength": 1}}},
						` + stackPeerEnvSchema + `
					]}}
				}
			}}
		}
	}`)
)

// stackDecorators returns @stack, @server, @database and @environment, from
// @superschematic/stack and only in Stack schemas. Each writes its class's
// declaration (ir.TypeDef's Stack, Server, Database or Environment), and a
// class takes one. A handle evaluates to {name, kind} and a class to a class
// reference, so Apply reads the same value from every form. Whether a class
// a declaration names is a deployable of the schema is verifyStack's, so it
// holds for the data forms too.
func stackDecorators() []DecoratorSpec {
	stack := []string{string(ir.SchemaKindStack)}
	spec := func(name string, args json.RawMessage, apply func(*ir.TypeDef, any) error) DecoratorSpec {
		return DecoratorSpec{
			Name: name, Packages: []string{pkgStack}, Target: TargetType, Kinds: stack, Args: args,
			Apply: func(n Node, args []any, _ Site) error {
				if other := stackDeclaration(n.Type); other != "" {
					return fmt.Errorf("class %s is already an @%s class; a class takes one of @stack, @server, @database, @network and @environment", n.Type.Name, other)
				}
				if len(args) != 1 {
					return fmt.Errorf("@%s takes exactly one argument", name)
				}
				return apply(n.Type, args[0])
			},
		}
	}
	return []DecoratorSpec{
		spec("stack", stackArgs, applyStack),
		spec("server", serverArgs, func(td *ir.TypeDef, arg any) error {
			var decl ir.ServerDecl
			if err := DecodeArgs([]any{arg}, &decl); err != nil {
				return err
			}
			td.Server = &decl
			return nil
		}),
		spec("database", databaseArgs, func(td *ir.TypeDef, arg any) error {
			var decl ir.DatabaseDecl
			if err := DecodeArgs([]any{arg}, &decl); err != nil {
				return err
			}
			td.Database = &decl
			return nil
		}),
		spec("network", networkArgs, applyNetwork),
		spec("environment", environmentArgs, applyEnvironment),
	}
}

// stackDeclaration names the stack declaration td already has, or "".
func stackDeclaration(td *ir.TypeDef) string {
	switch {
	case td.Stack != nil:
		return "stack"
	case td.Server != nil:
		return "server"
	case td.Database != nil:
		return "database"
	case td.Network != nil:
		return "network"
	case td.Environment != nil:
		return "environment"
	}
	return ""
}

// applyNetwork reads @network({ members, peers }).
func applyNetwork(td *ir.TypeDef, arg any) error {
	raw, ok := arg.(map[string]any)
	if !ok {
		return ArgErrorf(0, "@network takes an object")
	}
	decl := &ir.NetworkDecl{}
	if members, ok := raw["members"].([]any); ok {
		for i, v := range members {
			ref, err := networkMemberRef(v)
			if err != nil {
				return ArgErrorf(0, "@network members[%d]: %v", i, err)
			}
			decl.Members = append(decl.Members, ref)
		}
	}
	if peersMap, ok := raw["peers"].(map[string]any); ok && len(peersMap) > 0 {
		decl.Peers = map[string]*ir.NetworkPeer{}
		for _, peerName := range slices.Sorted(maps.Keys(peersMap)) {
			pObj, _ := peersMap[peerName].(map[string]any)
			peer := &ir.NetworkPeer{}
			peer.Description, _ = pObj["description"].(string)
			peer.OS, _ = pObj["os"].(string)
			peer.SSH, _ = pObj["ssh"].(bool)
			if portsMap, ok := pObj["ports"].(map[string]any); ok && len(portsMap) > 0 {
				peer.Ports = map[string]*ir.NetworkPort{}
				for _, alias := range slices.Sorted(maps.Keys(portsMap)) {
					portObj, _ := portsMap[alias].(map[string]any)
					portNum, _ := portObj["port"].(float64)
					proto, _ := portObj["protocol"].(string)
					peer.Ports[alias] = &ir.NetworkPort{Port: int(portNum), Protocol: proto}
				}
			}
			if calls, ok := pObj["calls"].([]any); ok {
				for i, v := range calls {
					ref, err := exposedRef(v)
					if err != nil {
						return ArgErrorf(0, "@network peers.%s.calls[%d]: %v", peerName, i, err)
					}
					peer.Calls = append(peer.Calls, ref)
				}
			}
			decl.Peers[peerName] = peer
		}
	}
	td.Network = decl
	return nil
}

// networkMemberRef reads a @network member: a handle, a declared deployable's
// class, or `{ of: <API handle>, job | worker | deriver | app }`.
func networkMemberRef(v any) (ir.DeployableRef, error) {
	if obj, ok := v.(map[string]any); ok {
		if _, hasOf := obj["of"]; hasOf {
			ref, err := deployableRef(obj["of"])
			if err != nil {
				return ir.DeployableRef{}, fmt.Errorf("of: %w", err)
			}
			for _, key := range []string{"job", "worker", "deriver", "app"} {
				name, _ := obj[key].(string)
				if name == "" {
					continue
				}
				if ref.Service == nil {
					return ir.DeployableRef{}, fmt.Errorf("%s %s names a %s of an API service, but of names no service; write `{ of: <API handle>, %s: %q }`", key, name, key, key, name)
				}
				switch key {
				case "job":
					ref.Job = name
				case "worker":
					ref.Worker = name
				case "deriver":
					ref.Deriver = name
				case "app":
					ref.App = name
				}
			}
			return ref, nil
		}
	}
	return deployableRef(v)
}

// applyStack reads @stack({ deploy, expose, origins, images, search }).
func applyStack(td *ir.TypeDef, arg any) error {
	var args struct {
		Deploy  []ir.ServiceRef `json:"deploy"`
		Expose  []any           `json:"expose"`
		Origins []*ir.Origin    `json:"origins"`
		Images  []any           `json:"images"`
		Search  *ir.ServiceRef  `json:"search"`
	}
	if err := DecodeArgs([]any{arg}, &args); err != nil {
		return err
	}
	decl := &ir.StackDecl{Deploy: args.Deploy, Origins: args.Origins, Search: args.Search}
	for i, v := range args.Expose {
		ref, err := exposedRef(v)
		if err != nil {
			return ArgErrorf(0, "@stack expose[%d]: %v", i, err)
		}
		decl.Expose = append(decl.Expose, ref)
	}
	for i, v := range args.Images {
		image, err := deployableImage(v)
		if err != nil {
			return ArgErrorf(0, "@stack images[%d]: %v", i, err)
		}
		decl.Images = append(decl.Images, image)
	}
	td.Stack = decl
	return nil
}

// deployableImage reads one `images` element (D144): of, with a job, a
// worker, a deriver or an app beside a handle as a settings element names
// one, and the image's packages and extend.
func deployableImage(v any) (*ir.DeployableImage, error) {
	element, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("want an object: { of, packages, extend }")
	}
	ref, err := deployableRef(element["of"])
	if err != nil {
		return nil, fmt.Errorf("of: %w", err)
	}
	image := &ir.DeployableImage{Of: ref}
	for _, key := range []string{"job", "worker", "deriver", "app"} {
		name, _ := element[key].(string)
		if name == "" {
			continue
		}
		if ref.Service == nil {
			return nil, fmt.Errorf("%s %s names a %s of the API service of names, but of names no service; write `of: <API handle>, %s: %q`", key, name, key, key, name)
		}
		switch key {
		case "job":
			image.Of.Job = name
		case "worker":
			image.Of.Worker = name
		case "deriver":
			image.Of.Deriver = name
		case "app":
			image.Of.App = name
		}
	}
	if list, ok := element["packages"].([]any); ok {
		for _, p := range list {
			name, _ := p.(string)
			image.Packages = append(image.Packages, name)
		}
	}
	image.Extend, _ = element["extend"].(string)
	return image, nil
}

// imagePackagePattern is the shape of a Debian package's name: lower-case
// letters, digits, plus, minus and period, two characters or more,
// beginning with a letter or a digit (Debian policy, section 5.6.1).
var imagePackagePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+$`)

// CheckDeployableImage checks one `images` element in every form (D144):
// it names packages or a Dockerfile to extend with; each package is a
// Debian package's name, with no version, option or shell word, named
// once; and extend is a slash-separated path under the repository root.
// Which deployable it names is resolution's to check.
func CheckDeployableImage(image *ir.DeployableImage) error {
	if len(image.Packages) == 0 && image.Extend == "" {
		return fmt.Errorf("names no packages and no Dockerfile to extend with; an image element sets packages, extend or both")
	}
	seen := map[string]bool{}
	for _, p := range image.Packages {
		switch {
		case !imagePackagePattern.MatchString(p):
			return fmt.Errorf("package %q is no Debian package name: lower-case letters, digits, +, - and ., two characters or more, with no version; what a package's name cannot say belongs in the Dockerfile `extend` names", p)
		case seen[p]:
			return fmt.Errorf("package %s is named twice", p)
		}
		seen[p] = true
	}
	if e := image.Extend; e != "" {
		if strings.HasPrefix(e, "/") || strings.Contains(e, `\`) || path.Clean(e) != e || e == ".." || strings.HasPrefix(e, "../") || e == "." {
			return fmt.Errorf("extend is %q; it is the path of a Dockerfile under the repository root, slash-separated and relative to it, as docker/shop-api.Dockerfile", e)
		}
	}
	return nil
}

// applyEnvironment reads @environment({ target, <target>: values, domain,
// dns, settings, parameters }).
func applyEnvironment(td *ir.TypeDef, arg any) error {
	args, ok := arg.(map[string]any)
	if !ok {
		return ArgErrorf(0, "@environment takes an object")
	}
	decl := &ir.EnvironmentDecl{}
	decl.Target, _ = args["target"].(string)
	for _, key := range slices.Sorted(maps.Keys(args)) {
		value := args[key]
		switch key {
		case "target":
		case "domain":
			decl.Domain, _ = value.(string)
		case "dns":
			for platform, values := range value.(map[string]any) {
				decl.DNS = &ir.DNSPlacement{Platform: platform, Values: nonEmpty(values.(map[string]any))}
			}
		case "networks":
			for i, element := range value.([]any) {
				netPlacement, err := networkPlacement(element.(map[string]any))
				if err != nil {
					return ArgErrorf(0, "@environment networks[%d]: %v", i, err)
				}
				decl.Networks = append(decl.Networks, netPlacement)
			}
		case "parameters":
			for _, p := range value.([]any) {
				decl.Parameters = append(decl.Parameters, p.(string))
			}
		case "uses":
			usesMap := value.(map[string]any)
			if len(usesMap) > 0 {
				decl.Uses = make(map[string]*ir.StackUse, len(usesMap))
			}
			for _, alias := range slices.Sorted(maps.Keys(usesMap)) {
				var u ir.StackUse
				if err := DecodeArgs([]any{usesMap[alias]}, &u); err != nil {
					return ArgErrorf(0, "@environment uses.%s: %v", alias, err)
				}
				decl.Uses[alias] = &u
			}
		case "settings":
			for i, element := range value.([]any) {
				settings, err := deployableSettings(element.(map[string]any))
				if err != nil {
					return ArgErrorf(0, "@environment settings[%d]: %v", i, err)
				}
				decl.Settings = append(decl.Settings, settings)
			}
		default:
			switch {
			case decl.Target == "":
				return ArgErrorf(0, "@environment holds values under %q but names no target; the values of a target are keyed by its name, so name the target to set them", key)
			case key != decl.Target:
				return ArgErrorf(0, "@environment holds values under %q, but its target is %s; the values of a target are keyed by its name", key, decl.Target)
			}
			decl.Values = nonEmpty(value.(map[string]any))
		}
	}
	td.Environment = decl
	return nil
}

// errRunnerSettings refuses a settings element's runner (D103). It named
// the engine's runner of a DB service whose types composed a behavior with
// @behavior (D58), and a DB type is a table, whose behaviors' timed work
// its API's @behaviorWorker runs, which a worker's element names.
var errRunnerSettings = errors.New("runner names the engine's runner of a DB service whose types composed a behavior with @behavior (D58), and a DB type is a table, whose behaviors' deadlines and changes its API's @behaviorWorker runs (D103): name that worker beside its API's handle, or remove runner")

// deployableSettings reads one settings element: of, job, worker, deriver,
// app, platform, env, a job's schedule, timeZone, enabled and onDeploy, a
// worker's and a deriver's enabled, instances and concurrency, a
// deriver's models and dailyCostCapMicros (#651), an app's enabled, a
// server's externalCallers (#1409), and the platform settings in every
// other key.
func deployableSettings(element map[string]any) (*ir.DeployableSettings, error) {
	settings := &ir.DeployableSettings{}
	var job, worker, deriver, app string
	// A worker's element takes maxInstances, mode and idle as its own
	// (D53, D145); on any other element each is the platform's setting of
	// that name, as a Cloud Run server's maxInstances is.
	isWorker := false
	if name, _ := element["worker"].(string); name != "" {
		isWorker = true
	}
	// A deriver's element takes models and dailyCostCapMicros as its own
	// (#651), as a worker's takes maxInstances.
	isDeriver := false
	if name, _ := element["deriver"].(string); name != "" {
		isDeriver = true
	}
	for _, key := range slices.Sorted(maps.Keys(element)) {
		value := element[key]
		switch key {
		case "of":
			ref, err := deployableRef(value)
			if err != nil {
				return nil, fmt.Errorf("of: %w", err)
			}
			settings.Of = ref
		case "job":
			job, _ = value.(string)
		case "worker":
			worker, _ = value.(string)
		case "runner":
			return nil, errRunnerSettings
		case "deriver":
			deriver, _ = value.(string)
		case "app":
			app, _ = value.(string)
		case "instances":
			n, _ := value.(float64)
			instances := int(n)
			settings.Instances = &instances
		case "concurrency":
			n, _ := value.(float64)
			concurrency := int(n)
			settings.Concurrency = &concurrency
		case "schedule":
			settings.Schedule, _ = value.(string)
		case "timeZone":
			settings.TimeZone, _ = value.(string)
		case "enabled":
			enabled, _ := value.(bool)
			settings.Enabled = &enabled
		case "onDeploy":
			onDeploy, _ := value.(bool)
			settings.OnDeploy = &onDeploy
		case "platform":
			settings.Platform, _ = value.(string)
		case "dialect":
			settings.Dialect, _ = value.(string)
		case "externalCallers":
			for i, item := range value.([]any) {
				var caller ir.ExternalCaller
				if err := DecodeArgs([]any{item}, &caller); err != nil {
					return nil, fmt.Errorf("externalCallers[%d]: %w", i, err)
				}
				settings.ExternalCallers = append(settings.ExternalCallers, &caller)
			}
		case "env":
			for _, field := range slices.Sorted(maps.Keys(value.(map[string]any))) {
				if settings.Env == nil {
					settings.Env = map[string]ir.EnvValue{}
				}
				v := value.(map[string]any)[field]
				if obj, ok := v.(map[string]any); ok {
					if param, ok := obj["parameter"].(string); ok {
						settings.Env[field] = ir.EnvValue{Parameter: param}
						continue
					}
					if peerObj, ok := obj["peer"].(map[string]any); ok {
						netClass, err := DecodeClassRef(peerObj["network"])
						if err != nil {
							return nil, fmt.Errorf("env.%s.peer.network: %w", field, err)
						}
						peerName, _ := peerObj["peer"].(string)
						portAlias, _ := peerObj["port"].(string)
						settings.Env[field] = ir.EnvValue{Peer: &ir.PeerRef{
							Network: netClass,
							Peer:    peerName,
							Port:    portAlias,
						}}
						continue
					}
				}
				settings.Env[field] = ir.EnvValue{Value: v}
			}
		default:
			if isDeriver {
				switch key {
				case "models":
					models, err := deriverModels(value)
					if err != nil {
						return nil, err
					}
					settings.Models = models
					continue
				case "dailyCostCapMicros":
					n, ok := value.(float64)
					if !ok || n != math.Trunc(n) || n < 1 || n > math.MaxInt64/2 {
						return nil, fmt.Errorf("dailyCostCapMicros is %v; it is a whole number of micros, one or more", value)
					}
					capMicros := int64(n)
					settings.DailyCostCapMicros = &capMicros
					continue
				}
			}
			if isWorker {
				switch key {
				case "maxInstances":
					n, ok := value.(float64)
					if !ok || n != float64(int(n)) {
						return nil, fmt.Errorf("maxInstances is %v; it is a whole number, one or more", value)
					}
					maxInstances := int(n)
					settings.MaxInstances = &maxInstances
					continue
				case "mode":
					mode, ok := value.(string)
					if !ok {
						return nil, fmt.Errorf("mode is %v; it is %q or %q", value, ir.WorkerModePool, ir.WorkerModeDrain)
					}
					settings.Mode = mode
					continue
				case "idle":
					idle, ok := value.(string)
					if !ok {
						return nil, fmt.Errorf("idle is %v; it is a duration such as \"30s\"", value)
					}
					settings.Idle = idle
					continue
				case "tick":
					tick, ok := value.(string)
					if !ok {
						return nil, fmt.Errorf("tick is %v; it is a duration of whole minutes up to 1h, such as \"5m\" or \"15m\"", value)
					}
					settings.Tick = tick
					continue
				}
			}
			if settings.Values == nil {
				settings.Values = map[string]any{}
			}
			settings.Values[key] = value
		}
	}
	if job != "" {
		if settings.Of.Service == nil {
			return nil, fmt.Errorf("job %s names a job of the API service of names, but of names no service; write `of: <API handle>, job: %q`", job, job)
		}
		settings.Of.Job = job
	}
	if worker != "" {
		if settings.Of.Service == nil {
			return nil, fmt.Errorf("worker %s names a worker of the API service of names, but of names no service; write `of: <API handle>, worker: %q`", worker, worker)
		}
		settings.Of.Worker = worker
	}
	if deriver != "" {
		if settings.Of.Service == nil {
			return nil, fmt.Errorf("deriver %s names a deriver of the API service of names, but of names no service; write `of: <API handle>, deriver: %q`", deriver, deriver)
		}
		settings.Of.Deriver = deriver
	}
	if app != "" {
		if settings.Of.Service == nil {
			return nil, fmt.Errorf("app %s names an app of the API service of names, but of names no service; write `of: <API handle>, app: %q`", app, app)
		}
		settings.Of.App = app
	}
	return settings, nil
}

// deriverModels reads a deriver's models setting (#651): an object of
// model labels, each to a provider's model, a string of 1 to
// ir.MaxDeriverModelLength characters.
func deriverModels(value any) (map[string]string, error) {
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("models is %v; it maps each model label to a provider's model, `models: { standard: \"<model>\" }`", value)
	}
	models := map[string]string{}
	for _, label := range slices.Sorted(maps.Keys(obj)) {
		model, ok := obj[label].(string)
		if !ok || model == "" || utf8.RuneCountInString(model) > ir.MaxDeriverModelLength {
			return nil, fmt.Errorf("models.%s is %#v; it is a provider's model, a string of 1 to %d characters", label, obj[label], ir.MaxDeriverModelLength)
		}
		models[label] = model
	}
	return models, nil
}

// exposedRef reads an `expose` entry: an app beside its API's handle,
// {of, app} (D78), or what deployableRef reads.
func exposedRef(v any) (ir.DeployableRef, error) {
	if obj, ok := v.(map[string]any); ok {
		if app, ok := obj["app"].(string); ok {
			ref, err := deployableRef(obj["of"])
			if err != nil || ref.Service == nil {
				return ir.DeployableRef{}, fmt.Errorf("app %s names an app of the API service of names, but of names no service; write `{ of: <API handle>, app: %q }`", app, app)
			}
			ref.App = app
			return ref, nil
		}
	}
	return deployableRef(v)
}

// deployableRef reads a handle, {name, kind}, or a declared deployable's
// class, {"class": name}.
func deployableRef(v any) (ir.DeployableRef, error) {
	if ref, ok := ir.AsClassRef(v); ok {
		return ir.DeployableRef{Deployable: ref.Class}, nil
	}
	var handle ir.ServiceRef
	if err := DecodeArgs([]any{v}, &handle); err != nil || handle.Name == "" || handle.Kind == "" {
		return ir.DeployableRef{}, fmt.Errorf("want a service handle or a declared deployable's class")
	}
	return ir.DeployableRef{Service: &handle}, nil
}

// networkPlacement reads one element of @environment's `networks`:
// `{ of: DeviceMesh, provider: "tailscale", enabled?: boolean, <provider>?: {...} }`.
func networkPlacement(element map[string]any) (*ir.NetworkPlacement, error) {
	netClass, err := DecodeClassRef(element["of"])
	if err != nil {
		return nil, fmt.Errorf("of: %w", err)
	}
	placement := &ir.NetworkPlacement{Of: netClass}
	placement.Provider, _ = element["provider"].(string)
	if enabled, ok := element["enabled"].(bool); ok {
		placement.Enabled = &enabled
	}
	var valuesKey string
	for _, key := range slices.Sorted(maps.Keys(element)) {
		switch key {
		case "of", "provider", "enabled":
			continue
		}
		if valuesKey != "" {
			return nil, fmt.Errorf("holds provider values under both %q and %q; a network entry takes one provider's values", valuesKey, key)
		}
		if placement.Provider != "" && key != placement.Provider {
			return nil, fmt.Errorf("holds values under %q, but its provider is %s; the values of a network provider are keyed by its name", key, placement.Provider)
		}
		valuesKey = key
		vals, _ := element[key].(map[string]any)
		placement.Values = nonEmpty(vals)
		if placement.Provider == "" {
			// When extending an environment and overriding values without repeating provider,
			// preserve the provider key so resolution can check it matches the inherited provider.
			placement.Provider = key
		}
	}
	return placement, nil
}

// nonEmpty returns m, or nil when it is empty, as the data forms leave out
// an empty object.
func nonEmpty(m map[string]any) map[string]any {
	if len(m) == 0 {
		return nil
	}
	return m
}

// verifyStack is the Stack kind's verification (docs/stack-model.md,
// section 4.1), in every form: the schema declares one @stack class, every
// class declares exactly one of @stack, @server, @database and
// @environment and holds no fields, only an @environment class extends
// another and then another @environment class, every class a declaration
// names is an @server or @database class of the schema, and no two
// environments share an order. Resolution checks the handles against the
// services they name.
func verifyStack(schema *ir.Schema, r VerifyReporter) {
	names := slices.Sorted(maps.Keys(schema.Types))
	var stacks []string
	// ordered holds the environment that took each order first, by name.
	// The TypeScript reader numbers the classes, so only a data form
	// writes two alike.
	ordered := map[int]string{}
	for _, name := range names {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		declared := []string{}
		for _, d := range []struct {
			name string
			set  bool
		}{
			{"stack", td.Stack != nil}, {"server", td.Server != nil},
			{"database", td.Database != nil}, {"network", td.Network != nil},
			{"environment", td.Environment != nil},
		} {
			if d.set {
				declared = append(declared, "@"+d.name)
			}
		}
		switch len(declared) {
		case 0:
			r.Errorf(td.Owner, "class %s declares nothing; every class of a Stack schema is a @stack, @server, @database, @network or @environment class", name)
			continue
		case 1:
		default:
			r.Errorf(td.Owner, "class %s is %s; a class takes one of them", name, strings.Join(declared, " and "))
			continue
		}
		if len(td.Fields) > 0 {
			r.Errorf(td.Owner, "class %s has fields; the classes of a Stack schema declare, and hold no fields", name)
		}
		if td.Stack != nil {
			stacks = append(stacks, name)
		}
		if td.Extends != "" {
			parent := schema.Types[td.Extends]
			switch {
			case td.Environment == nil:
				r.Errorf(td.Owner, "%s class %s extends %s; only an @environment class extends, another @environment class", declared[0], name, td.Extends)
			case parent == nil || parent.Environment == nil:
				r.Errorf(td.Owner, "@environment class %s extends %s, which is not an @environment class of this schema", name, td.Extends)
			}
		}
		checkRef := func(where string, ref ir.DeployableRef) {
			switch {
			case ref.Service != nil && ref.Deployable != "":
				r.Errorf(td.Owner, "%s names both service %s and deployable %s", where, ref.Service.Name, ref.Deployable)
			case ref.Service == nil && ref.Deployable == "":
				r.Errorf(td.Owner, "%s names no service and no deployable", where)
			case ref.Deployable != "":
				if d := schema.Types[ref.Deployable]; d == nil || (d.Server == nil && d.Database == nil) {
					r.Errorf(td.Owner, "%s names class %s, which is not an @server or @database class of this schema", where, ref.Deployable)
				}
				if ref.Job != "" {
					r.Errorf(td.Owner, "%s names job %s of deployable %s; a job belongs to an API service, so name the API's handle", where, ref.Job, ref.Deployable)
				}
				if ref.Worker != "" {
					r.Errorf(td.Owner, "%s names worker %s of deployable %s; a worker belongs to an API service, so name the API's handle", where, ref.Worker, ref.Deployable)
				}
				if ref.Deriver != "" {
					r.Errorf(td.Owner, "%s names deriver %s of deployable %s; a deriver belongs to an API service, so name the API's handle", where, ref.Deriver, ref.Deployable)
				}
				if ref.App != "" {
					r.Errorf(td.Owner, "%s names app %s of deployable %s; an app belongs to an API service, so name the API's handle", where, ref.App, ref.Deployable)
				}
			}
			if ref.Job != "" && ref.Worker != "" {
				r.Errorf(td.Owner, "%s names both job %s and worker %s; an element names one", where, ref.Job, ref.Worker)
			}
			if ref.Deriver != "" && (ref.Job != "" || ref.Worker != "") {
				r.Errorf(td.Owner, "%s names deriver %s and a job or a worker; an element names one", where, ref.Deriver)
			}
			if ref.App != "" && (ref.Job != "" || ref.Worker != "" || ref.Deriver != "") {
				r.Errorf(td.Owner, "%s names app %s and a job, a worker or a deriver; an element names one", where, ref.App)
			}
		}
		if td.Stack != nil {
			for i, ref := range td.Stack.Expose {
				where := fmt.Sprintf("@stack class %s expose[%d]", name, i)
				checkRef(where, ref)
				if ref.Job != "" {
					r.Errorf(td.Owner, "%s names job %s; only a server is exposed", where, ref.Job)
				}
				if ref.Worker != "" {
					r.Errorf(td.Owner, "%s names worker %s; only a server is exposed", where, ref.Worker)
				}
				if ref.Deriver != "" {
					r.Errorf(td.Owner, "%s names deriver %s; only a server is exposed", where, ref.Deriver)
				}
			}
			for i, image := range td.Stack.Images {
				if image == nil {
					continue
				}
				where := fmt.Sprintf("@stack class %s images[%d]", name, i)
				checkRef(where+" of", image.Of)
				if err := CheckDeployableImage(image); err != nil {
					r.Errorf(td.Owner, "%s %v", where, err)
				}
			}
		}
		if td.Network != nil {
			checkNetworkDecl(name, td.Owner, td.Network, checkRef, r)
		}
		if td.Environment != nil {
			for i, net := range td.Environment.Networks {
				if net == nil {
					continue
				}
				where := fmt.Sprintf("@environment class %s networks[%d]", name, i)
				if net.Of == "" {
					r.Errorf(td.Owner, "%s names no @network class", where)
				} else if target := schema.Types[net.Of]; target == nil || target.Network == nil {
					r.Errorf(td.Owner, "%s names class %s, which is not an @network class of this schema", where, net.Of)
				}
			}
			for i, settings := range td.Environment.Settings {
				if settings != nil {
					where := fmt.Sprintf("@environment class %s settings[%d]", name, i)
					checkRef(where+" of", settings.Of)
					checkJobSettings(where, td.Owner, settings, r)
					checkWorkerSettings(where, td.Owner, settings, r)
					checkExternalCallerSettings(where, td.Owner, settings, r)
					for _, field := range slices.Sorted(maps.Keys(settings.Env)) {
						ev := settings.Env[field]
						if ev.Peer == nil {
							continue
						}
						if ev.Peer.Network == "" {
							r.Errorf(td.Owner, "%s env.%s peer names no @network class", where, field)
						} else if target := schema.Types[ev.Peer.Network]; target == nil || target.Network == nil {
							r.Errorf(td.Owner, "%s env.%s peer names class %s, which is not an @network class of this schema", where, field, ev.Peer.Network)
						}
						if ev.Peer.Peer == "" {
							r.Errorf(td.Owner, "%s env.%s peer names no peer", where, field)
						}
						if ev.Peer.Port == "" {
							r.Errorf(td.Owner, "%s env.%s peer names no port", where, field)
						}
					}
				}
			}
			switch order := td.Environment.Order; {
			case order < 0:
				r.Errorf(td.Owner, "@environment class %s has order %d; an order counts from 1, and an environment without one leaves it out", name, order)
			case order == 0:
			case ordered[order] != "":
				r.Errorf(td.Owner, "@environment classes %s and %s both have order %d; each environment takes its own place in the order", ordered[order], name, order)
			default:
				ordered[order] = name
			}
		}
	}
	switch len(stacks) {
	case 0:
		r.Errorf("", "Stack schema %s declares no @stack class; one class names the stack", schema.Name)
	case 1:
	default:
		r.Errorf("", "Stack schema %s declares @stack on %s; a schema declares one stack", schema.Name, strings.Join(stacks, " and "))
	}
}

// checkJobSettings checks a settings element's job settings (D52): only an
// element whose of names a job sets a schedule, a time zone, enabled or
// onDeploy, a schedule is a five-field cron and a time zone an IANA one.
// Whether the API declares the job is resolution's to check.
func checkJobSettings(where, owner string, settings *ir.DeployableSettings, r VerifyReporter) {
	if settings.Of.Job == "" {
		var keys []string
		if settings.Schedule != "" {
			keys = append(keys, "schedule")
		}
		if settings.TimeZone != "" {
			keys = append(keys, "timeZone")
		}
		// A worker, a deriver, an app and a memory store take enabled too
		// (D53, D74, D78, D75).
		memoryStore := settings.Of.Service != nil && settings.Of.Service.Kind == ir.SchemaKindMemoryStore
		if settings.Enabled != nil && settings.Of.Worker == "" && settings.Of.Deriver == "" && settings.Of.App == "" && !memoryStore {
			keys = append(keys, "enabled")
		}
		if settings.OnDeploy != nil {
			keys = append(keys, "onDeploy")
		}
		if len(keys) > 0 {
			r.Errorf(owner, "%s sets %s, which only a job takes; name the job beside its API's handle, `of: <API handle>, job: \"<job class>\"`", where, strings.Join(keys, " and "))
		}
		return
	}
	if settings.Schedule != "" {
		if err := CheckSchedule(settings.Schedule); err != nil {
			r.Errorf(owner, "%s schedule: %v", where, err)
		}
	}
	if settings.TimeZone != "" {
		if err := CheckTimeZone(settings.TimeZone); err != nil {
			r.Errorf(owner, "%s timeZone: %v", where, err)
		}
	}
}

// checkExternalCallerSettings checks the callers from outside the stack a
// settings element declares (#1409): only an element of a server, an API's
// handle or a declared server's class, takes them.
func checkExternalCallerSettings(where, owner string, settings *ir.DeployableSettings, r VerifyReporter) {
	if len(settings.ExternalCallers) == 0 {
		return
	}
	of := settings.Of
	if of.Job != "" || of.Worker != "" || of.Deriver != "" || of.App != "" || (of.Service != nil && of.Service.Kind != ir.SchemaKindAPI) {
		r.Errorf(owner, "%s sets externalCallers, which only a server takes; set them on the API's handle alone, `of: <API handle>`", where)
		return
	}
	if err := CheckExternalCallers(settings.ExternalCallers); err != nil {
		r.Errorf(owner, "%s %v", where, err)
	}
}

// checkWorkerSettings checks a settings element's worker settings (D53):
// only an element whose of names a worker or a deriver sets instances or
// concurrency, instances are zero or more and a concurrency one or more.
// A deriver's instances are zero or one (D74). Whether the API declares
// the worker or the deriver is resolution's to check.
func checkWorkerSettings(where, owner string, settings *ir.DeployableSettings, r VerifyReporter) {
	if deriver := settings.Of.Deriver; deriver != "" {
		if settings.Schedule != "" || settings.TimeZone != "" {
			r.Errorf(owner, "%s sets a schedule or a time zone on deriver %s, which runs until it is stopped; only a job takes them", where, deriver)
		}
		if settings.Instances != nil && (*settings.Instances < 0 || *settings.Instances > 1) {
			r.Errorf(owner, "%s instances is %d; a deriver runs zero instances or one", where, *settings.Instances)
		}
		if settings.Concurrency != nil && *settings.Concurrency < 1 {
			r.Errorf(owner, "%s concurrency is %d; it is one or more", where, *settings.Concurrency)
		}
		for _, label := range slices.Sorted(maps.Keys(settings.Models)) {
			if model := settings.Models[label]; label == "" || model == "" || utf8.RuneCountInString(model) > ir.MaxDeriverModelLength {
				r.Errorf(owner, "%s models.%s is %q; a model label maps to a provider's model, a string of 1 to %d characters", where, label, model, ir.MaxDeriverModelLength)
			}
		}
		if settings.DailyCostCapMicros != nil && *settings.DailyCostCapMicros < 1 {
			r.Errorf(owner, "%s dailyCostCapMicros is %d; it is one or more", where, *settings.DailyCostCapMicros)
		}
		return
	}
	if settings.Models != nil || settings.DailyCostCapMicros != nil {
		r.Errorf(owner, "%s sets models or dailyCostCapMicros, which only a deriver takes; name the deriver beside its API's handle, `of: <API handle>, deriver: \"<deriver class>\"`", where)
	}
	if settings.Of.Worker == "" {
		var keys []string
		if settings.Instances != nil {
			keys = append(keys, "instances")
		}
		if settings.Concurrency != nil {
			keys = append(keys, "concurrency")
		}
		if settings.Mode != "" {
			keys = append(keys, "mode")
		}
		if settings.Idle != "" {
			keys = append(keys, "idle")
		}
		if settings.Tick != "" {
			keys = append(keys, "tick")
		}
		if len(keys) > 0 {
			r.Errorf(owner, "%s sets %s, which only a worker or a deriver takes; name the worker beside its API's handle, `of: <API handle>, worker: \"<worker class>\"`, or the deriver, `of: <API handle>, deriver: \"<deriver class>\"`", where, strings.Join(keys, " and "))
		}
		return
	}
	if settings.Schedule != "" || settings.TimeZone != "" {
		r.Errorf(owner, "%s sets a schedule or a time zone on worker %s, which runs until it is stopped; only a job takes them", where, settings.Of.Worker)
	}
	if settings.Instances != nil && *settings.Instances < 0 {
		r.Errorf(owner, "%s instances is %d; it is zero or more", where, *settings.Instances)
	}
	if settings.Concurrency != nil && *settings.Concurrency < 1 {
		r.Errorf(owner, "%s concurrency is %d; it is one or more", where, *settings.Concurrency)
	}
	if err := CheckWorkerMode(settings.Mode, settings.Idle); err != nil {
		r.Errorf(owner, "%s %v", where, err)
	}
	if err := CheckWorkerTick(settings.Tick); err != nil {
		r.Errorf(owner, "%s %v", where, err)
	}
}

// CheckWorkerMode checks a worker's mode and idle settings in every form
// (D145): a mode of pool or drain, and an idle of whole seconds, which
// only drain mode reads.
func CheckWorkerMode(mode, idle string) error {
	switch mode {
	case "", ir.WorkerModePool, ir.WorkerModeDrain:
	default:
		return fmt.Errorf("mode is %q; it is %q, a worker whose instances keep running, or %q, one that runs as a job that empties its queue and exits", mode, ir.WorkerModePool, ir.WorkerModeDrain)
	}
	if idle != "" {
		if _, err := TimeoutSeconds(idle); err != nil {
			return fmt.Errorf("idle: %w", err)
		}
	}
	return nil
}

// CheckWorkerTick checks a worker's fallback tick duration in every form:
// empty, or a duration of evenly spaced whole minutes up to an hour
// (1m, 2m, 3m, 4m, 5m, 6m, 10m, 12m, 15m, 20m, 30m or 1h).
func CheckWorkerTick(tick string) error {
	if tick == "" {
		return nil
	}
	_, _, err := WorkerTick(tick)
	return err
}

// WorkerTick parses a worker's fallback tick duration into its length in
// seconds and the evenly spaced five-field UTC cron schedule that runs it.
func WorkerTick(tick string) (int, string, error) {
	d, err := time.ParseDuration(tick)
	if err != nil || d <= 0 {
		return 0, "", fmt.Errorf("tick is %q; it is a duration of whole minutes, or 1h, such as \"5m\" or \"15m\"", tick)
	}
	maxTick := time.Duration(ir.MaxWorkerTickSeconds) * time.Second
	if d > maxTick {
		return 0, "", fmt.Errorf("tick is %q, and a worker's tick is an hour at most: the tick bounds how late a retry, a delayed message or one whose wake was lost runs; give it a tick of 1h or less", tick)
	}
	if d%time.Minute == 0 {
		seconds := int(d / time.Second)
		if _, cron, err := WorkerTickCron(seconds); err == nil {
			return seconds, cron, nil
		}
	}
	return 0, "", fmt.Errorf("tick is %q; a fallback schedule runs evenly spaced firings, so tick is 1m, 2m, 3m, 4m, 5m, 6m, 10m, 12m, 15m, 20m, 30m or 1h", tick)
}

// WorkerTickCron converts a worker's fallback tick in seconds to its short
// duration label ("1m", "15m", "1h") and five-field UTC cron expression.
func WorkerTickCron(seconds int) (string, string, error) {
	if seconds <= 0 || seconds > ir.MaxWorkerTickSeconds || seconds%60 != 0 {
		return "", "", fmt.Errorf("tick is %ds; a fallback schedule runs evenly spaced firings of 1m, 2m, 3m, 4m, 5m, 6m, 10m, 12m, 15m, 20m, 30m or 1h", seconds)
	}
	minutes := seconds / 60
	switch {
	case minutes == 1:
		return "1m", "* * * * *", nil
	case minutes < 60 && 60%minutes == 0:
		return fmt.Sprintf("%dm", minutes), fmt.Sprintf("*/%d * * * *", minutes), nil
	case minutes == 60:
		return "1h", "0 * * * *", nil
	}
	return "", "", fmt.Errorf("tick is %dm; a fallback schedule runs evenly spaced firings of 1m, 2m, 3m, 4m, 5m, 6m, 10m, 12m, 15m, 20m, 30m or 1h", minutes)
}

var (
	networkPeerNamePattern  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,31}$`)
	networkPortAliasPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,31}$`)
)

// checkNetworkDecl validates an @network class declaration in every form (TS, JSON, YAML).
func checkNetworkDecl(name, owner string, decl *ir.NetworkDecl, checkRef func(string, ir.DeployableRef), r VerifyReporter) {
	if len(decl.Members) == 0 {
		r.Errorf(owner, "@network class %s has no members; list at least one deployable in members", name)
	}
	for i, member := range decl.Members {
		checkRef(fmt.Sprintf("@network class %s members[%d]", name, i), member)
	}
	for _, peerName := range slices.Sorted(maps.Keys(decl.Peers)) {
		if !networkPeerNamePattern.MatchString(peerName) {
			r.Errorf(owner, "@network class %s peer %q must match ^[A-Za-z][A-Za-z0-9_-]{0,31}$ (letters, digits, hyphens and underscores, starting with a letter)", name, peerName)
		}
		peer := decl.Peers[peerName]
		if peer == nil {
			continue
		}
		switch peer.OS {
		case "", "macos", "linux", "windows":
		default:
			r.Errorf(owner, "@network class %s peer %s has os %q (want macos, linux or windows)", name, peerName, peer.OS)
		}
		for _, alias := range slices.Sorted(maps.Keys(peer.Ports)) {
			if !networkPortAliasPattern.MatchString(alias) {
				r.Errorf(owner, "@network class %s peer %s port alias %q must match ^[A-Za-z][A-Za-z0-9_-]{0,31}$", name, peerName, alias)
			}
			port := peer.Ports[alias]
			if port == nil {
				continue
			}
			if port.Port < 1 || port.Port > 65535 {
				r.Errorf(owner, "@network class %s peer %s port %s has port %d (want 1..65535)", name, peerName, alias, port.Port)
			}
			switch port.Protocol {
			case ir.NetworkProtocolHTTP, ir.NetworkProtocolHTTPS, ir.NetworkProtocolTCP:
			default:
				r.Errorf(owner, "@network class %s peer %s port %s has protocol %q (want http, https or tcp)", name, peerName, alias, port.Protocol)
			}
		}
		for i, called := range peer.Calls {
			where := fmt.Sprintf("@network class %s peer %s calls[%d]", name, peerName, i)
			checkRef(where, called)
			if called.Job != "" || called.Worker != "" || called.Deriver != "" {
				r.Errorf(owner, "%s names a job, worker or deriver; a peer may only call a server or an app", where)
			}
		}
	}
}
