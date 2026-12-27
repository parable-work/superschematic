package stackdeploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// ManifestVersion is the version of the deploy manifest's JSON form.
const ManifestVersion = 1

// Status is where a run's last deploy got to.
type Status string

const (
	// StatusDeploying: a deploy is part-way. The manifest records each
	// step as it finishes, so a deploy that died says how far it got.
	StatusDeploying Status = "deploying"

	// StatusDeployed: the last deploy ran every step.
	StatusDeployed Status = "deployed"

	// StatusFailed: the last deploy stopped at a step that failed.
	StatusFailed Status = "failed"
)

// Manifest is the record of what a run of an environment runs
// (docs/stack-model.md, section 11.2). The target's state store keeps one
// per run. It is the migration baseline, the record of what is running,
// and the starting point for a rollback: the next deploy plans each
// database's migration from the model it records, and carries forward the
// image of each server it is given none for.
type Manifest struct {
	// Version is ManifestVersion.
	Version int `json:"version"`

	// Stack, Environment and Run name the run (registry.Run.Name).
	Stack       string            `json:"stack"`
	Environment string            `json:"environment"`
	Run         string            `json:"run"`
	Parameters  map[string]string `json:"parameters,omitempty"`

	// Status is where the last deploy got to. Step names the last step it
	// finished, or for a failed deploy the step that failed, with Error.
	Status Status `json:"status"`
	Step   string `json:"step,omitempty"`
	Error  string `json:"error,omitempty"`

	// Time is when the manifest was written.
	Time time.Time `json:"time"`

	// Provenance records the source repository, commit, release version, and
	// imported bundle pins that this deploy applied.
	Provenance *DeployProvenance `json:"provenance,omitempty"`

	// Resolved is the resolved environment the deploy applied, before its
	// images were pinned.
	Resolved *ir.ResolvedEnvironment `json:"resolved"`

	// Services holds the IR digest of each service the stack reaches, by
	// name: `sha256:` and the hex SHA-256 of the IR's canonical JSON.
	Services map[string]string `json:"services,omitempty"`

	// Images holds the image each server and job runs, by deployable:
	// `<repository>@sha256:<digest>`. One whose rollout wave did not
	// finish keeps the image the previous deploy recorded.
	Images map[string]string `json:"images,omitempty"`

	// Contexts holds, by deployable, the digest of the build context each
	// image of Images was built from, when a deploy built it (Context): a
	// deploy builds the deployable's image again only when its context's
	// digest differs. An image given with --image has none.
	Contexts map[string]string `json:"contexts,omitempty"`

	// Databases holds the schema each database holds, by database
	// deployable and then by the DB service it hosts.
	Databases map[string]map[string]*AppliedSchema `json:"databases,omitempty"`

	// Sites holds the digest of the files each site serves, by site: what
	// a deploy published and pinned (D55). One whose rollout wave did not
	// finish keeps the digest the previous deploy recorded, and a deploy
	// given an earlier digest with --site serves those files again.
	Sites map[string]string `json:"sites,omitempty"`

	// Bundles holds the bundle each server, job or worker whose platform
	// builds one runs, by deployable: the digest of its files and each
	// file's hash, which a deploy pinned (D64). One whose rollout wave did
	// not finish keeps the bundle the previous deploy recorded, and a
	// deploy given an earlier digest with --bundle runs those files again.
	Bundles map[string]*Bundle `json:"bundles,omitempty"`

	// Hosts holds the release digest each managed BYO host deployable
	// (ArtifactHost, e.g. `tailscale.host`) last rolled out, by deployable.
	Hosts map[string]string `json:"hosts,omitempty"`
}

// DeployProvenance records the source repository, commit, release version, and
// imported bundle pins active when a deploy ran.
type DeployProvenance struct {
	Repo    string                       `json:"repo,omitempty"`
	Commit  string                       `json:"commit,omitempty"`
	Version string                       `json:"version,omitempty"`
	Imports map[string]*ImportProvenance `json:"imports,omitempty"`
}

