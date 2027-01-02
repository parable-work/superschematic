package gcp

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

// Bootstrap (docs/stack-model.md, section 7.3) runs once per project with
// an owner's application default credentials, and is safe to run again:
//
//  1. it enables the APIs the environment's graph and the deploy use;
//  2. it creates the state bucket and the KMS key directly, since Pulumi
//     needs them before it can run;
//  3. it applies a bootstrap graph through the provisioner, in a Pulumi
//     project of its own (`<stack>-bootstrap`, a stack per GCP project):
//     the Artifact Registry repository named after the stack, the
//     `deployer` and read-only `planner` service accounts with their
//     roles, their use of the state bucket and key, the `builder` account
//     image builds run as and the `migrator` account the migration job
//     runs as, the stack's worker pool scaler role (scalerRole), and
//     Workload Identity Federation for the GitHub repository
//     the git remote names, through which each account admits only the
//     runs of the jobs that sign in as it (D69): `planner` a pull
//     request's, and `deployer` a pull request's when the project holds
//     an environment with a parameter, and a push to the CI branch in the
//     GitHub environment of each environment without one in the project.
//     A pull request's run is admitted only from the stack's workflow,
//     for a pull request into the CI branch, and signs in under a
//     subject of its own pull request and run (#646);
//  4. it creates each platform credential's secret directly, readable by
//     `deployer` and `planner` only. Environments may share a credential,
//     and the bootstrap graph of one would delete another's, so the secret
//     is not in it;
//  5. it reads the project's number from Resource Manager and returns it
//     as `projectNumber`, beside `project`, which the core records in the
//     schema (D47): the generated CI's Workload Identity Federation names
//     its provider by the number, which no other value gives.
//
// The network a calling server's Direct VPC egress needs is not here: it
// is in the environment's graph, which only lowers it when an edge needs
// it (section 7.2). Bootstrap enables the Compute Engine API it needs.

// apiServices are the APIs every environment's deploy uses: the
// bootstrap's own (Service Usage, Resource Manager, IAM and its
// credentials and token exchange for Workload Identity Federation,
// Storage and KMS for the state, Artifact Registry for the images), Cloud
// Build and Cloud Logging for the image builds, Cloud Logging for the
// migration job's errors too, and Secret Manager.
var apiServices = []string{
	"artifactregistry.googleapis.com",
	"cloudbuild.googleapis.com",
	"cloudkms.googleapis.com",
	"cloudresourcemanager.googleapis.com",
	"iam.googleapis.com",
	"iamcredentials.googleapis.com",
	"logging.googleapis.com",
	"secretmanager.googleapis.com",
	"serviceusage.googleapis.com",
	"storage.googleapis.com",
	"sts.googleapis.com",
}

// graphServices are the APIs a resource type's module needs. A database
// needs Cloud Run too, for its migration job, and a job's schedule Cloud
// Scheduler (D52). A Cloud Run graph gets the Telemetry API, whose OTLP
// endpoint takes the spans, and Cloud Trace, which keeps them, whether or
// not this environment exports to Cloud Trace (D67, amended): another
// environment in the same project may, and bootstrap sees only its own.
// Enabling an API grants nothing; the trace agent role, which only an
// exporting deployable's account holds, is what admits a writer. A memory
// store's instance needs Memorystore, and Network Connectivity, whose
// service connection policy lets it create its endpoints (D75).
var graphServices = map[string][]string{
	"gcp:cloudrunv2/":          {"run.googleapis.com", "cloudtrace.googleapis.com", "telemetry.googleapis.com"},
	"gcp:cloudscheduler/":      {"cloudscheduler.googleapis.com"},
	"gcp:sql/":                 {"sqladmin.googleapis.com", "run.googleapis.com"},
	"gcp:compute/":             {"compute.googleapis.com"},
	"gcp:certificatemanager/":  {"certificatemanager.googleapis.com"},
	"gcp:dns/":                 {"dns.googleapis.com"},
	"gcp:memorystore/":         {"memorystore.googleapis.com", "networkconnectivity.googleapis.com"},
	"gcp:networkconnectivity/": {"networkconnectivity.googleapis.com"},
}

