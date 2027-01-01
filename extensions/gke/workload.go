package gke

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

const (
	defaultContainerPort = 8080
	servicePort          = 80
	defaultReplicas      = 1
	defaultCPU           = "250m"
	defaultMemory        = "256Mi"
	readinessPath        = "/readyz"
	livenessPath         = "/healthz"
	secretKey            = "value"
	tokenLifetime        = 600
	callsTokenDir        = "/var/run/secrets/superschematic.dev/calls"

	nameLabel      = "app.kubernetes.io/name"
	partOfLabel    = "app.kubernetes.io/part-of"
	managedByLabel = "app.kubernetes.io/managed-by"
	managedBy      = "superschematic"
)

func kebab(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func workloadResourceName(ctx registry.PlatformContext) any {
	base := kebab(ctx.Deployable.Name)
	if override, ok := ctx.Deployable.Settings["resourceName"].(string); ok && override != "" {
		base = override
	}
	return resname.Suffixed(ctx.Environment, base, "-")
}

func containerPortOf(d ir.ResolvedDeployable) int {
	if f, ok := d.Settings["port"].(float64); ok && f >= 1 {
		return int(f)
	}
	if i, ok := d.Settings["port"].(int); ok && i >= 1 {
		return i
	}
	return defaultContainerPort
}

func servicePortOf(d ir.ResolvedDeployable) (int, bool) {
	if p, ok := settingInt(d.Settings, "servicePort"); ok && p >= 1 {
		return p, true
	}
	return servicePort, false
}

func primaryServiceNameOf(env registry.StackEnvironment, d ir.ResolvedDeployable) any {
	if override, ok := d.Settings["serviceName"].(string); ok && override != "" {
		return resname.Suffixed(env, override, "-")
	}
	return d.ResourceName
}

func serviceAddress(ctx registry.PlatformContext) any {
	v := valuesOf(ctx.Environment)
	svcName := primaryServiceNameOf(ctx.Environment, ctx.Deployable)
	if sp, ok := servicePortOf(ctx.Deployable); ok && sp != servicePort {
		return resname.Join("http://", svcName, ".", v.namespace, ".svc.", v.clusterDomain, fmt.Sprintf(":%d", sp))
	}
	return resname.Join("http://", svcName, ".", v.namespace, ".svc.", v.clusterDomain)
}

func publicAddress(ctx registry.PlatformContext) any {
	d := ctx.Deployable
	if !d.Exposed {
		return nil
	}
	if host := hostnameOf(ctx.Environment, d); host != nil {
		return resname.Join("https://", host)
	}
	return nil
}

func appAddress(ctx registry.PlatformContext) any {
	if app := ctx.Deployable.App; app == nil || !app.Enabled || !app.IsHTTP() {
		return nil
	}
	return serviceAddress(ctx)
}

func appPublicAddress(ctx registry.PlatformContext) any {
	if app := ctx.Deployable.App; app == nil || !app.Enabled || !app.IsHTTP() {
		return nil
	}
	return publicAddress(ctx)
}

func hostnameOf(env registry.StackEnvironment, d ir.ResolvedDeployable) any {
	if h, ok := d.Settings["hostname"].(string); ok && h != "" {
		return h
	}
	if hosts, ok := settingStringSlice(d.Settings, "hostnames"); ok && len(hosts) > 0 {
		return hosts[0]
	}
	if env.Domain != "" {
		return resname.Join(d.ResourceName, ".", env.Domain)
	}
	return nil
}

// writtenHosts are the public hosts a workload's settings write out, by the
// setting that does. The hosts of extraRoutes count where there is a
// Gateway to route them.
func writtenHosts(settings map[string]any, gateway bool) map[string][]any {
	out := map[string][]any{}
	if host := settingString(settings, "hostname", ""); host != "" {
		out["hostname"] = []any{host}
	}
	if hosts, _ := settingStringSlice(settings, "hostnames"); len(hosts) > 0 {
		out["hostnames"] = hosts
	}
	if routes, _ := settings["extraRoutes"].([]any); gateway {
		for _, item := range routes {
			route, _ := item.(map[string]any)
			hosts, _ := settingStringSlice(route, "hostnames")
			out["extraRoutes"] = append(out["extraRoutes"], hosts...)
		}
	}
	return out
}

// checkMemberHosts refuses an exposed workload of a parameterized
// environment whose settings write a host its base's write too, as they do
// when it inherits the setting. A host reaches one of the two: a Gateway
// gives a request both match alike to the older route, and one only the
// member's matches to the member, and the member's public address would be
// its base's. The parameters do not follow a host as they do a name, since
// a host someone wrote has a DNS record and a certificate behind it. One
// the parameterized environment sets for itself is taken as written, and
// its members share it.
func checkMemberHosts(ctx registry.PlatformContext) error {
	env, d := ctx.Environment, ctx.Deployable
	if off, _ := ctx.BaseSettings["disabled"].(bool); off || env.Base == "" || !d.Exposed {
		return nil
	}
	base := env
	base.Values = env.BaseValues
	served := map[any]bool{}
	for _, hosts := range writtenHosts(ctx.BaseSettings, valuesOf(base).gateway != nil) {
		for _, host := range hosts {
			served[host] = true
		}
	}
	var shared, ways []string
	written := writtenHosts(d.Settings, valuesOf(env).gateway != nil)
	for _, setting := range slices.Sorted(maps.Keys(written)) {
		var hosts []string
		for _, host := range written[setting] {
			if name := fmt.Sprint(host); served[host] && !slices.Contains(hosts, name) {
				hosts = append(hosts, name)
			}
		}
		if len(hosts) == 0 {
			continue
		}
		shared = append(shared, fmt.Sprintf("%s (%s)", strings.Join(hosts, ", "), setting))
		if setting == "extraRoutes" {
			ways = append(ways, fmt.Sprintf("set extraRoutes in %s to routes on hosts of its own, which its members share", env.Name))
			continue
		}
		domain := "a domain you set in " + env.Base
		if env.Domain != "" {
			domain = "the domain " + env.Domain
		}
		ways = append(ways, fmt.Sprintf("set %s in %s to a host of its own, which its members share, or leave it out of %s and %s, and each member has its own host under %s", setting, env.Name, env.Base, env.Name, domain))
	}
	if len(shared) == 0 {
		return nil
	}
	return registry.Unrealizable("environment %s would serve it at a host of environment %s, and a host reaches one of the two: %s; %s",
		env.Name, env.Base, strings.Join(shared, ", "), strings.Join(ways, "; "))
}

const (
	// accountIDMax is how many characters a Google service account's id
	// holds.
	accountIDMax = 30

	// accountNameMax is how many of them `<stack>-<workload>` takes before
	// it is shortened, which leaves resname.ParameterRoom. Without
	// parameters it also keeps the account's IAM database user,
	// `<id>@<project>.iam`, within Postgres's 63 bytes for any project id.
	accountNameMax = accountIDMax - resname.ParameterRoom
)

// gsaID is the id of the Google service account the stack creates for a
// workload: `<stack>-<workload>`, then each parameter's name and value in a
// member of a parameterized environment. A name over accountNameMax
// characters is shortened (resname.Shorten) to a prefix and a hash of the
// whole, so two workloads have two accounts, and under parameters it leaves
// resname.ParameterRoom characters for their values. A shorter name is
// shortened alike when its parameters' names would leave a value no
// character. Any other name is whole: an account given another id is
// another account, without the first one's grants.
//
// The id depends on the workload alone, not on the stack's others, so
// adding a workload changes no other's account. Where the parameters' names
// leave too little of the name to shorten, it stays whole, and checkGSAID
// refuses the id.
func gsaID(env registry.StackEnvironment, d ir.ResolvedDeployable) any {
	name := kebab(env.Stack) + "-" + kebab(d.Name)
	params, _ := resname.LiteralLength(resname.Suffixed(env, "", "-"))
	fits := len(name) <= accountNameMax && len(name)+params < accountIDMax
	if keep := accountNameMax - params; !fits && keep > len("-")+resname.HashDigits {
		name = resname.Shorten(name, keep, "-")
	}
	return resname.Suffixed(env, name, "-")
}

// checkGSAID refuses an id that leaves its parameters' values no character
// within accountIDMax. Whether a value fits in what is left is known only
// to its deploy, where Google refuses an id that is too long.
func checkGSAID(env registry.StackEnvironment, d ir.ResolvedDeployable, id any) error {
	n, _ := resname.LiteralLength(id)
	if n < accountIDMax {
		return nil
	}
	return registry.Unrealizable("the id of its Google service account is %d characters before its parameter values, and Google allows %d in all; give environment %s's parameters (%s) shorter names, or name an account in %s's existingGsaEmail setting",
		n, accountIDMax, env.Name, strings.Join(env.Parameters, ", "), d.Name)
}

// labelNameOf is the value of a workload's name label, which selects its
// pods: its appName setting, under the parameters in a member of a
// parameterized environment as its resource name is, so that in one
// namespace neither a member's selectors nor its parent's reach the
// other's pods.
func labelNameOf(env registry.StackEnvironment, d ir.ResolvedDeployable) any {
	if override := settingString(d.Settings, "appName", ""); override != "" {
		return resname.Suffixed(env, override, "-")
	}
	return d.ResourceName
}

// podNameValues are the values of the name label a network rule's podNames
// select in the environment. A name is written by hand, and may be a
// workload's of the stack or one made elsewhere, which a platform, seeing
// its own workload's settings alone, cannot tell apart. So in a member of a
// parameterized environment a name selects the pods labelled as written and
// the member's own of that name (labelNameOf). A peer in a namespace other
// than the member's is none of its pods, and keeps the names given.
func podNameValues(env registry.StackEnvironment, peer map[string]any, names []any) []any {
	namespace := valuesOf(env).namespace
	if len(env.Parameters) == 0 || settingString(peer, "namespace", namespace) != namespace {
		return names
	}
	out := slices.Clone(names)
	for _, name := range names {
		if name, ok := name.(string); ok {
			out = append(out, resname.Suffixed(env, name, "-"))
		}
	}
	return out
}

// ksaNameOf is the name of the Kubernetes ServiceAccount a workload runs
// as. One the stack makes under the serviceAccountName setting takes the
// parameters in a member of a parameterized environment, as the workload's
// other objects do. With existingServiceAccount the name is of an account
// made elsewhere, and is as written in every environment.
func ksaNameOf(env registry.StackEnvironment, d ir.ResolvedDeployable) any {
	override := settingString(d.Settings, "serviceAccountName", "")
	if override == "" {
		return d.ResourceName
	}
	if existing, _ := d.Settings["existingServiceAccount"].(bool); existing {
		return override
	}
	return resname.Suffixed(env, override, "-")
}

func labelsOf(env registry.StackEnvironment, d ir.ResolvedDeployable) map[string]any {
	out := map[string]any{
		nameLabel:      labelNameOf(env, d),
		partOfLabel:    kebab(env.Stack),
		managedByLabel: managedBy,
	}
	if sel, ok := d.Settings["selectorLabels"].(map[string]any); ok {
		for _, k := range slices.Sorted(maps.Keys(sel)) {
			out[k] = sel[k]
		}
	}
	if extra, ok := d.Settings["podLabels"].(map[string]any); ok {
		for _, k := range slices.Sorted(maps.Keys(extra)) {
			out[k] = extra[k]
		}
	}
	return out
}

func metadataOf(env registry.StackEnvironment, v values, d ir.ResolvedDeployable, name any) map[string]any {
	return map[string]any{
		"name":      name,
		"namespace": v.namespace,
		"labels": map[string]any{
			nameLabel:      labelNameOf(env, d),
			partOfLabel:    kebab(env.Stack),
			managedByLabel: managedBy,
		},
	}
}

func selectorOf(env registry.StackEnvironment, d ir.ResolvedDeployable) map[string]any {
	out := map[string]any{nameLabel: labelNameOf(env, d)}
	if sel, ok := d.Settings["selectorLabels"].(map[string]any); ok {
		for _, k := range slices.Sorted(maps.Keys(sel)) {
			out[k] = sel[k]
		}
	}
	return out
}

func settingString(m map[string]any, key, def string) string {
	if s, ok := m[key].(string); ok && s != "" {
		return s
	}
	return def
}

func secretName(stack, secret string) string {
	return kebab(stack) + "-" + kebab(secret)
}

type gkePod struct {
	metadata         map[string]any
	spec             map[string]any
	container        map[string]any
	extraSvcPorts    []any
	configMapNodeIDs []string
}

func (p gkePod) template() map[string]any {
	return map[string]any{"metadata": p.metadata, "spec": p.spec}
}

func isEnabled(d ir.ResolvedDeployable) bool {
	if disabled, ok := d.Settings["disabled"].(bool); ok && disabled {
		return false
	}
	return true
}

func settingStringSlice(m map[string]any, key string) ([]any, bool) {
	raw, ok := m[key].([]any)
	if !ok {
		return nil, false
	}
	out := make([]any, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out, true
}

func settingInt(m map[string]any, key string) (int, bool) {
	switch v := m[key].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	default:
		return 0, false
	}
}

func k8sProviderResource(v values) *ir.Resource {
	props := map[string]any{
		"enableServerSideApply": true,
	}
	if v.namespace != "" {
		props["namespace"] = v.namespace
	}
	if !v.inCluster && v.kubeContext != "" {
		props["context"] = v.kubeContext
	}
	return &ir.Resource{
		ID:         k8sProviderID,
		Type:       TypeK8sProvider,
		Phase:      ir.PhaseInfrastructure,
		Properties: props,
	}
}

// inBaseNamespace reports whether env is a member of a parameterized
// environment that runs in the namespace of its base, the environment whose
// resources its members share.
func inBaseNamespace(env registry.StackEnvironment) bool {
	return env.Base != "" && sameNamespace(env.Values, env.BaseValues)
}

// checkNamespace refuses createNamespace in a member that runs in its base's
// namespace when the base does not create it: there is no Namespace to
// inherit, and one the member made would go, with the base's workloads in
// it, when the member is destroyed.
func checkNamespace(env registry.StackEnvironment) error {
	if creates, _ := env.BaseValues["createNamespace"].(bool); creates || !inBaseNamespace(env) {
		return nil
	}
	return registry.Unrealizable("environment %s sets createNamespace and is in namespace %v of environment %s, which does not create it; set createNamespace in %s, or give %s a namespace of its own",
		env.Name, env.Values["namespace"], env.Base, env.Base, env.Name)
}

// namespaceResource is the Namespace of an environment that sets
// createNamespace. A member of a parameterized environment inherits its
// base's when it runs in it, so its destroy leaves the namespace and what
// is in it. One whose own values name another namespace makes that one,
// which every member of its environment is then in.
func namespaceResource(env registry.StackEnvironment) *ir.Resource {
	v, inherited := valuesOf(env), inBaseNamespace(env)
	if inherited {
		v.namespaceLabels, _ = env.BaseValues["namespaceLabels"].(map[string]any)
	}
	labels := map[string]any{
		managedByLabel: managedBy,
	}
	for _, k := range slices.Sorted(maps.Keys(v.namespaceLabels)) {
		labels[k] = v.namespaceLabels[k]
	}
	return &ir.Resource{
		ID:        namespaceNodeID,
		Type:      TypeNamespace,
		Phase:     ir.PhaseInfrastructure,
		Provider:  k8sProviderID,
		Inherited: inherited,
		Properties: map[string]any{
			"metadata": map[string]any{
				"name":   v.namespace,
				"labels": labels,
			},
		},
	}
}

func attachK8sProvider(v values, res *ir.Resource) {
	if res == nil || !strings.HasPrefix(res.Type, "kubernetes:") {
		return
	}
	if res.Provider == "" {
		res.Provider = k8sProviderID
	}
	if v.createNamespace && res.Type != TypeNamespace && res.Type != TypeClusterRole && res.Type != TypeClusterRoleBinding {
		if !slices.Contains(res.DependsOn, namespaceNodeID) {
			res.DependsOn = append(res.DependsOn, namespaceNodeID)
		}
	}
}

// inlineConfigMaps are the names in a workload's configMaps setting.
func inlineConfigMaps(settings map[string]any) map[string]bool {
	return namesIn(settings, "configMaps", "name")
}

// configMapReferences are the names of the ConfigMaps a workload's settings
// mount or read: its own (inlineConfigMaps) and ones made elsewhere.
func configMapReferences(settings map[string]any) map[string]bool {
	out := namesIn(settings, "configMapVolumes", "configMapName")
	maps.Copy(out, namesIn(settings, "existingConfigMaps", "name"))
	sidecars, _ := settings["extraContainers"].([]any)
	for _, item := range sidecars {
		sidecar, _ := item.(map[string]any)
		maps.Copy(out, namesIn(sidecar, "existingConfigMaps", "name"))
	}
	return out
}

// namesIn are the strings under field in the objects of the list key.
func namesIn(settings map[string]any, key, field string) map[string]bool {
	out := map[string]bool{}
	items, _ := settings[key].([]any)
	for _, item := range items {
		m, _ := item.(map[string]any)
		if name, _ := m[field].(string); name != "" {
			out[name] = true
		}
	}
	return out
}

// configMapNames gives the object name of a ConfigMap a workload's settings
// name. One of the workload's own takes the parameters of a member of a
// parameterized environment, as the workload's other objects do, so the
// member's stands beside its parent's. Any other is made elsewhere, under
// the name given. checkConfigMapOwners refuses the one case in between, a
// member's reference to another workload's.
func configMapNames(env registry.StackEnvironment, d ir.ResolvedDeployable) func(string) any {
	own := inlineConfigMaps(d.Settings)
	return func(name string) any {
		if own[name] {
			return resname.Suffixed(env, name, "-")
		}
		return name
	}
}

func lowerPod(ctx registry.PlatformContext, baseEnv []any, nativeSidecar bool) (registry.Lowered, gkePod, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := valuesOf(env)

	var out registry.Lowered
	add := func(res ...*ir.Resource) {
		for _, r := range res {
			attachK8sProvider(v, r)
			out.Resources = append(out.Resources, r)
		}
	}
	add(k8sProviderResource(v))
	if v.createNamespace {
		if err := checkNamespace(env); err != nil {
			return registry.Lowered{}, gkePod{}, err
		}
		add(namespaceResource(env))
	}

	// 1. GCP Service Account (or adopted existing GSA) + Workload Identity binding + annotated KSA.
	// When workloadIdentity is explicitly false, omit the GSA and IAM binding so
	// isolated or non-GCP workloads run with a plain Kubernetes ServiceAccount.
	var gsaEmailVal any
	ksaName := ksaNameOf(env, d)
	workloadIdentityEnabled := true
	if wi, ok := d.Settings["workloadIdentity"].(bool); ok {
		workloadIdentityEnabled = wi
	}
	existingGsaEmail := adoptedAccount(d)
	existingWI, _ := d.Settings["existingWorkloadIdentity"].(bool)
	existingSA, _ := d.Settings["existingServiceAccount"].(bool)
	if !workloadIdentityEnabled {
		// No GCP Service Account or Workload Identity binding requested.
	} else if existingGsaEmail != "" {
		gsaEmailVal = existingGsaEmail
		if !existingWI {
			// Workloads that run as one Kubernetes account share its
			// binding to the adopted one, and a member that runs as its
			// parent's has the parent's. An account named with a
			// parameter is the workload's own in each member, and so is
			// its binding.
			bindingID := d.Name + ".workload-identity"
			name, whole := ksaName.(string)
			if whole {
				bindingID = existingGsaEmail + ".workload-identity." + name
			}
			out.MayInherit = append(out.MayInherit, bindingID)
			add(&ir.Resource{
				ID:           bindingID,
				Type:         gcp.TypeServiceAccountIAMMember,
				ByProperties: whole,
				Phase:        ir.PhaseInfrastructure,
				Properties: map[string]any{
					"serviceAccountId": fmt.Sprintf("projects/%s/serviceAccounts/%s", v.project, existingGsaEmail),
					"role":             "roles/iam.workloadIdentityUser",
					"member":           resname.Join("serviceAccount:", v.project, ".svc.id.goog[", v.namespace, "/", ksaName, "]"),
				},
			})
		}
	} else {
		gsaNodeID := d.Name + ".gsa"
		gsaAccountID := gsaID(env, d)
		if err := checkGSAID(env, d, gsaAccountID); err != nil {
			return registry.Lowered{}, gkePod{}, err
		}
		add(&ir.Resource{
			ID:    gsaNodeID,
			Type:  "gcp:serviceaccount/account:Account",
			Phase: ir.PhaseInfrastructure,
			Properties: map[string]any{
				"project":     v.project,
				"accountId":   gsaAccountID,
				"displayName": fmt.Sprintf("%s %s (%s)", env.Stack, d.Name, env.Name),
			},
		})
		add(&ir.Resource{
			ID:    d.Name + ".workload-identity",
			Type:  gcp.TypeServiceAccountIAMMember,
			Phase: ir.PhaseInfrastructure,
			Properties: map[string]any{
				"serviceAccountId": ir.Output{Resource: gsaNodeID, Name: "name"},
				"role":             "roles/iam.workloadIdentityUser",
				"member":           resname.Join("serviceAccount:", v.project, ".svc.id.goog[", v.namespace, "/", ksaName, "]"),
			},
		})
		gsaEmailVal = ir.Output{Resource: gsaNodeID, Name: "email"}
	}

	ksaNodeID := d.Name + ".account"
	ksaRef := ksaName
	if !existingSA {
		ksaMeta := metadataOf(env, v, d, ksaName)
		ksaAnn := map[string]any{}
		if gsaEmailVal != nil {
			ksaAnn["iam.gke.io/gcp-service-account"] = gsaEmailVal
		}
		if extra, ok := d.Settings["serviceAccountAnnotations"].(map[string]any); ok {
			for _, k := range slices.Sorted(maps.Keys(extra)) {
				ksaAnn[k] = extra[k]
			}
		}
		if len(ksaAnn) > 0 {
			ksaMeta["annotations"] = ksaAnn
		}
		add(&ir.Resource{
			ID:         ksaNodeID,
			Type:       kubernetes.TypeServiceAccount,
			Phase:      ir.PhaseInfrastructure,
			Properties: map[string]any{"metadata": ksaMeta},
		})
		ksaRef = ir.Output{Resource: ksaNodeID, Name: "metadata.name"}
	}

	// 2. Scoped K8s RBAC (Role + RoleBinding, optional ClusterRole + ClusterRoleBinding).
	if rawRules, ok := d.Settings["rbac"].([]any); ok && len(rawRules) > 0 {
		roleName := resname.Join(d.ResourceName, "-role")
		rbDeps := []string{d.Name + ".role"}
		if !existingSA {
			rbDeps = append([]string{ksaNodeID}, rbDeps...)
		}
		add(
			&ir.Resource{
				ID:    d.Name + ".role",
				Type:  TypeRole,
				Phase: ir.PhaseInfrastructure,
				Properties: map[string]any{
					"metadata": metadataOf(env, v, d, roleName),
					"rules":    rawRules,
				},
			},
			&ir.Resource{
				ID:        d.Name + ".rolebinding",
				Type:      TypeRoleBinding,
				Phase:     ir.PhaseInfrastructure,
				DependsOn: rbDeps,
				Properties: map[string]any{
					"metadata": metadataOf(env, v, d, roleName),
					"subjects": []any{map[string]any{
						"kind":      "ServiceAccount",
						"name":      ksaRef,
						"namespace": v.namespace,
					}},
					"roleRef": map[string]any{
						"apiGroup": "rbac.authorization.k8s.io",
						"kind":     "Role",
						"name":     roleName,
					},
				},
			},
		)
	}
	if rawClusterRules, ok := d.Settings["clusterRbac"].([]any); ok && len(rawClusterRules) > 0 {
		crName := resname.Join(v.namespace, "-", d.ResourceName, "-cluster-role")
		crbDeps := []string{d.Name + ".clusterrole"}
		if !existingSA {
			crbDeps = append([]string{ksaNodeID}, crbDeps...)
		}
		add(
			&ir.Resource{
				ID:    d.Name + ".clusterrole",
				Type:  TypeClusterRole,
				Phase: ir.PhaseInfrastructure,
				Properties: map[string]any{
					"metadata": map[string]any{
						"name": crName,
						"labels": map[string]any{
							nameLabel:      labelNameOf(env, d),
							partOfLabel:    kebab(env.Stack),
							managedByLabel: managedBy,
						},
					},
					"rules": rawClusterRules,
				},
			},
			&ir.Resource{
				ID:        d.Name + ".clusterrolebinding",
				Type:      TypeClusterRoleBinding,
				Phase:     ir.PhaseInfrastructure,
				DependsOn: crbDeps,
				Properties: map[string]any{
					"metadata": map[string]any{
						"name": crName,
						"labels": map[string]any{
							nameLabel:      labelNameOf(env, d),
							partOfLabel:    kebab(env.Stack),
							managedByLabel: managedBy,
						},
					},
					"subjects": []any{map[string]any{
						"kind":      "ServiceAccount",
						"name":      ksaRef,
						"namespace": v.namespace,
					}},
					"roleRef": map[string]any{
						"apiGroup": "rbac.authorization.k8s.io",
						"kind":     "ClusterRole",
						"name":     crName,
					},
				},
			},
		)
	}

	// 2b. Inline ConfigMaps owned by this workload, plus a deterministic SHA-256
	// checksum annotation so ConfigMap edits roll pods automatically. A member of
	// a parameterized environment has its own, named under its parameters, and
	// configMapName gives each reference below the same name.
	configMapName := configMapNames(env, d)
	var configMapNodeIDs []string
	var configMapChecksum string
	if rawCMs, ok := d.Settings["configMaps"].([]any); ok && len(rawCMs) > 0 {
		type cmEntry struct {
			name string
			data map[string]string
		}
		var hashed []cmEntry
		for _, item := range rawCMs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			cmName, _ := m["name"].(string)
			if cmName == "" {
				continue
			}
			cmMeta := metadataOf(env, v, d, configMapName(cmName))
			if extraLabels, ok := m["labels"].(map[string]any); ok && len(extraLabels) > 0 {
				lbls := cmMeta["labels"].(map[string]any)
				for _, k := range slices.Sorted(maps.Keys(extraLabels)) {
					if lv, ok := extraLabels[k].(string); ok {
						lbls[k] = lv
					}
				}
			}
			cmData := map[string]any{}
			hashData := map[string]string{}
			if rawData, ok := m["data"].(map[string]any); ok {
				for _, k := range slices.Sorted(maps.Keys(rawData)) {
					if dv, ok := rawData[k].(string); ok {
						cmData[k] = dv
						hashData[k] = dv
					}
				}
			}
			cmNodeID := d.Name + ".configmap." + kebab(cmName)
			add(&ir.Resource{
				ID:    cmNodeID,
				Type:  TypeConfigMap,
				Phase: ir.PhaseInfrastructure,
				Properties: map[string]any{
					"metadata": cmMeta,
					"data":     cmData,
				},
			})
			configMapNodeIDs = append(configMapNodeIDs, cmNodeID)
			hashed = append(hashed, cmEntry{name: cmName, data: hashData})
		}
		if len(hashed) > 0 {
			slices.SortFunc(hashed, func(a, b cmEntry) int { return strings.Compare(a.name, b.name) })
			h := sha256.New()
			for _, cm := range hashed {
				_, _ = fmt.Fprintf(h, "%d:%s\n", len(cm.name), cm.name)
				for _, k := range slices.Sorted(maps.Keys(cm.data)) {
					val := cm.data[k]
					_, _ = fmt.Fprintf(h, "%d:%s=%d:%s\n", len(k), k, len(val), val)
				}
			}
			configMapChecksum = hex.EncodeToString(h.Sum(nil))
		}
	}

	// 3. Env bindings + Cloud SQL Auth Proxy instance detection.
	explicitEnvs := explicitEnvNamesOf(d)
	envs := slices.Clone(baseEnv)
	// Emit Downward API fieldRefEnv variables before literal bindings and extraEnv
	// so Kubernetes $(VAR) substitution in env values can expand them.
	if rawFieldRefs, ok := d.Settings["fieldRefEnv"].(map[string]any); ok && len(rawFieldRefs) > 0 {
		for _, k := range slices.Sorted(maps.Keys(rawFieldRefs)) {
			if fp, ok := rawFieldRefs[k].(string); ok && fp != "" {
				envs = append(envs, map[string]any{
					"name": k,
					"valueFrom": map[string]any{
						"fieldRef": map[string]any{"fieldPath": fp},
					},
				})
			}
		}
	}
	var cloudSQLInstances []any
	verifiesCallers := false
	for _, b := range d.Bindings {
		switch b.Source {
		case ir.BindingLiteral, ir.BindingPeer:
			value, err := envValue(b.Value)
			if err != nil {
				return registry.Lowered{}, gkePod{}, fmt.Errorf("binding %s: %w", b.Field, err)
			}
			envs = append(envs, map[string]any{"name": b.Field, "value": value})
		case ir.BindingParameter:
			envs = append(envs, map[string]any{"name": b.Field, "value": ir.Parameter(b.Parameter)})
		case ir.BindingSecret:
			if v.secretsMode == "kubernetes" {
				continue
			}
			envs = append(envs, map[string]any{"name": b.Field, "valueFrom": map[string]any{
				"secretKeyRef": map[string]any{"name": secretName(env.Stack, b.Secret), "key": secretKey},
			}})
		case ir.BindingDerived:
			verifiesCallers = verifiesCallers || b.CallersOf != ""
			inst := extractCloudSQLInstance(b.Value)
			if inst != nil {
				cloudSQLInstances = append(cloudSQLInstances, inst)
				// When the workload explicitly supplies <PREFIX>_URL (for example via
				// existingSecrets or extraEnv), omit derived <PREFIX>_CLOUD_SQL_*
				// variables because database config loaders reject having both set.
				if explicitEnvs[b.Field+"_URL"] {
					continue
				}
			}
			vars, err := ir.DerivedVariables(b.Field, b.Value)
			if err != nil {
				return registry.Lowered{}, gkePod{}, fmt.Errorf("binding %s: %w", b.Field, err)
			}
			for _, variable := range vars {
				if variable.Secret {
					secNodeID := d.Name + ".secret." + strings.ToLower(variable.Name)
					secName := resname.Join(d.ResourceName, "-", kebab(variable.Name))
					add(&ir.Resource{
						ID:    secNodeID,
						Type:  kubernetes.TypeSecret,
						Phase: ir.PhaseInfrastructure,
						Properties: map[string]any{
							"metadata":   metadataOf(env, v, d, secName),
							"stringData": map[string]any{secretKey: variable.Value},
						},
					})
					envs = append(envs, map[string]any{"name": variable.Name, "valueFrom": map[string]any{
						"secretKeyRef": map[string]any{"name": ir.Output{Resource: secNodeID, Name: "metadata.name"}, "key": secretKey},
					}})
					continue
				}
				envs = append(envs, map[string]any{"name": variable.Name, "value": variable.Value})
			}
		}
	}

	// Target-level extra plain environment variables (for example passwordless
	// Cloud SQL IAM database URLs whose schema field is typed as Secret<string>).
	if rawExtraEnv, ok := d.Settings["extraEnv"].(map[string]any); ok && len(rawExtraEnv) > 0 {
		for _, k := range slices.Sorted(maps.Keys(rawExtraEnv)) {
			if val, ok := rawExtraEnv[k].(string); ok {
				envs = append(envs, map[string]any{"name": k, "value": val})
			}
		}
	}

	// Existing K8s Secrets and ConfigMaps (managed outside this stack, e.g. by a base platform stack).
	if rawSecs, ok := d.Settings["existingSecrets"].([]any); ok {
		for _, item := range rawSecs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			envName, _ := m["env"].(string)
			secName, _ := m["name"].(string)
			keyName, _ := m["key"].(string)
			if envName == "" || secName == "" || keyName == "" {
				continue
			}
			ref := map[string]any{"name": secName, "key": keyName}
			if opt, ok := m["optional"].(bool); ok {
				ref["optional"] = opt
			}
			envs = append(envs, map[string]any{
				"name":      envName,
				"valueFrom": map[string]any{"secretKeyRef": ref},
			})
		}
	}
	if rawCMs, ok := d.Settings["existingConfigMaps"].([]any); ok {
		for _, item := range rawCMs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			envName, _ := m["env"].(string)
			cmName, _ := m["name"].(string)
			keyName, _ := m["key"].(string)
			if envName == "" || cmName == "" || keyName == "" {
				continue
			}
			ref := map[string]any{"name": configMapName(cmName), "key": keyName}
			if opt, ok := m["optional"].(bool); ok {
				ref["optional"] = opt
			}
			envs = append(envs, map[string]any{
				"name":      envName,
				"valueFrom": map[string]any{"configMapKeyRef": ref},
			})
		}
	}

	if podNameEnv, ok := d.Settings["podNameEnv"].(string); ok && podNameEnv != "" {
		envs = append(envs, map[string]any{
			"name": podNameEnv,
			"valueFrom": map[string]any{
				"fieldRef": map[string]any{"fieldPath": "metadata.name"},
			},
		})
	}
	// Deduplicate env entries by name (last writer wins, preserving first-seen
	// order) so explicit bindings and existingSecrets/existingConfigMaps cleanly
	// supersede baseEnv defaults or generated Secret Manager refs.
	envs = dedupeEnvVars(envs)

	// 4. Container spec (prebuilt image + command/args, hardened securityContext).
	img := v.imageRepository + "/" + kebab(d.Name)
	if override, ok := d.Settings["image"].(string); ok && override != "" {
		img = override
	}
	if d.Prebuilt != nil && d.Prebuilt.Image != "" {
		img = d.Prebuilt.Image
	}
	readOnlyRootFS := true
	if ro, ok := d.Settings["readOnlyRootFilesystem"].(bool); ok {
		readOnlyRootFS = ro
	}
	cpuReq := settingString(d.Settings, "cpu", defaultCPU)
	memReq := settingString(d.Settings, "memory", defaultMemory)
	requests := map[string]any{"cpu": cpuReq, "memory": memReq}
	limits := map[string]any{"memory": settingString(d.Settings, "memoryLimit", memReq)}
	if cpuLim, ok := d.Settings["cpuLimit"].(string); ok && cpuLim != "" {
		limits["cpu"] = cpuLim
	}
	if ephReq, ok := d.Settings["ephemeralStorage"].(string); ok && ephReq != "" {
		requests["ephemeral-storage"] = ephReq
	}
	if ephLim, ok := d.Settings["ephemeralStorageLimit"].(string); ok && ephLim != "" {
		limits["ephemeral-storage"] = ephLim
	}
	containerSecCtx := map[string]any{
		"allowPrivilegeEscalation": false,
		"readOnlyRootFilesystem":   readOnlyRootFS,
		"capabilities":             map[string]any{"drop": []any{"ALL"}},
	}
	if sp, ok := d.Settings["seccompProfile"].(string); ok && sp != "" {
		containerSecCtx["seccompProfile"] = map[string]any{"type": sp}
	}
	container := map[string]any{
		"name":  kebab(d.Name),
		"image": img,
		"resources": map[string]any{
			"requests": requests,
			"limits":   limits,
		},
		"securityContext": containerSecCtx,
	}
	if cmds, ok := settingStringSlice(d.Settings, "command"); ok && len(cmds) > 0 {
		container["command"] = cmds
	} else if d.Prebuilt != nil && len(d.Prebuilt.Command) > 0 {
		cmds := make([]any, len(d.Prebuilt.Command))
		for i, c := range d.Prebuilt.Command {
			cmds[i] = c
		}
		container["command"] = cmds
	}
	if args, ok := settingStringSlice(d.Settings, "args"); ok {
		container["args"] = args
	} else if d.Prebuilt != nil && len(d.Prebuilt.Args) > 0 {
		args := make([]any, len(d.Prebuilt.Args))
		for i, a := range d.Prebuilt.Args {
			args[i] = a
		}
		container["args"] = args
	}
	if len(envs) > 0 {
		container["env"] = envs
	}

	containers := []any{container}
	var volumes []any
	var mounts []any

	// Projected tokens for in-cluster service-to-service calls.
	for _, b := range d.Bindings {
		if b.Source != ir.BindingDerived || b.Edge == "" {
			continue
		}
		m, ok := b.Value.(map[string]any)
		if !ok {
			continue
		}
		cred, ok := m["credential"].(map[string]any)
		if !ok {
			continue
		}
		tokFile, _ := cred["tokenFile"].(string)
		urlVal := m["url"]
		if tokFile == "" || urlVal == nil {
			continue
		}
		dir := strings.TrimSuffix(tokFile, "/token")
		slug := kebab(strings.TrimPrefix(dir, callsTokenDir+"/"))
		volName := "call-token-" + slug
		volumes = append(volumes, map[string]any{
			"name": volName,
			"projected": map[string]any{
				"sources": []any{map[string]any{
					"serviceAccountToken": map[string]any{
						"audience":          urlVal,
						"expirationSeconds": tokenLifetime,
						"path":              "token",
					},
				}},
			},
		})
		mounts = append(mounts, map[string]any{
			"name":      volName,
			"mountPath": dir,
			"readOnly":  true,
		})
	}

	// Track declared pod volume names so main container and sidecars can share
	// volumes without emitting duplicate entries in pod.spec.volumes.
	volumeSet := map[string]bool{}
	addVolume := func(name string, vol map[string]any) {
		if name == "" || volumeSet[name] {
			return
		}
		volumeSet[name] = true
		volumes = append(volumes, vol)
	}

	// EmptyDir scratch/spill volumes (e.g. /tmp, /tmp/datafusion-spill, /spill).
	// mountPath is optional so a volume can be created exclusively for sidecars.
	if rawVols, ok := d.Settings["emptyDirVolumes"].([]any); ok {
		for _, item := range rawVols {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			vName, _ := m["name"].(string)
			if vName == "" {
				continue
			}
			emptyDir := map[string]any{}
			if sz, ok := m["sizeLimit"].(string); ok && sz != "" {
				emptyDir["sizeLimit"] = sz
			}
			if med, ok := m["medium"].(string); ok && med != "" {
				emptyDir["medium"] = med
			}
			addVolume(vName, map[string]any{
				"name":     vName,
				"emptyDir": emptyDir,
			})
			if mPath, ok := m["mountPath"].(string); ok && mPath != "" {
				mounts = append(mounts, map[string]any{
					"name":      vName,
					"mountPath": mPath,
				})
			}
		}
	}

	// ConfigMap volumes (optional mountPath for sidecar-only mounts).
	if rawVols, ok := d.Settings["configMapVolumes"].([]any); ok {
		for _, item := range rawVols {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			vName, _ := m["name"].(string)
			cmName, _ := m["configMapName"].(string)
			if vName == "" || cmName == "" {
				continue
			}
			cmSrc := map[string]any{"name": configMapName(cmName)}
			if opt, ok := m["optional"].(bool); ok {
				cmSrc["optional"] = opt
			}
			addVolume(vName, map[string]any{
				"name":      vName,
				"configMap": cmSrc,
			})
			if mPath, ok := m["mountPath"].(string); ok && mPath != "" {
				vm := map[string]any{
					"name":      vName,
					"mountPath": mPath,
					"readOnly":  true,
				}
				if ro, ok := m["readOnly"].(bool); ok {
					vm["readOnly"] = ro
				}
				if sp, ok := m["subPath"].(string); ok && sp != "" {
					vm["subPath"] = sp
				}
				mounts = append(mounts, vm)
			}
		}
	}

	// Secret volumes (optional mountPath for sidecar-only mounts).
	if rawVols, ok := d.Settings["secretVolumes"].([]any); ok {
		for _, item := range rawVols {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			vName, _ := m["name"].(string)
			secName, _ := m["secretName"].(string)
			if vName == "" || secName == "" {
				continue
			}
			secSrc := map[string]any{"secretName": secName}
			if opt, ok := m["optional"].(bool); ok {
				secSrc["optional"] = opt
			}
			if rawItems, ok := m["items"].([]any); ok && len(rawItems) > 0 {
				var items []any
				for _, ri := range rawItems {
					im, ok := ri.(map[string]any)
					if !ok {
						continue
					}
					k, _ := im["key"].(string)
					p, _ := im["path"].(string)
					if k != "" && p != "" {
						items = append(items, map[string]any{"key": k, "path": p})
					}
				}
				if len(items) > 0 {
					secSrc["items"] = items
				}
			}
			addVolume(vName, map[string]any{
				"name":   vName,
				"secret": secSrc,
			})
			if mPath, ok := m["mountPath"].(string); ok && mPath != "" {
				vm := map[string]any{
					"name":      vName,
					"mountPath": mPath,
					"readOnly":  true,
				}
				if ro, ok := m["readOnly"].(bool); ok {
					vm["readOnly"] = ro
				}
				if sp, ok := m["subPath"].(string); ok && sp != "" {
					vm["subPath"] = sp
				}
				mounts = append(mounts, vm)
			}
		}
	}

	// Extra sidecar containers (for example auth/TLS proxies).
	var sidecarSvcPorts []any
	if rawSidecars, ok := d.Settings["extraContainers"].([]any); ok {
		for _, item := range rawSidecars {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			sc, scSvcPorts := lowerSidecarContainer(m, configMapName)
			if sc == nil {
				continue
			}
			containers = append(containers, sc)
			sidecarSvcPorts = append(sidecarSvcPorts, scSvcPorts...)
		}
	}

	// Cloud SQL Auth Proxy sidecar for stack-managed Cloud SQL databases (unix socket)
	// and/or adopted shared Cloud SQL instances (TCP or unix socket via cloudSqlConnections).
	var existingCloudSQLArgs []any
	existingCloudSQLSet := map[string]bool{}
	existingNeedsUnixSocket := false
	if rawConns, ok := d.Settings["cloudSqlConnections"].([]any); ok {
		for _, item := range rawConns {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			inst, _ := m["instance"].(string)
			if inst == "" {
				continue
			}
			existingCloudSQLSet[inst] = true
			var p int
			switch pv := m["port"].(type) {
			case float64:
				p = int(pv)
			case int:
				p = pv
			}
			if p > 0 {
				existingCloudSQLArgs = append(existingCloudSQLArgs, fmt.Sprintf("%s?port=%d", inst, p))
			} else {
				existingCloudSQLArgs = append(existingCloudSQLArgs, inst)
				existingNeedsUnixSocket = true
			}
		}
	}
	var managedCloudSQLInstances []any
	for _, inst := range cloudSQLInstances {
		if s, ok := inst.(string); ok && existingCloudSQLSet[s] {
			continue
		}
		managedCloudSQLInstances = append(managedCloudSQLInstances, inst)
	}
	var initContainers []any
	if (len(managedCloudSQLInstances) > 0 && v.cloudSqlMode == "proxy") || len(existingCloudSQLArgs) > 0 {
		proxyArgs := []any{"--auto-iam-authn", "--structured-logs"}
		if v.cloudSqlPrivateIp {
			proxyArgs = append(proxyArgs, "--private-ip")
		}
		if nativeSidecar {
			proxyArgs = append(proxyArgs, "--max-sigterm-delay=30s", "--http-address=0.0.0.0", "--http-port=9090", "--health-check")
		}
		needsSocket := (len(managedCloudSQLInstances) > 0 && v.cloudSqlMode == "proxy") || existingNeedsUnixSocket
		var proxyMounts []any
		if needsSocket {
			volumes = append(volumes, map[string]any{
				"name":     "cloudsql",
				"emptyDir": map[string]any{},
			})
			mounts = append(mounts, map[string]any{
				"name":      "cloudsql",
				"mountPath": "/cloudsql",
			})
			proxyArgs = append(proxyArgs, "--unix-socket=/cloudsql")
			proxyMounts = []any{map[string]any{"name": "cloudsql", "mountPath": "/cloudsql"}}
		}
		if v.cloudSqlMode == "proxy" {
			proxyArgs = append(proxyArgs, managedCloudSQLInstances...)
		}
		proxyArgs = append(proxyArgs, existingCloudSQLArgs...)
		proxyContainer := map[string]any{
			"name":  "cloud-sql-proxy",
			"image": v.cloudSqlProxyImage,
			"args":  proxyArgs,
			"securityContext": map[string]any{
				"allowPrivilegeEscalation": false,
				"readOnlyRootFilesystem":   true,
				"runAsNonRoot":             true,
				"capabilities":             map[string]any{"drop": []any{"ALL"}},
			},
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "50m", "memory": "64Mi"},
				"limits":   map[string]any{"memory": "128Mi"},
			},
		}
		if len(proxyMounts) > 0 {
			proxyContainer["volumeMounts"] = proxyMounts
		}
		if nativeSidecar {
			// Kubernetes native sidecar (1.29+): starts before job containers and
			// receives SIGTERM automatically when main containers exit so CronJobs
			// terminate cleanly instead of hanging on the proxy.
			proxyContainer["restartPolicy"] = "Always"
			proxyContainer["startupProbe"] = map[string]any{
				"httpGet":          map[string]any{"path": "/startup", "port": 9090},
				"periodSeconds":    2,
				"timeoutSeconds":   2,
				"failureThreshold": 30,
			}
			initContainers = append(initContainers, proxyContainer)
		} else {
			containers = append(containers, proxyContainer)
		}
	}
	if len(mounts) > 0 {
		container["volumeMounts"] = mounts
	}

	podSecCtx := map[string]any{
		"runAsNonRoot":   true,
		"runAsUser":      65532,
		"runAsGroup":     65532,
		"seccompProfile": map[string]any{"type": "RuntimeDefault"},
	}
	if fsg, ok := settingInt(d.Settings, "fsGroup"); ok && fsg >= 1 {
		podSecCtx["fsGroup"] = fsg
	}
	spec := map[string]any{
		"serviceAccountName": ksaRef,
		"securityContext":    podSecCtx,
		"containers":         containers,
	}
	if len(initContainers) > 0 {
		spec["initContainers"] = initContainers
	}
	if len(volumes) > 0 {
		spec["volumes"] = volumes
	}
	rbacList, _ := d.Settings["rbac"].([]any)
	clusterRbacList, _ := d.Settings["clusterRbac"].([]any)
	if explicitAutomount, ok := d.Settings["automountServiceAccountToken"].(bool); ok {
		spec["automountServiceAccountToken"] = explicitAutomount
	} else if verifiesCallers || len(rbacList) > 0 || len(clusterRbacList) > 0 {
		spec["automountServiceAccountToken"] = true
	}
	if rc, ok := d.Settings["runtimeClassName"].(string); ok && rc != "" {
		spec["runtimeClassName"] = rc
	}
	if ns, ok := d.Settings["nodeSelector"].(map[string]any); ok && len(ns) > 0 {
		spec["nodeSelector"] = ns
	}
	if aff := lowerAffinity(env, d); aff != nil {
		spec["affinity"] = aff
	}
	if tol, ok := d.Settings["tolerations"].([]any); ok && len(tol) > 0 {
		spec["tolerations"] = tol
	}
	if grace, ok := d.Settings["terminationGracePeriodSeconds"]; ok {
		spec["terminationGracePeriodSeconds"] = grace
	}
	if rawAliases, ok := d.Settings["hostAliases"].([]any); ok && len(rawAliases) > 0 {
		var aliases []any
		for _, item := range rawAliases {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			ip, _ := m["ip"].(string)
			hosts, hasHosts := settingStringSlice(m, "hostnames")
			if ip == "" || !hasHosts || len(hosts) == 0 {
				continue
			}
			aliases = append(aliases, map[string]any{
				"ip":        ip,
				"hostnames": hosts,
			})
		}
		if len(aliases) > 0 {
			spec["hostAliases"] = aliases
		}
	}

	meta := map[string]any{"labels": labelsOf(env, d)}
	annOut := map[string]any{}
	if configMapChecksum != "" {
		annOut["superschematic.dev/configmap-checksum"] = configMapChecksum
	}
	if ann, ok := d.Settings["podAnnotations"].(map[string]any); ok && len(ann) > 0 {
		for _, k := range slices.Sorted(maps.Keys(ann)) {
			annOut[k] = ann[k]
		}
	}
	if len(annOut) > 0 {
		meta["annotations"] = annOut
	}
	return out, gkePod{
		metadata:         meta,
		spec:             spec,
		container:        container,
		extraSvcPorts:    sidecarSvcPorts,
		configMapNodeIDs: configMapNodeIDs,
	}, nil
}

