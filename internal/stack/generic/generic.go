// Package generic is the core's generic connector (docs/stack-model.md,
// section 6.2, D63): the connector of an http or a site edge between two
// platforms of different providers that no connector names, such as a
// Cloud Run server calling a server on Cloudflare Workers, or a site in a
// Cloud Storage bucket whose browser calls a server on another cloud.
// Registry.Connector falls back to it; a connector that names both
// platforms always wins.
//
// It reaches the callee at its public address (PlatformSpec.PublicAddressOf,
// D55), so the callee must be exposed, which resolution checks
// (`cross-provider-unexposed`). An http edge authenticates with a key pair
// generated for the edge, a node of the Pulumi `tls` provider's
// PrivateKey with the Ed25519 algorithm: the caller signs a short-lived
// token with its private key, which its platform keeps in its secret store
// (ir.DerivedVariable.Secret), and the callee's ServiceAuthenticator
// verifies it against the public key in its callers field (section 9.2,
// D37). No long-lived cloud credential, such as a service account key,
// crosses to the other provider. A site edge carries no credential: the
// browser carries its end user's.
//
// The key comes out of the provider as PEM, the private key as PKCS#8 and
// the public key as SubjectPublicKeyInfo, which the HTTP runtimes' signed
// token source and verifier read beside a JWK, computing the key's kid as
// its RFC 7638 thumbprint.
//
// Each edge has two key slots, a and b (section 9.2, KeySlots). Each slot's
// key is replaced every RotationDays by a Rotating node of the Pulumi
// `time` provider, the two offset by half of that: the callee accepts both
// public keys, and the caller signs with the younger private key, the
// slot that rotates later. Callees deploy first, so a callee holds a new
// key before any caller signs with it.
package generic

import (
	"encoding/json"
	"errors"
	"maps"

	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/stack/generic/schemas"
	"github.com/parable-work/superschematic/internal/stack/generic/timeschemas"
	ir "github.com/parable-work/superschematic/ir"
)

// The names the core registers.
const (
	// HTTPConnector serves an http edge between platforms of two
	// providers; SiteConnector a site edge; NetworkHTTPConnector an http edge
	// routed privately over a shared overlay network.
	HTTPConnector        = "generic.http"
	SiteConnector        = "generic.site"
	NetworkHTTPConnector = "network.http"
)

// The key node of an http edge.
const (
	// Package is the Pulumi package of the key node's type, whose plugin
	// version a distribution pins for the provisioner (ProviderVersion).
	Package = "tls"

	// ProviderVersion is the pulumi-tls release the key node's type is
	// pinned at (schemas/pulumi-tls.json). A distribution passes it to the
	// pulumi provisioner beside each target's, so what resolution
	// validated is what applies.
	ProviderVersion = "5.6.2"

	// TypeKeyPair is the key node's type: a private key the provider
	// generates and keeps in the provisioner's state, which no file and no
	// environment.json holds.
	TypeKeyPair = "tls:index/privateKey:PrivateKey"

	// KeyAlgorithm is the key node's algorithm.
	KeyAlgorithm = "ED25519"

	// PrivateKeyOutput is the key node's output that holds the private
	// key, as the PEM of its PKCS#8 encoding (RFC 8410). The provider marks
	// it secret.
	PrivateKeyOutput = "privateKeyPemPkcs8"

	// PublicKeyOutput is the key node's output that holds the public key,
	// as the PEM of its SubjectPublicKeyInfo (RFC 8410).
	PublicKeyOutput = "publicKeyPem"

	// SignedTokenLifetime is the longest, in seconds, a token the caller
	// signs may live: 5 minutes, as the HTTP runtimes' signed-token
	// sources sign them.
	SignedTokenLifetime = 300
)

