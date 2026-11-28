package tailscale

import (
	"encoding/json"
	"fmt"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// credentialIDs returns the deterministic secret names, env var names, and
// Pulumi secret config keys for one Tailscale network in an environment.
func credentialIDs(stackName, envName, networkName string) (idCred, secretCred ir.PlatformCredential) {
	prefix := slug(stackName + "-" + envName + "-" + networkName)
	netEnv := envKey(networkName)
	netCfg := configKey(networkName)
	idCred = ir.PlatformCredential{
		Secret:      prefix + "-tailscale-oauth-id",
		Env:         "SS_NET_" + netEnv + "_TAILSCALE_OAUTH_ID",
		Config:      "net_" + netCfg + "_tailscale_oauth_id",
		Description: fmt.Sprintf("Tailscale OAuth client ID scoped to network %s (%s)", networkName, envName),
	}
	secretCred = ir.PlatformCredential{
		Secret:      prefix + "-tailscale-oauth-secret",
		Env:         "SS_NET_" + netEnv + "_TAILSCALE_OAUTH_SECRET",
		Config:      "net_" + netCfg + "_tailscale_oauth_secret",
		Description: fmt.Sprintf("Tailscale OAuth client secret scoped to network %s (%s)", networkName, envName),
	}
	return idCred, secretCred
}

func credentials(ctx registry.NetworkContext) []ir.PlatformCredential {
	idCred, secretCred := credentialIDs(ctx.Environment.Stack, ctx.Environment.Name, ctx.Network.Name)
	return []ir.PlatformCredential{idCred, secretCred}
}

// netRuntimeConfig mirrors cmd/superschematic-net-tailscale's Config JSON schema.
type netRuntimeConfig struct {
	Hostname   string             `json:"hostname"`
	Tags       []string           `json:"tags"`
	HealthAddr string             `json:"healthAddr"`
	AuthMode   string             `json:"authMode"`
	Forwards   []netForwardConfig `json:"forwards,omitempty"`
	Inbound    *netInboundConfig  `json:"inbound,omitempty"`
}

type netForwardConfig struct {
	Listen string `json:"listen"`
	Target string `json:"target"`
}

type netInboundConfig struct {
	Service string `json:"service,omitempty"`
	Port    int    `json:"port"`
	Backend string `json:"backend"`
}

func (e Extension) lower(ctx registry.NetworkContext) (registry.NetworkLowered, error) {
	netSlug := slug(ctx.Network.Name)
	idCred, secretCred := credentialIDs(ctx.Environment.Stack, ctx.Environment.Name, ctx.Network.Name)

	tailnetID, _ := ctx.Network.Values["tailnetId"].(string)
	providerProps := map[string]any{
		"oauthClientId":     ir.Config(idCred.Config),
		"oauthClientSecret": ir.Config(secretCred.Config),
	}
	if tailnetID != "" {
		providerProps["tailnet"] = tailnetID
	}

	provID := "net." + netSlug + ".provider"
	aclID := "net." + netSlug + ".acl"
	dnsID := "net." + netSlug + ".dns"
	settingsID := "net." + netSlug + ".settings"

	aclJSON, err := BuildACL(ctx)
	if err != nil {
		return registry.NetworkLowered{}, fmt.Errorf("build Tailscale ACL for %s: %w", ctx.Network.Name, err)
	}

	resources := []*ir.Resource{
		{
			ID:         provID,
			Type:       TypeProvider,
			Phase:      ir.PhaseInfrastructure,
			Properties: providerProps,
		},
		{
			ID:       aclID,
			Type:     TypeACL,
			Phase:    ir.PhaseInfrastructure,
			Provider: provID,
			Properties: map[string]any{
				"acl":                      aclJSON,
				"overwriteExistingContent": true,
			},
		},
		{
			ID:       dnsID,
			Type:     TypeDNSPreferences,
			Phase:    ir.PhaseInfrastructure,
			Provider: provID,
			Properties: map[string]any{
				"magicDns": true,
			},
		},
		{
			ID:       settingsID,
			Type:     TypeTailnetSettings,
			Phase:    ir.PhaseInfrastructure,
			Provider: provID,
			Properties: map[string]any{
				"devicesApprovalOn":       false,
				"aclsExternallyManagedOn": true,
			},
		},
	}

	image := e.sidecarImage()
	if override, ok := ctx.Network.Values["sidecarImage"].(string); ok && strings.TrimSpace(override) != "" {
		image = override
	}

	runtimes := map[string]*ir.NetworkRuntimeSpec{}
	for _, member := range ctx.Members {
		var att *ir.ResolvedNetworkAttachment
		for _, a := range member.Networks {
			if a.Network == ctx.Network.Name {
				att = a
				break
			}
		}
		if att == nil {
			continue
		}

		tag := memberTag(member.Name)
		oauthID := "net." + netSlug + ".oauth." + slug(member.Name)
		resources = append(resources, &ir.Resource{
			ID:            oauthID,
			Type:          TypeOAuthClient,
			Phase:         ir.PhaseInfrastructure,
			Provider:      provID,
			DependsOn:     []string{aclID},
			SecretOutputs: []string{"key"},
			Properties: map[string]any{
				"description": fmt.Sprintf("superschematic %s %s %s", ctx.Environment.Stack, ctx.Environment.Name, member.Name),
				"scopes":      []any{"auth_keys"},
				"tags":        []any{tag},
			},
		})

		forwards := make([]netForwardConfig, 0, len(att.Forwards))
		for _, fwd := range att.Forwards {
			forwards = append(forwards, netForwardConfig{
				Listen: fmt.Sprintf("127.0.0.1:%d", fwd.LocalPort),
				Target: fmt.Sprintf("%s:%d", peerHostname(fwd.Peer), fwd.RemotePort),
			})
		}

		rtCfg := netRuntimeConfig{
			Hostname:   memberHostname(ctx.Environment.Stack, ctx.Environment.Name, member.Name),
			Tags:       []string{tag},
			HealthAddr: fmt.Sprintf("127.0.0.1:%d", att.HealthPort),
			AuthMode:   "oauth",
			Forwards:   forwards,
		}
		if att.Inbound != nil {
			rtCfg.Inbound = &netInboundConfig{
				Service: att.Inbound.Service,
				Port:    80,
				Backend: "127.0.0.1:8080",
			}
		}
		cfgJSON, err := json.Marshal(rtCfg)
		if err != nil {
			return registry.NetworkLowered{}, fmt.Errorf("marshal runtime config for %s: %w", member.Name, err)
		}

		runtimes[member.Name] = &ir.NetworkRuntimeSpec{
			Image: image,
			Env: map[string]any{
				"SUPERSCHEMATIC_NET_CONFIG": string(cfgJSON),
			},
			Secrets: []ir.NetworkSecretRef{{
				Env:   "SUPERSCHEMATIC_TS_AUTHKEY",
				Value: ir.Output{Resource: oauthID, Name: "key"},
			}},
		}
	}

	return registry.NetworkLowered{
		Resources:      resources,
		MemberRuntimes: runtimes,
	}, nil
}