// lowerSidecarContainer lowers one of a workload's extraContainers, and the
// Service ports it adds. configMapName is the workload's configMapNames.
func lowerSidecarContainer(m map[string]any, configMapName func(string) any) (map[string]any, []any) {
	cName, _ := m["name"].(string)
	cImage, _ := m["image"].(string)
	if cName == "" || cImage == "" {
		return nil, nil
	}
	roRootFS := true
	if ro, ok := m["readOnlyRootFilesystem"].(bool); ok {
		roRootFS = ro
	}
	secCtx := map[string]any{
		"allowPrivilegeEscalation": false,
		"readOnlyRootFilesystem":   roRootFS,
		"capabilities":             map[string]any{"drop": []any{"ALL"}},
	}
	if uid, ok := settingInt(m, "runAsUser"); ok && uid > 0 {
		secCtx["runAsUser"] = uid
	}
	if gid, ok := settingInt(m, "runAsGroup"); ok && gid > 0 {
		secCtx["runAsGroup"] = gid
	}
	sc := map[string]any{
		"name":            cName,
		"image":           cImage,
		"securityContext": secCtx,
	}
	if cmds, ok := settingStringSlice(m, "command"); ok && len(cmds) > 0 {
		sc["command"] = cmds
	}
	if args, ok := settingStringSlice(m, "args"); ok {
		sc["args"] = args
	}
	requests := map[string]any{}
	limits := map[string]any{}
	if v, ok := m["cpu"].(string); ok && v != "" {
		requests["cpu"] = v
	}
	if v, ok := m["memory"].(string); ok && v != "" {
		requests["memory"] = v
	}
	if v, ok := m["cpuLimit"].(string); ok && v != "" {
		limits["cpu"] = v
	}
	if v, ok := m["memoryLimit"].(string); ok && v != "" {
		limits["memory"] = v
	}
	if len(requests) > 0 || len(limits) > 0 {
		res := map[string]any{}
		if len(requests) > 0 {
			res["requests"] = requests
		}
		if len(limits) > 0 {
			res["limits"] = limits
		}
		sc["resources"] = res
	}
	var cPorts, svcPorts []any
	if rawPorts, ok := m["ports"].([]any); ok {
		for _, item := range rawPorts {
			pm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			pName, _ := pm["name"].(string)
			cPort, _ := settingInt(pm, "containerPort")
			sPort, _ := settingInt(pm, "servicePort")
			if pName == "" || cPort < 1 {
				continue
			}
			cPorts = append(cPorts, map[string]any{"name": pName, "containerPort": cPort, "protocol": "TCP"})
			if sPort > 0 {
				svcPorts = append(svcPorts, map[string]any{"name": pName, "port": sPort, "targetPort": pName, "protocol": "TCP"})
			}
		}
	}
	if len(cPorts) > 0 {
		sc["ports"] = cPorts
	}
	var scEnvs []any
	if rawEnv, ok := m["env"].(map[string]any); ok {
		for _, k := range slices.Sorted(maps.Keys(rawEnv)) {
			if val, ok := rawEnv[k].(string); ok {
				scEnvs = append(scEnvs, map[string]any{"name": k, "value": val})
			}
		}
	}
	if rawSecs, ok := m["existingSecrets"].([]any); ok {
		for _, item := range rawSecs {
			rm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			envName, _ := rm["env"].(string)
			secName, _ := rm["name"].(string)
			secKey, _ := rm["key"].(string)
			if envName == "" || secName == "" || secKey == "" {
				continue
			}
			ref := map[string]any{"name": secName, "key": secKey}
			if opt, ok := rm["optional"].(bool); ok {
				ref["optional"] = opt
			}
			scEnvs = append(scEnvs, map[string]any{
				"name":      envName,
				"valueFrom": map[string]any{"secretKeyRef": ref},
			})
		}
	}
	if rawCMs, ok := m["existingConfigMaps"].([]any); ok {
		for _, item := range rawCMs {
			rm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			envName, _ := rm["env"].(string)
			cmName, _ := rm["name"].(string)
			cmKey, _ := rm["key"].(string)
			if envName == "" || cmName == "" || cmKey == "" {
				continue
			}
			ref := map[string]any{"name": configMapName(cmName), "key": cmKey}
			if opt, ok := rm["optional"].(bool); ok {
				ref["optional"] = opt
			}
			scEnvs = append(scEnvs, map[string]any{
				"name":      envName,
				"valueFrom": map[string]any{"configMapKeyRef": ref},
			})
		}
	}
	if len(scEnvs) > 0 {
		sc["env"] = scEnvs
	}
	if rawMounts, ok := m["volumeMounts"].([]any); ok {
		var scMounts []any
		for _, item := range rawMounts {
			vm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			vName, _ := vm["name"].(string)
			mPath, _ := vm["mountPath"].(string)
			if vName == "" || mPath == "" {
				continue
			}
			entry := map[string]any{"name": vName, "mountPath": mPath}
			if sp, ok := vm["subPath"].(string); ok && sp != "" {
				entry["subPath"] = sp
			}
			if ro, ok := vm["readOnly"].(bool); ok {
				entry["readOnly"] = ro
			}
			scMounts = append(scMounts, entry)
		}
		if len(scMounts) > 0 {
			sc["volumeMounts"] = scMounts
		}
	}
	if tcpPort, hasTCP := m["tcpProbePort"]; hasTCP && tcpPort != nil && tcpPort != "" {
		sc["readinessProbe"] = map[string]any{
			"tcpSocket":        map[string]any{"port": tcpPort},
			"periodSeconds":    5,
			"timeoutSeconds":   1,
			"failureThreshold": 3,
		}
		sc["livenessProbe"] = map[string]any{
			"tcpSocket":        map[string]any{"port": tcpPort},
			"periodSeconds":    10,
			"timeoutSeconds":   1,
			"failureThreshold": 3,
		}
	} else {
		if rPath, ok := m["readinessPath"].(string); ok && rPath != "" {
			rPort := m["readinessPort"]
			if rPort == nil && len(cPorts) > 0 {
				rPort = cPorts[0].(map[string]any)["name"]
			}
			hg := map[string]any{"path": rPath, "port": rPort}
			if scheme, ok := m["readinessScheme"].(string); ok && scheme != "" {
				hg["scheme"] = scheme
			}
			sc["readinessProbe"] = map[string]any{
				"httpGet":          hg,
				"periodSeconds":    5,
				"timeoutSeconds":   2,
				"failureThreshold": 3,
			}
		}
		if lPath, ok := m["livenessPath"].(string); ok && lPath != "" {
			lPort := m["livenessPort"]
			if lPort == nil {
				lPort = m["readinessPort"]
			}
			if lPort == nil && len(cPorts) > 0 {
				lPort = cPorts[0].(map[string]any)["name"]
			}
			hg := map[string]any{"path": lPath, "port": lPort}
			if scheme, ok := m["livenessScheme"].(string); ok && scheme != "" {
				hg["scheme"] = scheme
			}
			sc["livenessProbe"] = map[string]any{
				"httpGet":          hg,
				"periodSeconds":    15,
				"timeoutSeconds":   2,
				"failureThreshold": 3,
			}
		}
	}
	return sc, svcPorts
}

