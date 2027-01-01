package gke

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

// adoptedAccount is the email of the Google service account a workload's
// existingGsaEmail setting names, or empty where the stack makes its account.
func adoptedAccount(d ir.ResolvedDeployable) string {
	return settingString(d.Settings, "existingGsaEmail", "")
}

// workloadIdentityOf returns the IAM member expression, Cloud SQL IAM username,
// and optional stack-managed GSA node ID for a GKE workload.
func workloadIdentityOf(env registry.StackEnvironment, from ir.ResolvedDeployable) (member any, iamUser any, gsaNode string) {
	v := valuesOf(env)
	if email := adoptedAccount(from); email != "" {
		return "serviceAccount:" + email, strings.TrimSuffix(email, ".gserviceaccount.com"), ""
	}
	gsaNode = from.Name + ".gsa"
	return ir.Output{Resource: gsaNode, Name: "member"}, resname.Join(gsaID(env, from), "@", v.project, ".iam"), gsaNode
}

// accessNode returns res as the node that gives a workload's Google service
// account one kind of access to one resource. An account the stack makes for
// the workload has nodes of the workload's. Two workloads may adopt one
// account, and Google holds what both grant it as one grant, so an adopted
// account's nodes have its email in their IDs in place of the workload's
// name: the edges that need one grant share its node, and it goes with the
// last of them.
func accessNode(from ir.ResolvedDeployable, part, resource string, res *ir.Resource) *ir.Resource {
	owner := from.Name
	if email := adoptedAccount(from); email != "" {
		owner = email
		res.ByProperties = true
	}
	res.ID = owner + "." + part + "." + resource
	return res
}

// connectSQL binds a GKE workload's GSA (Workload Identity) to a Cloud SQL
// instance with IAM database authentication. When both the database instance
// (existingInstance) and workload identity (existingWorkloadIdentity) are
// adopted from base platform infrastructure, it returns the connection binding
// without emitting duplicate IAM or SQL user resources. A member of a
// parameterized environment shares its parent's instance, so where the two
// adopt one GSA the grants and the database user are the parent's, which the
// member inherits (registry.Connected.MayInherit).
func connectSQL(ctx registry.ConnectorContext) (registry.Connected, error) {
	from, to := ctx.From, ctx.To
	v := valuesOf(ctx.Environment)
	member, user, gsaNode := workloadIdentityOf(ctx.Environment, from)

	existingInstance, _ := to.Settings["existingInstance"].(string)
	existingDatabase, _ := to.Settings["existingDatabase"].(string)
	existingWI, _ := from.Settings["existingWorkloadIdentity"].(bool)

	var dbName any
	if existingInstance != "" {
		if existingDatabase != "" {
			dbName = existingDatabase
		} else {
			dbName = strings.ReplaceAll(legacyName(ctx.Edge.Service.Name), "-", "_")
		}
	} else {
		dbName = ir.Output{Resource: to.Name + ".database." + ctx.Edge.Service.Name, Name: "name"}
	}

	connVal := ir.DatabaseConnection{CloudSQL: &ir.CloudSQLConnection{
		Instance: to.Address,
		Database: dbName,
		User:     user,
	}}
	if !isEnabled(from) || (existingInstance != "" && existingWI) {
		return registry.Connected{Value: connVal}, nil
	}

	condition := map[string]any{
		"title": resname.Join("Cloud SQL instance ", to.ResourceName),
		"expression": resname.Join(
			`resource.type == "sqladmin.googleapis.com/Instance" && resource.name == "projects/`,
			v.project, "/instances/", to.ResourceName, `"`,
		),
	}
	// Two databases may be in one instance, which both of their edges grant
	// an adopted account access to.
	granted := to.Name
	if instance, ok := to.ResourceName.(string); ok && adoptedAccount(from) != "" {
		granted = instance
	}
	grant := func(part, role string) *ir.Resource {
		return accessNode(from, part, granted, &ir.Resource{
			Type: gcp.TypeProjectIAMMember,
			Properties: map[string]any{
				"project":   v.project,
				"role":      role,
				"member":    member,
				"condition": condition,
			},
		})
	}
	var instanceRef any = ir.Output{Resource: to.Name + ".instance", Name: "name"}
	if existingInstance != "" {
		instanceRef = to.ResourceName
	}
	dbUser := accessNode(from, "database-user", to.Name, &ir.Resource{
		Type: gcp.TypeUser,
		Properties: map[string]any{
			"project":        v.project,
			"instance":       instanceRef,
			"name":           user,
			"type":           "CLOUD_IAM_SERVICE_ACCOUNT",
			"deletionPolicy": "ABANDON",
		},
	})
	if gsaNode != "" {
		dbUser.DependsOn = []string{gsaNode}
	}
	client := grant("cloudsql-client", "roles/cloudsql.client")
	login := grant("cloudsql-login", "roles/cloudsql.instanceUser")
	return registry.Connected{
		Resources:  []*ir.Resource{client, login, dbUser},
		MayInherit: []string{client.ID, login.ID, dbUser.ID},
		Value:      connVal,
	}, nil
}

