package stack

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// effectiveNetwork is one `@network` placement merged over the environment
// chain, root first.
type effectiveNetwork struct {
	of       string
	provider string
	enabled  bool
	values   map[string]any
	from     string
}

// resolvedNetwork is one enabled `@network` during resolution and lowering.
type resolvedNetwork struct {
	decl    *ir.Network
	spec    registry.NetworkPlatformSpec
	res     *ir.ResolvedNetwork
	members []*deployable
}

// resolveNetworks validates every declared `@network` and every environment
// `networks` placement, verifies hosting-model compatibility between each
// member's compute platform and the network provider, checks the serverless
// inbound minInstances guardrail, and assigns deterministic localhost forward
// and health ports.
func (r *resolver) resolveNetworks() {
	r.networks = map[string]*resolvedNetwork{}
	r.disabledNetworks = map[string]bool{}

	declared := map[string]*ir.Network{}
	for _, net := range r.stack.Networks {
		if net == nil {
			continue
		}
		if !namePattern.MatchString(net.Name) {
			r.fail(CodeInvalidStack, "network name %q must be letters, digits, hyphens and underscores", net.Name)
			continue
		}
		if _, dup := declared[net.Name]; dup {
			r.fail(CodeInvalidStack, "stack %s declares network %s twice", r.stack.Name, net.Name)
			continue
		}
		declared[net.Name] = net
	}

	// Track per-deployable port allocation across all enabled networks in
	// deterministic network name order. Stored on r so private EdgeHTTP routes
	// continue the sequence cleanly without collisions.
	r.nextForwardPort = map[string]int{}
	nextHealthPort := map[string]int{}
	allocHealth := func(deployable string) int {
		p := nextHealthPort[deployable]
		if p == 0 {
			p = 19000
		}
		nextHealthPort[deployable] = p + 1
		return p
	}

	for _, netName := range slices.Sorted(maps.Keys(r.env.networks)) {
		en := r.env.networks[netName]
		decl, ok := declared[netName]
		if !ok {
			r.fail(CodeInvalidStack, "environment %s places network %s, which stack %s does not declare", en.from, netName, r.stack.Name)
			continue
		}
		if !en.enabled {
			r.disabledNetworks[netName] = true
			continue
		}
		if en.provider == "" {
			r.fail(CodeInvalidStack, "environment %s enables network %s without naming a provider", en.from, netName)
			continue
		}
		spec, ok := r.reg.NetworkPlatform(en.provider)
		if !ok {
			r.fail(CodeUnknownPlatform, "environment %s places network %s on %s, which is not a registered network platform (registered network platforms: %v)", en.from, netName, en.provider, r.reg.NetworkPlatforms())
			continue
		}
		if err := spec.ValidateValues(en.values); err != nil {
			r.fail(CodeInvalidValues, "environment %s: values for network %s (%s): %v", en.from, netName, spec.Name, err)
		}

		// Resolve members of this network.
		if len(decl.Members) == 0 {
			r.fail(CodeInvalidStack, "network %s has no members", netName)
			continue
		}
		seenMembers := map[string]bool{}
		var memberList []*deployable
		var memberNames []string
		for i, ref := range decl.Members {
			where := fmt.Sprintf("network %s members[%d] (%s)", netName, i, ref)
			d, ok := r.resolveDeployableRef(where, ref)
			if !ok {
				continue
			}
			if !d.res.Kind.RunsCode() {
				r.fail(CodeInvalidStack, "%s names %s %s; only deployables that run code (servers, jobs, workers, derivers, apps) may join a network", where, d.res.Kind, d.res.Name)
				continue
			}
			if seenMembers[d.res.Name] {
				r.fail(CodeInvalidStack, "network %s lists member %s twice", netName, d.res.Name)
				continue
			}
			seenMembers[d.res.Name] = true
			memberList = append(memberList, d)
			memberNames = append(memberNames, d.res.Name)
		}
		slices.SortFunc(memberList, func(a, b *deployable) int { return strings.Compare(a.res.Name, b.res.Name) })
		slices.Sort(memberNames)

		// Resolve peers and inbound calls.
		var resolvedPeers []*ir.ResolvedPeer
		inboundByMember := map[string][]string{}
		kebabPeers := map[string]string{}
		for _, peerName := range slices.Sorted(maps.Keys(decl.Peers)) {
			peer := decl.Peers[peerName]
			if peer == nil {
				continue
			}
			slug := networkSlug(peerName)
			if prev, clash := kebabPeers[slug]; clash {
				r.fail(CodeInvalidStack, "network %s peers %s and %s both map to network host name %s; rename one", netName, prev, peerName, slug)
			} else {
				kebabPeers[slug] = peerName
			}
			rp := &ir.ResolvedPeer{
				Name:        peerName,
				Description: peer.Description,
				OS:          peer.OS,
				SSH:         peer.SSH,
			}
			for _, alias := range slices.Sorted(maps.Keys(peer.Ports)) {
				port := peer.Ports[alias]
				if port == nil {
					continue
				}
				if port.Port < 1 || port.Port > 65535 {
					r.fail(CodeInvalidStack, "network %s peer %s port %s has port %d (want 1..65535)", netName, peerName, alias, port.Port)
					continue
				}
				if port.Protocol != ir.NetworkProtocolHTTP && port.Protocol != ir.NetworkProtocolHTTPS && port.Protocol != ir.NetworkProtocolTCP {
					r.fail(CodeInvalidStack, "network %s peer %s port %s has protocol %q (want http, https or tcp)", netName, peerName, alias, port.Protocol)
					continue
				}
				rp.Ports = append(rp.Ports, &ir.ResolvedPeerPort{
					Alias:    alias,
					Port:     port.Port,
					Protocol: port.Protocol,
				})
			}
			seenCalls := map[string]bool{}
			for i, ref := range peer.Calls {
				where := fmt.Sprintf("network %s peer %s calls[%d] (%s)", netName, peerName, i, ref)
				d, ok := r.resolveDeployableRef(where, ref)
				if !ok {
					continue
				}
				if d.res.Kind != ir.DeployableServer && d.res.Kind != ir.DeployableApp {
					r.fail(CodeInvalidStack, "%s names %s %s; an external peer may only call a server or an app", where, d.res.Kind, d.res.Name)
					continue
				}
				if !seenMembers[d.res.Name] {
					r.fail(CodeInvalidStack, "%s names %s %s, which is not a member of network %s; add it to members", where, d.res.Kind, d.res.Name, netName)
					continue
				}
				if !seenCalls[d.res.Name] {
					seenCalls[d.res.Name] = true
					rp.Calls = append(rp.Calls, d.res.Name)
					inboundByMember[d.res.Name] = append(inboundByMember[d.res.Name], peerName)
				}
			}
			slices.Sort(rp.Calls)
			resolvedPeers = append(resolvedPeers, rp)
		}

		rn := &resolvedNetwork{
			decl: decl,
			spec: spec,
			res: &ir.ResolvedNetwork{
				Name:     netName,
				Provider: spec.Name,
				Members:  memberNames,
				Peers:    resolvedPeers,
			},
			members: memberList,
		}
		if len(en.values) > 0 {
			rn.res.Values = deepCopy(en.values).(map[string]any)
		}
		r.networks[netName] = rn

		// Check hosting-model compatibility and construct attachments for every member.
		localPeers := localPeerHosts(en.values)
		for _, d := range memberList {
			if d.platform.Name == "" {
				continue // place() already reported a failure for this deployable
			}
			mode, ok := negotiateNetworkMode(d.platform.NetworkModes, spec.Modes)
			if !ok {
				r.fail(CodeUnrealizable, "%s %s is placed on %s, which supports no attachment mode required by network %s (provider %s needs %s); %s",
					d.res.Kind, d.res.Name, d.platform.Name, netName, spec.Name, formatModeList(spec.Modes), r.compatiblePlatformHint(d, spec.Modes, netName))
				continue
			}
			att := &ir.ResolvedNetworkAttachment{
				Network:  netName,
				Provider: spec.Name,
				Mode:     mode,
			}
			if mode == ir.NetworkModeHost {
				hostName, _ := d.settings.values["host"].(string)
				if hostName != "" {
					att.Host = hostName
				}
			}
			if mode != ir.NetworkModeLocal && mode != ir.NetworkModeHost {
				att.HealthPort = allocHealth(d.res.Name)
			}
			for _, peer := range resolvedPeers {
				for _, port := range peer.Ports {
					var localPort int
					var addr string
					switch mode {
					case ir.NetworkModeLocal:
						host := localPeers[peer.Name]
						if host == "" {
							host = "127.0.0.1"
						}
						localPort = port.Port
						addr = formatPeerAddress(port.Protocol, host, port.Port)
					case ir.NetworkModeHost:
						// A managed BYO host is directly on the overlay network and dials
						// other peers by MagicDNS hostname without a loopback forwarder.
						// When referencing a port on its own host, dial loopback directly.
						localPort = port.Port
						peerHost := networkSlug(peer.Name)
						if att.Host != "" && peer.Name == att.Host {
							peerHost = "127.0.0.1"
						}
						addr = formatPeerAddress(port.Protocol, peerHost, port.Port)
					default:
						localPort = r.allocForwardPort(d.res.Name)
						addr = formatPeerAddress(port.Protocol, "127.0.0.1", localPort)
					}
					att.Forwards = append(att.Forwards, ir.ResolvedPortForward{
						Peer:       peer.Name,
						PortAlias:  port.Alias,
						Protocol:   port.Protocol,
						LocalPort:  localPort,
						RemotePort: port.Port,
						Address:    addr,
					})
				}
			}
			if fromPeers := inboundByMember[d.res.Name]; len(fromPeers) > 0 {
				slices.Sort(fromPeers)
				if mode != ir.NetworkModeLocal && mode != ir.NetworkModeHost && !hasMinInstancesAtLeastOne(d.settings.values) {
					r.fail(CodeUnrealizable, "peer(s) %s initiate inbound connections to %s %s over network %s (mode %s), which requires minInstances >= 1 so inbound traffic is not dropped while scaled to zero; set minInstances: 1 in %s's settings",
						strings.Join(fromPeers, ", "), d.res.Kind, d.res.Name, netName, mode, d.res.Name)
					continue
				}
				att.Inbound = &ir.ResolvedInbound{
					Service:   networkSlug(r.stack.Name + "-" + r.envName() + "-" + d.res.Name),
					FromPeers: fromPeers,
				}
			}
			d.res.Networks = append(d.res.Networks, att)
		}
	}

	// Ensure every deployable's network attachments are sorted by network name.
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		if len(d.res.Networks) > 1 {
			slices.SortFunc(d.res.Networks, func(a, b *ir.ResolvedNetworkAttachment) int {
				return strings.Compare(a.Network, b.Network)
			})
		}
	}
}

