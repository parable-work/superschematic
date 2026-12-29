package stack

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// edge is one edge while it is resolved.
type edge struct {
	res       *ir.Edge
	connector registry.ConnectorSpec
	from, to  *deployable
}

// field is one config field of a server.
type field struct {
	name      string
	declaring string
	required  bool
	secret    bool
	def       *string
	// service is the first served service whose config has the field.
	service string
}

// DerivedField returns the name of the config field an edge of kind to
// service fills under the core's rule: the service's name in upper snake
// case, suffixed `_DATABASE` for a sql edge, `_SERVICE` for an http edge
// `_BUCKET` for a bucket edge and `_MEMORY_STORE` for a memoryStore edge
// (`SHOP_DB_DATABASE`, `SHOP_API_SERVICE`, `SHOP_MEDIA_BUCKET`,
// `SHOP_CACHE_MEMORY_STORE`). Input.FieldNames replaces the rule with the naming
// file's (section 3.4).
func DerivedField(kind ir.EdgeKind, service string) string {
	return ir.DerivedFieldNames{}.Field(kind, service)
}

// databaseOf returns the DB service an API service connects to: its
// `authDb`, or its one DB-kind dependency, as resolveUpstreamAuth in
// internal/generator/dispatch.go reads it (section 3.3).
func (r *resolver) databaseOf(svc *Service) (string, bool) {
	if svc.AuthDB != nil {
		db, ok := r.services[svc.AuthDB.Name]
		return svc.AuthDB.Name, ok && db.Kind == ir.SchemaKindDB && svc.AuthDB.Kind == db.Kind
	}
	var dbs []string
	for _, dep := range svc.Dependencies {
		if db, ok := r.services[dep.Name]; ok && dep.Kind == ir.SchemaKindDB && db.Kind == ir.SchemaKindDB {
			dbs = append(dbs, dep.Name)
		}
	}
	switch len(dbs) {
	case 0:
		return "", false
	case 1:
		return dbs[0], true
	}
	r.fail(CodeAmbiguousDatabase, "service %s depends on DB services %s and sets no authDb to name its database", svc.Name, strings.Join(dbs, ", "))
	return "", false
}

// deriveEdges finds every edge: a sql edge from each server to the
// database of each API it serves, an http edge from each server to the
// server of each API it calls, a bucket edge from each server to each
// bucket an API it serves lists (D54), and a memoryStore edge from each to
// each memory store an API it serves uses (D75). A job takes its API's
// edges, from itself (D52). Each finds the connector between the two
// platforms.
func (r *resolver) deriveEdges() {
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		if d.res.Kind == ir.DeployableSite {
			r.deriveSiteEdges(d)
			continue
		}
		if !d.res.Kind.RunsCode() {
			continue
		}
		for _, served := range d.res.Services {
			if d.res.Kind == ir.DeployableServer {
				if apiSvc := r.services[served.Name]; apiSvc != nil && apiSvc.Subscribable {
					d.res.Subscribable = true
					if apiSvc.MaxSubscriptionLifetimeSeconds > d.res.MaxSubscriptionLifetimeSeconds {
						d.res.MaxSubscriptionLifetimeSeconds = apiSvc.MaxSubscriptionLifetimeSeconds
					}
				}
			}
			if db, ok := r.databaseOf(r.services[served.Name]); ok {
				r.addEdge(ir.EdgeSQL, d, db)
				if r.services[db] != nil && r.services[db].Rules {
					d.res.Rules = true
				}
				if r.services[db] != nil && r.services[db].VersionGraph {
					d.res.VersionGraph = true
				}
				if r.services[db] != nil && r.services[db].FormulaSources {
					d.res.Formulas = true
				}
				// A server or worker whose API connects to a source database
				// reads or writes the stack's search database (#740); addEdge
				// deduplicates when the search database is already db.
				if r.stack.Search != nil && (d.res.Kind == ir.DeployableServer || d.res.Kind == ir.DeployableWorker) && r.services[db] != nil && r.services[db].SearchEnvironment {
					r.addEdge(ir.EdgeSQL, d, r.stack.Search.Name)
				}
			}
		}
		for _, callee := range d.res.Calls {
			r.addEdge(ir.EdgeHTTP, d, callee.Name)
		}
		for _, bucket := range d.res.Buckets {
			r.addEdge(ir.EdgeBucket, d, bucket.Name)
		}
		for _, store := range d.res.MemoryStores {
			r.addEdge(ir.EdgeMemoryStore, d, store.Name)
		}
	}
}

