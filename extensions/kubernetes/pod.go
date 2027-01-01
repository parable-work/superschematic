package kubernetes

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// Pod holds a workload's pod template and the main container in its spec.
// Each target can add its own sidecars, probes and scheduling settings.
type Pod struct {
	Metadata  map[string]any
	Spec      map[string]any
	Container map[string]any
}

// Template is the template a Deployment or Job takes.
func (p Pod) Template() map[string]any {
	return map[string]any{"metadata": p.Metadata, "spec": p.Spec}
}

// DeploymentSpec runs replicas of this template, selected by its labels.
func (p Pod) DeploymentSpec(replicas any, selector map[string]any) map[string]any {
	return map[string]any{
		"replicas": replicas,
		"selector": map[string]any{"matchLabels": selector},
		"template": p.Template(),
	}
}

// MainContainer describes a workload's primary container with its image
// and config. A prebuilt image can supply its own command and arguments.
// The target adds its resources, probes and explicit overrides.
func MainContainer(name, image string, prebuilt *ir.PrebuiltImage, env []any) map[string]any {
	container := map[string]any{"name": name, "image": image}
	if len(env) > 0 {
		container["env"] = env
	}
	if prebuilt != nil {
		if prebuilt.Image != "" {
			container["image"] = prebuilt.Image
		}
		setList := func(field string, values []string) {
			if len(values) == 0 {
				return
			}
			items := make([]any, len(values))
			for i, value := range values {
				items[i] = value
			}
			container[field] = items
		}
		setList("command", prebuilt.Command)
		setList("args", prebuilt.Args)
	}
	return container
}

// Labels are the labels shared by resources of a workload. Each target
// supplies its own spelling of the workload and stack names.
func Labels(name any, stack string) map[string]any {
	return map[string]any{NameLabel: name, PartOfLabel: stack, ManagedByLabel: ManagedBy}
}

// PodBindings are the environment of a pod, any Secrets made for it and
// the annotations that roll it on a Secret change. VerifiesCallers asks
// for the pod's service account token to fetch the cluster's keys.
type PodBindings struct {
	Env             []any
	Secrets         []*ir.Resource
	Annotations     map[string]any
	VerifiesCallers bool
}

// BindingEnv lowers the bindings in order. secretName names a stack secret,
// or returns an empty name when the target supplies the value separately.
// memberNode makes the Secret for a derived member with the target's names.
func BindingEnv(bindings []*ir.Binding, secretName func(string) string, memberNode func(ir.DerivedVariable) *ir.Resource) (PodBindings, error) {
	out := PodBindings{Annotations: map[string]any{}}
	addSecret := func(field string, name any) {
		out.Env = append(out.Env, map[string]any{"name": field, "valueFrom": map[string]any{
			"secretKeyRef": map[string]any{"name": name, "key": SecretKey},
		}})
	}
	for _, b := range bindings {
		switch b.Source {
		case ir.BindingLiteral, ir.BindingPeer:
			value, err := envValue(b.Value)
			if err != nil {
				return PodBindings{}, fmt.Errorf("binding %s: %w", b.Field, err)
			}
			out.Env = append(out.Env, map[string]any{"name": b.Field, "value": value})
		case ir.BindingParameter:
			out.Env = append(out.Env, map[string]any{"name": b.Field, "value": ir.Parameter(b.Parameter)})
		case ir.BindingSecret:
			if name := secretName(b.Secret); name != "" {
				addSecret(b.Field, name)
			}
		case ir.BindingDerived:
			out.VerifiesCallers = out.VerifiesCallers || b.CallersOf != ""
			vars, err := ir.DerivedVariables(b.Field, b.Value)
			if err != nil {
				return PodBindings{}, fmt.Errorf("binding %s: %w", b.Field, err)
			}
			for _, variable := range vars {
				if !variable.Secret {
					out.Env = append(out.Env, map[string]any{"name": variable.Name, "value": variable.Value})
					continue
				}
				node := memberNode(variable)
				out.Secrets = append(out.Secrets, node)
				addSecret(variable.Name, ir.Output{Resource: node.ID, Name: "metadata.name"})
				// A new value rolls the pods out, since a pod reads its
				// environment once.
				out.Annotations["superschematic.dev/secret."+strings.ToLower(variable.Name)] = ir.Output{Resource: node.ID, Name: "metadata.resourceVersion"}
			}
		default:
			return PodBindings{}, fmt.Errorf("binding %s has source %q", b.Field, b.Source)
		}
	}

	return out, nil
}

// SecretMemberNode keeps a derived member's value as an output reference
// in a Secret. The pod reads it with a secretKeyRef, never as a literal.
func SecretMemberNode(id string, metadata map[string]any, variable ir.DerivedVariable) *ir.Resource {
	return &ir.Resource{
		ID:    id,
		Type:  TypeSecret,
		Phase: ir.PhaseInfrastructure,
		Properties: map[string]any{
			"metadata":   metadata,
			"type":       "Opaque",
			"stringData": map[string]any{SecretKey: variable.Value},
		},
	}
}

// TokenVolumes returns the projected service account token volumes of a
// server's token-file credentials, one per file, and their mounts: each
// token's audience is the callee's address, which the credential's
// endpoint names and the callee's callers field lists as its audience
// (connectHTTP), with a lifetime of TokenLifetime. Two edges to two APIs
// of one callee share its file. Each target retains its own
// volume name prefix.
func TokenVolumes(d ir.ResolvedDeployable, prefix string) (volumes, mounts []any, err error) {
	seen := map[string]bool{}
	for _, b := range d.Bindings {
		if b.Source != ir.BindingDerived || b.CallersOf != "" || b.CORSOf != "" {
			continue
		}
		value, _ := b.Value.(map[string]any)
		credential, _ := value["credential"].(map[string]any)
		if credential["source"] != string(ir.CredentialTokenFile) {
			continue
		}
		file, ok := credential["tokenFile"].(string)
		if !ok || !path.IsAbs(file) {
			return nil, nil, fmt.Errorf("binding %s: a token-file credential's tokenFile is %v; want an absolute path", b.Field, credential["tokenFile"])
		}
		if seen[file] {
			continue
		}
		seen[file] = true
		dir := path.Dir(file)
		name := prefix + path.Base(dir)
		if len(name) > labelMax {
			name = strings.TrimRight(name[:labelMax], "-")
		}
		volumes = append(volumes, map[string]any{
			"name": name,
			"projected": map[string]any{"sources": []any{map[string]any{
				"serviceAccountToken": map[string]any{
					"audience":          value["url"],
					"expirationSeconds": TokenLifetime,
					"path":              path.Base(file),
				},
			}}},
		})
		mounts = append(mounts, map[string]any{"name": name, "mountPath": dir, "readOnly": true})
	}
	return volumes, mounts, nil
}

// envValue is a literal binding's value as an environment variable's: a
// string or a reference as it is, a number or a boolean in its JSON form.
func envValue(v any) (any, error) {
	switch v := v.(type) {
	case string, ir.Parameter, ir.Output, ir.Concat:
		return v, nil
	default:
		data, err := json.Marshal(v)
		return string(data), err
	}
}
