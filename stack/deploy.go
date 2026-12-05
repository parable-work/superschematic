package stack

import (
	"context"
	"io"

	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/stackdeploy"
	ir "github.com/parable-work/superschematic/ir"
)

// The cloud half of the `stack` commands (docs/stack-model.md, sections
// 7.3, 11.1 and 11.2), for an extension's tests and a command; see
// internal/stackdeploy.
type (
	// Options is what every operation reads; DeployOptions, PlanOptions,
	// BuildOptions, BootstrapOptions, SecretsOptions, RunJobOptions,
	// RunQueueOptions and UnlockOptions add each one's own.
	Options          = stackdeploy.Options
	DeployOptions    = stackdeploy.DeployOptions
	PlanOptions      = stackdeploy.PlanOptions
	BuildOptions     = stackdeploy.BuildOptions
	BootstrapOptions = stackdeploy.BootstrapOptions
	SecretsOptions   = stackdeploy.SecretsOptions
	RunJobOptions    = stackdeploy.RunJobOptions
	RunQueueOptions  = stackdeploy.RunQueueOptions
	UnlockOptions    = stackdeploy.UnlockOptions
	HostOptions      = stackdeploy.HostOptions
	HostLogsOptions  = stackdeploy.HostLogsOptions

	// Sources says where a stack's build wrote each server's and job's
	// Dockerfile; BuildResult is what a build made; Context is a build
	// context a deploy wrote for an image (WriteContext).
	Sources     = stackdeploy.Sources
	BuildResult = stackdeploy.BuildResult
	Context     = stackdeploy.Context

	// PlanResult is what a deploy would do; PendingNote names a migration
	// phase a failed deploy left part-way.
	PlanResult  = stackdeploy.PlanResult
	PendingNote = stackdeploy.PendingNote

	// Manifest is a run's deploy manifest, with each database's
	// AppliedSchema and any PendingMigration, and each Bundle (D64);
	// Status is where its last deploy got to.
	Manifest         = stackdeploy.Manifest
	AppliedSchema    = stackdeploy.AppliedSchema
	PendingMigration = stackdeploy.PendingMigration
	Bundle           = stackdeploy.Bundle
	Status           = stackdeploy.Status

	// DatabasePlan is one DB service's migration plan, with its Hazards;
	// a Planner makes one; Gate holds the hazards a deploy refuses, and
	// HazardsError is its refusal.
	DatabasePlan = stackdeploy.DatabasePlan
	Hazard       = stackdeploy.Hazard
	Planner      = stackdeploy.Planner
	Gate         = stackdeploy.Gate
	HazardsError = stackdeploy.HazardsError

	// Acknowledgment is one hazard a pull request acknowledges for an
	// environment, which an AcknowledgmentsFile in the Stack service's
	// AcknowledgmentsDir holds (#636); AcknowledgmentsError is a
	// gate whose acknowledgments do not match the plans.
	Acknowledgment       = stackdeploy.Acknowledgment
	AcknowledgmentsFile  = stackdeploy.AcknowledgmentsFile
	AcknowledgmentsError = stackdeploy.AcknowledgmentsError

	// Prompter asks a person for a secret value.
	Prompter = stackdeploy.Prompter

	// SchemaSource is the stack's schema and its directory, where
	// bootstrap records the values its target returns, with a
	// TypeScriptEdit of an EnvironmentValue for a TypeScript schema;
	// RecordedValue is what it did with one, a RecordOutcome.
	SchemaSource     = stackdeploy.SchemaSource
	TypeScriptEdit   = stackdeploy.TypeScriptEdit
	EnvironmentValue = stackdeploy.EnvironmentValue
	RecordedValue    = stackdeploy.RecordedValue
	RecordOutcome    = stackdeploy.RecordOutcome

	// RunOutputs is an outputs file: what one run exported, which the
	// bindings generator reads.
	RunOutputs = stackdeploy.RunOutputs
)