// deriveSiteEdges gives a site a site edge to the server of each API it
// calls, which must be exposed: the browser reaches the API at its public
// address (D55). An API the site serves on its own origin (D91) needs no
// exposure when its server is on the site's provider, whose site platform
// reaches it; on another provider the site's origin forwards to its public
// address, so it must be exposed.
func (r *resolver) deriveSiteEdges(d *deployable) {
	for _, callee := range d.res.Calls {
		if _, ext := r.externalServices[callee.Name]; ext {
			r.addEdge(ir.EdgeSite, d, callee.Name)
			continue
		}
		server, ok := r.deployables[r.byService[callee.Name]]
		if !ok {
			continue // collectMembers reported it
		}
		origin := d.res.Site.OriginAPI(callee.Name) != nil
		if origin && server.platform.Provider == d.platform.Provider {
			r.addEdge(ir.EdgeSite, d, callee.Name)
			continue
		}
		if origin && !server.res.Exposed {
			r.fail(CodeCrossProviderUnexposed, "site %s on %s (%s) serves %s on its origin, whose server %s on %s (%s) the stack does not expose; the origin forwards to a server of another provider only at its public address, so add %s to @stack's expose",
				d.res.Name, d.platform.Name, d.platform.Provider, callee.Name, server.res.Name, server.platform.Name, server.platform.Provider, callee.Name)
			continue
		}
		if !server.res.Exposed {
			r.fail(CodeSiteCallsUnexposed, "site %s calls %s, whose server %s the stack does not expose; a browser reaches only an exposed API, so add %s to @stack's expose", d.res.Name, callee.Name, server.res.Name, callee.Name)
			continue
		}
		if server.res.PublicAddress == nil {
			r.fail(CodeLowering, "site %s calls %s, and platform %s gives its server %s no public address to reach it at", d.res.Name, callee.Name, server.platform.Name, server.res.Name)
			continue
		}
		r.addEdge(ir.EdgeSite, d, callee.Name)
	}
	if d.res.PublicAddress == nil {
		r.fail(CodeLowering, "platform %s gives site %s no public address, which the CORS field of each API it calls lists", d.platform.Name, d.res.Name)
	}
}

func (r *resolver) fieldNamesFor(d *deployable) ir.DerivedFieldNames {
	if d != nil {
		for _, served := range d.res.Services {
			if svc := r.services[served.Name]; svc != nil && svc.FieldNames != nil {
				return *svc.FieldNames
			}
		}
	}
	return r.in.FieldNames
}

