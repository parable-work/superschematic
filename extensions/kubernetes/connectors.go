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
//     (TokenVolumes) and its source reads again each minute. The callee's
//     callers field lists the cluster's issuer, whose keys it fetches from
//     the API server with its own pod's token under the cluster's CA, and
//     the caller by its service account, `system:serviceaccount:<namespace>:
//     <caller>`, in `sub`, with tokens of at most TokenLifetime seconds.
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
		return registry.Connected{Value: ir.ServiceEndpoint{URL: fmt.Sprintf("http://127.0.0.1:%d", ContainerPort)}}, nil
	}
	env := ctx.Environment
	v := valuesOf(env)
	conn := ServiceAccountConnection(ctx, ServiceAccount{
		Name: from.ResourceName, Namespace: v.namespace, Issuer: v.issuer,
		JWKSURL: v.jwksURL, TokenName: kebab(to.Name),
	})
	if from.App == nil || from.App.Enabled {
		metadata := map[string]any{
			"name":      resname.Join(from.ResourceName, "-calls-", to.ResourceName),
			"namespace": v.namespace,
			"labels":    map[string]any{PartOfLabel: kebab(env.Stack), ManagedByLabel: ManagedBy},
		}
		conn.Resources = []*ir.Resource{CallPolicy(ctx, metadata, selector(from), selector(to), ContainerPort)}
	}
	return conn, nil
}

// ServiceAccount names the caller, the cluster that issues its credentials,
// and the directory of the callee's projected token.
type ServiceAccount struct {
	Name, Namespace any
	Issuer, JWKSURL any
	TokenName       string
}

// ServiceAccountConnection wires the endpoint and the callee's trust in
// this caller. Targets decide which edges also need an admission policy.
func ServiceAccountConnection(ctx registry.ConnectorContext, account ServiceAccount) registry.Connected {
	from, to := ctx.From, ctx.To
	serves := make([]string, len(from.Services))
	for i, ref := range from.Services {
		serves[i] = ref.Name
	}
	issuer := ir.ServiceAuthIssuer{
		Issuer:             account.Issuer,
		Audience:           to.Address,
		Algorithms:         []string{ir.AlgorithmRS256, ir.AlgorithmES256},
		JWKSURL:            account.JWKSURL,
		MaxLifetimeSeconds: TokenLifetime,
		Callers: []ir.ServiceAuthCaller{{
			Subject:    resname.Join("system:serviceaccount:", account.Namespace, ":", account.Name),
			Deployable: from.Name,
			Serves:     serves,
		}},
	}
	if account.JWKSURL == DefaultJWKSURL {
		issuer.JWKSBearerTokenFile = PodTokenFile
		issuer.JWKSCAFile = ClusterCAFile
	}
	endpoint := ir.ServiceEndpoint{
		URL: to.Address,
		Credential: &ir.ServiceCredential{
			Source:    ir.CredentialTokenFile,
			TokenFile: CallsTokenDir + "/" + account.TokenName + "/token",
		},
	}
	return registry.Connected{Value: endpoint, Callee: issuer}
}

// CallPolicy admits only the caller's pods to the callee. A zero port
// leaves the destination ports unrestricted for targets with custom ports.
func CallPolicy(ctx registry.ConnectorContext, metadata, caller, callee map[string]any, port int) *ir.Resource {
	ingress := map[string]any{
		"from": []any{map[string]any{"podSelector": map[string]any{"matchLabels": caller}}},
	}
	if port != 0 {
		ingress["ports"] = []any{map[string]any{"port": port, "protocol": "TCP"}}
	}
	return &ir.Resource{
		ID:    ctx.From.Name + ".calls." + ctx.To.Name,
		Type:  TypeNetworkPolicy,
		Phase: ir.PhaseInfrastructure,
		Properties: map[string]any{
			"metadata": metadata,
			"spec": map[string]any{
				"podSelector": map[string]any{"matchLabels": callee},
				"policyTypes": []any{"Ingress"},
				"ingress":     []any{ingress},
			},
		},
	}
}