// The rotation of an http edge's keys (section 9.2): a Rotating node of the
// Pulumi `time` provider per key slot.
const (
	// RotationPackage is the Pulumi package of the rotation node's type,
	// whose plugin version a distribution pins for the provisioner
	// (RotationProviderVersion), and whose plugin it downloads from
	// RotationPluginDownloadURL.
	RotationPackage = "time"

	// RotationProviderVersion is the pulumi-time release the rotation
	// node's type is pinned at (timeschemas/pulumi-time.json).
	RotationProviderVersion = "0.1.1"

	// RotationPluginDownloadURL is where the Pulumi CLI downloads the time
	// provider's plugin: pulumi-time is released from pulumiverse, not from
	// the Pulumi plugin server.
	RotationPluginDownloadURL = "github://api.github.com/pulumiverse"

	// TypeRotating is the rotation node's type: a timestamp the provider
	// recreates once its rotation time has passed, which it notices when
	// it reads the node (ir.Resource.Expires).
	TypeRotating = "time:index/rotating:Rotating"

	// RotationOutput is the rotation node's output that holds when it
	// rotates, an RFC 3339 UTC timestamp: what replaces the slot's key
	// node (ir.Resource.ReplacedBy), and the slot's rotates member.
	RotationOutput = "rotationRfc3339"

	// RotationDays is how often each key slot is replaced. The two slots
	// are offset by half of it.
	RotationDays = 180
)

// The two key slots of an edge.
const (
	SlotA = "a"
	SlotB = "b"
)

// KeySlots are the nodes and the derived members of an http edge's two
// rotating key slots, a and b (section 9.2), whose signed tokens use an
// Ed25519 key of the Pulumi `tls` provider:
//
//   - per slot, a Rotating node, `<key>.<slot>.rotation`, and a key node,
//     `<key>.<slot>`, which the Rotating node's rotationRfc3339 replaces
//     (ir.Resource.ReplacedBy), where key is KeyPairID's;
//   - a's Rotating node rotates every RotationDays from when it is made;
//   - b's first rotation is half a period after a's, its base timestamp
//     being a's rotation time and its period half of RotationDays. It
//     keeps that base when a rotates (ir.Resource.IgnoreChanges), so it
//     is recreated only when its own time passes, with the base a's
//     rotation time then holds: from then on each slot rotates every
//     RotationDays, half a period after the other;
//   - the caller's credential holds both private keys, each with the time
//     its slot rotates, and signs with the slot that rotates later, the
//     younger key;
//   - the callee accepts both public keys.
//
// A stack that deploys less often than every half period may find both
// slots expired in one deploy, which replaces both keys: calls fail
// between the callee's rollout and the caller's, as the caller still
// signs with an old key.
type KeySlots struct {
	// Resources are the four nodes: each slot's Rotating node and key.
	Resources []*ir.Resource

	// Credential is the caller's signed-token credential's slots.
	Credential *ir.ServiceCredentialSlots

	// Public are the callee's keys: a's, then b's.
	Public []ir.ServiceAuthKey
}

// NewKeySlots returns the key slots of the http edges from caller to
// callee, which two edges from one caller to two APIs of one callee share.
func NewKeySlots(caller, callee string) KeySlots {
	key := KeyPairID(caller, callee)
	var out KeySlots
	slot := func(name string, rotation map[string]any, ignore []string) ir.ServiceCredentialSlot {
		id := KeySlotID(key, name)
		rotationID := RotationID(key, name)
		rotates := ir.Output{Resource: rotationID, Name: RotationOutput}
		out.Resources = append(out.Resources,
			&ir.Resource{
				ID:            rotationID,
				Type:          TypeRotating,
				Properties:    rotation,
				IgnoreChanges: ignore,
				Expires:       true,
				Phase:         ir.PhaseInfrastructure,
			},
			&ir.Resource{
				ID:         id,
				Type:       TypeKeyPair,
				Properties: map[string]any{"algorithm": KeyAlgorithm},
				ReplacedBy: &rotates,
				Phase:      ir.PhaseInfrastructure,
			})
		out.Public = append(out.Public, ir.ServiceAuthKey{PEM: ir.Output{Resource: id, Name: PublicKeyOutput}})
		return ir.ServiceCredentialSlot{Key: ir.Output{Resource: id, Name: PrivateKeyOutput}, Rotates: rotates}
	}
	a := slot(SlotA, map[string]any{"rotationDays": RotationDays}, nil)
	b := slot(SlotB, map[string]any{
		"rfc3339":      ir.Output{Resource: RotationID(key, SlotA), Name: RotationOutput},
		"rotationDays": RotationDays / 2,
	}, []string{"rfc3339"})
	out.Credential = &ir.ServiceCredentialSlots{A: a, B: b}
	return out
}