// allocForwardPort allocates the next deterministic localhost forward port
// (18000+) for deployable.
func (r *resolver) allocForwardPort(deployable string) int {
	if r.nextForwardPort == nil {
		r.nextForwardPort = map[string]int{}
	}
	p := r.nextForwardPort[deployable]
	if p == 0 {
		p = 18000
	}
	r.nextForwardPort[deployable] = p + 1
	return p
}

// sharedPrivateNetwork returns the first enabled non-local private overlay
// network name (in deterministic sorted order) that both from and to are
// attached to, or "" when they share none.
func (r *resolver) sharedPrivateNetwork(from, to *deployable) string {
	toNets := map[string]ir.NetworkMode{}
	for _, att := range to.res.Networks {
		if att.Mode != ir.NetworkModeLocal {
			toNets[att.Network] = att.Mode
		}
	}
	for _, att := range from.res.Networks {
		if att.Mode == ir.NetworkModeLocal {
			continue
		}
		if _, ok := toNets[att.Network]; ok {
			return att.Network
		}
	}
	return ""
}

// registerPrivateHTTPEdge wires a private member-to-member EdgeHTTP route over
// shared network netName, allocating a deterministic localhost forward on
// sidecar/in-container callers (or direct overlay address on host callers) and
// recording inbound caller membership on the callee.
func (r *resolver) registerPrivateHTTPEdge(netName string, from, to *deployable) bool {
	var fromAtt, toAtt *ir.ResolvedNetworkAttachment
	for _, att := range from.res.Networks {
		if att.Network == netName {
			fromAtt = att
			break
		}
	}
	for _, att := range to.res.Networks {
		if att.Network == netName {
			toAtt = att
			break
		}
	}
	if fromAtt == nil || toAtt == nil {
		return false
	}

	targetHost := networkSlug(r.stack.Name + "-" + r.envName() + "-" + to.res.Name)
	targetPort := 80
	if to.platform.PrivateEndpoint != nil {
		h, p := to.platform.PrivateEndpoint(registry.PlatformContext{
			Environment: r.stackEnvironment(),
			Deployable:  cloneDeployable(to.res),
		})
		if h != "" {
			targetHost = h
		}
		if p > 0 {
			targetPort = p
		}
	}
	if toAtt.Mode != ir.NetworkModeHost && toAtt.Mode != ir.NetworkModeLocal {
		// Serverless sidecar / in-container callees must keep at least one
		// replica warm so private inbound calls over the overlay are not dropped.
		if !hasMinInstancesAtLeastOne(to.settings.values) {
			r.fail(CodeUnrealizable, "%s %s calls %s %s privately over network %s (mode %s), which requires minInstances >= 1 on %s so inbound private traffic is not dropped while scaled to zero; set minInstances: 1 in %s's settings",
				from.res.Kind, from.res.Name, to.res.Kind, to.res.Name, netName, toAtt.Mode, to.res.Name, to.res.Name)
			return false
		}
	}

	// Record inbound member access on the callee so ACLs and tsnet inbound
	// listeners permit calls from `from`.
	if toAtt.Inbound == nil {
		toAtt.Inbound = &ir.ResolvedInbound{
			Service: networkSlug(r.stack.Name + "-" + r.envName() + "-" + to.res.Name),
		}
	}
	if !slices.Contains(toAtt.Inbound.FromMembers, from.res.Name) {
		toAtt.Inbound.FromMembers = append(toAtt.Inbound.FromMembers, from.res.Name)
		slices.Sort(toAtt.Inbound.FromMembers)
	}

	// Idempotent forward allocation when one caller calls multiple APIs served
	// by the same callee deployable.
	for _, fwd := range fromAtt.Forwards {
		if fwd.Member == to.res.Name {
			return true
		}
	}

	var localPort int
	var addr string
	if fromAtt.Mode == ir.NetworkModeHost {
		localPort = targetPort
		addr = formatPeerAddress(ir.NetworkProtocolHTTP, targetHost, targetPort)
	} else {
		localPort = r.allocForwardPort(from.res.Name)
		addr = formatPeerAddress(ir.NetworkProtocolHTTP, "127.0.0.1", localPort)
	}
	fromAtt.Forwards = append(fromAtt.Forwards, ir.ResolvedPortForward{
		Member:     to.res.Name,
		TargetHost: targetHost,
		Protocol:   ir.NetworkProtocolHTTP,
		LocalPort:  localPort,
		RemotePort: targetPort,
		Address:    addr,
	})
	return true
}