func (r *resolver) addEdge(kind ir.EdgeKind, from *deployable, service string) {
	id := ir.EdgeID(kind, from.res.Name, service)
	if _, dup := r.edges[id]; dup {
		return
	}
	// to is nil for an external cross-stack service binding (`@environment({ uses })`).
	if ext, isExt := r.externalServices[service]; isExt && (kind == ir.EdgeHTTP || kind == ir.EdgeSite) {
		ref := ext.ref
		if ref.Kind == "" {
			ref.Kind = ir.SchemaKindAPI
		}
		if svc := r.services[service]; svc != nil {
			ref = ir.ServiceRef{Name: svc.Name, Kind: svc.Kind, Import: svc.Import}
		}
		e := &edge{
			res: &ir.Edge{
				ID:        id,
				Kind:      kind,
				From:      from.res.Name,
				To:        "external:" + ext.alias + ":" + service,
				Service:   ref,
				Field:     r.fieldNamesFor(from).Field(kind, service),
				Connector: "external",
			},
			from: from,
		}
		r.edges[id] = e
		return
	}
	to := r.deployables[r.byService[service]]
	svc := r.services[service]
	e := &edge{
		res: &ir.Edge{
			ID:      id,
			Kind:    kind,
			From:    from.res.Name,
			To:      to.res.Name,
			Service: ir.ServiceRef{Name: svc.Name, Kind: svc.Kind, Import: svc.Import},
			Field:   r.fieldNamesFor(from).Field(kind, service),
		},
		from: from,
		to:   to,
	}
	r.edges[id] = e
	connector, ok := r.reg.Connector(kind, from.res.Platform, to.res.Platform)
	if kind == ir.EdgeHTTP && from.res.Name != to.res.Name && (!ok || connector.Generic) {
		if sharedNet := r.sharedPrivateNetwork(from, to); sharedNet != "" {
			if netConn, hasNet := r.reg.PrivateNetworkConnector(kind); hasNet {
				if !r.registerPrivateHTTPEdge(sharedNet, from, to) {
					return
				}
				e.connector = netConn
				e.res.Connector = netConn.Name
				e.res.Network = sharedNet
				return
			}
		}
	}
	if !ok {
		r.fail(CodeNoConnector, "edge %s: no connector from %s to %s over %s", id, from.res.Platform, to.res.Platform, kind)
		return
	}
	if connector.Generic && kind == ir.EdgeHTTP && !r.reachesAcrossProviders(e) {
		return
	}
	e.connector = connector
	e.res.Connector = connector.Name
}

// reachesAcrossProviders checks an http edge the generic connector serves
// (D63): the deployables are on two providers, and the generic connector
// reaches the callee only at its public address, so its server must be
// exposed, with a public address its platform gives.
func (r *resolver) reachesAcrossProviders(e *edge) bool {
	from, to := e.from, e.to
	if !to.res.Exposed {
		r.fail(CodeCrossProviderUnexposed, "edge %s: %s %s on %s (%s) calls %s, whose server %s on %s (%s) the stack does not expose; a deployable reaches a server of another provider only at its public address, so add %s to @stack's expose",
			e.res.ID, from.res.Kind, from.res.Name, from.platform.Name, from.platform.Provider, e.res.Service.Name, to.res.Name, to.platform.Name, to.platform.Provider, e.res.Service.Name)
		return false
	}
	if to.res.PublicAddress == nil {
		r.fail(CodeLowering, "edge %s: %s %s calls %s across providers, and platform %s gives its server %s no public address to reach it at", e.res.ID, from.res.Kind, from.res.Name, e.res.Service.Name, to.platform.Name, to.res.Name)
		return false
	}
	return true
}

// edgesFrom returns the edges from a deployable, sorted by ID.
func (r *resolver) edgesFrom(name string) []*edge {
	var out []*edge
	for _, id := range slices.Sorted(maps.Keys(r.edges)) {
		if r.edges[id].res.From == name {
			out = append(out, r.edges[id])
		}
	}
	return out
}