// KeySlotID is the ID of a key slot's key node: `<key>.<slot>`, where key
// is KeyPairID's.
func KeySlotID(key, slot string) string { return key + "." + slot }

// RotationID is the ID of a key slot's Rotating node:
// `<key>.<slot>.rotation`.
func RotationID(key, slot string) string { return KeySlotID(key, slot) + ".rotation" }

// SignedTokenEdge is what a connector of a signed-token http edge returns
// besides the callee's address: the key slots' nodes, the caller's
// credential, and the callee's issuer, whose one caller is the caller,
// serving the APIs it serves. A target's own connector reuses it, as the
// cloudflare target's Workers connector does (D64).
func SignedTokenEdge(from, to ir.ResolvedDeployable) ([]*ir.Resource, *ir.ServiceCredential, ir.ServiceAuthIssuer) {
	slots := NewKeySlots(from.Name, to.Name)
	serves := make([]string, len(from.Services))
	for i, ref := range from.Services {
		serves[i] = ref.Name
	}
	return slots.Resources,
		&ir.ServiceCredential{
			Source:   ir.CredentialSignedToken,
			Audience: to.Name,
			Issuer:   from.Name,
			Slots:    slots.Credential,
		},
		ir.ServiceAuthIssuer{
			Issuer:             from.Name,
			Audience:           to.Name,
			Algorithms:         []string{ir.AlgorithmEdDSA},
			Keys:               slots.Public,
			MaxLifetimeSeconds: SignedTokenLifetime,
			Callers:            []ir.ServiceAuthCaller{{Subject: from.Name, Deployable: from.Name, Serves: serves}},
		}
}

// ResourceTypes returns the JSON Schema of the key node's and the rotation
// node's types, from their pins.
func ResourceTypes() (map[string]json.RawMessage, error) {
	types, err := schemas.ResourceTypes(ProviderVersion)
	if err != nil {
		return nil, err
	}
	rotation, err := timeschemas.ResourceTypes(RotationProviderVersion)
	if err != nil {
		return nil, err
	}
	maps.Copy(types, rotation)
	return types, nil
}

// Register adds the generic connectors for http and site edges, with the
// pinned schemas of the key node's and the rotation node's types.
func Register(r *registry.Registry) error {
	types, err := ResourceTypes()
	if err != nil {
		return err
	}
	if err := r.RegisterConnector(registry.ConnectorSpec{
		Name:          HTTPConnector,
		Edge:          ir.EdgeHTTP,
		Generic:       true,
		ResourceTypes: types,
		Connect:       connectHTTP,
	}); err != nil {
		return err
	}
	if err := r.RegisterConnector(registry.ConnectorSpec{
		Name:           NetworkHTTPConnector,
		Edge:           ir.EdgeHTTP,
		PrivateNetwork: true,
		ResourceTypes:  types,
		Connect:        connectNetworkHTTP,
	}); err != nil {
		return err
	}
	return r.RegisterConnector(registry.ConnectorSpec{
		Name:    SiteConnector,
		Edge:    ir.EdgeSite,
		Generic: true,
		Connect: connectSite,
	})
}

