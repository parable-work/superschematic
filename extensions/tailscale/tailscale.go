// Package tailscale is SuperSchematic's platform-managed Tailscale network
// extension. It registers the `tailscale` private network provider:
//
//   - At `stack bootstrap`, it creates an isolated tailnet per environment via
//     Tailscale's Tailnets API and stores single-tailnet-scoped OAuth
//     credentials in the target's secret store (or adopts a pre-created
//     dedicated tailnet when `tailnetId` is already set).
//   - At resolve/lower time, it emits an explicit `pulumi:providers:tailscale`
//     node (so multiple Tailscale networks can coexist cleanly in one
//     environment), a synthesized least-privilege ACL (`tailscale:index/acl:Acl`),
//     MagicDNS and tailnet settings, and per-member tag-scoped OAuth clients,
//     handing each member compute platform a `NetworkRuntimeSpec` running the
//     zero-VM `superschematic-net-tailscale` companion.
//   - For external peers (such as a Mac Mini running an iMessage bridge), it
//     implements `registry.PeerManager` for `stack network join|status|revoke`.
package tailscale

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/parable-work/superschematic/extensions/tailscale/schemas"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

const (
	// Name is the extension's name.
	Name = "tailscale"

	// Package is the Pulumi package name of the Tailscale provider.
	Package = "tailscale"

	// Platform is the registered network platform name (`provider: "tailscale"`).
	Platform = "tailscale"

	// ProviderVersion is the pinned pulumi-tailscale release version.
	ProviderVersion = "0.30.0"

	// DefaultSidecarImage is the default zero-VM tsnet companion image.
	// Override with Extension.SidecarImage or SUPERSCHEMATIC_TAILSCALE_SIDECAR_IMAGE.
	DefaultSidecarImage = "ghcr.io/parable-work/superschematic-net-tailscale:v0.0.0"

	// EnvSidecarImage overrides the companion container image at resolve time.
	EnvSidecarImage = "SUPERSCHEMATIC_TAILSCALE_SIDECAR_IMAGE"

	// EnvOrgClientID and EnvOrgClientSecret hold the organization-level
	// Tailscale OAuth client credentials (with `tailnets:write`) used ONLY on
	// the operator's machine during `stack bootstrap` to create a dedicated
	// tailnet. CI never holds these credentials.
	EnvOrgClientID     = "TAILSCALE_ORG_OAUTH_CLIENT_ID"
	EnvOrgClientSecret = "TAILSCALE_ORG_OAUTH_CLIENT_SECRET"
)

// Pulumi resource type tokens emitted by the tailscale extension.
const (
	TypeProvider          = "pulumi:providers:tailscale"
	TypeACL               = "tailscale:index/acl:Acl"
	TypeDNSPreferences    = "tailscale:index/dnsPreferences:DnsPreferences"
	TypeTailnetSettings   = "tailscale:index/tailnetSettings:TailnetSettings"
	TypeOAuthClient       = "tailscale:index/oauthClient:OauthClient"
	TypeFederatedIdentity = "tailscale:index/federatedIdentity:FederatedIdentity"
)

// Extension registers the `tailscale` private network platform and the
// `tailscale.host` / `tailscale.host-worker` managed BYO host platforms.
type Extension struct {
	// Client overrides the Tailscale REST API client (for tests).
	Client Client

	// SidecarImage overrides DefaultSidecarImage.
	SidecarImage string

	// Getenv overrides os.Getenv (for tests).
	Getenv func(string) string

	// HostTransport overrides the Tailscale SSH transport used by
	// `tailscale.host` and `tailscale.host-worker` (for tests).
	HostTransport HostTransport

	// BuildHostArtifact optionally builds or locates the host binary for a
	// managed BYO host rollout (for tests or custom toolchains).
	BuildHostArtifact func(ctx context.Context, req registry.HostDeployRequest) (string, error)

	// LocalExec overrides local build tool execution (`go`, `bun`, `cargo`)
	// when cross-compiling managed BYO host artifacts (for tests).
	LocalExec LocalCommandExec
}

// Name returns the extension's name.
func (Extension) Name() string { return Name }