func lowerIngressRule(env registry.StackEnvironment, rm map[string]any) map[string]any {
	rawFrom, ok := rm["from"].([]any)
	if !ok || len(rawFrom) == 0 {
		return nil
	}
	var from []any
	for _, item := range rawFrom {
		pm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		peer := map[string]any{}
		if cidr, ok := pm["cidr"].(string); ok && cidr != "" {
			ipBlock := map[string]any{"cidr": cidr}
			if except, ok := settingStringSlice(pm, "except"); ok && len(except) > 0 {
				ipBlock["except"] = except
			}
			peer["ipBlock"] = ipBlock
		}
		if nsSel := lowerNamespaceSelector(pm); nsSel != nil {
			peer["namespaceSelector"] = nsSel
		}
		podSel := map[string]any{}
		if rawLabels, ok := pm["podLabels"].(map[string]any); ok && len(rawLabels) > 0 {
			ml := make(map[string]any, len(rawLabels))
			for _, k := range slices.Sorted(maps.Keys(rawLabels)) {
				if v, ok := rawLabels[k].(string); ok {
					ml[k] = v
				}
			}
			if len(ml) > 0 {
				podSel["matchLabels"] = ml
			}
		}
		if names, ok := settingStringSlice(pm, "podNames"); ok && len(names) > 0 {
			podSel["matchExpressions"] = []any{map[string]any{
				"key":      nameLabel,
				"operator": "In",
				"values":   podNameValues(env, pm, names),
			}}
		}
		if len(podSel) > 0 {
			peer["podSelector"] = podSel
		}
		if len(peer) > 0 {
			from = append(from, peer)
		}
	}
	if len(from) == 0 {
		return nil
	}
	rule := map[string]any{"from": from}
	if rawPorts, ok := rm["ports"].([]any); ok && len(rawPorts) > 0 {
		var ports []any
		for _, item := range rawPorts {
			switch pv := item.(type) {
			case float64:
				if pv >= 1 {
					ports = append(ports, map[string]any{"port": int(pv), "protocol": "TCP"})
				}
			case int:
				if pv >= 1 {
					ports = append(ports, map[string]any{"port": pv, "protocol": "TCP"})
				}
			}
		}
		if len(ports) > 0 {
			rule["ports"] = ports
		}
	}
	return rule
}