// servicesFor returns the APIs a bootstrap of env enables, sorted.
func servicesFor(env *ir.ResolvedEnvironment) []string {
	out := slices.Clone(apiServices)
	if env.Resources != nil {
		for _, res := range env.Resources.Resources {
			for prefix, services := range graphServices {
				if strings.HasPrefix(res.Type, prefix) {
					out = append(out, services...)
				}
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// The roles of the two accounts that run the generated CI (section 11.3).
var (
	// deployerRoles let `deployer` apply every resource the gcp target
	// emits, push images, run image builds, migration jobs and a job's
	// executions on demand, read a failed execution's stderr from Cloud
	// Logging, and enable APIs. Cloud Scheduler's admin role is the one
	// that creates, updates and deletes scheduler jobs (D52); naming a
	// job's account in one is acting as it, which
	// roles/iam.serviceAccountUser allows. Storage's admin role creates a
	// site's bucket, sets its public grant, and writes its files (D55), and
	// creates a Bucket service's buckets, sets their IAM, and empties a
	// parameterized member's on its destroy (D54): no narrower predefined
	// role holds storage.buckets.create and storage.buckets.setIamPolicy,
	// and IAM checks a bucket's create on the project, where a condition
	// on the bucket's name cannot narrow it.
	//
	// A memory store (D75) takes two more. Memorystore's admin role
	// creates, updates and deletes a Memorystore for Valkey instance: its
	// editor role, the next narrower, updates one but neither creates nor
	// deletes it, and the instance has no IAM policy of its own to narrow
	// a grant to. Network Connectivity's consumer network admin role
	// creates the service connection policy on the environment's network,
	// and nothing of its hubs or spokes. The connection role an edge grants
	// a workload's account is a project grant held by a condition, which
	// resourcemanager.projectIamAdmin already sets, as it sets a Cloud SQL
	// edge's; compute.networkAdmin already makes the network and the
	// endpoints' subnet.
	deployerRoles = []string{
		"roles/artifactregistry.writer",
		"roles/certificatemanager.owner",
		"roles/cloudbuild.builds.editor",
		"roles/cloudscheduler.admin",
		"roles/cloudsql.admin",
		"roles/compute.loadBalancerAdmin",
		"roles/compute.networkAdmin",
		"roles/dns.admin",
		"roles/iam.serviceAccountAdmin",
		"roles/iam.serviceAccountUser",
		"roles/logging.viewer",
		"roles/memorystore.admin",
		"roles/networkconnectivity.consumerNetworkAdmin",
		"roles/resourcemanager.projectIamAdmin",
		"roles/run.admin",
		"roles/secretmanager.admin",
		"roles/serviceusage.serviceUsageConsumer",
		"roles/storage.admin",
	}

	// plannerRoles let `planner` read every resource and IAM policy a
	// preview refreshes, and see whether a secret has a value, without
	// reading one.
	plannerRoles = []string{
		"roles/iam.securityReviewer",
		"roles/secretmanager.viewer",
		"roles/serviceusage.serviceUsageConsumer",
		"roles/viewer",
	}

	// stateRoles are each account's roles on the state bucket and key.
	// A preview takes the stack's lock, an object it writes, so
	// `planner` writes objects too.
	stateRoles = map[string][2]string{
		"deployer": {"roles/storage.objectAdmin", "roles/cloudkms.cryptoKeyEncrypterDecrypter"},
		"planner":  {"roles/storage.objectUser", "roles/cloudkms.cryptoKeyEncrypterDecrypter"},
	}

	// builderRoles let `builder`, which a Cloud Build build runs as, write
	// its logs. It pushes to the stack's repository only, and reads only
	// the build contexts in the state bucket (stateReaders).
	builderRoles = []string{"roles/logging.logWriter"}

	// migratorRoles let `migrator`, which the migration job runs as, reach
	// a Cloud SQL instance through the connector and log in to it with
	// IAM. It reads only the job documents and plans in the state bucket,
	// and creates only the results of its stack's queue operations
	// (queueResultPrefix, D68, amended).
	migratorRoles = []string{"roles/cloudsql.client", "roles/cloudsql.instanceUser"}

	// stateReaders are the prefixes of the state bucket the accounts that
	// run builds and jobs read, and nothing else of it: not Pulumi's
	// state, nor the manifests.
	stateReaders = map[string]string{
		"builder":  buildPrefix,
		"migrator": migrationPrefix,
	}
)

// accountRoles are the bootstrap's accounts, in the order the graph names
// them.
var accountRoles = []string{"deployer", "planner", "builder", "migrator"}

// githubIssuer is the OIDC issuer of GitHub Actions' tokens.
const githubIssuer = "https://token.actions.githubusercontent.com"

// accountID is the id of one of the stack's CI accounts:
// `<stack>-deployer`, `<stack>-planner`. A stack whose name leaves its
// longest role's id over an account id's 30 characters names all four
// with its name shortened alike (accountStack, D97).
func accountID(stack, role string) string { return accountStack(stack) + "-" + role }

// accountStack is the stack's part of its CI accounts' ids: its name, or
// one shortened to leave room for its longest role.
func accountStack(stack string) string {
	longest := 0
	for _, role := range accountRoles {
		longest = max(longest, len(role))
	}
	return resname.Shorten(kebab(stack), accountIDMax-1-longest, "-")
}

// accountMember is the IAM member of one of the stack's CI accounts.
func accountMember(v values, stack, role string) string {
	return fmt.Sprintf("serviceAccount:%s@%s.iam.gserviceaccount.com", accountID(stack, role), v.project)
}

// roleKey shortens a role for a node ID: roles/run.admin is run-admin.
func roleKey(role string) string {
	return strings.ReplaceAll(strings.TrimPrefix(role, "roles/"), ".", "-")
}

// GitHubCI is the generated GitHub Actions workflow a bootstrap graph
// admits through Workload Identity Federation (D69).
type GitHubCI struct {
	// Repository is the GitHub repository (`acme/shop`); empty leaves
	// Workload Identity Federation out.
	Repository string

	// Branch is the branch the workflow deploys from; empty is
	// registry.DefaultCIBranch.
	Branch string

	// Environments are the stack's environments. Those in the project
	// decide whom each account admits; empty is the bootstrapped
	// environment alone.
	Environments []*ir.ResolvedEnvironment

	// Workflow is the path of the stack's workflow from the repository
	// root, the only workflow whose pull request runs an account admits
	// (#646); empty is `.github/workflows/<stack>.yml`.
	Workflow string
}

// The provider's attributes the accounts' bindings name (D69).
// attrEvent is the run's event. attrDeploy is the GitHub environment of a
// push or a manual run of the branch, which GitHub's default subject for a
// job in an environment ends with, `repo:<owner>/<repo>:environment:<name>`,
// and empty for every other run, so no binding admits it. attrPullRequest
// is pullRequestRun for a run of the stack's workflow on a pull request
// into the branch, and empty for every other run (#646): not a pull
// request run of another workflow, whose steps may ask for the token too,
// nor one of a pull request into another branch.
const (
	attrEvent       = "attribute.event_name"
	attrDeploy      = "attribute.deploy_environment"
	attrPullRequest = "attribute.stack_pull_request"
	pullRequestRun  = "true"
)

// gitHubName is a repository, a branch or a workflow path the provider's CEL may
// quote: no quote, backslash or space.
var gitHubName = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)

// ciAdmission is whom one of the CI accounts admits: the principal set of
// pull request runs, and the GitHub environments of the branch's deploys.
type ciAdmission struct {
	pullRequests bool
	environments []string
}

// ciAdmissions returns whom `planner` and `deployer` admit in env's
// project, from the environments in it, as the generated CI signs in
// (section 11.3): an environment without parameters plans as `planner` on
// a pull request and deploys as `deployer` on a push to the branch, in the
// GitHub environment of its name; one with a parameter deploys a member as
// `deployer` on a pull request; one with more has no CI job. It refuses a
// production environment in a project that a pull request deploys to,
// whose `deployer` that pull request would act as.
func ciAdmissions(env *ir.ResolvedEnvironment, v values, all []*ir.ResolvedEnvironment) (map[string]ciAdmission, error) {
	if len(all) == 0 {
		all = []*ir.ResolvedEnvironment{env}
	}
	var production, previews []string
	planner, deployer := ciAdmission{}, ciAdmission{}
	for _, e := range all {
		ev := valuesOf(registry.StackEnvironment{Values: e.Values})
		if e.Target != Target || ev.project != v.project {
			continue
		}
		switch len(e.Parameters) {
		case 0:
			if ev.production {
				production = append(production, e.Environment)
			}
			planner.pullRequests = true
			deployer.environments = append(deployer.environments, e.Environment)
		case 1:
			deployer.pullRequests = true
			previews = append(previews, e.Environment)
		}
	}
	if len(production) > 0 && len(previews) > 0 {
		return nil, fmt.Errorf("gcp: production environment %s shares project %s with %s, which pull requests deploy as the project's deployer; give it a project of its own",
			strings.Join(production, ", "), v.project, strings.Join(previews, ", "))
	}
	slices.Sort(deployer.environments)
	return map[string]ciAdmission{"planner": planner, "deployer": deployer}, nil
}

// BootstrapEnvironment returns the bootstrap graph of env's project as an
// environment the provisioner applies in one step: stack
// `<Stack>Bootstrap`, environment the project id. ci is the workflow
// Workload Identity Federation admits: each account admits only the runs
// of the jobs that sign in as it to an environment in the project (D69).
func BootstrapEnvironment(env *ir.ResolvedEnvironment, ci GitHubCI) (*ir.ResolvedEnvironment, error) {
	v, err := envValues(env)
	if err != nil {
		return nil, err
	}
	repository, branch, workflow := ci.Repository, ci.Branch, ci.Workflow
	if branch == "" {
		branch = registry.DefaultCIBranch
	}
	if workflow == "" {
		workflow = ".github/workflows/" + env.Stack + ".yml"
	}
	var admissions map[string]ciAdmission
	if repository != "" {
		for _, name := range []string{repository, branch, workflow} {
			if !gitHubName.MatchString(name) {
				return nil, fmt.Errorf("gcp: %q is not a GitHub repository, branch or workflow name Workload Identity Federation can admit", name)
			}
		}
		if admissions, err = ciAdmissions(env, v, ci.Environments); err != nil {
			return nil, err
		}
	}
	stack := kebab(env.Stack)
	var nodes []*ir.Resource
	add := func(id, typ string, props map[string]any) {
		res := &ir.Resource{ID: id, Type: typ, Properties: props, Phase: ir.PhaseInfrastructure, Owners: []string{"bootstrap"}}
		outs, _ := ir.ValueRefs(map[string]any(props))
		for _, o := range outs {
			if !slices.Contains(res.DependsOn, o.Resource) {
				res.DependsOn = append(res.DependsOn, o.Resource)
			}
		}
		sort.Strings(res.DependsOn)
		nodes = append(nodes, res)
	}
	add("repository", TypeRepository, map[string]any{
		"project":      v.project,
		"location":     v.region,
		"repositoryId": stack,
		"format":       "DOCKER",
		"description":  fmt.Sprintf("The images of stack %s", env.Stack),
	})
	key := stateKeyName(v)
	for _, role := range []string{"deployer", "planner"} {
		member := ir.Output{Resource: role, Name: "member"}
		add(role, TypeAccount, map[string]any{
			"project":     v.project,
			"accountId":   accountID(env.Stack, role),
			"displayName": fmt.Sprintf("%s %s", env.Stack, role),
		})
		roles := deployerRoles
		if role == "planner" {
			roles = plannerRoles
		}
		for _, r := range roles {
			add(role+".role."+roleKey(r), TypeProjectIAMMember, map[string]any{"project": v.project, "role": r, "member": member})
		}
		add(role+".state", TypeBucketIAMMember, map[string]any{"bucket": stateBucket(v.project), "role": stateRoles[role][0], "member": member})
		add(role+".state-key", TypeCryptoKeyIAMMember, map[string]any{"cryptoKeyId": key, "role": stateRoles[role][1], "member": member})
		admit := func(id, attribute, value string) {
			add(role+".github."+id, TypeServiceAccountIAMMember, map[string]any{
				"serviceAccountId": ir.Output{Resource: role, Name: "name"},
				"role":             "roles/iam.workloadIdentityUser",
				"member":           ir.Concat{"principalSet://iam.googleapis.com/", ir.Output{Resource: "github", Name: "name"}, "/" + attribute + "/" + value},
			})
		}
		if a := admissions[role]; a.pullRequests {
			admit("pull-request", attrPullRequest, pullRequestRun)
		}
		for _, name := range admissions[role].environments {
			admit("environment."+kebab(name), attrDeploy, name)
		}
	}
	for _, role := range []string{"builder", "migrator"} {
		member := ir.Output{Resource: role, Name: "member"}
		add(role, TypeAccount, map[string]any{
			"project":     v.project,
			"accountId":   accountID(env.Stack, role),
			"displayName": fmt.Sprintf("%s %s", env.Stack, role),
		})
		roles := builderRoles
		if role == "migrator" {
			roles = migratorRoles
		}
		for _, r := range roles {
			add(role+".role."+roleKey(r), TypeProjectIAMMember, map[string]any{"project": v.project, "role": r, "member": member})
		}
		prefix := stateReaders[role]
		add(role+".state", TypeBucketIAMMember, map[string]any{
			"bucket": stateBucket(v.project),
			"role":   "roles/storage.objectViewer",
			"member": member,
			"condition": map[string]any{
				"title":      "Objects under " + prefix,
				"expression": fmt.Sprintf(`resource.name.startsWith("projects/_/buckets/%s/objects/%s")`, stateBucket(v.project), prefix),
			},
		})
	}
	// The migrator writes a queue operation's result, and nothing else:
	// it may create objects under its stack's results, and neither read
	// nor replace them, since a replace needs delete (D68, amended).
	results := queueResultPrefix(env.Stack)
	add("migrator.queue-results", TypeBucketIAMMember, map[string]any{
		"bucket": stateBucket(v.project),
		"role":   "roles/storage.objectCreator",
		"member": ir.Output{Resource: "migrator", Name: "member"},
		"condition": map[string]any{
			"title":      "Objects under " + results,
			"expression": fmt.Sprintf(`resource.name.startsWith("projects/_/buckets/%s/objects/%s")`, stateBucket(v.project), results),
		},
	})
	// The worker scaler's role (D53, amended): read a worker pool and set
	// its instance count, which the migration job's scale command does as
	// the migrator. The environment's graph grants it on each scaled
	// worker's pool alone (scalerNodes); a deployer cannot create a role,
	// so bootstrap does, for every stack, whether or not a worker scales.
	add("scaler-role", TypeProjectCustomRole, map[string]any{
		"project":     v.project,
		"roleId":      scalerRoleID(env.Stack),
		"title":       fmt.Sprintf("%s worker pool scaler", env.Stack),
		"description": fmt.Sprintf("Reads a worker pool of stack %s and sets its instance count, as the migration job's scale command does", env.Stack),
		"permissions": slices.Clone(scalerPermissions),
		"stage":       "GA",
	})
	add("builder.repository", TypeRepositoryIAMMember, map[string]any{
		"project":    v.project,
		"location":   v.region,
		"repository": ir.Output{Resource: "repository", Name: "name"},
		"role":       "roles/artifactregistry.writer",
		"member":     ir.Output{Resource: "builder", Name: "member"},
	})
	if repository != "" {
		add("github", TypeWorkloadIdentityPool, map[string]any{
			"project":                v.project,
			"workloadIdentityPoolId": workloadIdentityPool(env.Stack),
			"displayName":            "GitHub Actions",
			"description":            fmt.Sprintf("The CI of %s", repository),
		})
		add("github.provider", TypeWorkloadIdentityProvider, map[string]any{
			"project":                        v.project,
			"workloadIdentityPoolId":         ir.Output{Resource: "github", Name: "workloadIdentityPoolId"},
			"workloadIdentityPoolProviderId": workloadIdentityProvider,
			"displayName":                    "GitHub",
			"attributeMapping": map[string]any{
				// A pull request's run signs in as its own principal, the
				// pull request's merge ref and the run, which Cloud Audit
				// Logs name beside the account it acts as: GitHub's subject
				// for every pull request run of the repository is the same
				// `repo:<owner>/<repo>:pull_request` (#646).
				"google.subject":       "assertion.event_name == 'pull_request' ? 'pull_request:' + assertion.ref + ':run:' + assertion.run_id : assertion.sub",
				"attribute.repository": "assertion.repository",
				"attribute.ref":        "assertion.ref",
				attrEvent:              "assertion.event_name",
				attrDeploy: fmt.Sprintf("(assertion.event_name == 'push' || assertion.event_name == 'workflow_dispatch') && assertion.ref == 'refs/heads/%s' ? assertion.sub.extract(':environment:{environment}') : ''",
					branch),
				attrPullRequest: fmt.Sprintf("assertion.event_name == 'pull_request' && assertion.base_ref == '%s' && assertion.workflow_ref == '%s/%s@' + assertion.ref ? '%s' : ''",
					branch, repository, workflow, pullRequestRun),
			},
			"attributeCondition": fmt.Sprintf("assertion.repository == '%s'", repository),
			"oidc":               map[string]any{"issuerUri": githubIssuer},
		})
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })
	var ids []string
	for _, n := range nodes {
		ids = append(ids, n.ID)
	}
	return &ir.ResolvedEnvironment{
		Version:     ir.ResolvedEnvironmentVersion,
		Stack:       env.Stack + "Bootstrap",
		Environment: v.project,
		Target:      Target,
		Provisioner: Provisioner,
		Values:      map[string]any{"project": v.project, "region": v.region},
		Deployables: []*ir.ResolvedDeployable{},
		Resources:   &ir.ResourceGraph{Resources: nodes},
		DeployOrder: []*ir.DeployStep{{Step: ir.StepInfrastructure, Resources: ids}},
	}, nil
}

// bootstrapper is the gcp target's Bootstrapper.
type bootstrapper struct{ ext Extension }

var _ registry.Bootstrapper = bootstrapper{}

// Bootstrap runs the steps above for req's environment, and returns the
// project's number for the core to record beside `project`.
func (b bootstrapper) Bootstrap(ctx context.Context, req registry.BootstrapRequest) (*registry.BootstrapResult, error) {
	env := req.Environment
	v, err := envValues(env)
	if err != nil {
		return nil, err
	}
	log := req.Log
	if log == nil {
		log = io.Discard
	}
	cloud := b.ext.cloud()
	logf := func(format string, args ...any) { _, _ = fmt.Fprintf(log, "  "+format+"\n", args...) }

	services := servicesFor(env)
	logf("enable %d APIs on %s", len(services), v.project)
	if err := cloud.EnableServices(ctx, v.project, services); err != nil {
		return nil, err
	}

	// Every call from here on may meet an API enabled moments ago.
	retry := func(what string, do func() error) error { return untilEnabled(ctx, logf, what, do) }

	bucket := stateBucket(v.project)
	var created bool
	err = retry("the state bucket", func() (err error) {
		created, err = cloud.EnsureBucket(ctx, v.project, bucket, v.region)
		return err
	})
	if err != nil {
		return nil, err
	}
	logf("state bucket gs://%s: %s", bucket, createdOrKept(created))
	for _, rule := range []LifecycleRule{stateLifecycle(), queueLifecycle()} {
		var changed bool
		err = retry("the state bucket's lifecycle", func() (err error) {
			changed, err = cloud.EnsureLifecycleRule(ctx, bucket, rule)
			return err
		})
		if err != nil {
			return nil, err
		}
		what := "kept"
		if changed {
			what = "set"
		}
		after := fmt.Sprintf("%d days", rule.AgeDays)
		if rule.AgeDays == 1 {
			after = "a day"
		}
		logf("state bucket lifecycle, which deletes what is under %s after %s: %s", strings.Join(rule.Prefixes, " and "), after, what)
	}
	err = retry("the state key", func() (err error) {
		created, err = cloud.EnsureKey(ctx, v.project, v.region, stateKeyRing, stateKey)
		return err
	})
	if err != nil {
		return nil, err
	}
	logf("state key %s: %s", stateKeyName(v), createdOrKept(created))

	graph, err := BootstrapEnvironment(env, GitHubCI{Repository: req.Repository, Branch: req.Branch, Workflow: req.Workflow, Environments: req.Environments})
	if err != nil {
		return nil, err
	}
	if req.Repository == "" {
		logf("no GitHub repository in the git remote: Workload Identity Federation is left out")
	}
	if req.Provisioner == nil || req.Dir == "" {
		return nil, fmt.Errorf("gcp: bootstrap needs the provisioner and a directory for its program")
	}
	dir := filepath.Join(req.Dir, "bootstrap")
	if err := req.Provisioner.Render(graph, dir); err != nil {
		return nil, err
	}
	backend, err := b.ext.StateStore(Name, stateLocation).Backend(ctx, env)
	if err != nil {
		return nil, err
	}
	logf("apply the bootstrap graph: %d nodes", len(graph.Resources.Resources))
	err = retry("the bootstrap graph", func() error {
		return req.Provisioner.Apply(ctx, registry.ProvisionRequest{Environment: graph, Dir: dir, Backend: backend}, *graph.DeployOrder[0])
	})
	if err != nil {
		return nil, err
	}
	logf("bootstrap graph applied")

	members := []string{accountMember(v, env.Stack, "deployer"), accountMember(v, env.Stack, "planner")}
	seen := map[string]bool{}
	for _, c := range req.Credentials {
		if seen[c.Secret] {
			continue
		}
		seen[c.Secret] = true
		err := retry("credential secret "+c.Secret, func() (err error) {
			if created, err = cloud.EnsureSecret(ctx, v.project, c.Secret); err != nil {
				return err
			}
			return cloud.GrantSecretAccess(ctx, v.project, c.Secret, members)
		})
		if err != nil {
			return nil, err
		}
		logf("credential secret %s: %s, readable by deployer and planner", c.Secret, createdOrKept(created))
	}

	var number string
	err = retry("the project's number", func() (err error) {
		number, err = cloud.ProjectNumber(ctx, v.project)
		return err
	})
	if err != nil {
		return nil, err
	}
	logf("project %s is number %s", v.project, number)
	return &registry.BootstrapResult{Values: []registry.BootstrapValue{{Key: "projectNumber", Value: number, Beside: "project"}}}, nil
}

// apiPropagation bounds how long bootstrap retries a call that an API it
// has just enabled refuses, and apiRetry is the wait between tries.
var apiPropagation, apiRetry = 5 * time.Minute, 15 * time.Second

// untilEnabled runs do until it succeeds, fails for another reason than an
// API that is not enabled, or apiPropagation passes. Enabling an API
// finishes before every Google server sees it, and for some minutes the
// API may refuse a call as one the project has not enabled: the first
// bootstrap of a fresh project met it from Cloud KMS, both on creating
// the key ring and, through the provisioner, on reading the key's IAM
// policy.
func untilEnabled(ctx context.Context, logf func(string, ...any), what string, do func() error) error {
	deadline := time.Now().Add(apiPropagation)
	for {
		err := do()
		if err == nil || !serviceDisabled(err) || time.Now().After(deadline) {
			return err
		}
		logf("%s: an API enabled moments ago refuses calls yet; retry in %s", what, apiRetry)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(apiRetry):
		}
	}
}

// serviceDisabled reports whether err is Google's refusal of a call to an
// API the project has not enabled, by the text both the client libraries'
// and the provisioner's errors carry: the 403's message, or its
// SERVICE_DISABLED reason.
func serviceDisabled(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "SERVICE_DISABLED") || strings.Contains(msg, "before or it is disabled")
}

func createdOrKept(created bool) string {
	if created {
		return "created"
	}
	return "exists"
}

var (
	defaultCloudOnce sync.Once
	defaultCloudOf   Cloud
)

// defaultCloud is the process's Cloud over the client libraries.
func defaultCloud() Cloud {
	defaultCloudOnce.Do(func() { defaultCloudOf = NewCloud() })
	return defaultCloudOf
}
