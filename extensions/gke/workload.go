package gke

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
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
	defaultReplicas = 1
	defaultCPU      = "250m"
	defaultMemory   = "256Mi"
)

// legacyName retains the spelling used by deployed GKE resources,
// accounts, paths and labels. It lowercases without splitting words:
// ShopAPIServer is shopapiserver. Switching to ir.Kebab would rename them.
func legacyName(s string) string {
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
	base := legacyName(ctx.Deployable.Name)
	if override, ok := ctx.Deployable.Settings["resourceName"].(string); ok && override != "" {
		base = override
	}
	return resname.Suffixed(ctx.Environment, base, "-")
}

func servicePortOf(d ir.ResolvedDeployable) (int, bool) {
	if p, ok := settingInt(d.Settings, "servicePort"); ok && p >= 1 {
		return p, true
	}
	return kubernetes.ServicePort, false
}

func primaryServiceNameOf(env registry.StackEnvironment, d ir.ResolvedDeployable, override string) any {
	if override != "" {
		return resname.Suffixed(env, override, "-")
	}
	return d.ResourceName
}

func serviceAddress(ctx registry.PlatformContext) any {
	v := valuesOf(ctx.Environment)
	svcName := primaryServiceNameOf(ctx.Environment, ctx.Deployable, settingString(ctx.Deployable.Settings, "serviceName", ""))
	if sp, ok := servicePortOf(ctx.Deployable); ok && sp != kubernetes.ServicePort {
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
func (cfg *workloadSettings) writtenHosts(gateway bool) map[string][]any {
	out := map[string][]any{}
	if cfg.Hostname != "" {
		out["hostname"] = []any{cfg.Hostname}
	}
	if len(cfg.Hostnames) > 0 {
		out["hostnames"] = cfg.Hostnames
	}
	if gateway {
		for _, route := range cfg.ExtraRoutes {
			out["extraRoutes"] = append(out["extraRoutes"], route.Hostnames...)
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
func checkMemberHosts(ctx registry.PlatformContext, cfg *workloadSettings) error {
	env, d := ctx.Environment, ctx.Deployable
	if env.Base == "" || !d.Exposed {
		return nil
	}
	baseSettings, err := decodeWorkloadSettings(ctx.BaseSettings)
	if err != nil {
		return err
	}
	if baseSettings.Disabled {
		return nil
	}
	base := env
	base.Values = env.BaseValues
	served := map[string]bool{}
	for _, hosts := range baseSettings.writtenHosts(valuesOf(base).gateway != nil) {
		for _, host := range hosts {
			served[fmt.Sprint(host)] = true
		}
	}
	var shared, ways []string
	written := cfg.writtenHosts(valuesOf(env).gateway != nil)
	for _, setting := range slices.Sorted(maps.Keys(written)) {
		var hosts []string
		for _, host := range written[setting] {
			if name := fmt.Sprint(host); served[name] && !slices.Contains(hosts, name) {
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
	name := legacyName(env.Stack) + "-" + legacyName(d.Name)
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
func (cfg workloadNaming) labelNameOf(env registry.StackEnvironment, d ir.ResolvedDeployable) any {
	if override := cfg.AppName; override != "" {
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
func podNameValues(env registry.StackEnvironment, peer networkPeer) []any {
	out := make([]any, 0, len(peer.PodNames))
	for _, name := range peer.PodNames {
		out = append(out, name)
	}
	namespace := valuesOf(env).namespace
	if len(env.Parameters) != 0 && cmp.Or(peer.Namespace, namespace) == namespace {
		for _, name := range peer.PodNames {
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
func (cfg workloadNaming) ksaNameOf(env registry.StackEnvironment, d ir.ResolvedDeployable) any {
	override := cfg.ServiceAccountName
	if override == "" {
		return d.ResourceName
	}
	if cfg.ExistingServiceAccount {
		return override
	}
	return resname.Suffixed(env, override, "-")
}

func labelsOf(env registry.StackEnvironment, d ir.ResolvedDeployable, cfg *workloadSettings) map[string]any {
	out := kubernetes.Labels(cfg.labelNameOf(env, d), legacyName(env.Stack))
	maps.Copy(out, cfg.SelectorLabels)
	maps.Copy(out, cfg.PodLabels)
	return out
}

func (cfg workloadNaming) metadataOf(env registry.StackEnvironment, v values, d ir.ResolvedDeployable, name any) map[string]any {
	return map[string]any{
		"name":      name,
		"namespace": v.namespace,
		"labels":    kubernetes.Labels(cfg.labelNameOf(env, d), legacyName(env.Stack)),
	}
}

func (cfg workloadNaming) selectorOf(env registry.StackEnvironment, d ir.ResolvedDeployable) map[string]any {
	out := map[string]any{kubernetes.NameLabel: cfg.labelNameOf(env, d)}
	maps.Copy(out, cfg.SelectorLabels)
	return out
}

func settingString(m map[string]any, key, def string) string {
	if s, ok := m[key].(string); ok && s != "" {
		return s
	}
	return def
}

func secretName(stack, secret string) string {
	return legacyName(stack) + "-" + legacyName(secret)
}

type gkePod struct {
	kubernetes.Pod
	extraSvcPorts    []any
	configMapNodeIDs []string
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
		kubernetes.ManagedByLabel: kubernetes.ManagedBy,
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
func configMapNames(env registry.StackEnvironment, configMaps []inlineConfigMap) func(string) any {
	own := make(map[string]bool, len(configMaps))
	for _, cm := range configMaps {
		own[cm.Name] = true
	}
	return func(name string) any {
		if own[name] {
			return resname.Suffixed(env, name, "-")
		}
		return name
	}
}

func lowerPod(ctx registry.PlatformContext, cfg *workloadSettings, baseEnv []any, nativeSidecar bool) (registry.Lowered, gkePod, error) {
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
	ksaName := cfg.ksaNameOf(env, d)
	workloadIdentityEnabled := cfg.WorkloadIdentity == nil || *cfg.WorkloadIdentity
	existingGsaEmail := cfg.ExistingGSAEmail
	existingWI := cfg.ExistingWorkloadIdentity
	existingSA := cfg.ExistingServiceAccount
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
		ksaMeta := cfg.metadataOf(env, v, d, ksaName)
		ksaAnn := map[string]any{}
		if gsaEmailVal != nil {
			ksaAnn["iam.gke.io/gcp-service-account"] = gsaEmailVal
		}
		maps.Copy(ksaAnn, cfg.ServiceAccountAnnotations)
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
	if rawRules := cfg.RBAC; len(rawRules) > 0 {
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
					"metadata": cfg.metadataOf(env, v, d, roleName),
					"rules":    rawRules,
				},
			},
			&ir.Resource{
				ID:        d.Name + ".rolebinding",
				Type:      TypeRoleBinding,
				Phase:     ir.PhaseInfrastructure,
				DependsOn: rbDeps,
				Properties: map[string]any{
					"metadata": cfg.metadataOf(env, v, d, roleName),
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
	if rawClusterRules := cfg.ClusterRBAC; len(rawClusterRules) > 0 {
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
						"name":   crName,
						"labels": kubernetes.Labels(cfg.labelNameOf(env, d), legacyName(env.Stack)),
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
						"name":   crName,
						"labels": kubernetes.Labels(cfg.labelNameOf(env, d), legacyName(env.Stack)),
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
	configMapName := configMapNames(env, cfg.ConfigMaps)
	var configMapNodeIDs []string
	var configMapChecksum string
	if len(cfg.ConfigMaps) > 0 {
		var hashed []inlineConfigMap
		for _, cm := range cfg.ConfigMaps {
			cmName := cm.Name
			if cmName == "" {
				continue
			}
			cmMeta := cfg.metadataOf(env, v, d, configMapName(cmName))
			labels := cmMeta["labels"].(map[string]any)
			for key, value := range cm.Labels {
				labels[key] = value
			}
			cmData := map[string]any{}
			for key, value := range cm.Data {
				cmData[key] = value
			}
			cmNodeID := d.Name + ".configmap." + legacyName(cmName)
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
			hashed = append(hashed, cm)
		}
		if len(hashed) > 0 {
			slices.SortFunc(hashed, func(a, b inlineConfigMap) int { return strings.Compare(a.Name, b.Name) })
			h := sha256.New()
			for _, cm := range hashed {
				_, _ = fmt.Fprintf(h, "%d:%s\n", len(cm.Name), cm.Name)
				for _, k := range slices.Sorted(maps.Keys(cm.Data)) {
					val := cm.Data[k]
					_, _ = fmt.Fprintf(h, "%d:%s=%d:%s\n", len(k), k, len(val), val)
				}
			}
			configMapChecksum = hex.EncodeToString(h.Sum(nil))
		}
	}

	// 3. Env bindings + Cloud SQL Auth Proxy instance detection.
	explicitEnvs := explicitEnvNamesOf(d, cfg)
	envs := slices.Clone(baseEnv)
	// Emit Downward API fieldRefEnv variables before literal bindings and extraEnv
	// so Kubernetes $(VAR) substitution in env values can expand them.
	if rawFieldRefs := cfg.FieldRefEnv; len(rawFieldRefs) > 0 {
		for _, k := range slices.Sorted(maps.Keys(rawFieldRefs)) {
			if fp := rawFieldRefs[k]; fp != "" {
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
	var bindings []*ir.Binding
	for _, b := range d.Bindings {
		if b.Source == ir.BindingDerived {
			if inst := extractCloudSQLInstance(b.Value); inst != nil {
				cloudSQLInstances = append(cloudSQLInstances, inst)
				// Keep the proxy even when an explicit URL replaces the
				// derived CLOUD_SQL_* variables. The loader refuses both.
				if explicitEnvs[b.Field+"_URL"] {
					continue
				}
			}
		}
		bindings = append(bindings, b)
	}
	bound, err := kubernetes.BindingEnv(bindings, func(id string) string {
		if v.secretsMode == "kubernetes" {
			return ""
		}
		return secretName(env.Stack, id)
	}, func(variable ir.DerivedVariable) *ir.Resource {
		id := d.Name + ".secret." + strings.ToLower(variable.Name)
		name := resname.Join(d.ResourceName, "-", legacyName(variable.Name))
		return kubernetes.SecretMemberNode(id, cfg.metadataOf(env, v, d, name), variable)
	})
	if err != nil {
		return registry.Lowered{}, gkePod{}, err
	}
	add(bound.Secrets...)
	envs = append(envs, bound.Env...)

	// Target-level extra plain environment variables (for example passwordless
	// Cloud SQL IAM database URLs whose schema field is typed as Secret<string>).
	envs = cfg.appendEnv(envs, cfg.ExtraEnv, configMapName)

	if podNameEnv := cfg.PodNameEnv; podNameEnv != "" {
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
	img := v.imageRepository + "/" + legacyName(d.Name)
	if override := cfg.Image; override != "" {
		img = override
	}
	readOnlyRootFS := cfg.ReadOnlyRootFilesystem == nil || *cfg.ReadOnlyRootFilesystem
	cpuReq := cmp.Or(cfg.CPU, defaultCPU)
	memReq := cmp.Or(cfg.Memory, defaultMemory)
	requests := map[string]any{"cpu": cpuReq, "memory": memReq}
	limits := map[string]any{"memory": cmp.Or(cfg.MemoryLimit, memReq)}
	if cpuLim := cfg.CPULimit; cpuLim != "" {
		limits["cpu"] = cpuLim
	}
	if ephReq := cfg.EphemeralStorage; ephReq != "" {
		requests["ephemeral-storage"] = ephReq
	}
	if ephLim := cfg.EphemeralStorageLimit; ephLim != "" {
		limits["ephemeral-storage"] = ephLim
	}
	containerSecCtx := map[string]any{
		"allowPrivilegeEscalation": false,
		"readOnlyRootFilesystem":   readOnlyRootFS,
		"capabilities":             map[string]any{"drop": []any{"ALL"}},
	}
	if sp := cfg.SeccompProfile; sp != "" {
		containerSecCtx["seccompProfile"] = map[string]any{"type": sp}
	}
	container := kubernetes.MainContainer(legacyName(d.Name), img, d.Prebuilt, envs)
	container["resources"] = map[string]any{"requests": requests, "limits": limits}
	container["securityContext"] = containerSecCtx
	if cmds := cfg.Command; len(cmds) > 0 {
		container["command"] = cmds
	}
	if cfg.Args != nil {
		container["args"] = cfg.Args
	}

	containers := []any{container}
	volumes, mounts, err := kubernetes.TokenVolumes(d, "call-token-")
	if err != nil {
		return registry.Lowered{}, gkePod{}, err
	}

	// Track declared pod volume names so main container and sidecars can share
	// volumes without emitting duplicate entries in pod.spec.volumes.
	volumeSet := map[string]bool{}
	for _, volume := range volumes {
		volumeSet[volume.(map[string]any)["name"].(string)] = true
	}
	addVolume := func(name string, vol map[string]any) {
		if name == "" || volumeSet[name] {
			return
		}
		volumeSet[name] = true
		volumes = append(volumes, vol)
	}

	// EmptyDir scratch/spill volumes (e.g. /tmp, /tmp/datafusion-spill, /spill).
	// mountPath is optional so a volume can be created exclusively for sidecars.
	for _, volume := range cfg.EmptyDirVolumes {
		if volume.Name == "" {
			continue
		}
		emptyDir := map[string]any{}
		if volume.SizeLimit != "" {
			emptyDir["sizeLimit"] = volume.SizeLimit
		}
		if volume.Medium != "" {
			emptyDir["medium"] = volume.Medium
		}
		addVolume(volume.Name, map[string]any{"name": volume.Name, "emptyDir": emptyDir})
		mounts = volume.appendMount(mounts, false)
	}

	for _, volume := range cfg.ConfigMapVolumes {
		if volume.Name == "" || volume.ConfigMapName == "" {
			continue
		}
		src := map[string]any{"name": configMapName(volume.ConfigMapName)}
		if volume.Optional != nil {
			src["optional"] = *volume.Optional
		}
		addVolume(volume.Name, map[string]any{"name": volume.Name, "configMap": src})
		mounts = volume.appendMount(mounts, true)
	}

	for _, volume := range cfg.SecretVolumes {
		if volume.Name == "" || volume.SecretName == "" {
			continue
		}
		src := map[string]any{"secretName": volume.SecretName}
		if volume.Optional != nil {
			src["optional"] = *volume.Optional
		}
		var items []any
		for _, item := range volume.Items {
			if item.Key != "" && item.Path != "" {
				items = append(items, map[string]any{"key": item.Key, "path": item.Path})
			}
		}
		if len(items) > 0 {
			src["items"] = items
		}
		addVolume(volume.Name, map[string]any{"name": volume.Name, "secret": src})
		mounts = volume.appendMount(mounts, true)
	}

	// Extra sidecar containers (for example auth/TLS proxies).
	var sidecarSvcPorts []any
	for _, m := range cfg.ExtraContainers {
		sc, scSvcPorts := lowerSidecarContainer(m, configMapName)
		if sc == nil {
			continue
		}
		containers = append(containers, sc)
		sidecarSvcPorts = append(sidecarSvcPorts, scSvcPorts...)
	}

	// Cloud SQL Auth Proxy sidecar for stack-managed Cloud SQL databases (unix socket)
	// and/or adopted shared Cloud SQL instances (TCP or unix socket via cloudSqlConnections).
	var existingCloudSQLArgs []any
	existingCloudSQLSet := map[string]bool{}
	existingNeedsUnixSocket := false
	for _, conn := range cfg.CloudSQLConnections {
		inst, p := conn.Instance, conn.Port
		if inst == "" {
			continue
		}
		existingCloudSQLSet[inst] = true
		if p > 0 {
			existingCloudSQLArgs = append(existingCloudSQLArgs, fmt.Sprintf("%s?port=%d", inst, p))
		} else {
			existingCloudSQLArgs = append(existingCloudSQLArgs, inst)
			existingNeedsUnixSocket = true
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
	if fsg := cfg.FSGroup; fsg >= 1 {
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
	if cfg.AutomountServiceAccountToken != nil {
		spec["automountServiceAccountToken"] = *cfg.AutomountServiceAccountToken
	} else if bound.VerifiesCallers || len(cfg.RBAC) > 0 || len(cfg.ClusterRBAC) > 0 {
		spec["automountServiceAccountToken"] = true
	}
	if rc := cfg.RuntimeClassName; rc != "" {
		spec["runtimeClassName"] = rc
	}
	if ns := cfg.NodeSelector; len(ns) > 0 {
		spec["nodeSelector"] = ns
	}
	if aff := lowerAffinity(env, d, cfg); aff != nil {
		spec["affinity"] = aff
	}
	if tol := cfg.Tolerations; len(tol) > 0 {
		spec["tolerations"] = tol
	}
	if cfg.TerminationGracePeriodSeconds != nil {
		spec["terminationGracePeriodSeconds"] = *cfg.TerminationGracePeriodSeconds
	}
	var aliases []any
	for _, alias := range cfg.HostAliases {
		if alias.IP != "" && len(alias.Hostnames) > 0 {
			aliases = append(aliases, map[string]any{"ip": alias.IP, "hostnames": alias.Hostnames})
		}
	}
	if len(aliases) > 0 {
		spec["hostAliases"] = aliases
	}
	meta := map[string]any{"labels": labelsOf(env, d, cfg)}
	annOut := map[string]any{}
	if configMapChecksum != "" {
		annOut["superschematic.dev/configmap-checksum"] = configMapChecksum
	}
	maps.Copy(annOut, cfg.PodAnnotations)
	maps.Copy(annOut, bound.Annotations)
	if len(annOut) > 0 {
		meta["annotations"] = annOut
	}
	return out, gkePod{
		Pod:              kubernetes.Pod{Metadata: meta, Spec: spec, Container: container},
		extraSvcPorts:    sidecarSvcPorts,
		configMapNodeIDs: configMapNodeIDs,
	}, nil
}

// lowerSidecarContainer lowers one of a workload's extraContainers, and the
// Service ports it adds. configMapName is the workload's configMapNames.
func lowerSidecarContainer(m sidecarSettings, configMapName func(string) any) (map[string]any, []any) {
	cName := m.Name
	cImage := m.Image
	if cName == "" || cImage == "" {
		return nil, nil
	}
	roRootFS := m.ReadOnlyRootFilesystem == nil || *m.ReadOnlyRootFilesystem
	secCtx := map[string]any{
		"allowPrivilegeEscalation": false,
		"readOnlyRootFilesystem":   roRootFS,
		"capabilities":             map[string]any{"drop": []any{"ALL"}},
	}
	if uid := m.RunAsUser; uid > 0 {
		secCtx["runAsUser"] = uid
	}
	if gid := m.RunAsGroup; gid > 0 {
		secCtx["runAsGroup"] = gid
	}
	sc := map[string]any{
		"name":            cName,
		"image":           cImage,
		"securityContext": secCtx,
	}
	if cmds := m.Command; len(cmds) > 0 {
		sc["command"] = cmds
	}
	if m.Args != nil {
		sc["args"] = m.Args
	}
	requests := map[string]any{}
	limits := map[string]any{}
	if v := m.CPU; v != "" {
		requests["cpu"] = v
	}
	if v := m.Memory; v != "" {
		requests["memory"] = v
	}
	if v := m.CPULimit; v != "" {
		limits["cpu"] = v
	}
	if v := m.MemoryLimit; v != "" {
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
	cPorts, svcPorts := appendPorts(nil, m.Ports)
	if len(cPorts) > 0 {
		sc["ports"] = cPorts
	}
	if envs := m.appendEnv(nil, m.Env, configMapName); len(envs) > 0 {
		sc["env"] = envs
	}
	var scMounts []any
	for _, mount := range m.VolumeMounts {
		scMounts = mount.appendMount(scMounts, false)
	}
	if len(scMounts) > 0 {
		sc["volumeMounts"] = scMounts
	}
	if tcpPort := m.TCPProbePort; tcpPort != nil && tcpPort != "" {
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
		if rPath := m.ReadinessPath; rPath != "" {
			rPort := m.ReadinessPort
			if rPort == nil && len(cPorts) > 0 {
				rPort = cPorts[0].(map[string]any)["name"]
			}
			hg := map[string]any{"path": rPath, "port": rPort}
			if scheme := m.ReadinessScheme; scheme != "" {
				hg["scheme"] = scheme
			}
			sc["readinessProbe"] = map[string]any{
				"httpGet":          hg,
				"periodSeconds":    5,
				"timeoutSeconds":   2,
				"failureThreshold": 3,
			}
		}
		if lPath := m.LivenessPath; lPath != "" {
			lPort := m.LivenessPort
			if lPort == nil {
				lPort = m.ReadinessPort
			}
			if lPort == nil && len(cPorts) > 0 {
				lPort = cPorts[0].(map[string]any)["name"]
			}
			hg := map[string]any{"path": lPath, "port": lPort}
			if scheme := m.LivenessScheme; scheme != "" {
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

// Keep literal values before Secret and ConfigMap references. The main
// container deduplicates this sequence along with its derived bindings.
func (c *containerSettings) appendEnv(dst []any, literals map[string]string, configMapName func(string) any) []any {
	for _, key := range slices.Sorted(maps.Keys(literals)) {
		dst = append(dst, map[string]any{"name": key, "value": literals[key]})
	}
	appendRefs := func(kind string, refs []envRef) {
		for _, ref := range refs {
			if ref.Env == "" || ref.Name == "" || ref.Key == "" {
				continue
			}
			var name any = ref.Name
			if kind == "configMapKeyRef" {
				name = configMapName(ref.Name)
			}
			source := map[string]any{"name": name, "key": ref.Key}
			if ref.Optional != nil {
				source["optional"] = *ref.Optional
			}
			dst = append(dst, map[string]any{
				"name":      ref.Env,
				"valueFrom": map[string]any{kind: source},
			})
		}
	}
	appendRefs("secretKeyRef", c.ExistingSecrets)
	appendRefs("configMapKeyRef", c.ExistingConfigMaps)
	return dst
}

func (v volumeSettings) appendMount(dst []any, defaultReadOnly bool) []any {
	if v.Name == "" || v.MountPath == "" {
		return dst
	}
	m := map[string]any{"name": v.Name, "mountPath": v.MountPath}
	if v.SubPath != "" {
		m["subPath"] = v.SubPath
	}
	if v.ReadOnly != nil {
		m["readOnly"] = *v.ReadOnly
	} else if defaultReadOnly {
		m["readOnly"] = true
	}
	return append(dst, m)
}

func appendPorts(container []any, ports []extraPort) ([]any, []any) {
	var service []any
	for _, p := range ports {
		if p.Name == "" || p.ContainerPort < 1 {
			continue
		}
		container = append(container, map[string]any{"name": p.Name, "containerPort": p.ContainerPort, "protocol": "TCP"})
		if p.ServicePort > 0 {
			sp := map[string]any{"name": p.Name, "port": p.ServicePort, "targetPort": p.Name, "protocol": "TCP"}
			if p.AppProtocol != "" {
				sp["appProtocol"] = p.AppProtocol
			}
			service = append(service, sp)
		}
	}
	return container, service
}

func lowerPeers(env registry.StackEnvironment, peers []networkPeer) []any {
	var out []any
	for _, p := range peers {
		peer := map[string]any{}
		if p.CIDR != "" {
			block := map[string]any{"cidr": p.CIDR}
			if len(p.Except) > 0 {
				block["except"] = p.Except
			}
			peer["ipBlock"] = block
		}
		if ns := lowerNamespaceSelector(p); ns != nil {
			peer["namespaceSelector"] = ns
		}
		pods := map[string]any{}
		if len(p.PodLabels) > 0 {
			pods["matchLabels"] = p.PodLabels
		}
		if len(p.PodNames) > 0 {
			pods["matchExpressions"] = []any{map[string]any{
				"key": kubernetes.NameLabel, "operator": "In", "values": podNameValues(env, p),
			}}
		}
		if len(pods) > 0 {
			peer["podSelector"] = pods
		}
		if len(peer) > 0 {
			out = append(out, peer)
		}
	}
	return out
}

func networkPolicySpec(env registry.StackEnvironment, d ir.ResolvedDeployable, cfg *workloadSettings, exposed bool) map[string]any {
	ingress := []any{}
	// An explicit empty ingress list denies traffic even on an exposed service.
	if cfg.IngressRules == nil && exposed {
		ingress = append(ingress, map[string]any{})
	}
	for _, in := range cfg.IngressRules {
		from := lowerPeers(env, in.From)
		if len(from) == 0 {
			continue
		}
		rule := map[string]any{"from": from}
		var ports []any
		for _, p := range in.Ports {
			if p > 0 {
				ports = append(ports, map[string]any{"port": p, "protocol": "TCP"})
			}
		}
		if len(ports) > 0 {
			rule["ports"] = ports
		}
		ingress = append(ingress, rule)
	}
	spec := map[string]any{
		"podSelector": map[string]any{"matchLabels": cfg.selectorOf(env, d)},
		"policyTypes": []any{"Ingress"},
		"ingress":     ingress,
	}
	if cfg.EgressRules == nil {
		return spec
	}
	egress := []any{}
	for _, out := range cfg.EgressRules {
		rule := map[string]any{}
		if to := lowerPeers(env, out.To); len(to) > 0 {
			rule["to"] = to
		}
		var ports []any
		for _, p := range out.Ports {
			if p.Port > 0 {
				ports = append(ports, map[string]any{"port": p.Port, "protocol": cmp.Or(p.Protocol, "TCP")})
			}
		}
		if len(ports) > 0 {
			rule["ports"] = ports
		}
		if len(rule) > 0 {
			egress = append(egress, rule)
		}
	}
	spec["policyTypes"] = []any{"Ingress", "Egress"}
	spec["egress"] = egress
	return spec
}

// explicitEnvNamesOf returns the set of environment variable names explicitly
// configured on a workload via literal/parameter bindings, extraEnv,
// existingSecrets, or existingConfigMaps.
func explicitEnvNamesOf(d ir.ResolvedDeployable, cfg *workloadSettings) map[string]bool {
	out := map[string]bool{}
	for _, b := range d.Bindings {
		if b.Source == ir.BindingLiteral || b.Source == ir.BindingParameter {
			out[b.Field] = true
		}
	}
	for k := range cfg.ExtraEnv {
		out[k] = true
	}
	for _, refs := range [][]envRef{cfg.ExistingSecrets, cfg.ExistingConfigMaps} {
		for _, ref := range refs {
			if ref.Env != "" {
				out[ref.Env] = true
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
	env := ctx.Environment
	v := valuesOf(env)
	cfg, err := decodeWorkloadSettings(d.Settings)
	if err != nil {
		return registry.Lowered{}, err
	}
	if err := checkMemberHosts(ctx, cfg); err != nil {
		return registry.Lowered{}, err
	}
	port := cmp.Or(cfg.Port, kubernetes.ContainerPort)

	out, p, err := lowerPod(ctx, cfg, []any{map[string]any{"name": "PORT", "value": fmt.Sprint(port)}}, false)
	if err != nil {
		return registry.Lowered{}, err
	}
	add := func(res ...*ir.Resource) {
		for _, r := range res {
			attachK8sProvider(v, r)
			out.Resources = append(out.Resources, r)
		}
	}

	primaryPortName := cmp.Or(cfg.PortName, "http")
	containerPorts := []any{map[string]any{"name": primaryPortName, "containerPort": port, "protocol": "TCP"}}
	containerPorts, extraSvcPorts := appendPorts(containerPorts, cfg.ExtraPorts)
	p.Container["ports"] = containerPorts
	readyPath := cmp.Or(cfg.ReadinessPath, probePath)
	livePath := cmp.Or(cfg.LivenessPath, kubernetes.LivenessPath)
	readyPort := any(primaryPortName)
	if rp := cfg.ReadinessPort; rp != nil && rp != "" {
		readyPort = rp
	}
	livePort := any(primaryPortName)
	if lp := cfg.LivenessPort; lp != nil && lp != "" {
		livePort = lp
	}
	if rawReady := cfg.ReadinessProbe; rawReady != nil {
		if rp := lowerProbe(rawReady, readyPort); rp != nil {
			p.Container["readinessProbe"] = rp
		}
	} else if readyPath != "" {
		p.Container["readinessProbe"] = map[string]any{
			"httpGet":          map[string]any{"path": readyPath, "port": readyPort},
			"periodSeconds":    5,
			"timeoutSeconds":   4,
			"failureThreshold": 2,
		}
	}
	if rawLive := cfg.LivenessProbe; rawLive != nil {
		if lp := lowerProbe(rawLive, livePort); lp != nil {
			p.Container["livenessProbe"] = lp
		}
	} else if readyPath != "" {
		p.Container["livenessProbe"] = map[string]any{
			"httpGet":          map[string]any{"path": livePath, "port": livePort},
			"periodSeconds":    15,
			"timeoutSeconds":   4,
			"failureThreshold": 3,
		}
	}
	if rawStart := cfg.StartupProbe; rawStart != nil {
		if sp := lowerProbe(rawStart, readyPort); sp != nil {
			p.Container["startupProbe"] = sp
		}
	}

	replicas := cmp.Or(cfg.Replicas, cfg.MinReplicas, defaultReplicas)
	deploySpec := p.DeploymentSpec(replicas, cfg.selectorOf(env, d))
	if strat := cfg.Strategy; strat != "" {
		deploySpec["strategy"] = map[string]any{"type": strat}
	}
	add(&ir.Resource{
		ID:        d.Name + ".deployment",
		Type:      kubernetes.TypeDeployment,
		DependsOn: slices.Clone(p.configMapNodeIDs),
		Properties: map[string]any{
			"metadata": cfg.metadataOf(env, v, d, d.ResourceName),
			"spec":     deploySpec,
		},
	})

	// Optional HPA when minReplicas or maxReplicas is configured.
	if maxR := cfg.MaxReplicas; maxR > 0 {
		minR := cmp.Or(cfg.MinReplicas, 1)
		hpaSpec := map[string]any{
			"scaleTargetRef": map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"name":       d.ResourceName,
			},
			"minReplicas": minR,
			"maxReplicas": maxR,
			"metrics":     lowerHPAMetrics(cfg),
		}
		if beh := lowerHPABehavior(cfg); beh != nil {
			hpaSpec["behavior"] = beh
		}
		add(&ir.Resource{
			ID:        d.Name + ".hpa",
			Type:      TypeHPA,
			DependsOn: []string{d.Name + ".deployment"},
			Properties: map[string]any{
				"metadata": cfg.metadataOf(env, v, d, d.ResourceName),
				"spec":     hpaSpec,
			},
		})
	}

	// Optional PDB when minAvailable or maxUnavailable is configured.
	if cfg.MinAvailable != nil || cfg.MaxUnavailable != nil {
		pdbSpec := map[string]any{
			"selector": map[string]any{"matchLabels": cfg.selectorOf(env, d)},
		}
		if cfg.MinAvailable != nil {
			pdbSpec["minAvailable"] = cfg.MinAvailable
		} else {
			pdbSpec["maxUnavailable"] = cfg.MaxUnavailable
		}
		add(&ir.Resource{
			ID:   d.Name + ".pdb",
			Type: TypePDB,
			Properties: map[string]any{
				"metadata": cfg.metadataOf(env, v, d, d.ResourceName),
				"spec":     pdbSpec,
			},
		})
	}

	// Service: ClusterIP when internal or behind GKE Gateway API; LoadBalancer only if exposed without Gateway
	// (unless serviceType explicitly overrides it, e.g. ClusterIP in an environment without a Gateway).
	svcType := "ClusterIP"
	if explicitSvcType := cfg.ServiceType; explicitSvcType != "" {
		svcType = explicitSvcType
	} else if d.Exposed && v.gateway == nil {
		svcType = "LoadBalancer"
	}
	headless := cfg.Headless
	if headless && svcType == "LoadBalancer" {
		return registry.Lowered{}, fmt.Errorf("%s: headless service cannot use serviceType LoadBalancer", d.Name)
	}
	primarySvcName := primaryServiceNameOf(env, d, cfg.ServiceName)
	primarySvcPort, explicitSvcPort := cmp.Or(cfg.ServicePort, kubernetes.ServicePort), cfg.ServicePort > 0
	exposePrimary := cfg.ExposePrimaryPort == nil || *cfg.ExposePrimaryPort
	var svcPorts []any
	primaryAppProtocol := cfg.PortAppProtocol
	if exposePrimary || (len(extraSvcPorts) == 0 && len(p.extraSvcPorts) == 0) {
		p1 := map[string]any{"name": primaryPortName, "port": primarySvcPort, "targetPort": primaryPortName, "protocol": "TCP"}
		if primaryAppProtocol != "" {
			p1["appProtocol"] = primaryAppProtocol
		}
		svcPorts = append(svcPorts, p1)
		if !explicitSvcPort && port != kubernetes.ServicePort && port != kubernetes.ContainerPort {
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
		"selector": cfg.selectorOf(env, d),
		"ports":    svcPorts,
	}
	if headless {
		svcSpec["clusterIP"] = "None"
	}
	add(&ir.Resource{
		ID:   d.Name + ".service",
		Type: kubernetes.TypeService,
		Properties: map[string]any{
			"metadata": cfg.metadataOf(env, v, d, primarySvcName),
			"spec":     svcSpec,
		},
	})

	// NetworkPolicy: deny-by-default unless exposed or explicit ingressRules are configured
	// (in-stack callers add their own per-edge NetworkPolicy resources).
	npSpec := networkPolicySpec(env, d, cfg, d.Exposed)
	add(&ir.Resource{
		ID:    d.Name + ".ingress",
		Type:  kubernetes.TypeNetworkPolicy,
		Phase: ir.PhaseInfrastructure,
		Properties: map[string]any{
			"metadata": cfg.metadataOf(env, v, d, d.ResourceName),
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
				"matches": lowerPathMatches(cfg.pathSettings),
				"backendRefs": []any{map[string]any{
					"name": primarySvcName,
					"port": primarySvcPort,
				}},
			}},
		}
		if hosts := hostnamesOf(env, d, cfg); len(hosts) > 0 {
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
					"metadata":   cfg.metadataOf(env, v, d, resname.Join(d.ResourceName, "-route")),
					"spec":       routeSpec,
				}},
			},
		})
		hcPath := livePath
		if readyPath != "" {
			hcPath = readyPath
		}
		if overrideHC := cfg.HealthCheckPath; overrideHC != "" {
			hcPath = overrideHC
		}
		hcPortSpec := cfg.HealthCheckPortSpecification
		add(&ir.Resource{
			ID:        d.Name + ".healthcheck",
			Type:      TypeConfigGroup,
			Phase:     ir.PhaseExposure,
			DependsOn: []string{d.Name + ".service"},
			Properties: map[string]any{
				"objs": []any{map[string]any{
					"apiVersion": "networking.gke.io/v1",
					"kind":       "HealthCheckPolicy",
					"metadata":   cfg.metadataOf(env, v, d, resname.Join(d.ResourceName, "-hc")),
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
		if bpDefault := lowerBackendPolicyDefault(cfg.routeSettings); bpDefault != nil {
			add(&ir.Resource{
				ID:        d.Name + ".backendpolicy",
				Type:      TypeConfigGroup,
				Phase:     ir.PhaseExposure,
				DependsOn: []string{d.Name + ".service"},
				Properties: map[string]any{
					"objs": []any{map[string]any{
						"apiVersion": "networking.gke.io/v1",
						"kind":       "GCPBackendPolicy",
						"metadata":   cfg.metadataOf(env, v, d, resname.Join(d.ResourceName, "-bp")),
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
		if extraRes := lowerExtraRoutes(env, v, d, cfg, port, primaryPortName, primarySvcName, primarySvcPort, hcPath); len(extraRes) > 0 {
			add(extraRes...)
		}
	}

	return out, nil
}

func lowerDeployment(ctx registry.PlatformContext) (registry.Lowered, error) {
	return lowerServing(ctx, kubernetes.ReadinessPath)
}

func lowerApp(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	if !isEnabled(d) || d.App == nil || !d.App.Enabled {
		return registry.Lowered{}, nil
	}
	if !d.App.IsHTTP() {
		return lowerBackgroundDeployment(ctx, kubernetes.LoopSpec{Instances: defaultReplicas})
	}
	path := d.App.Readiness
	if path == "" {
		path = kubernetes.ReadinessPath
	}
	return lowerServing(ctx, path)
}

func lowerBackgroundDeployment(ctx registry.PlatformContext, loop kubernetes.LoopSpec) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := valuesOf(env)
	cfg, err := decodeWorkloadSettings(d.Settings)
	if err != nil {
		return registry.Lowered{}, err
	}
	out, p, err := lowerPod(ctx, cfg, loop.Variables, false)
	if err != nil {
		return registry.Lowered{}, err
	}
	if _, set := p.Spec["terminationGracePeriodSeconds"]; !set && loop.GraceSeconds > 0 {
		p.Spec["terminationGracePeriodSeconds"] = loop.GraceSeconds
	}
	replicas := loop.Instances
	if cfg.Replicas > 0 && loop.Instances > 0 {
		replicas = cfg.Replicas
	}
	bgNPSpec := networkPolicySpec(env, d, cfg, false)
	bgRes := []*ir.Resource{
		{
			ID:        d.Name + ".deployment",
			Type:      kubernetes.TypeDeployment,
			DependsOn: slices.Clone(p.configMapNodeIDs),
			Properties: map[string]any{
				"metadata": cfg.metadataOf(env, v, d, d.ResourceName),
				"spec":     p.DeploymentSpec(replicas, cfg.selectorOf(env, d)),
			},
		},
		{
			ID:    d.Name + ".ingress",
			Type:  kubernetes.TypeNetworkPolicy,
			Phase: ir.PhaseInfrastructure,
			Properties: map[string]any{
				"metadata": cfg.metadataOf(env, v, d, d.ResourceName),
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
	if !isEnabled(ctx.Deployable) {
		return registry.Lowered{}, nil
	}
	spec, err := kubernetes.WorkerSpec(ctx.Deployable)
	if err != nil {
		return registry.Lowered{}, err
	}
	return lowerBackgroundDeployment(ctx, spec)
}

func lowerDeriver(ctx registry.PlatformContext) (registry.Lowered, error) {
	if !isEnabled(ctx.Deployable) {
		return registry.Lowered{}, nil
	}
	spec, err := kubernetes.DeriverSpec(ctx.Deployable)
	if err != nil {
		return registry.Lowered{}, err
	}
	return lowerBackgroundDeployment(ctx, spec)
}

func lowerCronJob(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := valuesOf(env)
	if !isEnabled(d) {
		return registry.Lowered{}, nil
	}
	cfg, err := decodeWorkloadSettings(d.Settings)
	if err != nil {
		return registry.Lowered{}, err
	}
	out, p, err := lowerPod(ctx, cfg, nil, true)
	if err != nil {
		return registry.Lowered{}, err
	}
	cronSpec, err := kubernetes.CronJobSpec(d, p.Pod)
	if err != nil {
		return registry.Lowered{}, err
	}
	// Apply GKE overrides after the resolved run. A Job-level deadline
	// bounds the entire run, in addition to each pod's timeout.
	if schedule := cfg.Schedule; schedule != "" {
		cronSpec["schedule"], cronSpec["suspend"] = schedule, false
	}
	if cfg.Suspend != nil {
		cronSpec["suspend"] = *cfg.Suspend
	}
	jobSpec := cronSpec["jobTemplate"].(map[string]any)["spec"].(map[string]any)
	if deadline := cfg.ActiveDeadlineSeconds; deadline > 0 {
		jobSpec["activeDeadlineSeconds"] = deadline
	}
	if cfg.BackoffLimit != nil {
		jobSpec["backoffLimit"] = *cfg.BackoffLimit
	}
	if cp := cfg.ConcurrencyPolicy; cp != "" {
		cronSpec["concurrencyPolicy"] = cp
	}
	if cfg.SuccessfulJobsHistoryLimit != nil {
		cronSpec["successfulJobsHistoryLimit"] = *cfg.SuccessfulJobsHistoryLimit
	}
	if cfg.FailedJobsHistoryLimit != nil {
		cronSpec["failedJobsHistoryLimit"] = *cfg.FailedJobsHistoryLimit
	}
	cronRes := &ir.Resource{
		ID:        d.Name + ".cronjob",
		Type:      kubernetes.TypeCronJob,
		DependsOn: slices.Clone(p.configMapNodeIDs),
		Properties: map[string]any{
			"metadata": cfg.metadataOf(env, v, d, d.ResourceName),
			"spec":     cronSpec,
		},
	}
	attachK8sProvider(v, cronRes)
	out.Resources = append(out.Resources, cronRes)

	if cfg.IngressRules != nil || cfg.EgressRules != nil {
		npSpec := networkPolicySpec(env, d, cfg, false)
		npRes := &ir.Resource{
			ID:    d.Name + ".ingress",
			Type:  kubernetes.TypeNetworkPolicy,
			Phase: ir.PhaseInfrastructure,
			Properties: map[string]any{
				"metadata": cfg.metadataOf(env, v, d, d.ResourceName),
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