func lowerEgressRule(env registry.StackEnvironment, rm map[string]any) map[string]any {
	rule := map[string]any{}
	if rawTo, ok := rm["to"].([]any); ok && len(rawTo) > 0 {
		var to []any
		for _, item := range rawTo {
			pm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			peer := map[string]any{}
			if cidr, ok := pm["cidr"].(string); ok && cidr != "" {
				ipBlock := map[string]any{"cidr": cidr}
				if except, ok := settingStringSlice(pm, "except"); ok && len(except) > 0 {
					ipBlock["except"] = except
				}
				peer["ipBlock"] = ipBlock
			}
			if nsSel := lowerNamespaceSelector(pm); nsSel != nil {
				peer["namespaceSelector"] = nsSel
			}
			podSel := map[string]any{}
			if rawLabels, ok := pm["podLabels"].(map[string]any); ok && len(rawLabels) > 0 {
				ml := make(map[string]any, len(rawLabels))
				for _, k := range slices.Sorted(maps.Keys(rawLabels)) {
					if v, ok := rawLabels[k].(string); ok {
						ml[k] = v
					}
				}
				if len(ml) > 0 {
					podSel["matchLabels"] = ml
				}
			}
			if names, ok := settingStringSlice(pm, "podNames"); ok && len(names) > 0 {
				podSel["matchExpressions"] = []any{map[string]any{
					"key":      nameLabel,
					"operator": "In",
					"values":   podNameValues(env, pm, names),
				}}
			}
			if len(podSel) > 0 {
				peer["podSelector"] = podSel
			}
			if len(peer) > 0 {
				to = append(to, peer)
			}
		}
		if len(to) > 0 {
			rule["to"] = to
		}
	}
	if rawPorts, ok := rm["ports"].([]any); ok && len(rawPorts) > 0 {
		var ports []any
		for _, item := range rawPorts {
			pm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			p, ok := settingInt(pm, "port")
			if !ok || p < 1 {
				continue
			}
			proto := "TCP"
			if pr, ok := pm["protocol"].(string); ok && pr != "" {
				proto = pr
			}
			ports = append(ports, map[string]any{"port": p, "protocol": proto})
		}
		if len(ports) > 0 {
			rule["ports"] = ports
		}
	}
	if len(rule) == 0 {
		return nil
	}
	return rule
}