// bindConfig binds every config field of every server and job: a secret
// for a `Secret<T>` field, the environment's literal or parameter, the
// field's default, or the value its edge's connector derives (section
// 5.1). A job's fields are its API's, and so are its edges (D52); it
// serves no request, so it has no callers field.
func (r *resolver) bindConfig() {
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		if d.res.Kind == ir.DeployableSite {
			r.bindSite(d)
			continue
		}
		if !d.res.Kind.RunsCode() {
			for _, key := range slices.Sorted(maps.Keys(d.settings.env)) {
				r.fail(CodeUnknownEnvKey, "environment %s sets env %s on %s %s, which has no config", d.settings.envFrom[key], key, d.res.Kind, name)
			}
			continue
		}
		r.collectFields(d)
		derived := map[string]*edge{}
		for _, e := range r.edgesFrom(name) {
			if other, clash := derived[e.res.Field]; clash {
				r.fail(CodeFieldCollision, "%s %s: edges %s and %s derive the same field %s", d.res.Kind, name, other.res.ID, e.res.ID, e.res.Field)
			}
			derived[e.res.Field] = e
			for _, fieldName := range slices.Sorted(maps.Keys(d.fields)) {
				if f := d.fields[fieldName]; ir.DerivedFieldClaims(e.res.Field, f.name) {
					r.fail(CodeFieldCollision, "%s %s: config field %s of %s collides with %s, the field edge %s derives", d.res.Kind, name, f.name, f.declaring, e.res.Field, e.res.ID)
				}
			}
		}
		var callers, identity, cors map[string]string
		refused := map[string]bool{}
		if d.res.Kind == ir.DeployableServer || d.res.Kind == ir.DeployableApp {
			// An app serves requests over its API's Deps as the API's
			// server does, so it reads its API's callers and identity
			// fields (D78). No deployable calls it and no site does, so
			// its callers field lists no issuer and it has no CORS field.
			callers = r.callersFields(d)
			refused = r.checkCallersFields(d, callers, derived)
			// A job serves no request: it builds no identity service, so
			// it reads no identity config field (D50, D52).
			identity = r.identityFields(d)
			r.checkIdentityFields(d, identity, callers, derived)
		}
		if d.res.Kind == ir.DeployableServer {
			cors = r.corsFields(d)
			for key := range r.checkCORSFields(d, cors, callers, identity, derived) {
				refused[key] = true
			}
		}
		for _, key := range slices.Sorted(maps.Keys(d.settings.env)) {
			if _, ok := d.fields[key]; ok || refused[key] || identity[key] != "" {
				continue
			}
			if d.settings.inherited[key] {
				// The job's API's server takes it for another API it
				// serves, and the server's own binding checked it.
				continue
			}
			if e, ok := derived[key]; ok {
				r.fail(CodeUnknownEnvKey, "environment %s sets env %s on %s %s, the field edge %s derives", d.settings.envFrom[key], key, d.res.Kind, name, e.res.ID)
				continue
			}
			r.fail(CodeUnknownEnvKey, "environment %s sets env %s on %s %s, which is not a field of %s", d.settings.envFrom[key], key, d.res.Kind, name, r.configTypes(d))
		}
		var bindings []*ir.Binding
		for _, fieldName := range slices.Sorted(maps.Keys(d.fields)) {
			if b := r.bindField(d, d.fields[fieldName]); b != nil {
				bindings = append(bindings, b)
			}
		}
		for _, e := range r.edgesFrom(name) {
			bindings = append(bindings, &ir.Binding{Field: e.res.Field, Source: ir.BindingDerived, Edge: e.res.ID})
		}
		bindings = append(bindings, r.callersBindings(d, callers)...)
		bindings = append(bindings, r.identityBindings(d, identity)...)
		bindings = append(bindings, r.corsBindings(d, cors)...)
		slices.SortFunc(bindings, func(a, b *ir.Binding) int { return strings.Compare(a.Field, b.Field) })
		d.res.Bindings = bindings
	}
}

// clientVersionsDeclaring names what declares ir.MinClientVersionsSetting,
// for a message: no `@envVars` type does.
const clientVersionsDeclaring = "the setting of an API whose config says clientVersions"

