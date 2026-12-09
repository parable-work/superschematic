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
	SSH       []aclSSH            `json:"ssh,omitempty"`
}

type aclGrant struct {
	Src []string `json:"src"`
	Dst []string `json:"dst"`
	IP  []string `json:"ip"`
}

type aclSSH struct {
	Action string   `json:"action"`
	Src    []string `json:"src"`
	Dst    []string `json:"dst"`
	Users  []string `json:"users"`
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
// JSON from the network's declared members, external peers, ports, inbound
// calls, private member-to-member edges, and SSH-enabled BYO hosts.
// Everything not explicitly permitted is default-denied.
func BuildACL(ctx registry.NetworkContext) (string, error) {
	// Resolve each member's effective Tailscale tag. A managed BYO host
	// deployable (NetworkModeHost) runs on its onboarded peer host and inherits
	// `tag:peer-<host>` rather than minting a separate member tag.
	memberAtt := map[string]*ir.ResolvedNetworkAttachment{}
	memberByName := map[string]ir.ResolvedDeployable{}
	tagOfMember := map[string]string{}
	hostMembers := map[string]bool{}
	sshUsersByPeer := map[string][]string{}

	for _, member := range ctx.Members {
		memberByName[member.Name] = member
		for _, a := range member.Networks {
			if a.Network == ctx.Network.Name {
				memberAtt[member.Name] = a
				if a.Mode == ir.NetworkModeHost && a.Host != "" {
					tagOfMember[member.Name] = peerTag(a.Host)
					hostMembers[member.Name] = true
					user := hostSettingString(member.Settings, "user")
					if user == "" {
						user = defaultHostUser
					}
					if !slices.Contains(sshUsersByPeer[a.Host], user) {
						sshUsersByPeer[a.Host] = append(sshUsersByPeer[a.Host], user)
					}
				} else {
					tagOfMember[member.Name] = memberTag(member.Name)
				}
				break
			}
		}
	}

	tagOwners := map[string][]string{}
	for _, member := range ctx.Network.Members {
		if hostMembers[member] {
			continue
		}
		tagOwners[memberTag(member)] = []string{"autogroup:admin"}
	}
	for _, peer := range ctx.Network.Peers {
		tagOwners[peerTag(peer.Name)] = []string{"autogroup:admin"}
	}

	type pair struct {
		src string
		dst string
	}
	portsByPair := map[pair][]int{}
	addGrant := func(src, dst string, ports ...int) {
		if src == "" || dst == "" || src == dst {
			return
		}
		k := pair{src: src, dst: dst}
		for _, p := range ports {
			if p > 0 && !slices.Contains(portsByPair[k], p) {
				portsByPair[k] = append(portsByPair[k], p)
			}
		}
	}

	// Egress grants: each member may reach declared peer ports and private
	// member-to-member HTTP callees on this network.
	for _, member := range ctx.Members {
		att := memberAtt[member.Name]
		if att == nil {
			continue
		}
		srcTag := tagOfMember[member.Name]
		for _, fwd := range att.Forwards {
			switch {
			case fwd.Peer != "":
				addGrant(srcTag, peerTag(fwd.Peer), fwd.RemotePort)
			case fwd.Member != "":
				dstTag := tagOfMember[fwd.Member]
				if dstTag == "" {
					dstTag = memberTag(fwd.Member)
				}
				addGrant(srcTag, dstTag, fwd.RemotePort)
			}
		}

		// Inbound grants: unmanaged external peers declaring `calls` to this
		// member may reach its inbound listener.
		if att.Inbound != nil && len(att.Inbound.FromPeers) > 0 {
			inboundPorts := []int{80, 443}
			if att.Mode == ir.NetworkModeHost {
				inboundPorts = []int{hostPortFromSettings(member.Settings)}
				if hostSettingBool(member.Settings, "tailscaleServe") {
					inboundPorts = append(inboundPorts, 443)
				}
			}
			for _, p := range att.Inbound.FromPeers {
				addGrant(peerTag(p), srcTag, inboundPorts...)
			}
		}
	}

	// Multi-host workerd mesh cluster grants: peers sharing the same
	// workerd.clusterBucket on this Tailscale network may communicate strictly
	// on their configured workerd cluster RPC port.
	type clusterPeer struct {
		tag  string
		port int
	}
	clustersByBucket := map[string][]clusterPeer{}
	for _, member := range ctx.Members {
		if member.Host == nil || member.Host.Runtime != HostRuntimeWorkerd || member.Host.Workerd == nil || member.Host.Workerd.ClusterBucket == "" {
			continue
		}
		if memberAtt[member.Name] == nil {
			continue
		}
		cp := member.Host.Workerd.ClusterPort
		if cp <= 0 {
			cp = defaultWorkerdClusterPort
		}
		clustersByBucket[member.Host.Workerd.ClusterBucket] = append(clustersByBucket[member.Host.Workerd.ClusterBucket], clusterPeer{
			tag:  tagOfMember[member.Name],
			port: cp,
		})
	}
	for _, bucket := range slices.Sorted(maps.Keys(clustersByBucket)) {
		peers := clustersByBucket[bucket]
		for _, a := range peers {
			for _, b := range peers {
				if a.tag != b.tag {
					addGrant(a.tag, b.tag, b.port)
				}
			}
		}
	}

	// Group grants deterministically. Merge identical (dst, ports) sets that share
	// multiple peer sources only when emitted from inbound peer lists, or emit
	// one clean sorted grant per (src, dst) pair.
	pairs := make([]pair, 0, len(portsByPair))
	for k := range portsByPair {
		pairs = append(pairs, k)
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].src != pairs[j].src {
			return pairs[i].src < pairs[j].src
		}
		return pairs[i].dst < pairs[j].dst
	})

	grants := make([]aclGrant, 0, len(pairs))
	for _, k := range pairs {
		ports := portsByPair[k]
		sort.Ints(ports)
		ips := make([]string, len(ports))
		for i, p := range ports {
			ips[i] = fmt.Sprintf("tcp:%d", p)
		}
		grants = append(grants, aclGrant{
			Src: []string{k.src},
			Dst: []string{k.dst},
			IP:  ips,
		})
	}

	// Tailscale SSH rules for peers explicitly opting into `ssh: true`.
	var sshRules []aclSSH
	for _, peer := range ctx.Network.Peers {
		if !peer.SSH {
			continue
		}
		users := append([]string{"autogroup:nonroot"}, sshUsersByPeer[peer.Name]...)
		if len(sshUsersByPeer[peer.Name]) == 0 {
			users = append(users, defaultHostUser)
		}
		sort.Strings(users)
		users = slices.Compact(users)
		sshRules = append(sshRules, aclSSH{
			Action: "accept",
			Src:    []string{"autogroup:admin"},
			Dst:    []string{peerTag(peer.Name)},
			Users:  users,
		})
	}

	doc := aclDocument{
		TagOwners: tagOwners,
		Grants:    grants,
		SSH:       sshRules,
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
