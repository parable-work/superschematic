package tailscale

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

type aclDocument struct {
	TagOwners map[string][]string `json:"tagOwners"`
	Grants    []aclGrant          `json:"grants"`
}

type aclGrant struct {
	Src []string `json:"src"`
	Dst []string `json:"dst"`
	IP  []string `json:"ip"`
}

// memberTag returns the Tailscale tag for a managed member deployable.
func memberTag(deployable string) string {
	return "tag:ss-" + slug(deployable)
}

// peerTag returns the Tailscale tag for an external peer.
func peerTag(peer string) string {
	return "tag:peer-" + slug(peer)
}

// peerHostname returns the MagicDNS hostname for an external peer.
func peerHostname(peer string) string {
	return slug(peer)
}

// memberHostname returns the MagicDNS hostname for a managed member workload.
func memberHostname(stackName, envName, deployable string) string {
	return slug(stackName + "-" + envName + "-" + deployable)
}

// BuildACL synthesizes a deterministic, least-privilege Tailscale ACL policy
// JSON from the network's declared members, external peers, ports, and inbound
// calls. Everything not explicitly permitted is default-denied.
func BuildACL(ctx registry.NetworkContext) (string, error) {
	tagOwners := map[string][]string{}
	for _, member := range ctx.Network.Members {
		tagOwners[memberTag(member)] = []string{"autogroup:admin"}
	}
	for _, peer := range ctx.Network.Peers {
		tagOwners[peerTag(peer.Name)] = []string{"autogroup:admin"}
	}

	grants := []aclGrant{}
	// Egress grants: each member may reach declared ports of every peer on this network.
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
		portsByPeer := map[string][]int{}
		for _, fwd := range att.Forwards {
			if !slices.Contains(portsByPeer[fwd.Peer], fwd.RemotePort) {
				portsByPeer[fwd.Peer] = append(portsByPeer[fwd.Peer], fwd.RemotePort)
			}
		}
		for _, peerName := range slices.Sorted(maps.Keys(portsByPeer)) {
			ports := portsByPeer[peerName]
			sort.Ints(ports)
			ips := make([]string, len(ports))
			for i, p := range ports {
				ips[i] = fmt.Sprintf("tcp:%d", p)
			}
			grants = append(grants, aclGrant{
				Src: []string{memberTag(member.Name)},
				Dst: []string{peerTag(peerName)},
				IP:  ips,
			})
		}

		// Inbound grants: peers declaring `calls` to this member may reach its inbound listener.
		if att.Inbound != nil && len(att.Inbound.FromPeers) > 0 {
			srcs := make([]string, len(att.Inbound.FromPeers))
			for i, p := range att.Inbound.FromPeers {
				srcs[i] = peerTag(p)
			}
			sort.Strings(srcs)
			grants = append(grants, aclGrant{
				Src: srcs,
				Dst: []string{memberTag(member.Name)},
				IP:  []string{"tcp:80", "tcp:443"},
			})
		}
	}

	doc := aclDocument{
		TagOwners: tagOwners,
		Grants:    grants,
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data) + "\n", nil
}

// slug converts an identifier into a DNS/tag-safe lowercase hyphenated slug.
func slug(name string) string {
	var b strings.Builder
	prevHyphen := false
	for i, r := range name {
		switch {
		case r >= 'A' && r <= 'Z':
			if i > 0 && !prevHyphen {
				prev := rune(name[i-1])
				if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') {
					b.WriteByte('-')
				}
			}
			b.WriteRune(r - 'A' + 'a')
			prevHyphen = false
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevHyphen = false
		default:
			if !prevHyphen && b.Len() > 0 {
				b.WriteByte('-')
				prevHyphen = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// configKey converts an identifier into a valid lowercase underscore config key.
func configKey(name string) string {
	return strings.ReplaceAll(slug(name), "-", "_")
}

// envKey converts an identifier into an uppercase underscore env variable fragment.
func envKey(name string) string {
	return strings.ToUpper(configKey(name))
}