// connectStorage grants objectUser on the GCS bucket to the workload's GSA. A
// member of a parameterized environment has a bucket of its own, and so a
// grant of its own, whichever GSA it runs as.
func connectStorage(ctx registry.ConnectorContext) (registry.Connected, error) {
	from, to := ctx.From, ctx.To
	if !isEnabled(from) {
		return registry.Connected{Value: ir.BucketConnection{Name: to.Address}}, nil
	}
	member, _, _ := workloadIdentityOf(ctx.Environment, from)
	return registry.Connected{
		Resources: []*ir.Resource{accessNode(from, "storage", to.Name, &ir.Resource{
			Type: gcp.TypeBucketIAMMember,
			Properties: map[string]any{
				"bucket": ir.Output{Resource: to.Name + ".bucket", Name: "name"},
				"role":   "roles/storage.objectUser",
				"member": member,
			},
		})},
		Value: ir.BucketConnection{
			Name: to.Address,
		},
	}, nil
}

// connectMemoryStore grants Valkey IAM access to the workload's GSA. When the
// store is adopted via existingInstance, no stack-managed instance output CA is
// referenced; plain redis:// URLs use MemoryStoreAuthNone with no IAM grant, and
// rediss:// URLs with existingWorkloadIdentity skip emitting duplicate IAM
// bindings. A member of a parameterized environment shares its parent's
// instance, so where the two adopt one GSA it inherits the parent's grant.
func connectMemoryStore(ctx registry.ConnectorContext) (registry.Connected, error) {
	from, to := ctx.From, ctx.To
	v := valuesOf(ctx.Environment)
	existingInstance, _ := to.Settings["existingInstance"].(string)
	existingWI, _ := from.Settings["existingWorkloadIdentity"].(bool)

	if existingInstance != "" {
		urlStr, _ := to.Address.(string)
		if urlStr == "" {
			return registry.Connected{}, fmt.Errorf("memory store %s: existingInstance requires existingUrl (redis:// or rediss://)", to.Name)
		}
		if strings.HasPrefix(urlStr, "redis://") {
			return registry.Connected{Value: ir.MemoryStoreConnection{
				Store: ctx.Edge.Service.Name,
				URL:   to.Address,
				Auth:  ir.MemoryStoreAuthNone,
			}}, nil
		}
		val := ir.MemoryStoreConnection{
			Store: ctx.Edge.Service.Name,
			URL:   to.Address,
			Auth:  ir.MemoryStoreAuthIAM,
		}
		if !isEnabled(from) || existingWI {
			return registry.Connected{Value: val}, nil
		}
		member, _, _ := workloadIdentityOf(ctx.Environment, from)
		grant := accessNode(from, "memorystore", to.Name, &ir.Resource{
			Type: gcp.TypeProjectIAMMember,
			Properties: map[string]any{
				"project": v.project,
				"role":    "roles/memorystore.dbConnectionUser",
				"member":  member,
				"condition": map[string]any{
					"title": resname.Join("Memorystore instance ", to.ResourceName),
					"expression": resname.Join(
						`resource.type == "memorystore.googleapis.com/Instance" && resource.name == "projects/`,
						v.project, "/locations/", v.region, "/instances/", to.ResourceName, `"`,
					),
				},
			},
		})
		return registry.Connected{
			MayInherit: []string{grant.ID},
			Resources:  []*ir.Resource{grant},
			Value:      val,
		}, nil
	}

	val := ir.MemoryStoreConnection{
		Store: ctx.Edge.Service.Name,
		URL:   to.Address,
		CA:    ir.Output{Resource: to.Name + ".instance", Name: "managedServerCas[0].caCerts[0].certificates[0]"},
		Auth:  ir.MemoryStoreAuthIAM,
	}
	if !isEnabled(from) {
		return registry.Connected{Value: val}, nil
	}
	member, _, _ := workloadIdentityOf(ctx.Environment, from)
	grant := accessNode(from, "memorystore", to.Name, &ir.Resource{
		Type: gcp.TypeProjectIAMMember,
		Properties: map[string]any{
			"project": v.project,
			"role":    "roles/memorystore.dbConnectionUser",
			"member":  member,
			"condition": map[string]any{
				"title": resname.Join("Memorystore instance ", to.ResourceName),
				"expression": resname.Join(
					`resource.type == "memorystore.googleapis.com/Instance" && resource.name == "projects/`,
					v.project, "/locations/", v.region, "/instances/", to.ResourceName, `"`,
				),
			},
		},
	})
	return registry.Connected{
		MayInherit: []string{grant.ID},
		Resources:  []*ir.Resource{grant},
		Value:      val,
	}, nil
}

