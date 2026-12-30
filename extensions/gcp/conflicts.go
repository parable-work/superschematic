package gcp

import (
	"encoding/json"
	"fmt"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// namedType is a type of resource that Google Cloud holds one of under a
// name: the property its name is in, and what a message calls it. A type
// whose name is one inside another resource, as a database's is in its
// instance, is left out, since the resource around it is here.
type namedType struct {
	typ      string
	property string
	label    string
}

// namedTypes are the types of an environment's resources conflicts
// compares, in the order a message gives its examples.
var namedTypes = []namedType{
	{TypeService, "name", "Cloud Run service"},
	{TypeInstance, "name", "Cloud SQL instance"},
	{TypeAccount, "accountId", "service account"},
	{TypeBucket, "name", "bucket"},
	{TypeSecret, "secretId", "secret"},
	{TypeJob, "name", "Cloud Run job"},
	{TypeWorkerPool, "name", "Cloud Run worker pool"},
	{TypeSchedulerJob, "name", "Cloud Scheduler job"},
	{TypeMemoryStoreInstance, "instanceId", "Memorystore instance"},
	{TypeNetwork, "name", "network"},
	{TypeSubnetwork, "name", "subnet"},
	{TypeRouter, "name", "router"},
	{TypeServiceConnectionPolicy, "name", "service connection policy"},
	{TypeGlobalAddress, "name", "address"},
	{TypeEndpointGroup, "name", "endpoint group"},
	{TypeGlobalEndpointGroup, "name", "endpoint group"},
	{TypeBackendService, "name", "backend service"},
	{TypeBackendBucket, "name", "backend bucket"},
	{TypeURLMap, "name", "URL map"},
	{TypeHTTPSProxy, "name", "HTTPS proxy"},
	{TypeHTTPProxy, "name", "HTTP proxy"},
	{TypeForwardingRule, "name", "forwarding rule"},
	{TypeDNSAuthorization, "name", "DNS authorization"},
	{TypeCertificate, "name", "certificate"},
	{TypeCertificateMap, "name", "certificate map"},
}

// conflictExamples is how many of the names two environments share a
// message gives.
const conflictExamples = 3

// conflicts returns what keeps two environments of one stack from being
// deployed beside each other (registry.TargetSpec.Conflicts): resources
// each would make under one name in one project, and a host both serve. A
// resource a member of a parameterized environment inherits is its
// parent's, so it is no conflict.
func conflicts(a, b *ir.ResolvedEnvironment) []string {
	var out []string
	if project, shared := SharedNames(a, b); len(shared) > 0 {
		fix := fmt.Sprintf("set %s: %q in the values of the one that is not deployed yet, or give each a project of its own (setting it on a deployed environment replaces its resources, its databases included)", resourceNamesKey, resourceNamesEnvironment)
		if a.Values[resourceNamesKey] == resourceNamesEnvironment && b.Values[resourceNamesKey] == resourceNamesEnvironment {
			fix = "rename one of them, since their names read alike in kebab case, or give each a project of its own"
		}
		out = append(out, NamedAlike(a, b, "project "+project, shared, fix))
	}
	if a.Domain != "" && a.Domain == b.Domain {
		served := map[string]bool{}
		for _, d := range a.Deployables {
			if d.PublicAddress != nil {
				served[identity(d.PublicAddress)] = true
			}
		}
		for _, d := range b.Deployables {
			if d.PublicAddress != nil && served[identity(d.PublicAddress)] {
				out = append(out, fmt.Sprintf("environments %s and %s of stack %s both serve %s under the domain %s; give each a domain of its own",
					a.Environment, b.Environment, a.Stack, d.Name, a.Domain))
				break
			}
		}
	}
	return out
}

// NamedAlike is the message of a conflict between two environments of one
// stack that would both make each of shared in where, such as `project
// acme-shop`, with fix as the way out. It gives the first few of shared.
func NamedAlike(a, b *ir.ResolvedEnvironment, where string, shared []string, fix string) string {
	examples := shared[:min(len(shared), conflictExamples)]
	more := ""
	if n := len(shared) - len(examples); n > 0 {
		more = fmt.Sprintf(" and %d more", n)
	}
	return fmt.Sprintf("environments %s and %s of stack %s are both in %s and name resources alike: %s%s; only one of them can be deployed there: %s",
		a.Environment, b.Environment, a.Stack, where, strings.Join(examples, ", "), more, fix)
}

// SharedNames are the Google Cloud resources two environments in one
// project would both make under one name in one place, each as a message
// names it, in namedTypes' order, and that project. Environments in two
// projects share none, and a resource an environment inherits or only
// refers to is not one it makes. A target of another extension whose
// environments make Google Cloud resources, as extensions/gke's do, finds
// its conflicts with it too.
func SharedNames(a, b *ir.ResolvedEnvironment) (string, []string) {
	project, _ := a.Values["project"].(string)
	if other, _ := b.Values["project"].(string); project == "" || project != other {
		return "", nil
	}
	var out []string
	for _, t := range namedTypes {
		made := map[string]bool{}
		for _, res := range a.Resources.Resources {
			if res.Type == t.typ && !res.Inherited {
				made[place(res, t.property)] = true
			}
		}
		for _, res := range b.Resources.Resources {
			if res.Type == t.typ && !res.Inherited && made[place(res, t.property)] {
				out = append(out, t.label+" "+NameText(res.Properties[t.property]))
			}
		}
	}
	return project, out
}

// place is a resource's name and the region it is in, which is none for a
// type whose names are the project's.
func place(res *ir.Resource, property string) string {
	return identity([]any{res.Properties[property], res.Properties["region"], res.Properties["location"]})
}

// identity is a value as text two equal values share.
func identity(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(data)
}

// NameText is a name as a message shows it, each parameter as its own name
// in braces.
func NameText(name any) string {
	parts, ok := name.(ir.Concat)
	if !ok {
		return fmt.Sprint(name)
	}
	var out strings.Builder
	for _, part := range parts {
		if param, ok := part.(ir.Parameter); ok {
			fmt.Fprintf(&out, "{%s}", string(param))
			continue
		}
		fmt.Fprint(&out, part)
	}
	return out.String()
}