// ImportProvenance records one imported upstream bundle pin active when a
// deploy ran.
type ImportProvenance struct {
	Kind          string `json:"kind,omitempty"`
	Source        string `json:"source,omitempty"`
	Repo          string `json:"repo,omitempty"`
	Tag           string `json:"tag,omitempty"`
	Rev           string `json:"rev,omitempty"`
	Digest        string `json:"digest,omitempty"`
	ContentSHA256 string `json:"contentSha256,omitempty"`
}

// Clone returns a deep copy of p, or nil when p is nil or completely empty.
func (p *DeployProvenance) Clone() *DeployProvenance {
	if p == nil {
		return nil
	}
	if p.Repo == "" && p.Commit == "" && p.Version == "" && len(p.Imports) == 0 {
		return nil
	}
	out := &DeployProvenance{
		Repo:    p.Repo,
		Commit:  p.Commit,
		Version: p.Version,
	}
	if len(p.Imports) > 0 {
		out.Imports = make(map[string]*ImportProvenance, len(p.Imports))
		for _, alias := range slices.Sorted(maps.Keys(p.Imports)) {
			if imp := p.Imports[alias]; imp != nil {
				copied := *imp
				out.Imports[alias] = &copied
			}
		}
	}
	return out
}

// AppliedSchema is the schema one DB service's database holds, as the
// migration runner recorded it (D27).
type AppliedSchema struct {
	// Dialect is the database's SQL dialect.
	Dialect string `json:"dialect"`

	// Hash is the model's hash, and Model its canonical JSON. After a
	// rollout that failed, it is the model between a plan's phases, which
	// the next deploy plans from (D27, amended).
	Hash  string          `json:"hash"`
	Model json.RawMessage `json:"model"`

	// Pending is a plan whose phase a deploy started and did not finish.
	// The next deploy finishes that phase first, since the runner resumes
	// it and refuses any other plan until it does.
	Pending *PendingMigration `json:"pending,omitempty"`

	// Servers are the servers, jobs and workers (D53) that connected to the
	// DB service when the migration runner last ran on it, sorted, by
	// their sql edges. A runner that owns the
	// database's privileges gave each what it reads and writes (D46), so a
	// deploy runs the expand phase of a DB service whose connecting
	// servers changed even when its plan has no expand steps.
	Servers []string `json:"servers,omitempty"`
}

// PendingMigration is one phase of one plan that did not finish.
type PendingMigration struct {
	Phase ir.MigrationPhase `json:"phase"`
	Plan  *DatabasePlan     `json:"plan"`
}

// Marshal encodes the manifest as indented JSON.
func (m *Manifest) Marshal() ([]byte, error) {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// UnmarshalManifest decodes a manifest and checks its version.
func UnmarshalManifest(data []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("deploy manifest: %w", err)
	}
	if m.Version != ManifestVersion {
		return nil, fmt.Errorf("deploy manifest version %d; this binary reads version %d", m.Version, ManifestVersion)
	}
	// Marshal indents the models and plan documents it embeds; read them
	// back in their canonical form, which their hashes are over.
	for _, dbName := range slices.Sorted(maps.Keys(m.Databases)) {
		database := m.Databases[dbName]
		for _, appliedName := range slices.Sorted(maps.Keys(database)) {
			applied := database[appliedName]
			if err := canonicalize(&applied.Model); err != nil {
				return nil, fmt.Errorf("deploy manifest: %w", err)
			}
			if p := applied.Pending; p != nil && p.Plan != nil {
				for _, raw := range []*json.RawMessage{&p.Plan.ToModel, &p.Plan.ExpandedModel, &p.Plan.Document} {
					if err := canonicalize(raw); err != nil {
						return nil, fmt.Errorf("deploy manifest: %w", err)
					}
				}
			}
		}
	}
	return &m, nil
}

// canonicalize replaces a JSON value with its canonical form; an empty one
// stays empty.
func canonicalize(raw *json.RawMessage) error {
	if len(*raw) == 0 {
		return nil
	}
	canonical, err := ir.CanonicalJSON(*raw)
	if err != nil {
		return err
	}
	*raw = canonical
	return nil
}

// applied returns the schema the manifest records for a DB service, or
// nil.
func (m *Manifest) applied(database, service string) *AppliedSchema {
	if m == nil {
		return nil
	}
	return m.Databases[database][service]
}

