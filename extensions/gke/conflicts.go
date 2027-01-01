package gke

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
)

// conflicts returns what keeps two environments of one stack from being
// deployed beside each other (registry.TargetSpec.Conflicts). No name holds
// the environment's: a Google Cloud resource's, such as a workload's service
// account (gsaID), is one per project, and a workload's one per namespace of
// a cluster. What an environment adopts through existingGsaEmail or
// existingInstance it does not make, so two may share it, but not a grant
// both make to such an account: Google holds equal grants as one, so the
// destroy of either environment takes it from the other.
func conflicts(a, b *ir.ResolvedEnvironment) []string {
	var out []string
	project, shared := gcp.SharedNames(a, b)
	switch {
	case len(shared) > 0:
		// In two projects, as this asks, their grants differ too.
		out = append(out, gcp.NamedAlike(a, b, "project "+project, shared,
			"give the one that is not deployed yet a project of its own (a deployed environment given another project makes its resources anew there, its databases empty)"))
	case isMemberOf(a, b):
		out = append(out, memberGrants(a)...)
	case isMemberOf(b, a):
		out = append(out, memberGrants(b)...)
	default:
		out = append(out, sharedGrants(a, b)...)
	}
	if namespace, shared := sharedWorkloads(a, b); len(shared) > 0 {
		out = append(out, gcp.NamedAlike(a, b, namespace, shared, "give each a namespace of its own"))
	}
	return out
}

// sharedWorkloads are the workloads two environments in one namespace of
// one cluster would both make under one name, each as a message names it,
// and that namespace. A workload is known by its Kubernetes ServiceAccount:
// each has one, named as its other objects are, and a disabled one has none.
func sharedWorkloads(a, b *ir.ResolvedEnvironment) (string, []string) {
	if !sameNamespace(a.Values, b.Values) {
		return "", nil
	}
	var out []string
	for _, name := range workloadNames(b) {
		for _, other := range workloadNames(a) {
			if reflect.DeepEqual(name, other) {
				out = append(out, "workload "+gcp.NameText(name))
				break
			}
		}
	}
	return fmt.Sprintf("namespace %v of cluster %v", a.Values["namespace"], a.Values["cluster"]), out
}

// sameNamespace reports whether two environments' values name one namespace
// of one cluster.
func sameNamespace(a, b map[string]any) bool {
	for _, key := range []string{"project", "region", "cluster", "namespace"} {
		if a[key] != b[key] {
			return false
		}
	}
	return true
}

// workloadNames are the names of the workloads env makes in its namespace.
func workloadNames(env *ir.ResolvedEnvironment) []any {
	var out []any
	for _, res := range env.Resources.Resources {
		if res.Type != kubernetes.TypeServiceAccount || res.Inherited {
			continue
		}
		if metadata, ok := res.Properties["metadata"].(map[string]any); ok {
			out = append(out, metadata["name"])
		}
	}
	return out
}

// isMemberOf reports whether env is a parameterized environment that
// extends parent, so each of its members shares the parent's infrastructure.
func isMemberOf(env, parent *ir.ResolvedEnvironment) bool {
	return len(env.Parameters) > 0 && env.Extends == parent.Environment
}

// memberGrants is the conflict between the members of env, a parameterized
// environment, that each make the same grants to an account they adopt: the
// ones the parent does not make, which they would inherit. env's pair with
// its parent reports it, so it is given once.
func memberGrants(env *ir.ResolvedEnvironment) []string {
	grants := adoptedGrants(env)
	if len(grants) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("the members of environment %s of stack %s each make the same IAM grants to %s; Google Cloud holds them once, so destroying one member takes them from the others: "+
		"leave existingGsaEmail out of the settings of each workload that runs as it, and each member has an account of its own, or name the account the workload has in %s, whose grants a member inherits",
		env.Environment, env.Stack, accountsText(slices.Collect(maps.Values(grants))), env.Extends)}
}

// sharedGrants is the conflict between two environments that make the same
// grants to an account both adopt.
func sharedGrants(a, b *ir.ResolvedEnvironment) []string {
	theirs := adoptedGrants(a)
	var shared []grant
	for key, g := range adoptedGrants(b) {
		if _, ok := theirs[key]; ok {
			shared = append(shared, g)
		}
	}
	if len(shared) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("environments %s and %s of stack %s make the same IAM grants to %s; Google Cloud holds them once, so destroying one environment takes them from the other: "+
		"give each an account of its own, or make the grants and the IAM database user where the account is made and set existingWorkloadIdentity in both on each workload that runs as it",
		a.Environment, b.Environment, a.Stack, accountsText(shared))}
}

// grant is an IAM grant an environment makes to an account made elsewhere.
type grant struct{ account, role string }

// adoptedGrants are the grants env makes to the accounts its workloads
// adopt, by what Google tells two apart by: the resource, the role, the
// member and the condition. One that reads a parameter or another node is
// left out, since it is to an account, or on a resource, of env's own.
func adoptedGrants(env *ir.ResolvedEnvironment) map[string]grant {
	out := map[string]grant{}
	for _, res := range env.Resources.Resources {
		if res.Inherited || res.ExternalStack != "" {
			continue
		}
		var account string
		switch res.Type {
		case gcp.TypeProjectIAMMember, gcp.TypeBucketIAMMember:
			account, _ = res.Properties["member"].(string)
			account = strings.TrimPrefix(account, "serviceAccount:")
		case gcp.TypeServiceAccountIAMMember:
			account, _ = res.Properties["serviceAccountId"].(string)
			account = account[strings.LastIndexByte(account, '/')+1:]
		default:
			continue
		}
		if outputs, parameters := ir.ValueRefs(res.Properties); len(outputs)+len(parameters) > 0 {
			continue
		}
		key, err := json.Marshal([]any{res.Type, res.Properties})
		if err != nil {
			continue
		}
		role, _ := res.Properties["role"].(string)
		out[string(key)] = grant{account: account, role: role}
	}
	return out
}

// accountsText names each account of grants and the roles it is granted.
func accountsText(grants []grant) string {
	roles := map[string][]string{}
	for _, g := range grants {
		if !slices.Contains(roles[g.account], g.role) {
			roles[g.account] = append(roles[g.account], g.role)
		}
	}
	var out []string
	for _, account := range slices.Sorted(maps.Keys(roles)) {
		slices.Sort(roles[account])
		out = append(out, fmt.Sprintf("account %s (%s)", account, strings.Join(roles[account], ", ")))
	}
	return strings.Join(out, " and ")
}