// collectFields gathers a server's config fields from the `@envVars` types
// of the APIs it serves. One field declared by one type is one field
// however many served configs include it. An API whose config says
// clientVersions adds the optional ir.MinClientVersionsSetting (D143).
func (r *resolver) collectFields(d *deployable) {
	d.fields = map[string]*field{}
	for _, served := range d.res.Services {
		svc := r.services[served.Name]
		if svc.ClientVersions {
			// One optional field however many served APIs say
			// clientVersions: a client is the application's (D143).
			name := ir.MinClientVersionsSetting
			if prev, ok := d.fields[name]; !ok {
				d.fields[name] = &field{name: name, declaring: clientVersionsDeclaring, service: svc.Name}
			} else if prev.declaring != clientVersionsDeclaring {
				r.fail(CodeFieldCollision, "server %s: config field %s is declared by %s (service %s) and is %s (service %s)", d.res.Name, name, prev.declaring, prev.service, clientVersionsDeclaring, svc.Name)
			}
		}
		if svc.Config == nil {
			continue
		}
		for _, f := range svc.Config.Fields {
			declaring := f.declaringType(svc.Config.Type)
			if prev, ok := d.fields[f.Name]; ok {
				if prev.declaring != declaring {
					r.fail(CodeFieldCollision, "server %s: config field %s is declared by both %s (service %s) and %s (service %s)", d.res.Name, f.Name, prev.declaring, prev.service, declaring, svc.Name)
				}
				continue
			}
			d.fields[f.Name] = &field{
				name:      f.Name,
				declaring: declaring,
				required:  f.Required,
				secret:    f.Secret,
				def:       f.Default,
				service:   svc.Name,
			}
		}
	}
}

// configTypes names a server's `@envVars` types for an error message.
func (r *resolver) configTypes(d *deployable) string {
	var types []string
	for _, served := range d.res.Services {
		if cfg := r.services[served.Name].Config; cfg != nil && !slices.Contains(types, cfg.Type) {
			types = append(types, cfg.Type)
		}
	}
	if len(types) == 0 {
		return "any @envVars type: it serves none"
	}
	return strings.Join(types, " or ")
}

// bindField binds one config field of a server or a job. A job's value
// that it takes from its API's server was checked with the server's, and a
// field a job leaves unbound its server leaves unbound too, so neither is
// reported twice.
func (r *resolver) bindField(d *deployable, f *field) *ir.Binding {
	value, set := d.settings.env[f.name]
	fail := func(code Code, format string, args ...any) {
		if !d.settings.inherited[f.name] {
			r.fail(code, format, args...)
		}
	}
	switch {
	case f.secret:
		if set {
			fail(CodeSecretLiteral, "environment %s sets %s on %s %s, a Secret<T> field of %s; a secret's value is entered with `stack secrets set`, never written in a file", d.settings.envFrom[f.name], f.name, d.res.Kind, d.res.Name, f.declaring)
			if !d.settings.inherited[f.name] {
				return nil
			}
		}
		if !f.required && r.unreadProviderSetting(d, f.name) {
			// No provider the environment names reads it (D159, #608).
			return nil
		}
		return &ir.Binding{Field: f.name, Source: ir.BindingSecret, Secret: ir.SecretID(f.declaring, f.name)}
	case set && ((value.Parameter != "" && value.Value != nil) || (value.Peer != nil && (value.Value != nil || value.Parameter != ""))):
		fail(CodeInvalidSettings, "environment %s sets %s on %s %s to more than one of value, parameter and peer", d.settings.envFrom[f.name], f.name, d.res.Kind, d.res.Name)
	case set && value.Peer != nil:
		return r.resolvePeerBinding(d, f, value.Peer, fail)
	case set && value.Parameter != "":
		if !slices.Contains(r.env.parameters, value.Parameter) {
			fail(CodeUnknownParameter, "environment %s binds %s on %s %s to parameter %s, which environment %s does not declare", d.settings.envFrom[f.name], f.name, d.res.Kind, d.res.Name, value.Parameter, r.envName())
			return nil
		}
		return &ir.Binding{Field: f.name, Source: ir.BindingParameter, Parameter: value.Parameter}
	case set:
		if !isScalar(value.Value) {
			fail(CodeInvalidSettings, "environment %s sets %s on %s %s to %s; a literal is a string, a number or a boolean", d.settings.envFrom[f.name], f.name, d.res.Kind, d.res.Name, describe(value.Value))
			return nil
		}
		return &ir.Binding{Field: f.name, Source: ir.BindingLiteral, Value: value.Value}
	case f.def != nil:
		return &ir.Binding{Field: f.name, Source: ir.BindingLiteral, Value: *f.def, Default: true}
	case f.required && d.res.Kind == ir.DeployableServer:
		r.fail(CodeUnboundField, "server %s: required config field %s of %s has no binding and no default", d.res.Name, f.name, f.declaring)
	}
	return nil
}