func lowerEgressRules(env registry.StackEnvironment, d ir.ResolvedDeployable) ([]any, bool) {
	rawRules, ok := d.Settings["egressRules"].([]any)
	if !ok {
		return nil, false
	}
	egress := []any{}
	for _, item := range rawRules {
		rm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if rule := lowerEgressRule(env, rm); rule != nil {
			egress = append(egress, rule)
		}
	}
	return egress, true
}

// explicitEnvNamesOf returns the set of environment variable names explicitly
// configured on a workload via literal/parameter bindings, extraEnv,
// existingSecrets, or existingConfigMaps.
func explicitEnvNamesOf(d ir.ResolvedDeployable) map[string]bool {
	out := map[string]bool{}
	for _, b := range d.Bindings {
		if b.Source == ir.BindingLiteral || b.Source == ir.BindingParameter {
			out[b.Field] = true
		}
	}
	if rawExtra, ok := d.Settings["extraEnv"].(map[string]any); ok {
		for k := range rawExtra {
			out[k] = true
		}
	}
	for _, key := range []string{"existingSecrets", "existingConfigMaps"} {
		if rawList, ok := d.Settings[key].([]any); ok {
			for _, item := range rawList {
				if m, ok := item.(map[string]any); ok {
					if envName, _ := m["env"].(string); envName != "" {
						out[envName] = true
					}
				}
			}
		}
	}
	return out
}

