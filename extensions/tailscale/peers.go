package tailscale

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

const defaultJoinTTL = time.Hour

type peerManager struct {
	ext Extension
}

func (e Extension) peerManager() registry.PeerManager {
	return peerManager{ext: e}
}

func readTailnetCreds(ctx context.Context, env *ir.ResolvedEnvironment, net *ir.ResolvedNetwork, secrets registry.SecretStore) (OAuthCredentials, string, error) {
	if secrets == nil {
		return OAuthCredentials{}, "", fmt.Errorf("target %s has no secret store", env.Target)
	}
	tailnetID, _ := net.Values["tailnetId"].(string)
	if strings.TrimSpace(tailnetID) == "" {
		return OAuthCredentials{}, "", fmt.Errorf("network %s in environment %s has no tailnetId; run `superschematic stack bootstrap %s` first", net.Name, env.Environment, env.Environment)
	}
	idCred, secretCred := credentialIDs(env.Stack, env.Environment, net.Name)
	idBytes, err := secrets.Get(ctx, env, idCred.Secret)
	if err != nil {
		return OAuthCredentials{}, "", fmt.Errorf("read %s (run `superschematic stack bootstrap %s`): %w", idCred.Secret, env.Environment, err)
	}
	secretBytes, err := secrets.Get(ctx, env, secretCred.Secret)
	if err != nil {
		return OAuthCredentials{}, "", fmt.Errorf("read %s (run `superschematic stack bootstrap %s`): %w", secretCred.Secret, env.Environment, err)
	}
	return OAuthCredentials{
		ClientID:     strings.TrimSpace(string(idBytes)),
		ClientSecret: strings.TrimSpace(string(secretBytes)),
	}, tailnetID, nil
}

func (m peerManager) JoinPeer(ctx context.Context, req registry.PeerJoinRequest) (*registry.PeerJoinResult, error) {
	if req.Environment == nil || req.Network == nil || req.Peer == nil {
		return nil, fmt.Errorf("tailscale join: missing environment, network or peer")
	}
	creds, tailnetID, err := readTailnetCreds(ctx, req.Environment, req.Network, req.Secrets)
	if err != nil {
		return nil, err
	}
	ttl := req.TTL
	if ttl <= 0 {
		ttl = defaultJoinTTL
	}
	tag := peerTag(req.Peer.Name)
	host := peerHostname(req.Peer.Name)
	minted, err := m.ext.client().CreateAuthKey(ctx, creds, tailnetID, CreateAuthKeyRequest{
		Description:   fmt.Sprintf("superschematic peer %s (%s/%s)", req.Peer.Name, req.Environment.Environment, req.Network.Name),
		Tags:          []string{tag},
		Reusable:      false,
		Ephemeral:     false,
		Preauthorized: true,
		ExpirySeconds: int(ttl.Seconds()),
	})
	if err != nil {
		return nil, fmt.Errorf("mint Tailscale join key for %s: %w", req.Peer.Name, err)
	}

	var installCmd string
	switch strings.ToLower(req.Peer.OS) {
	case "macos":
		installCmd = "brew install --cask tailscale"
	case "linux":
		installCmd = "curl -fsSL https://tailscale.com/install.sh | sh"
	case "windows":
		installCmd = "winget install Tailscale.Tailscale"
	default:
		installCmd = "Install Tailscale from https://tailscale.com/download"
	}

	sshFlag := ""
	if req.Peer.SSH {
		sshFlag = " --ssh"
	}
	joinCmd := fmt.Sprintf("tailscale up --auth-key=%s --hostname=%s%s", minted.Key, host, sshFlag)
	if strings.EqualFold(req.Peer.OS, "macos") {
		joinCmd = fmt.Sprintf("tailscale up --auth-key=%s --hostname=%s%s  # (or via /Applications/Tailscale.app/Contents/MacOS/Tailscale)", minted.Key, host, sshFlag)
	}

	var expected []string
	for _, p := range req.Peer.Ports {
		expected = append(expected, fmt.Sprintf("port %d/%s (%s)", p.Port, p.Protocol, p.Alias))
	}
	notes := []string{
		fmt.Sprintf("Single-use pre-authorized key tagged %s (expires %s).", tag, minted.ExpiresAt.UTC().Format(time.RFC3339)),
		"Keep this key private; it is printed once and never saved to disk.",
		fmt.Sprintf("Verify connectivity with: superschematic stack network status %s %s", req.Environment.Environment, req.Network.Name),
	}
	if req.Peer.SSH {
		notes = append(notes, "Tailscale SSH (--ssh) is enabled so `superschematic stack deploy` and `stack host` can manage services on this host.")
	}

	return &registry.PeerJoinResult{
		Peer:         req.Peer.Name,
		Network:      req.Network.Name,
		Tag:          tag,
		Hostname:     host,
		AuthKey:      minted.Key,
		ExpiresAt:    minted.ExpiresAt,
		InstallCmd:   installCmd,
		JoinCmd:      joinCmd,
		ExpectedPort: expected,
		Notes:        notes,
	}, nil
}

