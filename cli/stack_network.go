package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

func init() {
	registerStackCommands(newStackNetworkCmd)
}

func newStackNetworkCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "network",
		Short: "Manage private overlay networks and external peers",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(
		newStackNetworkJoinCmd(a),
		newStackNetworkStatusCmd(a),
		newStackNetworkRevokeCmd(a),
	)
	return cmd
}

func newStackNetworkJoinCmd(a *app) *cobra.Command {
	var flags stackFlags
	var ttl time.Duration
	cmd := &cobra.Command{
		Use:   "join <environment> <network> <peer>",
		Short: "Mint a single-use join key and print onboarding instructions for an external peer",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			envName, netName, peerName := args[0], args[1], args[2]
			c, err := openDeployContext(cmd, a, &flags, envName, false)
			if err != nil {
				return err
			}
			defer c.close()

			net, spec, target, err := resolveNetworkPeerManager(c, netName)
			if err != nil {
				return err
			}
			peer := findPeer(net, peerName)
			if peer == nil {
				return fmt.Errorf("network %s in environment %s declares no peer %q (its peers: %s)", netName, envName, peerName, peerNameList(net))
			}

			res, err := spec.Peers.JoinPeer(cmd.Context(), registry.PeerJoinRequest{
				Environment: c.env,
				Network:     net,
				Peer:        peer,
				Secrets:     target.Secrets,
				TTL:         ttl,
				Log:         cmd.ErrOrStderr(),
			})
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "Peer %s on network %s (%s)\n", res.Peer, res.Network, net.Provider)
			if peer.Description != "" {
				_, _ = fmt.Fprintf(out, "Description: %s\n", peer.Description)
			}
			_, _ = fmt.Fprintf(out, "Tag:         %s\n", res.Tag)
			_, _ = fmt.Fprintf(out, "Hostname:    %s\n", res.Hostname)
			if !res.ExpiresAt.IsZero() {
				_, _ = fmt.Fprintf(out, "Expires:     %s\n", res.ExpiresAt.UTC().Format(time.RFC3339))
			}
			_, _ = fmt.Fprintln(out)
			if res.InstallCmd != "" {
				_, _ = fmt.Fprintf(out, "1. Install client (if not already installed):\n   %s\n\n", res.InstallCmd)
			}
			_, _ = fmt.Fprintf(out, "2. Join the network:\n   %s\n", res.JoinCmd)
			if len(res.ExpectedPort) > 0 {
				_, _ = fmt.Fprintf(out, "\n3. Ensure local service(s) are listening:\n")
				for _, p := range res.ExpectedPort {
					_, _ = fmt.Fprintf(out, "   - %s\n", p)
				}
			}
			if len(res.Notes) > 0 {
				_, _ = fmt.Fprintln(out)
				for _, note := range res.Notes {
					_, _ = fmt.Fprintln(out, note)
				}
			}
			return nil
		},
	}
	flags.register(cmd, false)
	cmd.Flags().DurationVar(&ttl, "ttl", time.Hour, "how long the single-use onboarding key remains valid")
	return cmd
}

func newStackNetworkStatusCmd(a *app) *cobra.Command {
	var flags stackFlags
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status <environment> [network]",
		Short: "Show live connectivity status of external peers and managed members",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			envName := args[0]
			filterNet := ""
			if len(args) == 2 {
				filterNet = args[1]
			}
			c, err := openDeployContext(cmd, a, &flags, envName, false)
			if err != nil {
				return err
			}
			defer c.close()

			var nets []*ir.ResolvedNetwork
			if filterNet != "" {
				n := c.env.Network(filterNet)
				if n == nil {
					return fmt.Errorf("environment %s has no enabled network %q", envName, filterNet)
				}
				nets = []*ir.ResolvedNetwork{n}
			} else {
				nets = c.env.Networks
			}
			if len(nets) == 0 {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "environment %s has no private networks\n", envName)
				return nil
			}

			type netReport struct {
				Network  string                `json:"network"`
				Provider string                `json:"provider"`
				Nodes    []registry.PeerStatus `json:"nodes"`
			}
			var reports []netReport
			for _, n := range nets {
				_, spec, target, err := resolveNetworkPeerManager(c, n.Name)
				if err != nil {
					return err
				}
				nodes, err := spec.Peers.ListStatus(cmd.Context(), c.env, n, target.Secrets)
				if err != nil {
					return err
				}
				reports = append(reports, netReport{Network: n.Name, Provider: n.Provider, Nodes: nodes})
			}

			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(reports)
			}

			out := cmd.OutOrStdout()
			for i, rep := range reports {
				if i > 0 {
					_, _ = fmt.Fprintln(out)
				}
				_, _ = fmt.Fprintf(out, "Network %s (%s)\n", rep.Network, rep.Provider)
				tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
				_, _ = fmt.Fprintln(tw, "KIND\tNAME\tSTATUS\tTAG\tADDRESS\tDNS\tLAST SEEN")
				for _, node := range rep.Nodes {
					status := "offline"
					if node.Online {
						status = "online"
					}
					addr := "-"
					if len(node.Addresses) > 0 {
						addr = node.Addresses[0]
					}
					dns := node.DNSName
					if dns == "" {
						dns = "-"
					}
					seen := "-"
					if !node.LastSeen.IsZero() {
						seen = node.LastSeen.UTC().Format(time.RFC3339)
					}
					_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", node.Kind, node.Name, status, node.Tag, addr, dns, seen)
				}
				_ = tw.Flush()
			}
			return nil
		},
	}
	flags.register(cmd, false)
	cmd.Flags().BoolVar(&asJSON, "json", false, "output status as JSON")
	return cmd
}