func extractCloudSQLInstance(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	cs, ok := m["cloudSql"].(map[string]any)
	if !ok {
		return nil
	}
	return cs["instance"]
}

func lowerServing(ctx registry.PlatformContext, probePath string) (registry.Lowered, error) {
	d := ctx.Deployable
	if !isEnabled(d) {
		return registry.Lowered{}, nil
	}
	if err := checkMemberHosts(ctx); err != nil {
		return registry.Lowered{}, err
	}
	env := ctx.Environment
	v := valuesOf(env)
	port := containerPortOf(d)

	out, p, err := lowerPod(ctx, []any{map[string]any{"name": "PORT", "value": fmt.Sprint(port)}}, false)
	if err != nil {
		return registry.Lowered{}, err
	}
	add := func(res ...*ir.Resource) {
		for _, r := range res {
			attachK8sProvider(v, r)
			out.Resources = append(out.Resources, r)
		}
	}

	primaryPortName := primaryPortNameOf(d)
	containerPorts := []any{map[string]any{"name": primaryPortName, "containerPort": port, "protocol": "TCP"}}
	var extraSvcPorts []any
	if rawExtra, ok := d.Settings["extraPorts"].([]any); ok {
		for _, item := range rawExtra {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			pName, _ := m["name"].(string)
			var cPort, sPort int
			switch v := m["containerPort"].(type) {
			case float64:
				cPort = int(v)
			case int:
				cPort = v
			}
			switch v := m["servicePort"].(type) {
			case float64:
				sPort = int(v)
			case int:
				sPort = v
			}
			if pName == "" || cPort < 1 {
				continue
			}
			containerPorts = append(containerPorts, map[string]any{"name": pName, "containerPort": cPort, "protocol": "TCP"})
			if sPort > 0 {
				sp := map[string]any{"name": pName, "port": sPort, "targetPort": pName, "protocol": "TCP"}
				if ap, ok := m["appProtocol"].(string); ok && ap != "" {
					sp["appProtocol"] = ap
				}
				extraSvcPorts = append(extraSvcPorts, sp)
			}
		}
	}
	p.container["ports"] = containerPorts
	readyPath := settingString(d.Settings, "readinessPath", probePath)
	livePath := settingString(d.Settings, "livenessPath", livenessPath)
	readyPort := any(primaryPortName)
	if rp, ok := d.Settings["readinessPort"]; ok && rp != nil && rp != "" {
		readyPort = rp
	}
	livePort := any(primaryPortName)
	if lp, ok := d.Settings["livenessPort"]; ok && lp != nil && lp != "" {
		livePort = lp
	}
	if rawReady, ok := d.Settings["readinessProbe"].(map[string]any); ok {
		if rp := lowerProbe(rawReady, readyPort); rp != nil {
			p.container["readinessProbe"] = rp
		}
	} else if readyPath != "" {
		p.container["readinessProbe"] = map[string]any{
			"httpGet":          map[string]any{"path": readyPath, "port": readyPort},
			"periodSeconds":    5,
			"timeoutSeconds":   4,
			"failureThreshold": 2,
		}
	}
	if rawLive, ok := d.Settings["livenessProbe"].(map[string]any); ok {
		if lp := lowerProbe(rawLive, livePort); lp != nil {
			p.container["livenessProbe"] = lp
		}
	} else if readyPath != "" {
		p.container["livenessProbe"] = map[string]any{
			"httpGet":          map[string]any{"path": livePath, "port": livePort},
			"periodSeconds":    15,
			"timeoutSeconds":   4,
			"failureThreshold": 3,
		}
	}
	if rawStart, ok := d.Settings["startupProbe"].(map[string]any); ok {
		if sp := lowerProbe(rawStart, readyPort); sp != nil {
			p.container["startupProbe"] = sp
		}
	}

	replicas := any(defaultReplicas)
	if n, ok := d.Settings["replicas"]; ok {
		replicas = n
	} else if n, ok := d.Settings["minReplicas"]; ok {
		replicas = n
	}
	deploySpec := map[string]any{
		"replicas": replicas,
		"selector": map[string]any{"matchLabels": selectorOf(env, d)},
		"template": p.template(),
	}
	if strat, ok := d.Settings["strategy"].(string); ok && strat != "" {
		deploySpec["strategy"] = map[string]any{"type": strat}
	}
	add(&ir.Resource{
		ID:        d.Name + ".deployment",
		Type:      kubernetes.TypeDeployment,
		DependsOn: slices.Clone(p.configMapNodeIDs),
		Properties: map[string]any{
			"metadata": metadataOf(env, v, d, d.ResourceName),
			"spec":     deploySpec,
		},
	})

	// Optional HPA when minReplicas or maxReplicas is configured.
	if maxR, hasMax := d.Settings["maxReplicas"]; hasMax {
		minR := any(1)
		if m, ok := d.Settings["minReplicas"]; ok {
			minR = m
		}
		hpaSpec := map[string]any{
			"scaleTargetRef": map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"name":       d.ResourceName,
			},
			"minReplicas": minR,
			"maxReplicas": maxR,
			"metrics":     lowerHPAMetrics(d),
		}
		if beh := lowerHPABehavior(d); beh != nil {
			hpaSpec["behavior"] = beh
		}
		add(&ir.Resource{
			ID:        d.Name + ".hpa",
			Type:      TypeHPA,
			DependsOn: []string{d.Name + ".deployment"},
			Properties: map[string]any{
				"metadata": metadataOf(env, v, d, d.ResourceName),
				"spec":     hpaSpec,
			},
		})
	}

	// Optional PDB when minAvailable or maxUnavailable is configured.
	minAvail, hasMinAvail := d.Settings["minAvailable"]
	maxUnavail, hasMaxUnavail := d.Settings["maxUnavailable"]
	if hasMinAvail || hasMaxUnavail {
		pdbSpec := map[string]any{
			"selector": map[string]any{"matchLabels": selectorOf(env, d)},
		}
		if hasMinAvail {
			pdbSpec["minAvailable"] = minAvail
		} else {
			pdbSpec["maxUnavailable"] = maxUnavail
		}
		add(&ir.Resource{
			ID:   d.Name + ".pdb",
			Type: TypePDB,
			Properties: map[string]any{
				"metadata": metadataOf(env, v, d, d.ResourceName),
				"spec":     pdbSpec,
			},
		})
	}

	// Service: ClusterIP when internal or behind GKE Gateway API; LoadBalancer only if exposed without Gateway
	// (unless serviceType explicitly overrides it, e.g. ClusterIP in an environment without a Gateway).
	svcType := "ClusterIP"
	if explicitSvcType, ok := d.Settings["serviceType"].(string); ok && explicitSvcType != "" {
		svcType = explicitSvcType
	} else if d.Exposed && v.gateway == nil {
		svcType = "LoadBalancer"
	}
	headless, _ := d.Settings["headless"].(bool)
	if headless && svcType == "LoadBalancer" {
		return registry.Lowered{}, fmt.Errorf("%s: headless service cannot use serviceType LoadBalancer", d.Name)
	}
	primarySvcName := primaryServiceNameOf(env, d)
	primarySvcPort, explicitSvcPort := servicePortOf(d)
	exposePrimary := true
	if ep, ok := d.Settings["exposePrimaryPort"].(bool); ok {
		exposePrimary = ep
	}
	var svcPorts []any
	primaryAppProtocol := settingString(d.Settings, "portAppProtocol", "")
	if exposePrimary || (len(extraSvcPorts) == 0 && len(p.extraSvcPorts) == 0) {
		p1 := map[string]any{"name": primaryPortName, "port": primarySvcPort, "targetPort": primaryPortName, "protocol": "TCP"}
		if primaryAppProtocol != "" {
			p1["appProtocol"] = primaryAppProtocol
		}
		svcPorts = append(svcPorts, p1)
		if !explicitSvcPort && port != servicePort && port != defaultContainerPort {
			p2 := map[string]any{"name": fmt.Sprintf("%s-%d", primaryPortName, port), "port": port, "targetPort": primaryPortName, "protocol": "TCP"}
			if primaryAppProtocol != "" {
				p2["appProtocol"] = primaryAppProtocol
			}
			svcPorts = append(svcPorts, p2)
		}
	}
	svcPorts = append(svcPorts, extraSvcPorts...)
	svcPorts = append(svcPorts, p.extraSvcPorts...)
	svcSpec := map[string]any{
		"type":     svcType,
		"selector": selectorOf(env, d),
		"ports":    svcPorts,
	}
	if headless {
		svcSpec["clusterIP"] = "None"
	}
	add(&ir.Resource{
		ID:   d.Name + ".service",
		Type: kubernetes.TypeService,
		Properties: map[string]any{
			"metadata": metadataOf(env, v, d, primarySvcName),
			"spec":     svcSpec,
		},
	})

	// NetworkPolicy: deny-by-default unless exposed or explicit ingressRules are configured
	// (in-stack callers add their own per-edge NetworkPolicy resources).
	ingress := []any{}
	rawIngressRules, hasExplicitIngress := d.Settings["ingressRules"].([]any)
	if hasExplicitIngress {
		for _, item := range rawIngressRules {
			rm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if rule := lowerIngressRule(env, rm); rule != nil {
				ingress = append(ingress, rule)
			}
		}
	} else if d.Exposed {
		ingress = []any{map[string]any{}}
	}
	npSpec := map[string]any{
		"podSelector": map[string]any{"matchLabels": selectorOf(env, d)},
		"policyTypes": []any{"Ingress"},
		"ingress":     ingress,
	}
	if egress, hasEgress := lowerEgressRules(env, d); hasEgress {
		npSpec["policyTypes"] = []any{"Ingress", "Egress"}
		npSpec["egress"] = egress
	}
	add(&ir.Resource{
		ID:    d.Name + ".ingress",
		Type:  kubernetes.TypeNetworkPolicy,
		Phase: ir.PhaseInfrastructure,
		Properties: map[string]any{
			"metadata": metadataOf(env, v, d, d.ResourceName),
			"spec":     npSpec,
		},
	})

	// GKE Gateway API HTTPRoute + HealthCheckPolicy + optional Cloud Armor GCPBackendPolicy,
	// plus any additional extraRoutes (with optional dedicated backend Services and policies).
	if d.Exposed && v.gateway != nil {
		parentRef := map[string]any{"name": v.gateway.name}
		if v.gateway.namespace != "" {
			parentRef["namespace"] = v.gateway.namespace
		}
		if v.gateway.sectionName != "" {
			parentRef["sectionName"] = v.gateway.sectionName
		}
		routeSpec := map[string]any{
			"parentRefs": []any{parentRef},
			"rules": []any{map[string]any{
				"matches": lowerPathMatches(d.Settings),
				"backendRefs": []any{map[string]any{
					"name": primarySvcName,
					"port": primarySvcPort,
				}},
			}},
		}
		if hosts := hostnamesOf(env, d); len(hosts) > 0 {
			routeSpec["hostnames"] = hosts
		}
		add(&ir.Resource{
			ID:        d.Name + ".httproute",
			Type:      TypeConfigGroup,
			Phase:     ir.PhaseExposure,
			DependsOn: []string{d.Name + ".service"},
			Properties: map[string]any{
				"objs": []any{map[string]any{
					"apiVersion": "gateway.networking.k8s.io/v1",
					"kind":       "HTTPRoute",
					"metadata":   metadataOf(env, v, d, resname.Join(d.ResourceName, "-route")),
					"spec":       routeSpec,
				}},
			},
		})
		hcPath := livePath
		if readyPath != "" {
			hcPath = readyPath
		}
		if overrideHC := settingString(d.Settings, "healthCheckPath", ""); overrideHC != "" {
			hcPath = overrideHC
		}
		hcPortSpec, _ := d.Settings["healthCheckPortSpecification"].(string)
		add(&ir.Resource{
			ID:        d.Name + ".healthcheck",
			Type:      TypeConfigGroup,
			Phase:     ir.PhaseExposure,
			DependsOn: []string{d.Name + ".service"},
			Properties: map[string]any{
				"objs": []any{map[string]any{
					"apiVersion": "networking.gke.io/v1",
					"kind":       "HealthCheckPolicy",
					"metadata":   metadataOf(env, v, d, resname.Join(d.ResourceName, "-hc")),
					"spec": map[string]any{
						"default": map[string]any{
							"checkIntervalSec":   10,
							"timeoutSec":         5,
							"healthyThreshold":   1,
							"unhealthyThreshold": 3,
							"config": map[string]any{
								"type":            "HTTP",
								"httpHealthCheck": lowerHealthCheckHTTPConfig(port, hcPath, hcPortSpec),
							},
						},
						"targetRef": map[string]any{
							"group": "",
							"kind":  "Service",
							"name":  primarySvcName,
						},
					},
				}},
			},
		})
		if bpDefault := lowerBackendPolicyDefault(d.Settings); bpDefault != nil {
			add(&ir.Resource{
				ID:        d.Name + ".backendpolicy",
				Type:      TypeConfigGroup,
				Phase:     ir.PhaseExposure,
				DependsOn: []string{d.Name + ".service"},
				Properties: map[string]any{
					"objs": []any{map[string]any{
						"apiVersion": "networking.gke.io/v1",
						"kind":       "GCPBackendPolicy",
						"metadata":   metadataOf(env, v, d, resname.Join(d.ResourceName, "-bp")),
						"spec": map[string]any{
							"default": bpDefault,
							"targetRef": map[string]any{
								"group": "",
								"kind":  "Service",
								"name":  primarySvcName,
							},
						},
					}},
				},
			})
		}
		if extraRes := lowerExtraRoutes(env, v, d, port, primaryPortName, primarySvcName, primarySvcPort, hcPath); len(extraRes) > 0 {
			add(extraRes...)
		}
	}

	return out, nil
}