func (m peerManager) ListStatus(ctx context.Context, env *ir.ResolvedEnvironment, net *ir.ResolvedNetwork, secrets registry.SecretStore) ([]registry.PeerStatus, error) {
	creds, tailnetID, err := readTailnetCreds(ctx, env, net, secrets)
	if err != nil {
		return nil, err
	}
	devices, err := m.ext.client().ListDevices(ctx, creds, tailnetID)
	if err != nil {
		return nil, fmt.Errorf("list Tailscale devices on %s: %w", net.Name, err)
	}

	byTag := map[string][]Device{}
	for _, dev := range devices {
		for _, t := range dev.Tags {
			byTag[t] = append(byTag[t], dev)
		}
	}

	var out []registry.PeerStatus
	for _, peer := range net.Peers {
		tag := peerTag(peer.Name)
		matched := byTag[tag]
		if len(matched) == 0 {
			out = append(out, registry.PeerStatus{
				Name:     peer.Name,
				Kind:     "peer",
				Hostname: peerHostname(peer.Name),
				Tag:      tag,
				OS:       peer.OS,
				Online:   false,
			})
			continue
		}
		for _, dev := range matched {
			out = append(out, registry.PeerStatus{
				Name:      peer.Name,
				Kind:      "peer",
				Hostname:  dev.Hostname,
				Tag:       tag,
				Online:    dev.Connected,
				Addresses: dev.Addresses,
				DNSName:   dev.Name,
				OS:        dev.OS,
				LastSeen:  dev.LastSeen,
				DeviceID:  dev.ID,
			})
		}
	}

	for _, member := range net.Members {
		tag := memberTag(member)
		hostname := memberHostname(env.Stack, env.Environment, member)
		if dep := env.Deployable(member); dep != nil && dep.Host != nil && dep.Host.Host != "" {
			tag = peerTag(dep.Host.Host)
			hostname = dep.Host.Hostname
		}
		matched := byTag[tag]
		if len(matched) == 0 {
			out = append(out, registry.PeerStatus{
				Name:     member,
				Kind:     "member",
				Hostname: hostname,
				Tag:      tag,
				Online:   false,
			})
			continue
		}
		for _, dev := range matched {
			out = append(out, registry.PeerStatus{
				Name:      member,
				Kind:      "member",
				Hostname:  dev.Hostname,
				Tag:       tag,
				Online:    dev.Connected,
				Addresses: dev.Addresses,
				DNSName:   dev.Name,
				OS:        dev.OS,
				LastSeen:  dev.LastSeen,
				DeviceID:  dev.ID,
			})
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind // "member" before "peer"
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (m peerManager) RevokePeer(ctx context.Context, env *ir.ResolvedEnvironment, net *ir.ResolvedNetwork, peer *ir.ResolvedPeer, secrets registry.SecretStore, log io.Writer) (int, error) {
	creds, tailnetID, err := readTailnetCreds(ctx, env, net, secrets)
	if err != nil {
		return 0, err
	}
	devices, err := m.ext.client().ListDevices(ctx, creds, tailnetID)
	if err != nil {
		return 0, fmt.Errorf("list Tailscale devices on %s: %w", net.Name, err)
	}
	tag := peerTag(peer.Name)
	removed := 0
	for _, dev := range devices {
		if !slices.Contains(dev.Tags, tag) {
			continue
		}
		if err := m.ext.client().DeleteDevice(ctx, creds, dev.ID); err != nil {
			return removed, fmt.Errorf("delete Tailscale device %s (%s): %w", dev.Hostname, dev.ID, err)
		}
		if log != nil {
			_, _ = fmt.Fprintf(log, "removed device %s (%s) tagged %s\n", dev.Hostname, dev.ID, tag)
		}
		removed++
	}
	return removed, nil
}