// GoVersion is the Go release the images superschematic generates a
// Dockerfile for build with: tools.env's GO_VERSION, the go directive of
// every module it writes.
const GoVersion = servergen.GoVersion

// The statuses a manifest records.
const (
	StatusDeploying = stackdeploy.StatusDeploying
	StatusDeployed  = stackdeploy.StatusDeployed
	StatusFailed    = stackdeploy.StatusFailed
)

// OutputsVersion is the version of the outputs file format, and
// OutputsFile its name beside environment.json; see internal/stackdeploy.
const (
	OutputsVersion = stackdeploy.OutputsVersion
	OutputsFile    = stackdeploy.OutputsFile
)

// Deploy deploys a run; see internal/stackdeploy.Deploy.
func Deploy(ctx context.Context, o DeployOptions) (*Manifest, error) {
	return stackdeploy.Deploy(ctx, o)
}

// Plan returns what a deploy of a run would do; see
// internal/stackdeploy.Plan.
func Plan(ctx context.Context, o PlanOptions) (*PlanResult, error) { return stackdeploy.Plan(ctx, o) }

// Build builds the images of a run's servers and jobs without deploying
// them; see
// internal/stackdeploy.Build.
func Build(ctx context.Context, o BuildOptions) (*BuildResult, error) {
	return stackdeploy.Build(ctx, o)
}

// WriteContext writes the build context of a Dockerfile as a gzipped
// tarball, cut down by its ignore file, with the Dockerfile at extend in
// it when one extends the image (D144); see
// internal/stackdeploy.WriteContext.
func WriteContext(w io.Writer, root, dockerfile string, extend ...string) (*Context, error) {
	return stackdeploy.WriteContext(w, root, dockerfile, extend...)
}

// SplitImage splits an image reference by digest into its repository and
// its digest; see internal/stackdeploy.SplitImage.
func SplitImage(image string) (repository, digest string, err error) {
	return stackdeploy.SplitImage(image)
}

// Destroy removes a run's resources and manifest; see
// internal/stackdeploy.Destroy.
func Destroy(ctx context.Context, o Options) error { return stackdeploy.Destroy(ctx, o) }

// Outputs returns a run's outputs file; see internal/stackdeploy.Outputs.
func Outputs(ctx context.Context, o Options) (*RunOutputs, error) { return stackdeploy.Outputs(ctx, o) }

// RunJob runs a deployed job once on demand (D52); see
// internal/stackdeploy.RunJob.
func RunJob(ctx context.Context, o RunJobOptions) error { return stackdeploy.RunJob(ctx, o) }

// RunQueue runs an operation on a queue's dead messages in a deployed
// run, and returns the runner's result (D68, amended); see
// internal/stackdeploy.RunQueue.
func RunQueue(ctx context.Context, o RunQueueOptions) ([]byte, error) {
	return stackdeploy.RunQueue(ctx, o)
}

// Unlock removes a run's deploy lock, which a deploy whose process died
// leaves (D46, amended); see internal/stackdeploy.Unlock.
func Unlock(ctx context.Context, o UnlockOptions) (*registry.DeployLock, error) {
	return stackdeploy.Unlock(ctx, o)
}

// HostStatus queries the runtime status of managed BYO host deployables; see
// internal/stackdeploy.HostStatus.
func HostStatus(ctx context.Context, o HostOptions) ([]*registry.HostServiceStatus, error) {
	return stackdeploy.HostStatus(ctx, o)
}

// HostLogs fetches trailing service logs from a managed BYO host deployable;
// see internal/stackdeploy.HostLogs.
func HostLogs(ctx context.Context, o HostLogsOptions) error {
	return stackdeploy.HostLogs(ctx, o)
}

// RestartHost restarts a managed BYO host deployable's OS service; see
// internal/stackdeploy.RestartHost.
func RestartHost(ctx context.Context, o HostOptions) error {
	return stackdeploy.RestartHost(ctx, o)
}