func lowerDeployment(ctx registry.PlatformContext) (registry.Lowered, error) {
	return lowerServing(ctx, readinessPath)
}

func lowerApp(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	if !isEnabled(d) || d.App == nil || !d.App.Enabled {
		return registry.Lowered{}, nil
	}
	if !d.App.IsHTTP() {
		return lowerBackgroundDeployment(ctx, any(defaultReplicas))
	}
	path := d.App.Readiness
	if path == "" {
		path = readinessPath
	}
	return lowerServing(ctx, path)
}

func lowerBackgroundDeployment(ctx registry.PlatformContext, replicas any) (registry.Lowered, error) {
	d := ctx.Deployable
	if !isEnabled(d) {
		return registry.Lowered{}, nil
	}
	env := ctx.Environment
	v := valuesOf(env)
	out, p, err := lowerPod(ctx, nil, false)
	if err != nil {
		return registry.Lowered{}, err
	}
	if n, ok := d.Settings["replicas"]; ok {
		replicas = n
	}
	bgIngress := []any{}
	if rawRules, ok := d.Settings["ingressRules"].([]any); ok {
		for _, item := range rawRules {
			rm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if rule := lowerIngressRule(env, rm); rule != nil {
				bgIngress = append(bgIngress, rule)
			}
		}
	}
	bgNPSpec := map[string]any{
		"podSelector": map[string]any{"matchLabels": selectorOf(env, d)},
		"policyTypes": []any{"Ingress"},
		"ingress":     bgIngress,
	}
	if egress, hasEgress := lowerEgressRules(env, d); hasEgress {
		bgNPSpec["policyTypes"] = []any{"Ingress", "Egress"}
		bgNPSpec["egress"] = egress
	}
	bgRes := []*ir.Resource{
		{
			ID:        d.Name + ".deployment",
			Type:      kubernetes.TypeDeployment,
			DependsOn: slices.Clone(p.configMapNodeIDs),
			Properties: map[string]any{
				"metadata": metadataOf(env, v, d, d.ResourceName),
				"spec": map[string]any{
					"replicas": replicas,
					"selector": map[string]any{"matchLabels": selectorOf(env, d)},
					"template": p.template(),
				},
			},
		},
		{
			ID:    d.Name + ".ingress",
			Type:  kubernetes.TypeNetworkPolicy,
			Phase: ir.PhaseInfrastructure,
			Properties: map[string]any{
				"metadata": metadataOf(env, v, d, d.ResourceName),
				"spec":     bgNPSpec,
			},
		},
	}
	for _, r := range bgRes {
		attachK8sProvider(v, r)
		out.Resources = append(out.Resources, r)
	}
	return out, nil
}