// literalSecret returns the variable of a derived value's secret member
// (ir.SecretDerivedMember) that holds a literal rather than a reference,
// or "" when none does.
func literalSecret(field string, value any) string {
	vars, err := ir.DerivedVariables(field, value)
	if err != nil {
		return "" // a platform reports the value it cannot encode
	}
	for _, v := range vars {
		if _, literal := v.Value.(string); v.Secret && literal {
			return v.Name
		}
	}
	return ""
}

// contractOf names the derived value an edge of kind fills its field
// with, for an error message.
func contractOf(kind ir.EdgeKind) string {
	switch kind {
	case ir.EdgeSQL:
		return "database connection (ir.DatabaseConnection)"
	case ir.EdgeSite:
		return "site endpoint (ir.SiteEndpoint)"
	}
	if kind == ir.EdgeBucket {
		return "bucket connection (ir.BucketConnection)"
	}
	if kind == ir.EdgeMemoryStore {
		return "memory store connection (ir.MemoryStoreConnection)"
	}
	return "service endpoint (ir.ServiceEndpoint)"
}

func isScalar(v any) bool {
	switch v.(type) {
	case string, bool, float64, float32, int, int32, int64, json.Number:
		return true
	}
	return false
}

func describe(v any) string {
	if v == nil {
		return "nothing"
	}
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(data)
}

// secrets lists the environment's secrets with the servers that read
// them.
func (r *resolver) secrets() []*ir.StackSecret {
	byID := map[string]*ir.StackSecret{}
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		for _, b := range d.res.Bindings {
			if b.Source != ir.BindingSecret {
				continue
			}
			s, ok := byID[b.Secret]
			if !ok {
				f := d.fields[b.Field]
				s = &ir.StackSecret{ID: b.Secret, Type: f.declaring, Field: f.name}
				byID[b.Secret] = s
			}
			s.Readers = append(s.Readers, name)
		}
	}
	var out []*ir.StackSecret
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		out = append(out, byID[id])
	}
	return out
}