// connectHTTP reaches the callee at its public address, with a token the
// caller signs with the edge's Ed25519 keys (D37):
//
//   - the edge's two key slots (KeySlots), each a Rotating node and a key
//     node, which the provisioner generates;
//   - the caller's service endpoint: the callee's public address, and a
//     signed-token credential whose iss and sub are the caller's deployable
//     and whose aud is the callee's, signed with the younger slot's private
//     key, each a secret member its platform sets from its secret store;
//   - the callee's issuer: the caller as an issuer of its own, its keys the
//     two slots' public keys, tokens that live at most
//     SignedTokenLifetime seconds, and the caller its one identity.
//
// Two edges from one caller to two APIs of one callee share the slots:
// the caller is one issuer to the callee. Resolution has checked that the
// callee is exposed (`cross-provider-unexposed`); Connect refuses one with
// no public address all the same.
func connectHTTP(ctx registry.ConnectorContext) (registry.Connected, error) {
	from, to := ctx.From, ctx.To
	if !to.Exposed || to.PublicAddress == nil {
		return registry.Connected{}, errors.New("the generic connector reaches a server only at its public address, and the callee has none: expose it")
	}
	resources, credential, callee := SignedTokenEdge(from, to)
	return registry.Connected{
		Resources: resources,
		Value:     ir.ServiceEndpoint{URL: to.PublicAddress, Credential: credential},
		Callee:    callee,
	}, nil
}

// connectNetworkHTTP realizes an http edge privately over a shared overlay
// network (such as GCP Cloud Run <-> Cloudflare Container <-> Tailscale BYO
// host). The callee does NOT need to be publicly exposed: callers dial the
// deterministic loopback forwarder (sidecar / in-container) or direct overlay
// MagicDNS address (host mode), still authenticated with a per-edge Ed25519
// signed JWT (D37/D63) for defense-in-depth alongside overlay WireGuard + ACLs.
func connectNetworkHTTP(ctx registry.ConnectorContext) (registry.Connected, error) {
	from, to := ctx.From, ctx.To
	netName := ctx.Edge.Network
	if netName == "" {
		return registry.Connected{}, errors.New("private-network http edge names no shared network")
	}
	var targetURL string
	for _, att := range from.Networks {
		if att.Network != netName {
			continue
		}
		for _, fwd := range att.Forwards {
			if fwd.Member == to.Name && fwd.Address != "" {
				targetURL = fwd.Address
				break
			}
		}
	}
	if targetURL == "" {
		return registry.Connected{}, errors.New("caller has no resolved private network forward to callee " + to.Name + " on network " + netName)
	}
	resources, credential, callee := SignedTokenEdge(from, to)
	return registry.Connected{
		Resources: resources,
		Value:     ir.ServiceEndpoint{URL: targetURL, Credential: credential},
		Callee:    callee,
	}, nil
}

// connectSite derives the public address of the server whose API a site
// calls (D55), as every site connector does: the browser carries its end
// user's token, and the server answers the site's origin through its CORS
// field, so the edge needs no resource. For an API the site serves on its
// own origin (D91), the page's URL is the same-origin one
// (ir.SiteOriginURL), and the site's platform forwards to the server's
// public address, the endpoint's upstream: resolution has checked the
// server is exposed.
func connectSite(ctx registry.ConnectorContext) (registry.Connected, error) {
	if ctx.From.Site.OriginAPI(ctx.Edge.Service.Name) != nil {
		if !ctx.To.Exposed || ctx.To.PublicAddress == nil {
			return registry.Connected{}, errors.New("the generic connector forwards a site's origin to a server of another provider only at its public address, and the server has none: expose it")
		}
		return registry.Connected{Value: ir.SiteEndpoint{
			URL:      ir.SiteOriginURL(ctx.From.PublicAddress, ctx.Edge.Service.Name),
			Upstream: ctx.To.PublicAddress,
		}}, nil
	}
	return registry.Connected{Value: ir.SiteEndpoint{URL: ctx.To.PublicAddress}}, nil
}

// KeyPairID is the prefix of the IDs of the key slots of the http edges
// from one deployable to a server of another provider,
// `<caller>.calls.<callee>.key` (KeySlotID, RotationID), the shape of the
// local target's key pairs', which no environment holds beside these for
// the same two deployables, since one connector serves a pair of
// platforms.
func KeyPairID(caller, callee string) string { return caller + ".calls." + callee + ".key" }
