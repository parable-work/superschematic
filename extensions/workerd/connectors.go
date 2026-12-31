package workerd

import (
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// connectD1 derives a D1 binding for a SQLite-first database hosted on
// `workerd.d1`.
func connectD1(ctx registry.ConnectorContext) (registry.Connected, error) {
	return registry.Connected{
		Value: ir.DatabaseConnection{
			D1: &ir.D1Connection{
				Binding:  ctx.Edge.Field,
				Database: ctx.Edge.Service.Name,
			},
		},
	}, nil
}

// connectPostgres derives a direct Postgres TCP connection string reference
// (`<FIELD>_URL`, consumed by `workersPostgresPool`, #1084) from the
// database's node without requiring Cloudflare Hyperdrive. The string is a
// secret's value, which the node names (postgresSecretID): the bundle binds
// the variable to the process's one for that secret, and no file holds it.
func connectPostgres(ctx registry.ConnectorContext) (registry.Connected, error) {
	return registry.Connected{
		Value: ir.DatabaseConnection{
			URL: ir.Output{Resource: postgresResourceID(ctx.To.Name, ctx.Edge.Service.Name), Name: "url"},
		},
	}, nil
}

// connectR2 derives a native workerd R2 bucket binding.
func connectR2(ctx registry.ConnectorContext) (registry.Connected, error) {
	return registry.Connected{
		Value: ir.BucketConnection{
			Name:    ctx.To.ResourceName,
			Binding: ctx.Edge.Field,
		},
	}, nil
}

// connectMemoryStore derives a Durable Object namespace binding pointing to the
// composed `MemoryStoreObject` SQLite Durable Object class.
func connectMemoryStore(ctx registry.ConnectorContext) (registry.Connected, error) {
	return registry.Connected{
		Value: ir.MemoryStoreConnection{
			Store: ctx.Edge.Service.Name,
			DurableObject: &ir.DurableObjectMemoryStore{
				Binding:    ctx.Edge.Field,
				ClassName:  MemoryStoreClass,
				ScriptName: MemoryStoreScript,
			},
		},
	}, nil
}

// connectHTTP derives the service binding between two deployables of the
// bundle, whose call never leaves the process. The caller signs it as it does
// on every target (D37), with a key the process makes in memory when it is
// first needed and nothing stores (workerdconfig.ServiceKeysScript). So the
// edge has no node and the endpoint names no credential: the callee's issuer
// gives the caller's public key as a URL that only the bundle answers, and
// the caller's runtime asks the bundle for each token.
func connectHTTP(ctx registry.ConnectorContext) (registry.Connected, error) {
	from, to := ctx.From, ctx.To
	endpoint := ir.ServiceEndpoint{URL: to.Address}
	if from.Name == to.Name {
		return registry.Connected{Value: endpoint}, nil
	}
	endpoint.Binding = &ir.ServiceBinding{
		Name: ctx.Edge.Field,
		// The audience of the caller's tokens, which the callee checks.
		Worker: to.Name,
	}
	serves := make([]string, len(from.Services))
	for i, ref := range from.Services {
		serves[i] = ref.Name
	}
	return registry.Connected{
		Value: endpoint,
		Callee: ir.ServiceAuthIssuer{
			Issuer:             from.Name,
			Audience:           to.Name,
			Algorithms:         []string{ir.AlgorithmEdDSA},
			JWKSURL:            workerdconfig.ServiceKeysURL(from.Name),
			MaxLifetimeSeconds: 300,
			Callers:            []ir.ServiceAuthCaller{{Subject: from.Name, Deployable: from.Name, Serves: serves}},
		},
	}, nil
}

// connectSite derives the site's origin URL for same-origin APIs (D91) or the
// server's public address otherwise.
func connectSite(ctx registry.ConnectorContext) (registry.Connected, error) {
	if ctx.From.Site != nil && ctx.From.Site.OriginAPI(ctx.Edge.Service.Name) != nil {
		return registry.Connected{
			Value: ir.SiteEndpoint{
				URL:      ir.SiteOriginURL(ctx.From.PublicAddress, ctx.Edge.Service.Name),
				Upstream: ctx.To.Address,
			},
		}, nil
	}
	return registry.Connected{
		Value: ir.SiteEndpoint{
			URL: ctx.To.PublicAddress,
		},
	}, nil
}