func lowerWorker(ctx registry.PlatformContext) (registry.Lowered, error) {
	w := ctx.Deployable.Worker
	if w == nil || w.Instances == 0 {
		return registry.Lowered{}, nil
	}
	return lowerBackgroundDeployment(ctx, w.Instances)
}

func lowerDeriver(ctx registry.PlatformContext) (registry.Lowered, error) {
	dr := ctx.Deployable.Deriver
	if dr == nil || dr.Instances == 0 {
		return registry.Lowered{}, nil
	}
	return lowerBackgroundDeployment(ctx, dr.Instances)
}

func lowerCronJob(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := valuesOf(env)
	if !isEnabled(d) || d.Job == nil {
		return registry.Lowered{}, nil
	}
	out, p, err := lowerPod(ctx, nil, true)
	if err != nil {
		return registry.Lowered{}, err
	}
	p.spec["restartPolicy"] = "OnFailure"
	schedule := d.Job.Schedule
	if s, ok := d.Settings["schedule"].(string); ok && s != "" {
		schedule = s
	}
	suspend := false
	if schedule == "" {
		schedule = "0 0 1 1 *"
		suspend = true
	}
	if s, ok := d.Settings["suspend"].(bool); ok {
		suspend = s
	}
	jobSpec := map[string]any{
		"template": p.template(),
	}
	if deadline, ok := settingInt(d.Settings, "activeDeadlineSeconds"); ok && deadline > 0 {
		jobSpec["activeDeadlineSeconds"] = deadline
	}
	if backoff, ok := settingInt(d.Settings, "backoffLimit"); ok {
		jobSpec["backoffLimit"] = backoff
	}
	cronSpec := map[string]any{
		"schedule":    schedule,
		"suspend":     suspend,
		"jobTemplate": map[string]any{"spec": jobSpec},
	}
	if cp, ok := d.Settings["concurrencyPolicy"].(string); ok && cp != "" {
		cronSpec["concurrencyPolicy"] = cp
	}
	if keep, ok := settingInt(d.Settings, "successfulJobsHistoryLimit"); ok {
		cronSpec["successfulJobsHistoryLimit"] = keep
	}
	if keep, ok := settingInt(d.Settings, "failedJobsHistoryLimit"); ok {
		cronSpec["failedJobsHistoryLimit"] = keep
	}
	cronRes := &ir.Resource{
		ID:        d.Name + ".cronjob",
		Type:      kubernetes.TypeCronJob,
		DependsOn: slices.Clone(p.configMapNodeIDs),
		Properties: map[string]any{
			"metadata": metadataOf(env, v, d, d.ResourceName),
			"spec":     cronSpec,
		},
	}
	attachK8sProvider(v, cronRes)
	out.Resources = append(out.Resources, cronRes)

	rawCronIngress, hasCronIngress := d.Settings["ingressRules"].([]any)
	cronEgress, hasCronEgress := lowerEgressRules(env, d)
	if hasCronIngress || hasCronEgress {
		cronIngress := []any{}
		for _, item := range rawCronIngress {
			rm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if rule := lowerIngressRule(env, rm); rule != nil {
				cronIngress = append(cronIngress, rule)
			}
		}
		npSpec := map[string]any{
			"podSelector": map[string]any{"matchLabels": selectorOf(env, d)},
			"policyTypes": []any{"Ingress"},
			"ingress":     cronIngress,
		}
		if hasCronEgress {
			npSpec["policyTypes"] = []any{"Ingress", "Egress"}
			npSpec["egress"] = cronEgress
		}
		npRes := &ir.Resource{
			ID:    d.Name + ".ingress",
			Type:  kubernetes.TypeNetworkPolicy,
			Phase: ir.PhaseInfrastructure,
			Properties: map[string]any{
				"metadata": metadataOf(env, v, d, d.ResourceName),
				"spec":     npSpec,
			},
		}
		attachK8sProvider(v, npRes)
		out.Resources = append(out.Resources, npRes)
	}
	return out, nil
}

func dedupeEnvVars(envs []any) []any {
	out := make([]any, 0, len(envs))
	seen := make(map[string]int, len(envs))
	for _, item := range envs {
		m, ok := item.(map[string]any)
		if !ok {
			out = append(out, item)
			continue
		}
		name, _ := m["name"].(string)
		if name == "" {
			out = append(out, item)
			continue
		}
		if idx, exists := seen[name]; exists {
			out[idx] = item
			continue
		}
		seen[name] = len(out)
		out = append(out, item)
	}
	return out
}

func envValue(v any) (any, error) {
	switch v := v.(type) {
	case string, ir.Parameter, ir.Output, ir.Concat:
		return v, nil
	default:
		data, err := json.Marshal(v)
		return string(data), err
	}
}
