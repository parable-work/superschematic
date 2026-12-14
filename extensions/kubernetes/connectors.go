package kubernetes

import (
	"fmt"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

// connectHTTP realizes an http edge to a server from a server, an app, a
// job, a worker or a deriver that calls it (sections 9.2 and 21.3), at two
// layers:
//
//   - admission: a NetworkPolicy that admits the caller's pods to the
//     callee's on its container port, beside the callee's own, which
//     admits no other peer (lowerDeployment);
//   - identity: the caller's derived value is the callee's in-cluster
//     address and a token-file credential, the projected service account
//     token whose audience is that address, which the caller's pods mount
//     (tokenVolumes) and its source reads again each minute. The callee's
//     callers field lists the cluster's issuer, whose keys it fetches from
//     the API server with its own pod's token under the cluster's CA, and
//     the caller by its service account, `system:serviceaccount:<namespace>:
//     <caller>`, in `sub`, with tokens of at most tokenLifetime seconds.
//
// With the environment's jwksUrl set, the callee fetches the keys there
// with the system's roots and no token: a public key set, such as GKE's
// for the cluster, needs neither.
//
// An app the environment turns off runs no pod, so its edges admit none:
// they derive its endpoint and its callee's entry alone, as the core
// requires of every edge, and no NetworkPolicy.
//
// A server that calls an API it serves itself reaches it over loopback
// and needs no policy. The connector gives the call no credential: the
// server signs it with a loopback key of its own, which only its process
// holds (section 9.2).
func connectHTTP(ctx registry.ConnectorContext) (registry.Connected, error) {
	from, to := ctx.From, ctx.To
	if from.Name == to.Name {
		return registry.Connected{Value: ir.ServiceEndpoint{URL: fmt.Sprintf("http://127.0.0.1:%d", containerPort)}}, nil
	}
	env := ctx.Environment
	v := valuesOf(env)
	serves := make([]string, len(from.Services))
	for i, ref := range from.Services {
		serves[i] = ref.Name
	}
	issuer := ir.ServiceAuthIssuer{
		Issuer:             v.issuer,
		Audience:           to.Address,
		Algorithms:         []string{ir.AlgorithmRS256, ir.AlgorithmES256},
		JWKSURL:            v.jwksURL,
		MaxLifetimeSeconds: tokenLifetime,
		Callers: []ir.ServiceAuthCaller{{
			Subject:    resname.Join("system:serviceaccount:", v.namespace, ":", from.ResourceName),
			Deployable: from.Name,
			Serves:     serves,
		}},
	}
	if v.jwksURL == DefaultJWKSURL {
		issuer.JWKSBearerTokenFile = PodTokenFile
		issuer.JWKSCAFile = ClusterCAFile
	}
	endpoint := ir.ServiceEndpoint{
		URL: to.Address,
		Credential: &ir.ServiceCredential{
			Source:    ir.CredentialTokenFile,
			TokenFile: callsTokenDir + "/" + kebab(to.Name) + "/token",
		},
	}
	if from.App != nil && !from.App.Enabled {
		return registry.Connected{Value: endpoint, Callee: issuer}, nil
	}
	return registry.Connected{
		Resources: []*ir.Resource{{
			ID:    from.Name + ".calls." + to.Name,
			Type:  TypeNetworkPolicy,
			Phase: ir.PhaseInfrastructure,
			Properties: map[string]any{
				"metadata": map[string]any{
					"name":      resname.Join(from.ResourceName, "-calls-", to.ResourceName),
					"namespace": v.namespace,
					"labels":    map[string]any{partOfLabel: kebab(env.Stack), managedByLabel: managedBy},
				},
				"spec": map[string]any{
					"podSelector": map[string]any{"matchLabels": selector(to)},
					"policyTypes": []any{"Ingress"},
					"ingress": []any{map[string]any{
						"from":  []any{map[string]any{"podSelector": map[string]any{"matchLabels": selector(from)}}},
						"ports": []any{map[string]any{"port": containerPort, "protocol": "TCP"}},
					}},
				},
			},
		}},
		Value:  endpoint,
		Callee: issuer,
	}, nil
}