func newStackNetworkRevokeCmd(a *app) *cobra.Command {
	var flags stackFlags
	cmd := &cobra.Command{
		Use:   "revoke <environment> <network> <peer>",
		Short: "Remove an external peer's registered device(s) from a private network",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			envName, netName, peerName := args[0], args[1], args[2]
			c, err := openDeployContext(cmd, a, &flags, envName, false)
			if err != nil {
				return err
			}
			defer c.close()

			net, spec, target, err := resolveNetworkPeerManager(c, netName)
			if err != nil {
				return err
			}
			peer := findPeer(net, peerName)
			if peer == nil {
				return fmt.Errorf("network %s in environment %s declares no peer %q (its peers: %s)", netName, envName, peerName, peerNameList(net))
			}

			removed, err := spec.Peers.RevokePeer(cmd.Context(), c.env, net, peer, target.Secrets, cmd.OutOrStdout())
			if err != nil {
				return err
			}
			if removed == 0 {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "no registered devices found for peer %s on network %s\n", peerName, netName)
			} else {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "revoked %d device(s) for peer %s on network %s\n", removed, peerName, netName)
			}
			return nil
		},
	}
	flags.register(cmd, false)
	return cmd
}

func resolveNetworkPeerManager(c *deployContext, netName string) (*ir.ResolvedNetwork, registry.NetworkPlatformSpec, registry.TargetSpec, error) {
	net := c.env.Network(netName)
	if net == nil {
		var known []string
		for _, n := range c.env.Networks {
			known = append(known, n.Name)
		}
		if len(known) == 0 {
			return nil, registry.NetworkPlatformSpec{}, registry.TargetSpec{}, fmt.Errorf("environment %s has no private networks", c.env.Environment)
		}
		return nil, registry.NetworkPlatformSpec{}, registry.TargetSpec{}, fmt.Errorf("environment %s has no enabled network %q (its networks: %s)", c.env.Environment, netName, strings.Join(known, ", "))
	}
	spec, ok := c.reg.NetworkPlatform(net.Provider)
	if !ok {
		return nil, registry.NetworkPlatformSpec{}, registry.TargetSpec{}, fmt.Errorf("network %s uses provider %s, which this binary does not link", netName, net.Provider)
	}
	if spec.Peers == nil {
		return nil, registry.NetworkPlatformSpec{}, registry.TargetSpec{}, fmt.Errorf("network provider %s does not manage external peers", net.Provider)
	}
	target, ok := c.reg.Target(c.env.Target)
	if !ok {
		return nil, registry.NetworkPlatformSpec{}, registry.TargetSpec{}, fmt.Errorf("environment %s has target %s, which this binary does not link", c.env.Environment, c.env.Target)
	}
	return net, spec, target, nil
}

func findPeer(net *ir.ResolvedNetwork, name string) *ir.ResolvedPeer {
	for _, p := range net.Peers {
		if p.Name == name {
			return p
		}
	}
	return nil
}

func peerNameList(net *ir.ResolvedNetwork) string {
	if len(net.Peers) == 0 {
		return "none"
	}
	names := make([]string, len(net.Peers))
	for i, p := range net.Peers {
		names[i] = p.Name
	}
	return strings.Join(names, ", ")
}
