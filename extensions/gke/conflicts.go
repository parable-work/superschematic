package gke

import (
	"fmt"
	"reflect"

	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
)

// conflicts returns what keeps two environments of one stack from being
// deployed beside each other (registry.TargetSpec.Conflicts). No name holds
// the environment's: a Google Cloud resource's, such as a workload's service
// account (gsaID), is one per project, and a workload's one per namespace of
// a cluster. What an environment adopts through existingGsaEmail or
// existingInstance it does not make, so two may share it.
func conflicts(a, b *ir.ResolvedEnvironment) []string {
	var out []string
	if project, shared := gcp.SharedNames(a, b); len(shared) > 0 {
		out = append(out, gcp.NamedAlike(a, b, "project "+project, shared,
			"give the one that is not deployed yet a project of its own (a deployed environment given another project makes its resources anew there, its databases empty)"))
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