// Connectors run before lowering. Project just these fields so an HTTP
// edge never needs to decode the two endpoints' entire pod configurations.
func endpointNames(d ir.ResolvedDeployable) workloadNaming {
	labels, _ := d.Settings["selectorLabels"].(map[string]any)
	existing, _ := d.Settings["existingServiceAccount"].(bool)
	return workloadNaming{
		AppName:                settingString(d.Settings, "appName", ""),
		ServiceAccountName:     settingString(d.Settings, "serviceAccountName", ""),
		ExistingServiceAccount: existing,
		SelectorLabels:         labels,
	}
}

// connectHTTP creates a NetworkPolicy admitting the caller pod and wires
// in-cluster Service URL + projected service account token authentication.
// A call from or to a disabled workload is off: it has the URL alone, and
// the callee does not have the caller's ServiceAccount as a caller, since the
// stack does not make that account and another workload may run as it.
func connectHTTP(ctx registry.ConnectorContext) (registry.Connected, error) {
	from, to := ctx.From, ctx.To
	v := valuesOf(ctx.Environment)
	if from.Name == to.Name {
		return registry.Connected{Value: ir.ServiceEndpoint{URL: to.Address}}, nil
	}
	if !isEnabled(from) || !isEnabled(to) {
		return registry.Connected{Value: ir.ServiceEndpoint{URL: to.Address}, Off: true}, nil
	}
	caller, callee := endpointNames(from), endpointNames(to)
	metadata := callee.metadataOf(ctx.Environment, v, to, resname.Join(from.ResourceName, "-calls-", to.ResourceName))
	policy := kubernetes.CallPolicy(ctx, metadata, caller.selectorOf(ctx.Environment, from), callee.selectorOf(ctx.Environment, to), 0)
	attachK8sProvider(v, policy)
	connResources := []*ir.Resource{k8sProviderResource(v), policy}
	if v.createNamespace {
		connResources = append(connResources, namespaceResource(ctx.Environment))
	}
	conn := kubernetes.ServiceAccountConnection(ctx, kubernetes.ServiceAccount{
		Name: caller.ksaNameOf(ctx.Environment, from), Namespace: v.namespace, Issuer: v.serviceAccountIssuer,
		JWKSURL: v.jwksURL, TokenName: legacyName(to.Name),
	})
	conn.Resources = connResources
	return conn, nil
}

func connectSite(ctx registry.ConnectorContext) (registry.Connected, error) {
	return registry.Connected{Value: ir.SiteEndpoint{URL: ctx.To.PublicAddress}}, nil
}