// negotiateNetworkMode returns the first network mode in providerModes that
// platformModes also supports.
func negotiateNetworkMode(platformModes, providerModes []ir.NetworkMode) (ir.NetworkMode, bool) {
	for _, want := range providerModes {
		if slices.Contains(platformModes, want) {
			return want, true
		}
	}
	return "", false
}

// compatiblePlatformHint suggests compatible platforms of the same kind for an
// actionable CodeUnrealizable error message.
func (r *resolver) compatiblePlatformHint(d *deployable, providerModes []ir.NetworkMode, netName string) string {
	var sameProvider, otherProvider []string
	for _, pname := range r.reg.Platforms() {
		p, ok := r.reg.Platform(pname)
		if !ok || p.Kind != d.res.Kind {
			continue
		}
		if _, compat := negotiateNetworkMode(p.NetworkModes, providerModes); !compat {
			continue
		}
		if p.Provider == d.platform.Provider {
			sameProvider = append(sameProvider, p.Name)
		} else {
			otherProvider = append(otherProvider, p.Name)
		}
	}
	candidates := sameProvider
	if len(candidates) == 0 {
		candidates = otherProvider
	}
	if len(candidates) == 0 {
		return fmt.Sprintf("remove %s from network %s or use a different network provider", d.res.Name, netName)
	}
	return fmt.Sprintf("place %s on %s, or remove it from network %s", d.res.Name, strings.Join(candidates, " or "), netName)
}

