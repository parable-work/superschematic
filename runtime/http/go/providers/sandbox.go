package providers

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// The sandbox provider (D159): where an agent run's instance runs (D158).
// The dispatcher starts a fresh instance per run with the run's token, the
// MCP URL and the credential references, and cancels it when the run
// stops; only what the instance wrote through the API outlives it. A
// provider for a container platform, a VM service or a local process
// implements it.

// Capability profiles for an agent sandbox instance.
const (
	ProfileMCPOnly      = "mcp-only"
	ProfileReadOnly     = "readonly"
	ProfileAppOnly      = "app-only"
	ProfileCoding       = "coding"
	ProfileBrowser      = "browser"
	ProfileCredentialed = "credentialed"
	ProfileCodeDev      = "code-dev"
	ProfileFull         = "full"
)

// Container sizing tiers for an agent sandbox instance.
const (
	SandboxSizeLite      = "lite"
	SandboxSizeStandard1 = "standard-1"
	SandboxSizeStandard2 = "standard-2"
)

// SandboxSizePreset returns the default resource limits for a named sizing tier.
func SandboxSizePreset(size string) (SandboxLimits, bool) {
	switch size {
	case SandboxSizeLite:
		return SandboxLimits{WallSeconds: 300, CPUSeconds: 60, MemoryMB: 512}, true
	case SandboxSizeStandard1:
		return SandboxLimits{WallSeconds: 1800, CPUSeconds: 600, MemoryMB: 4096}, true
	case SandboxSizeStandard2:
		return SandboxLimits{WallSeconds: 3600, CPUSeconds: 1200, MemoryMB: 8192}, true
	default:
		return SandboxLimits{}, false
	}
}

// DefaultInternetForProfile reports whether a capability profile enables
// outbound internet egress by default.
func DefaultInternetForProfile(profile string) bool {
	return profile == ProfileBrowser || profile == ProfileCredentialed || profile == ProfileFull
}

// ProfileAllowsBash reports whether a capability profile allows local shell execution.
func ProfileAllowsBash(profile string) bool {
	return profile == ProfileCoding || profile == ProfileCodeDev || profile == ProfileFull
}

// SandboxLimits are the limits a provider enforces on an instance.
type SandboxLimits struct {
	WallSeconds int `json:"wallSeconds,omitempty"`
	CPUSeconds  int `json:"cpuSeconds,omitempty"`
	MemoryMB    int `json:"memoryMb,omitempty"`
}

// SandboxSpec is what one run's instance gets.
type SandboxSpec struct {
	// RunID is the run the instance serves, which its records name.
	RunID string `json:"runId"`
	// Image is what the instance runs, for a container platform; Command a
	// program, for a local process.
	Image   string   `json:"image,omitempty"`
	Command []string `json:"command,omitempty"`
	// Env are plain settings: the MCP URL, the definition's version.
	Env map[string]string `json:"env,omitempty"`
	// Secrets are secrets the instance reads, the run token among them,
	// which the provider passes without logging.
	Secrets map[string]SecretValue `json:"secrets,omitempty"`
	Limits  *SandboxLimits         `json:"limits,omitempty"`
	// CapabilityProfile selects the sandbox tool capability envelope
	// (readonly, app-only, browser, code-dev, full).
	CapabilityProfile string `json:"capabilityProfile,omitempty"`
	// EnableInternet controls container egress; when nil, defaults from CapabilityProfile.
	EnableInternet *bool `json:"enableInternet,omitempty"`
	// Size selects a container resource sizing tier (lite, standard-1, standard-2).
	Size string `json:"size,omitempty"`
}

// SandboxInstance is a started instance.
type SandboxInstance struct {
	ID        string    `json:"id"`
	StartedAt time.Time `json:"startedAt"`
}

// SandboxState is where an instance stands.
type SandboxState string

// The sandbox states.
const (
	SandboxStarting  SandboxState = "starting"
	SandboxRunning   SandboxState = "running"
	SandboxSucceeded SandboxState = "succeeded"
	SandboxFailed    SandboxState = "failed"
	SandboxCancelled SandboxState = "cancelled"
)

// SandboxStatus is where an instance stands.
type SandboxStatus struct {
	ID       string       `json:"id"`
	State    SandboxState `json:"state"`
	ExitCode *int         `json:"exitCode,omitempty"`
	Detail   string       `json:"detail,omitempty"`
}

// Amount is an amount a provider charges, as a decimal string.
type Amount struct {
	Value    string `json:"value"`
	Currency string `json:"currency"`
}

// SandboxCost is what an instance cost so far, for the Budget behavior
// (D104).
type SandboxCost struct {
	ID          string  `json:"id"`
	WallSeconds float64 `json:"wallSeconds"`
	CPUSeconds  float64 `json:"cpuSeconds"`
	// Amount is what the platform charges, when it says.
	Amount *Amount `json:"amount,omitempty"`
}

// SandboxProvider is a sandbox provider.
type SandboxProvider interface {
	Start(ctx context.Context, spec SandboxSpec) (SandboxInstance, error)
	// Cancel stops the instance; cancelling one that has stopped does
	// nothing.
	Cancel(ctx context.Context, id string) error
	Status(ctx context.Context, id string) (SandboxStatus, error)
	Cost(ctx context.Context, id string) (SandboxCost, error)
}

// RemoteAgentProtocolVersion is the current wire protocol version negotiated
// by RemoteAgentLauncher implementations (#930).
const RemoteAgentProtocolVersion = 1

var digestPinnedImagePattern = regexp.MustCompile(`^[^\s@]+@sha256:[0-9a-f]{64}$`)