// UninstallHost stops and removes a managed BYO host deployable's OS service;
// see internal/stackdeploy.UninstallHost.
func UninstallHost(ctx context.Context, o HostOptions) error {
	return stackdeploy.UninstallHost(ctx, o)
}

// ErrUnlockDeclined is what Unlock returns when its Confirm declines.
var ErrUnlockDeclined = stackdeploy.ErrUnlockDeclined

// What bootstrap did with a value its target returned.
const (
	ValueRecorded = stackdeploy.ValueRecorded
	ValueUpdated  = stackdeploy.ValueUpdated
	ValueMatches  = stackdeploy.ValueMatches
	ValueByHand   = stackdeploy.ValueByHand
)

// Bootstrap prepares the cloud project an environment deploys to, and
// records the values its target returns in the schema; see
// internal/stackdeploy.Bootstrap.
func Bootstrap(ctx context.Context, o BootstrapOptions) ([]RecordedValue, error) {
	return stackdeploy.Bootstrap(ctx, o)
}

// SetSecrets asks for and stores secret values; see
// internal/stackdeploy.SetSecrets.
func SetSecrets(ctx context.Context, o SecretsOptions) ([]string, error) {
	return stackdeploy.SetSecrets(ctx, o)
}

// ParseImages reads `--image <deployable>=<image>` values; see
// internal/stackdeploy.ParseImages.
func ParseImages(values []string) (map[string]string, error) { return stackdeploy.ParseImages(values) }

// PinImages pins each server's and job's image to a digest; see
// internal/stackdeploy.PinImages.
func PinImages(env *ir.ResolvedEnvironment, images map[string]string) (*ir.ResolvedEnvironment, error) {
	return stackdeploy.PinImages(env, images)
}

// ParseBundles reads `--bundle <deployable>=sha256:<digest>` values; see
// internal/stackdeploy.ParseBundles.
func ParseBundles(values []string) (map[string]string, error) {
	return stackdeploy.ParseBundles(values)
}

// PinSites pins the digest of the files each site serves in its nodes
// (D55); see internal/stackdeploy.PinSites.
func PinSites(env *ir.ResolvedEnvironment, digests map[string]string) (*ir.ResolvedEnvironment, error) {
	return stackdeploy.PinSites(env, digests)
}

// PinBundles pins each bundle's digest and its files' hashes in its
// deployable's nodes (D64); see internal/stackdeploy.PinBundles.
func PinBundles(env *ir.ResolvedEnvironment, bundles map[string]Bundle) (*ir.ResolvedEnvironment, error) {
	return stackdeploy.PinBundles(env, bundles)
}

// UnmarshalManifest decodes a deploy manifest; see
// internal/stackdeploy.UnmarshalManifest.
func UnmarshalManifest(data []byte) (*Manifest, error) { return stackdeploy.UnmarshalManifest(data) }

// NewOutputs returns the outputs file of one run of env; see
// internal/stackdeploy.NewOutputs.
func NewOutputs(env *ir.ResolvedEnvironment, parameters map[string]string, resources map[string]map[string]any) *RunOutputs {
	return stackdeploy.NewOutputs(env, parameters, resources)
}

// UnmarshalOutputs decodes an outputs file; see
// internal/stackdeploy.UnmarshalOutputs.
func UnmarshalOutputs(data []byte) (*RunOutputs, error) { return stackdeploy.UnmarshalOutputs(data) }

// AcknowledgmentsDir is the directory of a Stack service that holds the
// acknowledgments of its environments, one <environment>.json each.
const AcknowledgmentsDir = stackdeploy.AcknowledgmentsDir

// ReadAcknowledgments reads environment's acknowledgments from an
// acknowledgments directory, refusing an entry that is no
// <environment>.json of environments, and returns the file's path.
func ReadAcknowledgments(dir, environment string, environments []string) ([]Acknowledgment, string, error) {
	return stackdeploy.ReadAcknowledgments(dir, environment, environments)
}