// setApplied records the schema a DB service's database holds.
func (m *Manifest) setApplied(database, service string, applied *AppliedSchema) {
	if m.Databases == nil {
		m.Databases = map[string]map[string]*AppliedSchema{}
	}
	if m.Databases[database] == nil {
		m.Databases[database] = map[string]*AppliedSchema{}
	}
	m.Databases[database][service] = applied
}

// setImage records the image a server runs, and the context a deploy
// built it from, or none.
func (m *Manifest) setImage(server, image, context string) {
	if m.Images == nil {
		m.Images = map[string]string{}
	}
	m.Images[server] = image
	if context == "" {
		delete(m.Contexts, server)
		return
	}
	if m.Contexts == nil {
		m.Contexts = map[string]string{}
	}
	m.Contexts[server] = context
}

// setSite records the digest of the files a site serves.
func (m *Manifest) setSite(site, digest string) {
	if m.Sites == nil {
		m.Sites = map[string]string{}
	}
	m.Sites[site] = digest
}

// setBundle records the bundle a deployable runs.
func (m *Manifest) setBundle(deployable string, b Bundle) {
	if m.Bundles == nil {
		m.Bundles = map[string]*Bundle{}
	}
	m.Bundles[deployable] = &Bundle{Digest: b.Digest, Files: maps.Clone(b.Files)}
}

// setHost records the release digest a managed BYO host deployable runs.
func (m *Manifest) setHost(deployable, release string) {
	if m.Hosts == nil {
		m.Hosts = map[string]string{}
	}
	m.Hosts[deployable] = release
}

// readManifest returns the run's manifest, or nil when the run was never
// deployed. It refuses a manifest of another run.
func readManifest(ctx context.Context, store registry.StateStore, run registry.Run) (*Manifest, error) {
	data, err := store.ReadManifest(ctx, run)
	if errors.Is(err, registry.ErrNoManifest) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the deploy manifest of %s: %w", run.Name(), err)
	}
	m, err := UnmarshalManifest(data)
	if err != nil {
		return nil, fmt.Errorf("the deploy manifest of %s: %w", run.Name(), err)
	}
	if m.Stack != run.Environment.Stack || m.Run != run.Name() {
		return nil, fmt.Errorf("the deploy manifest the state store holds for %s is %s of stack %s", run.Name(), m.Run, m.Stack)
	}
	return m, nil
}

// nextManifest starts the manifest of a deploy from the previous one: the
// images, bundles, sites and the databases' schemas carry forward until a
// step changes them. Only the deployables env still has are carried, and
// the artifact of a deployable that runs code, a server's, a job's, a
// worker's, a runner's, a deriver's or an app's (D78), only when it is
// still of its kind.
func nextManifest(prev *Manifest, run registry.Run, digests map[string]string, provenance *DeployProvenance) *Manifest {
	env := run.Environment
	m := &Manifest{
		Version:     ManifestVersion,
		Stack:       env.Stack,
		Environment: env.Environment,
		Run:         run.Name(),
		Parameters:  maps.Clone(run.Parameters),
		Status:      StatusDeploying,
		Provenance:  provenance.Clone(),
		Resolved:    env,
		Services:    maps.Clone(digests),
	}
	if prev == nil {
		return m
	}
	for _, d := range env.Deployables {
		switch d.Kind {
		case ir.DeployableServer, ir.DeployableJob, ir.DeployableWorker, ir.DeployableDeriver, ir.DeployableApp:
			if b := prev.Bundles[d.Name]; d.HasBundle() && b != nil {
				m.setBundle(d.Name, *b)
			}
			if image, ok := prev.Images[d.Name]; ok && d.HasImage() {
				m.setImage(d.Name, image, prev.Contexts[d.Name])
			}
			if rel, ok := prev.Hosts[d.Name]; ok && d.HasHost() {
				m.setHost(d.Name, rel)
			}
		case ir.DeployableDatabase:
			for _, svc := range d.Services {
				if applied := prev.applied(d.Name, svc.Name); applied != nil {
					copied := *applied
					m.setApplied(d.Name, svc.Name, &copied)
				}
			}
		case ir.DeployableSite:
			if digest, ok := prev.Sites[d.Name]; ok {
				m.setSite(d.Name, digest)
			}
		}
	}
	return m
}
