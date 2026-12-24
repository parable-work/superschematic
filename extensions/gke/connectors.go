package gke

import (
	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

// connectSQL binds a GKE workload's GSA (Workload Identity) to a Cloud SQL
// instance with IAM database authentication.
func connectSQL(ctx registry.ConnectorContext) (registry.Connected, error) {
	from, to := ctx.From, ctx.To
	v := valuesOf(ctx.Environment)
	gsaNode := from.Name + ".gsa"
	member := ir.Output{Resource: gsaNode, Name: "member"}
	condition := map[string]any{
		"title": resname.Join("Cloud SQL instance ", to.ResourceName),
		"expression": resname.Join(
			`resource.type == "sqladmin.googleapis.com/Instance" && resource.name == "projects/`,
			v.project, "/instances/", to.ResourceName, `"`,
		),
	}
	grant := func(part, role string) *ir.Resource {
		return &ir.Resource{
			ID:   from.Name + "." + part + "." + to.Name,
			Type: gcp.TypeProjectIAMMember,
			Properties: map[string]any{
				"project":   v.project,
				"role":      role,
				"member":    member,
				"condition": condition,
			},
		}
	}
	user := resname.Join(gsaID(ctx.Environment, from), "@", v.project, ".iam")
	return registry.Connected{
		Resources: []*ir.Resource{
			grant("cloudsql-client", "roles/cloudsql.client"),
			grant("cloudsql-login", "roles/cloudsql.instanceUser"),
			{
				ID:        from.Name + ".database-user." + to.Name,
				Type:      gcp.TypeUser,
				DependsOn: []string{gsaNode},
				Properties: map[string]any{
					"project":        v.project,
					"instance":       ir.Output{Resource: to.Name + ".instance", Name: "name"},
					"name":           user,
					"type":           "CLOUD_IAM_SERVICE_ACCOUNT",
					"deletionPolicy": "ABANDON",
				},
			},
		},
		Value: ir.DatabaseConnection{CloudSQL: &ir.CloudSQLConnection{
			Instance: to.Address,
			Database: ir.Output{Resource: to.Name + ".database." + ctx.Edge.Service.Name, Name: "name"},
			User:     user,
		}},
	}, nil
}

// connectStorage grants objectUser on the GCS bucket to the workload's GSA.
func connectStorage(ctx registry.ConnectorContext) (registry.Connected, error) {
	from, to := ctx.From, ctx.To
	gsaNode := from.Name + ".gsa"
	return registry.Connected{
		Resources: []*ir.Resource{{
			ID:   from.Name + ".storage." + to.Name,
			Type: gcp.TypeBucketIAMMember,
			Properties: map[string]any{
				"bucket": ir.Output{Resource: to.Name + ".bucket", Name: "name"},
				"role":   "roles/storage.objectUser",
				"member": ir.Output{Resource: gsaNode, Name: "member"},
			},
		}},
		Value: ir.BucketConnection{
			Name: to.Address,
		},
	}, nil
}

// connectMemoryStore grants Valkey IAM access to the workload's GSA.
func connectMemoryStore(ctx registry.ConnectorContext) (registry.Connected, error) {
	from, to := ctx.From, ctx.To
	v := valuesOf(ctx.Environment)
	gsaNode := from.Name + ".gsa"
	return registry.Connected{
		Resources: []*ir.Resource{{
			ID:   from.Name + ".memorystore." + to.Name,
			Type: gcp.TypeProjectIAMMember,
			Properties: map[string]any{
				"project": v.project,
				"role":    "roles/memorystore.dbConnectionUser",
				"member":  ir.Output{Resource: gsaNode, Name: "member"},
				"condition": map[string]any{
					"title": resname.Join("Memorystore instance ", to.ResourceName),
					"expression": resname.Join(
						`resource.type == "memorystore.googleapis.com/Instance" && resource.name == "projects/`,
						v.project, "/locations/", v.region, "/instances/", to.ResourceName, `"`,
					),
				},
			},
		}},
		Value: ir.MemoryStoreConnection{
			Store: ctx.Edge.Service.Name,
			URL:   to.Address,
			CA:    ir.Output{Resource: to.Name + ".instance", Name: "managedServerCa.caCerts[0].certificates[0]"},
			Auth:  ir.MemoryStoreAuthIAM,
		},
	}, nil
}

// connectHTTP creates a NetworkPolicy admitting the caller pod and wires
// in-cluster Service URL + projected service account token authentication.
func connectHTTP(ctx registry.ConnectorContext) (registry.Connected, error) {
	from, to := ctx.From, ctx.To
	v := valuesOf(ctx.Environment)
	if from.Name == to.Name {
		return registry.Connected{Value: ir.ServiceEndpoint{URL: to.Address}}, nil
	}
	policy := &ir.Resource{
		ID:    from.Name + ".calls." + to.Name,
		Type:  kubernetes.TypeNetworkPolicy,
		Phase: ir.PhaseInfrastructure,
		Properties: map[string]any{
			"metadata": metadataOf(ctx.Environment, v, to, resname.Join(from.ResourceName, "-calls-", to.ResourceName)),
			"spec": map[string]any{
				"podSelector": map[string]any{"matchLabels": selectorOf(to)},
				"policyTypes": []any{"Ingress"},
				"ingress": []any{map[string]any{
					"from": []any{map[string]any{
						"podSelector": map[string]any{"matchLabels": selectorOf(from)},
					}},
				}},
			},
		},
	}
	serves := make([]string, len(from.Services))
	for i, ref := range from.Services {
		serves[i] = ref.Name
	}
	issuer := ir.ServiceAuthIssuer{
		Issuer:             v.serviceAccountIssuer,
		Audience:           to.Address,
		Algorithms:         []string{ir.AlgorithmRS256, ir.AlgorithmES256},
		JWKSURL:            v.jwksURL,
		MaxLifetimeSeconds: tokenLifetime,
		Callers: []ir.ServiceAuthCaller{{
			Deployable: from.Name,
			Serves:     serves,
			Subject:    resname.Join("system:serviceaccount:", v.namespace, ":", from.ResourceName),
		}},
	}
	if v.jwksURL == kubernetes.DefaultJWKSURL {
		issuer.JWKSBearerTokenFile = kubernetes.PodTokenFile
		issuer.JWKSCAFile = kubernetes.ClusterCAFile
	}
	return registry.Connected{
		Resources: []*ir.Resource{policy},
		Value: ir.ServiceEndpoint{
			URL: to.Address,
			Credential: &ir.ServiceCredential{
				Source:    ir.CredentialTokenFile,
				TokenFile: callsTokenDir + "/" + kebab(to.Name) + "/token",
			},
		},
		Callee: issuer,
	}, nil
}

func connectSite(ctx registry.ConnectorContext) (registry.Connected, error) {
	return registry.Connected{Value: ir.SiteEndpoint{URL: ctx.To.PublicAddress}}, nil
}