// IsDigestPinnedImage reports whether image is a digest-pinned container
// reference (<repo>@sha256:<64 hex chars>) (#930).
func IsDigestPinnedImage(image string) bool {
	return digestPinnedImagePattern.MatchString(image)
}

// RemoteAgentLaunchSpec is what a one-way remote agent handoff receives (#930).
type RemoteAgentLaunchSpec struct {
	// ProtocolVersion is negotiated before launch; unknown versions fail closed.
	ProtocolVersion int `json:"protocolVersion"`
	// AgentID is the logical agent identity used for single-instance convergence.
	AgentID string `json:"agentId"`
	// RunID is the agent run record id.
	RunID string `json:"runId"`
	// AttemptID is an optional caller-supplied attempt identifier.
	AttemptID string `json:"attemptId,omitempty"`
	// Image is a container image (digest-pinned for container substrates).
	Image string `json:"image,omitempty"`
	// Command is the command and arguments for process/container execution.
	Command []string `json:"command,omitempty"`
	// Env are non-secret bootstrap settings (e.g. AGENT_ENDPOINT, AGENT_RUN_ID).
	Env map[string]string `json:"env,omitempty"`
	// Secrets are bootstrap secrets (e.g. AGENT_RUN_TOKEN), delivered via
	// immutable per-attempt secret mechanisms and never logged or persisted.
	Secrets map[string]SecretValue `json:"secrets,omitempty"`
	// IdleShutdownSeconds is the optional inactivity self-reap timeout.
	IdleShutdownSeconds int `json:"idleShutdownSeconds,omitempty"`
	// MaxLifetimeSeconds is the mandatory substrate-level hard TTL backstop.
	MaxLifetimeSeconds int `json:"maxLifetimeSeconds"`
	// SingleInstance requests convergence of concurrent launches for AgentID
	// to a single live body.
	SingleInstance bool `json:"singleInstance"`
	// Limits are optional CPU/memory resource limits.
	Limits *SandboxLimits `json:"limits,omitempty"`
}

// RemoteAgentLaunchResult is returned by a one-way RemoteAgentLauncher.Launch
// call (#930).
type RemoteAgentLaunchResult struct {
	AttemptID string `json:"attemptId"`
	// Converged is true when an existing live body for AgentID satisfied the
	// launch without spawning a duplicate.
	Converged bool `json:"converged"`
}

// RemoteAgentLauncher is an optional one-way remote substrate provider with
// zero backchannel after launch (#930). Status flows via Presence heartbeats
// and steering/stop via Lease directives.
type RemoteAgentLauncher interface {
	// ProtocolVersion returns the protocol version supported by this launcher.
	ProtocolVersion() int
	// Launch performs an idempotent one-way handoff to start or converge a
	// remote body. Unknown protocol versions must fail closed without launching
	// compute.
	Launch(ctx context.Context, spec RemoteAgentLaunchSpec) (RemoteAgentLaunchResult, error)
}

// RemoteAgentLaunchErrorCode categorizes fail-closed RemoteAgentLaunchSpec errors.
type RemoteAgentLaunchErrorCode string

const (
	RemoteLaunchErrUnsupportedProtocol RemoteAgentLaunchErrorCode = "unsupported_protocol"
	RemoteLaunchErrInvalidSpec         RemoteAgentLaunchErrorCode = "invalid_spec"
	RemoteLaunchErrUnpinnedImage       RemoteAgentLaunchErrorCode = "unpinned_image"
)

// RemoteAgentLaunchError is returned when a RemoteAgentLaunchSpec fails
// fail-closed validation (#930).
type RemoteAgentLaunchError struct {
	Code    RemoteAgentLaunchErrorCode
	Message string
}

func (e *RemoteAgentLaunchError) Error() string { return e.Message }

// ValidateRemoteAgentLaunchSpec checks spec against supportedProtocolVersion
// before any secret is created or compute launched (#930).
func ValidateRemoteAgentLaunchSpec(spec RemoteAgentLaunchSpec, supportedProtocolVersion int, requireDigestPinnedImage bool) error {
	if spec.ProtocolVersion != supportedProtocolVersion {
		return &RemoteAgentLaunchError{
			Code:    RemoteLaunchErrUnsupportedProtocol,
			Message: fmt.Sprintf("unsupported remote agent protocolVersion %d; launcher supports %d", spec.ProtocolVersion, supportedProtocolVersion),
		}
	}
	if strings.TrimSpace(spec.AgentID) == "" {
		return &RemoteAgentLaunchError{
			Code:    RemoteLaunchErrInvalidSpec,
			Message: "remote agent launch requires a non-empty agentId",
		}
	}
	if strings.TrimSpace(spec.RunID) == "" {
		return &RemoteAgentLaunchError{
			Code:    RemoteLaunchErrInvalidSpec,
			Message: "remote agent launch requires a non-empty runId",
		}
	}
	if spec.MaxLifetimeSeconds <= 0 {
		return &RemoteAgentLaunchError{
			Code:    RemoteLaunchErrInvalidSpec,
			Message: "remote agent launch requires a positive maxLifetimeSeconds as a mandatory substrate TTL backstop",
		}
	}
	if spec.IdleShutdownSeconds < 0 {
		return &RemoteAgentLaunchError{
			Code:    RemoteLaunchErrInvalidSpec,
			Message: "idleShutdownSeconds must not be negative",
		}
	}
	if requireDigestPinnedImage && !IsDigestPinnedImage(spec.Image) {
		return &RemoteAgentLaunchError{
			Code:    RemoteLaunchErrUnpinnedImage,
			Message: fmt.Sprintf("remote container image must be digest-pinned (<repo>@sha256:<64-hex>), got %q", spec.Image),
		}
	}
	return nil
}
