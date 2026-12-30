package gcp

import (
	"fmt"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

// serverlessAuthorizationHeader is the header Cloud Run's invoker check
// reads an ID token from when it is present, which leaves the end user's
// Authorization to the application (section 9.2).
const serverlessAuthorizationHeader = "X-Serverless-Authorization"

// connectSQL realizes a sql edge from a Cloud Run server, a Cloud Run job
// (D52) or a Cloud Run worker pool (D53), to a Cloud SQL database
// (sections 7.2 and 7.4). The workload's account gets the Cloud SQL client
// role, to reach the instance through the connector, and the instance
// user role, to log in with IAM, both held to the edge's instance by an
// IAM condition; and an IAM database user on the instance, which the
// migration job gives read and write privileges on the edge's DB
// service's tables.
// The derived value is the Cloud SQL connection the entrypoint dials, so
// there is no password: a Go or TypeScript entrypoint through its
// language's Cloud SQL connector, and a Rust one, whose language has none,
// over the Unix socket Cloud Run mounts at /cloudsql/<connection name>
// (lowerWorkload), as the same IAM database user, with an access token
// from the metadata server as its password (D57). The grants, the user
// and the value are the same whatever the language.
func connectSQL(ctx registry.ConnectorContext) (registry.Connected, error) {
	from, to := ctx.From, ctx.To
	v := valuesOf(ctx.Environment)
	account := from.Name + ".account"
	member := ir.Output{Resource: account, Name: "member"}
	condition := map[string]any{
		"title": resname.Join("Cloud SQL instance ", to.ResourceName),
		"expression": resname.Join(
			`resource.type == "sqladmin.googleapis.com/Instance" && resource.name == "projects/`,
			v.project, "/instances/", to.ResourceName, `"`,
		),
	}
	grant := func(part, role string) *ir.Resource {
		return &ir.Resource{ID: from.Name + "." + part + "." + to.Name, Type: TypeProjectIAMMember, Properties: map[string]any{
			"project":   v.project,
			"role":      role,
			"member":    member,
			"condition": condition,
		}}
	}
	// A service account's Postgres user is its email without
	// `.gserviceaccount.com`. The account's id is the server's, the job's
	// or the worker's name (lowerWorkload). Check it against Postgres's
	// 63-byte identifier limit (D97): a 30-character account in a
	// 30-character project reaches 65 bytes.
	user := resname.Join(from.ResourceName, "@", v.project, ".iam")
	if err := checkPostgresUser("the IAM database user of "+from.Name, user, from.ResourceName, v.project, renameOf(from)); err != nil {
		return registry.Connected{}, err
	}
	return registry.Connected{
		Resources: []*ir.Resource{
			grant("cloudsql-client", "roles/cloudsql.client"),
			grant("cloudsql-login", "roles/cloudsql.instanceUser"),
			{
				ID:        from.Name + ".database-user." + to.Name,
				Type:      TypeUser,
				DependsOn: []string{account},
				Properties: map[string]any{
					"project":  v.project,
					"instance": ir.Output{Resource: to.Name + ".instance", Name: "name"},
					"name":     user,
					"type":     "CLOUD_IAM_SERVICE_ACCOUNT",
					// The migration job gives the user privileges (section
					// 8.4), and Postgres drops no role that holds any, so the
					// node abandons it when it goes: after the job took them
					// back from a server that left, or with its database.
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

// serviceAudience is the audience of the ID tokens a Cloud Run service
// accepts from its callers: the service's full resource name, which its
// own lowering lists as a custom audience (lowerService). The service's
// run.app URL is an output of the service, which the service's own
// callers field could not reference without the service depending on
// itself; a name the resolver composes can be in both.
func serviceAudience(v values, name any) any {
	return resname.Join("//run.googleapis.com/projects/", v.project, "/locations/", v.region, "/services/", name)
}

// serverAudience is serviceAudience of the server a platform context holds:
// what a caller from outside the stack sends too (#1409).
func serverAudience(ctx registry.PlatformContext) any {
	return serviceAudience(valuesOf(ctx.Environment), ctx.Deployable.ResourceName)
}

// ExternalCredential is the service credential a workload that runs as a
// Google service account sends an API outside the stack: a Google ID token
// for audience from the metadata server, as connectHTTP gives it for a
// callee of the stack. It is every Cloud Run workload's here, and every GKE
// workload's in extensions/gke, through Workload Identity. The token names
// the workload's service account by its email, which the callee's stack
// admits in its externalCallers. It always travels in
// X-Serverless-Authorization too: only the callee's stack knows whether its
// invoker check is on, which reads the token there.
func ExternalCredential(_ registry.PlatformContext, audience string) *ir.ServiceCredential {
	return &ir.ServiceCredential{
		Source:   ir.CredentialGoogleIDToken,
		Audience: audience,
		Headers:  []string{ir.ServiceAuthorizationHeader, serverlessAuthorizationHeader},
	}
}

// externalInvokers grants each caller from outside the stack that server d
// lists by a Google service account (#1409) the invoker role on it, as
// connectHTTP grants a caller of the stack: Cloud Run's invoker check admits
// an internal server's callers by it. The check is off on a server that is
// exposed or that a site's origin serves, which needs no grant.
func externalInvokers(v values, d ir.ResolvedDeployable) []*ir.Resource {
	var out []*ir.Resource
	granted := map[string]bool{}
	for _, b := range d.Bindings {
		for _, c := range b.ExternalCallers {
			if c.Issuer != ir.GoogleIssuer || granted[c.Subject] {
				continue
			}
			granted[c.Subject] = true
			out = append(out, &ir.Resource{
				ID:   d.Name + ".run-invoker.external." + c.Name,
				Type: TypeServiceIAMMember,
				Properties: map[string]any{
					"project":  v.project,
					"location": v.region,
					"name":     ir.Output{Resource: d.Name + ".service", Name: "name"},
					"role":     "roles/run.invoker",
					"member":   "serviceAccount:" + c.Subject,
				},
			})
		}
	}
	return out
}

// serviceAccountEmail is the email of a server's, a job's or a worker's
// service account, whose id is the deployable's name (lowerWorkload).
func serviceAccountEmail(v values, name any) any {
	return resname.Join(name, "@", v.project, ".iam.gserviceaccount.com")
}

// connectHTTP realizes an http edge from a Cloud Run server, a Cloud Run
// job (D52) or a Cloud Run worker pool (D53), to a server it calls
// (sections 7.2 and 9.2). The caller's account gets the invoker role on
// the callee, which Cloud Run's invoker check admits an internal callee
// by. The derived value is the callee's run.app URL, which the caller
// reaches through the VPC (lowerService), and a Google ID token from the
// metadata server as the service credential, for the callee's custom
// audience (serviceAudience). The token travels in Service-Authorization,
// which the callee verifies, and to an internal callee also in
// X-Serverless-Authorization, which the invoker check reads so the end
// user's Authorization reaches the application.
//
// The callee verifies the token against Google's keys, with its custom
// audience, and knows the caller by its service account's email in the
// token's email claim. A job's or a worker's caller entry serves its API,
// so an operation whose `from` names the API admits its jobs and workers
// as its server.
//
// A server that calls an API it serves itself reaches it over loopback and
// needs no grant. The connector gives the call no credential: the server
// signs it with a loopback key of its own, which only its process holds
// (docs/stack-model.md, section 9.9).
func connectHTTP(ctx registry.ConnectorContext) (registry.Connected, error) {
	from, to := ctx.From, ctx.To
	if from.Name == to.Name {
		return registry.Connected{Value: ir.ServiceEndpoint{URL: fmt.Sprintf("http://127.0.0.1:%d", containerPort)}}, nil
	}
	v := valuesOf(ctx.Environment)
	audience := serviceAudience(v, to.ResourceName)
	credential := &ir.ServiceCredential{Source: ir.CredentialGoogleIDToken, Audience: audience}
	if !to.Exposed && len(to.Origins) == 0 {
		// The invoker check is on: it reads the token here. A callee a
		// site's origin serves (D91) has it off, as an exposed one does.
		credential.Headers = []string{ir.ServiceAuthorizationHeader, serverlessAuthorizationHeader}
	}
	serves := make([]string, len(from.Services))
	for i, ref := range from.Services {
		serves[i] = ref.Name
	}
	return registry.Connected{
		Resources: []*ir.Resource{{
			ID:   from.Name + ".run-invoker." + to.Name,
			Type: TypeServiceIAMMember,
			Properties: map[string]any{
				"project":  v.project,
				"location": v.region,
				"name":     ir.Output{Resource: to.Name + ".service", Name: "name"},
				"role":     "roles/run.invoker",
				"member":   ir.Output{Resource: from.Name + ".account", Name: "member"},
			},
		}},
		Value: ir.ServiceEndpoint{URL: to.Address, Credential: credential},
		Callee: ir.GoogleServiceAuthIssuer(audience, ir.ServiceAuthCaller{
			Subject:    serviceAccountEmail(v, from.ResourceName),
			Deployable: from.Name,
			Serves:     serves,
		}),
	}, nil
}