func formatModeList(modes []ir.NetworkMode) string {
	names := make([]string, len(modes))
	for i, m := range modes {
		names[i] = string(m)
	}
	if len(names) == 1 {
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}

func formatPeerAddress(protocol, host string, port int) string {
	switch protocol {
	case ir.NetworkProtocolHTTP:
		return fmt.Sprintf("http://%s:%d", host, port)
	case ir.NetworkProtocolHTTPS:
		return fmt.Sprintf("https://%s:%d", host, port)
	default:
		return fmt.Sprintf("%s:%d", host, port)
	}
}

func localPeerHosts(values map[string]any) map[string]string {
	out := map[string]string{}
	peers, ok := values["peers"].(map[string]any)
	if !ok {
		return out
	}
	for k, v := range peers {
		if s, ok := v.(string); ok && s != "" {
			out[k] = s
		}
	}
	return out
}

func hasMinInstancesAtLeastOne(values map[string]any) bool {
	if values == nil {
		return false
	}
	switch v := values["minInstances"].(type) {
	case int:
		return v >= 1
	case int64:
		return v >= 1
	case float64:
		return v >= 1
	}
	return false
}

// networkSlug converts an identifier (CamelCase, snake_case, or kebab-case) to
// a lowercase DNS-safe slug (e.g., "macMini" -> "mac-mini").
func networkSlug(name string) string {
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

// resolvePeerBinding resolves `{ peer: { network, peer, port } }` on deployable d.
func (r *resolver) resolvePeerBinding(d *deployable, f *field, ref *ir.PeerRef, fail func(Code, string, ...any)) *ir.Binding {
	from := d.settings.envFrom[f.name]
	if ref.Network == "" || ref.Peer == "" || ref.Port == "" {
		fail(CodeInvalidSettings, "environment %s binds %s on %s %s to an incomplete peer reference; set network, peer and port", from, f.name, d.res.Kind, d.res.Name)
		return nil
	}
	if r.disabledNetworks[ref.Network] {
		fail(CodeInvalidSettings, "environment %s binds %s on %s %s to peer %s.%s on network %s, which is disabled in environment %s; override %s in %s's settings", from, f.name, d.res.Kind, d.res.Name, ref.Peer, ref.Port, ref.Network, r.envName(), f.name, r.envName())
		return nil
	}
	rn, ok := r.networks[ref.Network]
	if !ok {
		if r.stack.Network(ref.Network) == nil {
			fail(CodeInvalidStack, "environment %s binds %s on %s %s to network %s, which stack %s does not declare", from, f.name, d.res.Kind, d.res.Name, ref.Network, r.stack.Name)
		} else {
			fail(CodeInvalidSettings, "environment %s binds %s on %s %s to peer %s.%s on network %s, which is not enabled in environment %s; place %s in @environment's networks", from, f.name, d.res.Kind, d.res.Name, ref.Peer, ref.Port, ref.Network, r.envName(), ref.Network)
		}
		return nil
	}
	var att *ir.ResolvedNetworkAttachment
	for _, a := range d.res.Networks {
		if a.Network == ref.Network {
			att = a
			break
		}
	}
	if att == nil {
		fail(CodeInvalidSettings, "environment %s binds %s on %s %s to peer %s.%s on network %s, but %s %s is not a member of %s; add it to @network's members", from, f.name, d.res.Kind, d.res.Name, ref.Peer, ref.Port, ref.Network, d.res.Kind, d.res.Name, ref.Network)
		return nil
	}
	peerFound := false
	for _, p := range rn.res.Peers {
		if p.Name == ref.Peer {
			peerFound = true
			break
		}
	}
	if !peerFound {
		fail(CodeInvalidSettings, "environment %s binds %s on %s %s to peer %s of network %s, which declares no such peer", from, f.name, d.res.Kind, d.res.Name, ref.Peer, ref.Network)
		return nil
	}
	for _, fwd := range att.Forwards {
		if fwd.Peer == ref.Peer && fwd.PortAlias == ref.Port {
			return &ir.Binding{
				Field:  f.name,
				Source: ir.BindingPeer,
				Value:  fwd.Address,
				Peer: &ir.PeerRef{
					Network: ref.Network,
					Peer:    ref.Peer,
					Port:    ref.Port,
				},
			}
		}
	}
	fail(CodeInvalidSettings, "environment %s binds %s on %s %s to port %s of peer %s on network %s, which declares no such port", from, f.name, d.res.Kind, d.res.Name, ref.Port, ref.Peer, ref.Network)
	return nil
}

// lowerNetworks lowers every enabled network platform BEFORE compute platforms
// run, attaching each member's NetworkRuntimeSpec so compute platforms can
// inject sidecars or in-container wrappers.
func (r *resolver) lowerNetworks(out *ir.ResolvedEnvironment) {
	if len(r.networks) == 0 {
		return
	}
	usedSecrets := map[string]string{}
	usedEnvs := map[string]string{}
	usedConfigs := map[string]string{}

	for _, netName := range slices.Sorted(maps.Keys(r.networks)) {
		rn := r.networks[netName]
		members := make([]ir.ResolvedDeployable, len(rn.members))
		memberSet := map[string]*deployable{}
		identities := map[string]*registry.OIDCIdentity{}
		stackEnv := r.stackEnvironment()
		for i, m := range rn.members {
			cloned := cloneDeployable(m.res)
			members[i] = cloned
			memberSet[m.res.Name] = m
			if m.platform.WorkloadIdentity != nil {
				if ident := m.platform.WorkloadIdentity(registry.PlatformContext{
					Environment: stackEnv,
					Deployable:  cloned,
				}); ident != nil {
					copied := *ident
					identities[m.res.Name] = &copied
				}
			}
		}
		netCopy := cloneResolvedNetwork(rn.res)
		ctx := registry.NetworkContext{
			Environment:      stackEnv,
			Network:          netCopy,
			Members:          members,
			MemberIdentities: identities,
		}
		if rn.spec.Credentials != nil {
			rn.res.Credentials = r.networkCredentials(netName, rn.spec.Name, rn.spec.Credentials(ctx), usedSecrets, usedEnvs, usedConfigs)
		}
		lowered, err := rn.spec.Lower(ctx)
		var unrealizable *registry.UnrealizableError
		switch {
		case errors.As(err, &unrealizable):
			r.fail(CodeUnrealizable, "network %s (%s): %v", netName, rn.spec.Name, err)
			continue
		case err != nil:
			r.fail(CodeLowering, "network platform %s lowering %s: %v", rn.spec.Name, netName, err)
			continue
		}
		r.produce("network:"+netName, ir.PhaseInfrastructure, lowered.Resources)
		for _, memberName := range slices.Sorted(maps.Keys(lowered.MemberRuntimes)) {
			spec := lowered.MemberRuntimes[memberName]
			if spec == nil {
				continue
			}
			d, ok := memberSet[memberName]
			if !ok {
				r.fail(CodeLowering, "network platform %s returned a runtime spec for %s, which is not a member of network %s", rn.spec.Name, memberName, netName)
				continue
			}
			rt := &ir.NetworkRuntimeSpec{Image: spec.Image}
			if len(spec.Env) > 0 {
				where := fmt.Sprintf("network platform %s runtime env of %s on %s", rn.spec.Name, memberName, netName)
				norm := r.normalize(where, spec.Env)
				if m, ok := norm.(map[string]any); ok {
					r.checkParameters(where, m)
					rt.Env = m
				}
			}
			for _, sec := range spec.Secrets {
				if sec.Env == "" {
					r.fail(CodeLowering, "network platform %s returned a runtime secret with no env var name for %s on %s", rn.spec.Name, memberName, netName)
					continue
				}
				where := fmt.Sprintf("network platform %s runtime secret %s of %s on %s", rn.spec.Name, sec.Env, memberName, netName)
				norm := r.normalize(where, sec.Value)
				if _, literal := norm.(string); literal {
					r.fail(CodeLowering, "%s is a literal string; a runtime secret must reference a resource output so environment.json never holds a secret", where)
					continue
				}
				r.checkParameters(where, norm)
				rt.Secrets = append(rt.Secrets, ir.NetworkSecretRef{Env: sec.Env, Value: norm})
			}
			for _, att := range d.res.Networks {
				if att.Network == netName {
					att.Runtime = rt
					break
				}
			}
		}
		out.Networks = append(out.Networks, rn.res)
	}
}

func (r *resolver) networkCredentials(netName, platform string, creds []ir.PlatformCredential, usedSecrets, usedEnvs, usedConfigs map[string]string) []*ir.PlatformCredential {
	var out []*ir.PlatformCredential
	for _, c := range creds {
		switch {
		case c.Secret == "":
			r.fail(CodeLowering, "network platform %s (%s) names a credential with no secret", platform, netName)
		case !envVarPattern.MatchString(c.Env):
			r.fail(CodeLowering, "network platform %s (%s) reads secret %s from environment variable %q, which is not a variable name", platform, netName, c.Secret, c.Env)
		case c.Config != "" && !parameterPattern.MatchString(c.Config):
			r.fail(CodeLowering, "network platform %s (%s) binds secret %s to config key %q, which is not a valid config key", platform, netName, c.Secret, c.Config)
		case usedSecrets[c.Secret] != "":
			r.fail(CodeLowering, "network platform %s (%s) names secret %s, which %s already uses", platform, netName, c.Secret, usedSecrets[c.Secret])
		case usedEnvs[c.Env] != "":
			r.fail(CodeLowering, "network platform %s (%s) uses environment variable %s, which %s already uses", platform, netName, c.Env, usedEnvs[c.Env])
		case c.Config != "" && usedConfigs[c.Config] != "":
			r.fail(CodeLowering, "network platform %s (%s) uses config key %s, which %s already uses", platform, netName, c.Config, usedConfigs[c.Config])
		default:
			usedSecrets[c.Secret] = netName
			usedEnvs[c.Env] = netName
			if c.Config != "" {
				usedConfigs[c.Config] = netName
			}
			copied := c
			out = append(out, &copied)
		}
	}
	return out
}

func cloneResolvedNetwork(n *ir.ResolvedNetwork) ir.ResolvedNetwork {
	c := *n
	if n.Values != nil {
		c.Values = deepCopy(n.Values).(map[string]any)
	}
	c.Members = slices.Clone(n.Members)
	if n.Peers != nil {
		c.Peers = make([]*ir.ResolvedPeer, len(n.Peers))
		for i, p := range n.Peers {
			cp := *p
			cp.Calls = slices.Clone(p.Calls)
			if p.Ports != nil {
				cp.Ports = make([]*ir.ResolvedPeerPort, len(p.Ports))
				for j, port := range p.Ports {
					cport := *port
					cp.Ports[j] = &cport
				}
			}
			c.Peers[i] = &cp
		}
	}
	if n.Credentials != nil {
		c.Credentials = make([]*ir.PlatformCredential, len(n.Credentials))
		for i, cred := range n.Credentials {
			cc := *cred
			c.Credentials[i] = &cc
		}
	}
	return c
}
