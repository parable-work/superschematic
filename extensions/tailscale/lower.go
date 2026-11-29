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

const defaultWIFAudience = "https://api.tailscale.com"

// netRuntimeConfig mirrors cmd/superschematic-net-tailscale's Config JSON schema.
type netRuntimeConfig struct {
	Hostname   string             `json:"hostname"`
	Tags       []string           `json:"tags"`
	HealthAddr string             `json:"healthAddr"`
	AuthMode   string             `json:"authMode"`
	WIF        *netWIFConfig      `json:"wif,omitempty"`
	Forwards   []netForwardConfig `json:"forwards,omitempty"`
	Inbound    *netInboundConfig  `json:"inbound,omitempty"`
}

type netWIFConfig struct {
	Audience string `json:"audience,omitempty"`
	Tailnet  string `json:"tailnet,omitempty"`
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
	// Validate managed BYO host members against the network's declared peers.
	peersByName := map[string]*ir.ResolvedPeer{}
	for _, peer := range ctx.Network.Peers {
		peersByName[peer.Name] = peer
	}
	for _, member := range ctx.Members {
		var att *ir.ResolvedNetworkAttachment
		for _, a := range member.Networks {
			if a.Network == ctx.Network.Name {
				att = a
				break
			}
		}
		if att == nil || att.Mode != ir.NetworkModeHost {
			continue
		}
		hostName := att.Host
		if hostName == "" {
			hostName = hostSettingString(member.Settings, "host")
		}
		if hostName == "" {
			return registry.NetworkLowered{}, registry.Unrealizable("%s %s runs on %s (mode host) without setting host", member.Kind, member.Name, member.Platform)
		}
		peer, ok := peersByName[hostName]
		if !ok {
			return registry.NetworkLowered{}, registry.Unrealizable("%s %s targets host %q, which is not a declared peer of network %s", member.Kind, member.Name, hostName, ctx.Network.Name)
		}
		if !peer.SSH {
			return registry.NetworkLowered{}, registry.Unrealizable("%s %s deploys onto peer %q of network %s, which does not enable ssh; set ssh: true on peer %s in @network %s",
				member.Kind, member.Name, hostName, ctx.Network.Name, hostName, ctx.Network.Name)
		}
		if wantOS := hostSettingString(member.Settings, "os"); wantOS != "" && peer.OS != "" && !strings.EqualFold(wantOS, peer.OS) {
			return registry.NetworkLowered{}, registry.Unrealizable("%s %s sets os %q for peer %q of network %s, whose declared peer os is %q",
				member.Kind, member.Name, wantOS, hostName, ctx.Network.Name, peer.OS)
		}
	}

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

	authModePref, _ := ctx.Network.Values["authMode"].(string)
	if authModePref == "" {
		authModePref = "auto"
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
		if att == nil || att.Mode == ir.NetworkModeHost {
			// Managed BYO hosts run directly on an already-onboarded peer host
			// and need neither a per-member OAuth client nor a tsnet companion.
			continue
		}

		tag := memberTag(member.Name)
		ident := ctx.MemberIdentities[member.Name]
		hasGCPWIF := ident != nil && ident.Provider == "gcp" && ident.Issuer != "" && ident.Subject != nil

		var useWIF bool
		switch authModePref {
		case "auto":
			useWIF = hasGCPWIF
		case "wif":
			if !hasGCPWIF {
				return registry.NetworkLowered{}, registry.Unrealizable("network %s sets authMode \"wif\", but %s %s on %s exposes no GCP workload OIDC identity; use authMode \"auto\" or \"oauth\"",
					ctx.Network.Name, member.Kind, member.Name, member.Platform)
			}
			useWIF = true
		case "oauth":
			useWIF = false
		default:
			return registry.NetworkLowered{}, registry.Unrealizable("network %s has unsupported authMode %q (want auto, oauth or wif)", ctx.Network.Name, authModePref)
		}

		forwards := make([]netForwardConfig, 0, len(att.Forwards))
		for _, fwd := range att.Forwards {
			var target string
			switch {
			case fwd.Peer != "":
				target = fmt.Sprintf("%s:%d", peerHostname(fwd.Peer), fwd.RemotePort)
			case fwd.Member != "":
				host := fwd.TargetHost
				if host == "" {
					host = memberHostname(ctx.Environment.Stack, ctx.Environment.Name, fwd.Member)
				}
				target = fmt.Sprintf("%s:%d", host, fwd.RemotePort)
			default:
				continue
			}
			forwards = append(forwards, netForwardConfig{
				Listen: fmt.Sprintf("127.0.0.1:%d", fwd.LocalPort),
				Target: target,
			})
		}

		rtCfg := netRuntimeConfig{
			Hostname:   memberHostname(ctx.Environment.Stack, ctx.Environment.Name, member.Name),
			Tags:       []string{tag},
			HealthAddr: fmt.Sprintf("127.0.0.1:%d", att.HealthPort),
			AuthMode:   "oauth",
			Forwards:   forwards,
		}
		if att.Inbound != nil && (len(att.Inbound.FromPeers) > 0 || len(att.Inbound.FromMembers) > 0) {
			rtCfg.Inbound = &netInboundConfig{
				Service: att.Inbound.Service,
				Port:    80,
				Backend: "127.0.0.1:8080",
			}
		}

		if useWIF {
			wifID := "net." + netSlug + ".wif." + slug(member.Name)
			aud := ident.Audience
			if aud == "" {
				aud = defaultWIFAudience
			}
			resources = append(resources, &ir.Resource{
				ID:        wifID,
				Type:      TypeFederatedIdentity,
				Phase:     ir.PhaseInfrastructure,
				Provider:  provID,
				DependsOn: []string{aclID},
				Properties: map[string]any{
					"description": fmt.Sprintf("superschematic %s %s %s", ctx.Environment.Stack, ctx.Environment.Name, member.Name),
					"issuer":      ident.Issuer,
					"audience":    aud,
					"subject":     ident.Subject,
					"scopes":      []any{"auth_keys"},
					"tags":        []any{tag},
				},
			})

			wifTailnet := tailnetID
			if wifTailnet == "" {
				wifTailnet = "-"
			}
			rtCfg.AuthMode = "gcp-wif"
			rtCfg.WIF = &netWIFConfig{
				Audience: aud,
				Tailnet:  wifTailnet,
			}
			cfgJSON, err := json.Marshal(rtCfg)
			if err != nil {
				return registry.NetworkLowered{}, fmt.Errorf("marshal runtime config for %s: %w", member.Name, err)
			}
			runtimes[member.Name] = &ir.NetworkRuntimeSpec{
				Image: image,
				Env: map[string]any{
					"SUPERSCHEMATIC_NET_CONFIG":       string(cfgJSON),
					"SUPERSCHEMATIC_TS_WIF_CLIENT_ID": ir.Output{Resource: wifID, Name: "id"},
				},
			}
			continue
		}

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