// secretIDPattern is a stack secret's ID a platform may name: a type's
// name and a field's, joined with a dot (ir.SecretID).
var secretIDPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\.[A-Za-z_][A-Za-z0-9_]*$`)

// readSecrets adds to out's secrets each one a platform says deployable
// name reads beyond its config's fields (registry.Lowered.Secrets), with
// the deployable among its readers: a field of the same identity shares
// it. It refuses an ID that is no `<Type>.<FIELD>`.
func (r *resolver) readSecrets(out *ir.ResolvedEnvironment, name, platform string, ids []string) {
	for _, id := range ids {
		if !secretIDPattern.MatchString(id) {
			r.fail(CodeLowering, "platform %s says %s reads secret %q, which is no <Type>.<FIELD>", platform, name, id)
			continue
		}
		i := slices.IndexFunc(out.Secrets, func(s *ir.StackSecret) bool { return s.ID == id })
		if i < 0 {
			typ, field, _ := strings.Cut(id, ".")
			out.Secrets = append(out.Secrets, &ir.StackSecret{ID: id, Type: typ, Field: field})
			slices.SortFunc(out.Secrets, func(a, b *ir.StackSecret) int { return strings.Compare(a.ID, b.ID) })
			i = slices.IndexFunc(out.Secrets, func(s *ir.StackSecret) bool { return s.ID == id })
		}
		s := out.Secrets[i]
		if !slices.Contains(s.Readers, name) {
			s.Readers = append(s.Readers, name)
			slices.Sort(s.Readers)
		}
	}
}

// connectEdges asks each edge's connector for its resources and its
// derived binding's value, which must meet the contract of the edge's
// kind (ir.CheckDerivedValue). Every connector sees the bindings as they
// stood before any connector ran: the derived bindings without values.
func (r *resolver) connectEdges() {
	values := map[string]any{}
	callees := map[string]any{}
	ran := map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(r.edges)) {
		e := r.edges[id]
		if e.to == nil && e.res.Connector == "external" {
			ext, ok := r.externalServices[e.res.Service.Name]
			if !ok {
				r.fail(CodeLowering, "edge %s references external service %s, which no uses entry provides", id, e.res.Service.Name)
				continue
			}
			var urlVal any
			if ext.use.URL != "" {
				urlVal = ext.use.URL
			} else {
				nodeID := "external." + ext.alias + "." + e.res.Service.Name
				exportKey := "exports.service." + e.res.Service.Name + ".address"
				if e.res.Kind == ir.EdgeSite {
					exportKey = "exports.service." + e.res.Service.Name + ".publicAddress"
				}
				r.produce(id, ir.PhaseInfrastructure, []*ir.Resource{{
					ID:             nodeID,
					Type:           "superschematic:stack:ExternalService",
					Phase:          ir.PhaseInfrastructure,
					ExternalStack:  ext.alias,
					ExternalOutput: exportKey,
				}})
				urlVal = ir.Output{Resource: nodeID, Name: "address"}
			}
			if e.res.Kind == ir.EdgeSite {
				values[id] = map[string]any{"url": urlVal}
			} else {
				val := map[string]any{"url": urlVal}
				if ext.use.Audience != "" {
					val["audience"] = ext.use.Audience
				}
				values[id] = val
			}
			ran[id] = true
			continue
		}
		ctx := registry.ConnectorContext{
			Environment: r.stackEnvironment(),
			Edge:        *e.res,
			From:        cloneDeployable(e.from.res),
			To:          cloneDeployable(e.to.res),
		}
		connected, err := e.connector.Connect(ctx)
		if err != nil {
			r.fail(CodeLowering, "connector %s on edge %s: %v", e.connector.Name, id, err)
			continue
		}
		where := fmt.Sprintf("connector %s derives %s with", e.connector.Name, e.res.Field)
		values[id] = r.normalize(where, connected.Value)
		switch {
		case connected.Value == nil:
			r.fail(CodeLowering, "connector %s on edge %s derives no value for %s", e.connector.Name, id, e.res.Field)
		case values[id] != nil:
			if err := ir.CheckDerivedValue(e.res.Kind, values[id]); err != nil {
				r.fail(CodeLowering, "connector %s on edge %s derives a value for %s that is no %s: %v", e.connector.Name, id, e.res.Field, contractOf(e.res.Kind), err)
			} else if name := literalSecret(e.res.Field, values[id]); name != "" {
				r.fail(CodeLowering, "connector %s on edge %s derives %s, a secret member, as a literal; a connector derives a secret as a reference to an output, so that environment.json never holds it (D63)", e.connector.Name, id, name)
			}
		}
		r.checkParameters(where, values[id])
		r.produce(id, ir.PhaseInfrastructure, connected.Resources)
		ran[id] = true
		if connected.Callee == nil {
			continue
		}
		where = fmt.Sprintf("connector %s gives the callee of %s", e.connector.Name, id)
		callee := r.normalize(where, connected.Callee)
		switch {
		case e.res.Kind != ir.EdgeHTTP || e.res.From == e.res.To:
			r.fail(CodeLowering, "connector %s on edge %s gives the callee a caller to verify, but only an http edge between two servers has one: a call within one server carries the server's own loopback credential, which no connector gives", e.connector.Name, id)
			continue
		case callee == nil:
			continue
		}
		if err := checkCallee(e, callee); err != nil {
			r.fail(CodeLowering, "connector %s on edge %s gives %s a caller to verify that is no issuer of a callers field (ir.ServiceAuthIssuer): %v", e.connector.Name, id, e.res.To, err)
			continue
		}
		r.checkParameters(where, callee)
		callees[id] = callee
	}
	for _, id := range slices.Sorted(maps.Keys(r.edges)) {
		for _, b := range r.edges[id].from.res.Bindings {
			if b.Edge == id {
				b.Value = values[id]
			}
		}
	}
	r.fillCallers(callees, ran)
	r.fillCORS()
}