// Register adds the `tailscale` network platform, its pinned resource schemas,
// and the `tailscale.host` / `tailscale.host-worker` managed BYO host platforms.
func (e Extension) Register(r *registry.Registry) error {
	types, err := schemas.ResourceTypes(ProviderVersion)
	if err != nil {
		return fmt.Errorf("tailscale: load pinned schemas: %w", err)
	}
	types[TypeProvider] = json.RawMessage(providerSchema)

	if err := r.RegisterNetworkPlatform(registry.NetworkPlatformSpec{
		Name:          Platform,
		Extension:     Name,
		Modes:         []registry.NetworkMode{registry.NetworkModeSidecar, registry.NetworkModeInContainer, registry.NetworkModeHost},
		Values:        json.RawMessage(networkValuesSchema),
		ResourceTypes: types,
		Credentials:   credentials,
		Lower:         e.lower,
		Bootstrap:     e.bootstrapper(),
		Peers:         e.peerManager(),
	}); err != nil {
		return err
	}

	deployer := e.hostDeployer()
	langs := []string{registry.APILanguageGo, registry.APILanguageTypeScript, registry.APILanguageRust}

	if err := r.RegisterPlatform(registry.PlatformSpec{
		Name:            HostServer,
		Kind:            ir.DeployableServer,
		Provider:        Platform,
		Extension:       Name,
		Languages:       langs,
		Artifact:        ir.ArtifactHost,
		NetworkModes:    []registry.NetworkMode{registry.NetworkModeHost},
		Settings:        json.RawMessage(hostServerSettings),
		NameOf:          hostNameOf,
		AddressOf:       hostAddressOf,
		PrivateEndpoint: hostPrivateEndpoint,
		Lower:           e.lowerHostServer,
		HostDeployer:    deployer,
	}); err != nil {
		return err
	}

	return r.RegisterPlatform(registry.PlatformSpec{
		Name:         HostWorker,
		Kind:         ir.DeployableWorker,
		Provider:     Platform,
		Extension:    Name,
		Languages:    langs,
		Artifact:     ir.ArtifactHost,
		NetworkModes: []registry.NetworkMode{registry.NetworkModeHost},
		Settings:     json.RawMessage(hostWorkerSettings),
		NameOf:       hostNameOf,
		AddressOf:    hostWorkerAddressOf,
		Lower:        e.lowerHostWorker,
		HostDeployer: deployer,
	})
}

func (e Extension) getenv(key string) string {
	if e.Getenv != nil {
		return e.Getenv(key)
	}
	return os.Getenv(key)
}

func (e Extension) client() Client {
	if e.Client != nil {
		return e.Client
	}
	return &httpClient{}
}

// sidecarImageDigest is an optional immutable OCI manifest digest
// (`sha256:<64-hex>`) stamped at release build time via -ldflags -X so release
// binaries pin DefaultSidecarImage by digest. Empty in local checkouts.
var sidecarImageDigest string

// DefaultSidecarImageRef returns the default zero-VM tsnet companion image
// reference, pinned by sidecarImageDigest when a valid digest was stamped at
// build time.
func DefaultSidecarImageRef() string {
	if isValidImageDigest(sidecarImageDigest) {
		return DefaultSidecarImage + "@" + sidecarImageDigest
	}
	return DefaultSidecarImage
}

func isValidImageDigest(d string) bool {
	hexPart, ok := strings.CutPrefix(d, "sha256:")
	if !ok || len(hexPart) != 64 || strings.ToLower(hexPart) != hexPart {
		return false
	}
	_, err := hex.DecodeString(hexPart)
	return err == nil
}

func (e Extension) sidecarImage() string {
	if e.SidecarImage != "" {
		return e.SidecarImage
	}
	if env := strings.TrimSpace(e.getenv(EnvSidecarImage)); env != "" {
		return env
	}
	return DefaultSidecarImageRef()
}

const networkValuesSchema = `{
  "type": "object",
  "properties": {
    "tailnetId": {"type": "string", "minLength": 1},
    "displayName": {"type": "string", "minLength": 1},
    "sidecarImage": {"type": "string", "minLength": 1},
    "authMode": {"enum": ["auto", "oauth", "wif"]}
  },
  "additionalProperties": false
}`

const providerSchema = `{
  "type": "object",
  "properties": {
    "apiKey": {"type": "string"},
    "audience": {"type": "string"},
    "baseUrl": {"type": "string"},
    "identityToken": {"type": "string"},
    "identityTokenEnvironmentVariableName": {"type": "string"},
    "oauthClientId": {"type": "string"},
    "oauthClientSecret": {"type": "string"},
    "scopes": {"type": "array", "items": {"type": "string"}},
    "tailnet": {"type": "string"},
    "userAgent": {"type": "string"}
  },
  "additionalProperties": false
}`
