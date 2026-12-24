package gcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

// The site platform (docs/stack-model.md, section 7.2, D55): a site's
// files sit in a Cloud Storage bucket of its own, each build's under the
// hex digest of its files, and a global external Application Load
// Balancer serves them through a backend bucket with Cloud CDN, at the
// site's host under the environment's domain. The URL map rewrites every
// path to the prefix of the files the site serves, so the switch to a new
// build, or back to an earlier one, is one change to the URL map, which
// the deploy pins as it pins a server's image (stackdeploy.PinSites).
//
// A site with an origin (D91) serves the APIs of it on the same load
// balancer: each API's path, `/api/<service>` and every path under it,
// goes to a serverless network endpoint group of its Cloud Run service (or
// a global internet network endpoint group for a server on another
// provider), without Cloud CDN, with the path taken off, so the page, its
// config and its APIs share one host and one certificate, and a cookie
// session needs no CORS, no trusted origin and no shared domain.
//
// A backend bucket reads only objects the public can read: Cloud CDN's own
// account reads a private bucket for signed requests alone, and a
// browser's are not signed. So the bucket grants allUsers object viewer,
// which the policy nothing-public-unless-exposed allows a site, since a
// site is always exposed. An organization policy that forbids public
// buckets (domain restricted sharing, or enforced public access
// prevention) refuses the grant, and the site cannot be served from that
// project.

// The objects of a site's bucket the publisher writes beside a build's
// files, under its prefix (sitePublisher).
const (
	// siteMarker is the object written after the last file, so a
	// prefix that holds it holds every file.
	siteMarker = "__superschematic/files"

	// siteReservedPath is the path the URL map sends to the site's
	// anchor, a backend service with no backends (lowerSite).
	siteReservedPath = "/__superschematic/none"
)

// Cache-Control of a site's objects. Cloud CDN keeps what Cloud Storage
// serves as its Cache-Control says (cacheMode USE_ORIGIN_HEADERS). A file
// whose name holds its content's hash is cached a year, immutable: its
// name has that content in every build, so a cached copy is right whether
// the CDN keys it on the path before the URL map's rewrite or after it.
// Every other file, index.html and the fallback among them, is no-cache:
// the CDN keeps it, and asks the bucket whether it changed before it
// serves it, since a file of a new build may come under the same path as
// one of the last, and the switch to a new build shows at once
// (ir.SiteFileCacheControl, D55, amended). The config is no-store: a
// deploy writes it again for the same build when an API's address
// changes.
const siteConfigCache = "no-store"

// siteUploads is how many files of a site the publisher uploads at once.
const siteUploads = 8

// sitePublicAddress is where a browser reaches a site, its origin in the
// CORS field of each API it calls: `https://` and its host under the
// environment's domain, or with no domain, `http://` and its load
// balancer's address, since a certificate needs a host to be issued for.
// A site has no other address: AddressOf is this too.
func sitePublicAddress(ctx registry.PlatformContext) any {
	d := ctx.Deployable
	if ctx.Environment.Domain != "" {
		return resname.Join("https://", hostName(ctx.Environment, d), ".", ctx.Environment.Domain)
	}
	return resname.Join("http://", ir.Output{Resource: d.Name + ".address", Name: "address"})
}

// siteBucket names a site's bucket: the project, then the site's name,
// `acme-staging-shop-web`, or `acme-staging-shop-web-pr123` under a
// parameter, with the environment's name before it under resourceNames. A
// bucket's name is global, and a project's id is too. A name over a
// bucket's 63 characters is shortened (D97), and the second result says
// so.
func siteBucket(env registry.StackEnvironment, v values, d ir.ResolvedDeployable) (any, bool) {
	return named(env, v.project+"-"+kebab(d.Name), "-", 63)
}

// lowerSite lowers a site to:
//
//   - its bucket, in the environment's region, with uniform access, which
//     destroying the environment empties, and a grant of object viewer
//     to allUsers, which a backend bucket needs (see above); in the
//     infrastructure phase, so the deploy puts the files in it before the
//     site's rollout step;
//   - a backend bucket over it with Cloud CDN, which keeps each object as
//     its Cache-Control says;
//   - its URL map, in the rollout phase: `/` serves the build's
//     index.html, and every other path the build's file there, the path
//     rewritten to the build's prefix, ir.SiteDigestToken until the
//     deploy pins it. A site with a fallback serves it, with 200, for a
//     path that has no file, by the URL map's custom error response for
//     404. A load balancer with backend buckets alone serves no custom
//     error response, so the URL map also sends one reserved path to an
//     anchor, a backend service with no backends, which answers it 503;
//   - for each API the site serves on its origin (D91), the backend of its
//     Cloud Run service and the URL map's rules that send its paths
//     there (lowerOrigin), ahead of the files' rule; the fallback then
//     sits on the files' rules alone;
//   - the load balancer's frontend and DNS records (loadBalancer.frontend),
//     its address in the infrastructure phase: one host, and one
//     certificate for it, for the site and the APIs of its origin.
func lowerSite(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := valuesOf(env)
	if d.Site == nil {
		return registry.Lowered{}, fmt.Errorf("site %s says nothing of how it builds", d.Name)
	}
	bucket, short := siteBucket(env, v, d)
	if err := checkLength("the bucket name of "+d.Name, bucket, 3, 63, renameOf(d)); err != nil {
		return registry.Lowered{}, err
	}
	bucketProps := map[string]any{
		"project":                  v.project,
		"name":                     bucket,
		"location":                 strings.ToUpper(v.region),
		"uniformBucketLevelAccess": true,
		"publicAccessPrevention":   "inherited",
		"forceDestroy":             true,
		"website":                  map[string]any{"mainPageSuffix": "index.html"},
	}
	if labels := nameLabels(d, short); labels != nil {
		bucketProps["labels"] = labels
	}
	lb := loadBalancer{v: v, d: d}
	infrastructure := func(res *ir.Resource) *ir.Resource {
		res.Phase = ir.PhaseInfrastructure
		return res
	}
	files := lb.out("backend", "id")
	backends := []*ir.Resource{
		{ID: lb.id("bucket"), Type: TypeBucket, Phase: ir.PhaseInfrastructure, Properties: bucketProps},
		{ID: lb.id("public-read"), Type: TypeBucketIAMMember, Phase: ir.PhaseInfrastructure, Properties: map[string]any{
			"bucket": lb.out("bucket", "name"),
			"role":   "roles/storage.objectViewer",
			"member": "allUsers",
		}},
		infrastructure(lb.node("backend", TypeBackendBucket, "backend", map[string]any{
			"bucketName": lb.out("bucket", "name"),
			"enableCdn":  true,
			"cdnPolicy":  map[string]any{"cacheMode": "USE_ORIGIN_HEADERS"},
		})),
	}
	prefix := "/" + ir.SiteDigestToken + "/"
	rewrite := func(priority int, match map[string]any, to string) map[string]any {
		return map[string]any{
			"priority":    priority,
			"matchRules":  []any{match},
			"service":     files,
			"routeAction": map[string]any{"urlRewrite": map[string]any{"pathPrefixRewrite": to}},
		}
	}
	rules := []any{rewrite(1, map[string]any{"fullPathMatch": "/"}, prefix+"index.html")}
	matcher := map[string]any{"name": "files", "defaultService": files}
	var notFound func() map[string]any
	if fallback := d.Site.Fallback; fallback != "" {
		backends = append(backends, infrastructure(lb.node("anchor", TypeBackendService, "anchor", map[string]any{
			"loadBalancingScheme": "EXTERNAL_MANAGED",
		})))
		rules = append(rules, map[string]any{
			"priority":   2,
			"matchRules": []any{map[string]any{"fullPathMatch": siteReservedPath}},
			"service":    lb.out("anchor", "id"),
		})
		notFound = func() map[string]any {
			return map[string]any{
				"errorService": files,
				"errorResponseRules": []any{map[string]any{
					"matchResponseCodes":   []any{"404"},
					"path":                 prefix + fallback,
					"overrideResponseCode": 200,
				}},
			}
		}
	}
	apis, apiRules, err := lowerOrigin(lb, v, d, 3)
	if err != nil {
		return registry.Lowered{}, err
	}
	backends = append(backends, apis...)
	rules = append(rules, apiRules...)
	rules = append(rules, rewrite(3+len(apiRules), map[string]any{"prefixMatch": "/"}, prefix))
	switch {
	case notFound == nil:
	case len(apiRules) == 0:
		matcher["defaultCustomErrorResponsePolicy"] = notFound()
	default:
		// The path matcher's policy would answer an API's 404 with the
		// fallback too, so the files' two rules take it alone, and an API's
		// 404 reaches the page as the API answered it (D91).
		rules[0].(map[string]any)["customErrorResponsePolicy"] = notFound()
		rules[len(rules)-1].(map[string]any)["customErrorResponsePolicy"] = notFound()
	}
	matcher["routeRules"] = rules
	urlMap := lb.node("url-map", TypeURLMap, "lb", map[string]any{
		"defaultService": files,
		"hostRules":      []any{map[string]any{"hosts": []any{"*"}, "pathMatcher": "files"}},
		"pathMatchers":   []any{matcher},
	})
	urlMap.Phase = ir.PhaseRollout
	backends = append(backends, urlMap)
	nodes, records := lb.frontend(env, backends)
	// With no domain, the address is the site's origin, which the CORS
	// field of each API it calls lists, so it is there before they roll
	// out.
	for _, res := range nodes {
		if res.ID == lb.id("address") {
			res.Phase = ir.PhaseInfrastructure
		}
	}
	return registry.Lowered{Resources: nodes, Records: records}, nil
}

// originPrefixHeader is the request header that names the path a site's
// origin serves an API under (D91), as `stack dev`'s proxy sets it (D82).
const originPrefixHeader = "X-Forwarded-Prefix"

// wellKnownOAuthPaths lists the origin-root OAuth 2.1 and OpenID Connect
// discovery paths (#695) that a site's load balancer forwards to an OAuth
// origin API with the path intact and X-Forwarded-Prefix set to the API's path.
var wellKnownOAuthPaths = []string{
	"/.well-known/oauth-protected-resource",
	"/.well-known/oauth-authorization-server",
	"/.well-known/openid-configuration",
}

// lowerOrigin returns the nodes and route rules of the APIs a site serves
// on its origin (D91), the rules' priorities from first, before the rule
// that serves the site's files for every other path. For each API:
//
//   - on Cloud Run, a serverless network endpoint group of its Cloud Run
//     service, and a backend service over it, without Cloud CDN, so no
//     answer of an API is cached; both in the site's rollout step, after
//     the server's;
//   - on another provider, where the generic connector derives the server's
//     public address as ir.SiteEndpoint.Upstream, a global internet network
//     endpoint group (INTERNET_FQDN_PORT), its global network endpoint with
//     the upstream's FQDN and port, and a backend service over it with the
//     upstream's protocol (HTTPS or HTTP) and without Cloud CDN, all in the
//     site's rollout step; dynamic output upstreams, non-FQDN hosts,
//     unsupported schemes and non-root paths/queries/fragments are refused;
//   - two rules, one for the API's path and one for every path under it,
//     that send the request there with the path taken off, its query kept,
//     X-Forwarded-Prefix the path (as `stack dev`'s proxy forwards it), and
//     for an internet NEG hostRewrite set to the upstream's FQDN. For a
//     Cloud Run backend the load balancer passes the browser's Host and
//     sets X-Forwarded-Proto, so the identity runtime's cross-origin check
//     sees the page's origin;
//   - when the API has OAuth enabled (#695), rules without pathPrefixRewrite
//     that forward the path-suffixed /.well-known discovery paths for the
//     API (and bare /.well-known discovery paths for the first OAuth API)
//     with the path intact, X-Forwarded-Prefix set to the API's path, and
//     hostRewrite set for an internet NEG.
func lowerOrigin(lb loadBalancer, v values, d ir.ResolvedDeployable, first int) ([]*ir.Resource, []any, error) {
	var nodes []*ir.Resource
	var rules []any
	type oauthBackend struct {
		backend     any
		path        string
		hostRewrite any
	}
	var firstOAuth *oauthBackend
	wellKnownRule := func(priority int, backend any, apiPath string, hostRewrite any, matches []any) map[string]any {
		rule := map[string]any{
			"priority":   priority,
			"matchRules": matches,
			"service":    backend,
			"headerAction": map[string]any{"requestHeadersToAdds": []any{map[string]any{
				"headerName": originPrefixHeader, "headerValue": apiPath, "replace": true,
			}}},
		}
		if hostRewrite != nil {
			rule["routeAction"] = map[string]any{"urlRewrite": map[string]any{"hostRewrite": hostRewrite}}
		}
		return rule
	}
	for _, api := range d.Site.Origin {
		var upstream any
		for _, b := range d.Bindings {
			if value, _ := b.Value.(map[string]any); b.Field == api.Service && value["upstream"] != nil {
				upstream = value["upstream"]
				break
			}
		}
		// The nodes are named after the site and the API; a name over 63
		// characters keeps the site's part and shortens the API's (D97),
		// and the node's description names both.
		service, short := resname.Fit(resname.Join(d.ResourceName, "-", kebab(api.Service), "-neg"), kebab(api.Service), "-", 63)
		for _, suffix := range []string{"-neg", "-api"} {
			if err := checkLength("the load balancer's "+suffix[1:]+" of "+api.Service+" on site "+d.Name, resname.Join(d.ResourceName, "-", service, suffix), 1, 63, "the site or the API"); err != nil {
				return nil, nil, err
			}
		}
		described := func(props map[string]any) map[string]any {
			if short {
				props["description"] = fmt.Sprintf("API %s on the origin of site %s", api.Service, d.Name)
			}
			return props
		}
		part := "api." + api.Service + "."
		var hostRewrite any
		if upstream != nil {
			u, err := parseOriginUpstream(d.Name, api.Service, api.Server, upstream)
			if err != nil {
				return nil, nil, err
			}
			group := lb.node(part+"endpoint-group", TypeGlobalEndpointGroup, service+"-neg", described(map[string]any{
				"networkEndpointType": "INTERNET_FQDN_PORT",
				"defaultPort":         u.port,
			}))
			endpoint := &ir.Resource{
				ID:    lb.id(part + "endpoint"),
				Type:  TypeGlobalEndpoint,
				Phase: ir.PhaseRollout,
				Properties: map[string]any{
					"project":                    v.project,
					"globalNetworkEndpointGroup": lb.out(part+"endpoint-group", "name"),
					"fqdn":                       u.fqdn,
					"port":                       u.port,
				},
			}
			backend := lb.node(part+"backend", TypeBackendService, service+"-api", described(map[string]any{
				"loadBalancingScheme": "EXTERNAL_MANAGED",
				"protocol":            u.protocol,
				"backends":            []any{map[string]any{"group": lb.out(part+"endpoint-group", "id")}},
				"enableCdn":           false,
			}))
			backend.DependsOn = []string{endpoint.ID}
			group.Phase, backend.Phase = ir.PhaseRollout, ir.PhaseRollout
			nodes = append(nodes, group, endpoint, backend)
			hostRewrite = u.fqdn
		} else {
			group := lb.node(part+"endpoint-group", TypeEndpointGroup, service+"-neg", described(map[string]any{
				"region":              v.region,
				"networkEndpointType": "SERVERLESS",
				"cloudRun":            map[string]any{"service": ir.Output{Resource: api.Server + ".service", Name: "name"}},
			}))
			backend := lb.node(part+"backend", TypeBackendService, service+"-api", described(map[string]any{
				"loadBalancingScheme": "EXTERNAL_MANAGED",
				"backends":            []any{map[string]any{"group": lb.out(part+"endpoint-group", "id")}},
				"enableCdn":           false,
			}))
			group.Phase, backend.Phase = ir.PhaseRollout, ir.PhaseRollout
			nodes = append(nodes, group, backend)
		}
		backendID := lb.out(part+"backend", "id")
		route := func(priority int, match map[string]any) map[string]any {
			urlRewrite := map[string]any{"pathPrefixRewrite": "/"}
			if hostRewrite != nil {
				urlRewrite["hostRewrite"] = hostRewrite
			}
			return map[string]any{
				"priority":    priority,
				"matchRules":  []any{match},
				"service":     backendID,
				"routeAction": map[string]any{"urlRewrite": urlRewrite},
				"headerAction": map[string]any{"requestHeadersToAdds": []any{map[string]any{
					"headerName": originPrefixHeader, "headerValue": api.Path, "replace": true,
				}}},
			}
		}
		rules = append(rules, route(first, map[string]any{"fullPathMatch": api.Path}), route(first+1, map[string]any{"prefixMatch": api.Path + "/"}))
		first += 2
		if api.OAuth {
			for _, doc := range wellKnownOAuthPaths {
				rules = append(rules, wellKnownRule(first, backendID, api.Path, hostRewrite, []any{
					map[string]any{"fullPathMatch": doc + api.Path},
					map[string]any{"prefixMatch": doc + api.Path + "/"},
				}))
				first++
			}
			if firstOAuth == nil {
				firstOAuth = &oauthBackend{backend: backendID, path: api.Path, hostRewrite: hostRewrite}
			}
		}
	}
	if firstOAuth != nil {
		for _, doc := range wellKnownOAuthPaths {
			rules = append(rules, wellKnownRule(first, firstOAuth.backend, firstOAuth.path, firstOAuth.hostRewrite, []any{
				map[string]any{"fullPathMatch": doc},
			}))
			first++
		}
	}
	return nodes, rules, nil
}

// originUpstream is the parsed static upstream of an API on another
// provider behind a GCP site's load balancer (D91).
type originUpstream struct {
	fqdn     any    // string or ir.Concat of strings and ir.Parameter
	port     int    // 1..65535
	protocol string // "HTTPS" or "HTTP"
}

// parseOriginUpstream parses an upstream public address from the generic
// connector (ir.SiteEndpoint.Upstream) into the FQDN, port and protocol a
// GCP internet network endpoint group (INTERNET_FQDN_PORT) needs. It
// accepts literal https:// and http:// root URLs (and parameterized ones
// whose parameters appear inside the FQDN), and refuses dynamic ir.Output
// references, unsupported schemes, missing hosts, IP literals, non-FQDN
// hostnames, invalid ports, userinfo, and non-root paths, queries or
// fragments that GlobalNetworkEndpoint cannot express statically.
func parseOriginUpstream(site, service, server string, upstream any) (originUpstream, error) {
	fail := func(reason string) (originUpstream, error) {
		return originUpstream{}, registry.Unrealizable("site %s serves %s on its origin, and %s's server %s is on another provider whose upstream %s; a GCP internet network endpoint group (INTERNET_FQDN_PORT) requires a static http:// or https:// root URL with an FQDN host", site, service, service, server, reason)
	}
	var pieces []any
	switch v := upstream.(type) {
	case string:
		pieces = []any{v}
	case ir.Concat:
		pieces = v
	case ir.Output:
		return fail("references a dynamic resource output")
	default:
		return fail("is not a static URL")
	}
	if len(pieces) == 0 {
		return fail("is empty")
	}
	var probe strings.Builder
	for i, piece := range pieces {
		switch p := piece.(type) {
		case string:
			probe.WriteString(p)
		case ir.Parameter:
			fmt.Fprintf(&probe, "p%d", i)
		case ir.Output:
			return fail("references a dynamic resource output")
		default:
			return fail("is not a static URL")
		}
	}
	raw := probe.String()
	if strings.ContainsAny(raw, " \t\r\n") {
		return fail("contains whitespace")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fail("is not a valid URL")
	}
	var protocol string
	var port int
	switch u.Scheme {
	case "https":
		protocol, port = "HTTPS", 443
	case "http":
		protocol, port = "HTTP", 80
	default:
		return fail("uses unsupported scheme " + fmt.Sprintf("%q", u.Scheme))
	}
	prefix := u.Scheme + "://"
	if u.Opaque != "" || len(raw) < len(prefix) || !strings.EqualFold(raw[:len(prefix)], prefix) {
		return fail("must be an authority URL with " + prefix)
	}
	if u.User != nil {
		return fail("includes userinfo")
	}
	if u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "?") {
		return fail("includes a query string")
	}
	if u.Fragment != "" || u.RawFragment != "" || strings.Contains(raw, "#") {
		return fail("includes a fragment")
	}
	if (u.Path != "" && u.Path != "/") || u.RawPath != "" {
		return fail("has non-root path " + fmt.Sprintf("%q", u.Path))
	}
	host := u.Hostname()
	if host == "" {
		return fail("has no host")
	}
	if strings.HasSuffix(u.Host, ":") {
		return fail("has an empty port")
	}
	if rawPort := u.Port(); rawPort != "" {
		p, err := strconv.Atoi(rawPort)
		if err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != rawPort {
			return fail("has invalid port " + fmt.Sprintf("%q", rawPort))
		}
		port = p
	}
	if _, err := netip.ParseAddr(host); err == nil || strings.ContainsAny(u.Host, "[]") {
		return fail("uses IP address " + fmt.Sprintf("%q", host) + " instead of an FQDN")
	}
	if !isValidFQDN(host) {
		return fail("uses host " + fmt.Sprintf("%q", host) + ", which is not a valid FQDN")
	}
	suffix := ""
	if rawPort := u.Port(); rawPort != "" {
		suffix += ":" + rawPort
	}
	if u.Path == "/" {
		suffix += "/"
	}
	fqdnParts := slices.Clone(pieces)
	first, ok := fqdnParts[0].(string)
	if !ok || len(first) < len(prefix) || !strings.EqualFold(first[:len(prefix)], prefix) {
		return fail("has a dynamic scheme")
	}
	fqdnParts[0] = first[len(prefix):]
	lastIdx := len(fqdnParts) - 1
	last, ok := fqdnParts[lastIdx].(string)
	if !ok || !strings.HasSuffix(last, suffix) {
		return fail("has a dynamic port or path")
	}
	fqdnParts[lastIdx] = strings.TrimSuffix(last, suffix)
	for i, part := range fqdnParts {
		if s, ok := part.(string); ok {
			fqdnParts[i] = strings.ToLower(s)
		}
	}
	fqdn := resname.Join(fqdnParts...)
	if fqdn == "" {
		return fail("has no host")
	}
	if n, refs := resname.LiteralLength(fqdn); (!refs && n > 253) || (refs && n >= 253) {
		return fail("has an FQDN over 253 characters")
	}
	return originUpstream{fqdn: fqdn, port: port, protocol: protocol}, nil
}

// isValidFQDN reports whether host is a syntactically valid multi-label DNS
// domain name acceptable to GCP's INTERNET_FQDN_PORT endpoint type.
func isValidFQDN(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return false
	}
	isAlpha := func(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	isAlphaNum := func(c byte) bool { return isAlpha(c) || isDigit(c) }
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if !isAlphaNum(label[0]) || !isAlphaNum(label[len(label)-1]) {
			return false
		}
		for i := 0; i < len(label); i++ {
			if !isAlphaNum(label[i]) && label[i] != '-' {
				return false
			}
		}
	}
	tld := labels[len(labels)-1]
	hasLetter := false
	for i := 0; i < len(tld); i++ {
		if isAlpha(tld[i]) {
			hasLetter = true
			break
		}
	}
	return hasLetter
}

// connectSite realizes a site edge to a Cloud Run server (D55): the site's
// config holds the server's public address (servicePublicAddress). The
// server needs no grant: it is exposed, and its invoker check is off. For
// an API the site serves on its origin (D91), the config holds the API's
// path on the site's own origin (ir.SiteOriginURL), which the site's load
// balancer routes to the server (lowerOrigin), exposed or not.
func connectSite(ctx registry.ConnectorContext) (registry.Connected, error) {
	if ctx.From.Site.OriginAPI(ctx.Edge.Service.Name) != nil {
		return registry.Connected{Value: ir.SiteEndpoint{URL: ir.SiteOriginURL(ctx.From.PublicAddress, ctx.Edge.Service.Name)}}, nil
	}
	return registry.Connected{Value: ir.SiteEndpoint{URL: ctx.To.PublicAddress}}, nil
}

// sitePublisher is the gcp target's SitePublisher (D55). It puts a build's
// files in the site's bucket under the build's hex digest, as their paths
// below the build's directory, each with its content type and
// Cache-Control, and siteMarker last; files whose marker is there are not
// put again. It writes the run's config at ir.SiteConfigPath under the
// same prefix, where the URL map serves it once the deploy switches to the
// build. The files of every build stay, so a deploy given an earlier
// digest switches back to them.
type sitePublisher struct{ ext Extension }

var _ registry.SitePublisher = sitePublisher{}

// Publish uploads req's files unless they are in the site's bucket, and
// writes its config.
func (p sitePublisher) Publish(ctx context.Context, req registry.SitePublishRequest) error {
	if err := req.Check(); err != nil {
		return err
	}
	env := req.Run.Environment
	if d := env.Deployable(req.Site); d.Platform != Site {
		return fmt.Errorf("gcp: site %s is on platform %s, not %s, so the gcp target does not publish it", req.Site, d.Platform, Site)
	}
	bucket, err := nodeString(env, req.Site+".bucket", "name", req.Run.Parameters)
	if err != nil {
		return err
	}
	log := req.Log
	if log == nil {
		log = io.Discard
	}
	logf := func(format string, args ...any) { _, _ = fmt.Fprintf(log, "  "+format+"\n", args...) }
	cloud := p.ext.cloud()
	hex := strings.TrimPrefix(req.Digest, "sha256:")
	fallback := ""
	if d := env.Deployable(req.Site); d.Site != nil {
		fallback = d.Site.Fallback
	}
	where := "gs://" + bucket + "/" + hex + "/"
	switch _, err := cloud.ReadObject(ctx, bucket, hex+"/"+siteMarker); {
	case err == nil:
		logf("files of site %s are in %s", req.Site, where)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	case req.Dir == "":
		return fmt.Errorf("gcp: site %s has no files %s in %s; deploy a build of it, or give the digest of files an earlier deploy published", req.Site, req.Digest, where)
	default:
		n, err := uploadSite(ctx, cloud, bucket, hex, req.Dir, fallback)
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("gcp: site %s: %w; the infrastructure step of a deploy of %s creates its bucket", req.Site, err, req.Run.Name())
		}
		if err != nil {
			return err
		}
		if err := cloud.WriteSiteObject(ctx, bucket, hex+"/"+siteMarker, []byte(req.Digest+"\n"), "text/plain; charset=utf-8", siteConfigCache); err != nil {
			return err
		}
		logf("uploaded %d files of site %s to %s", n, req.Site, where)
	}
	if req.Config == nil {
		return nil
	}
	if err := cloud.WriteSiteObject(ctx, bucket, hex+ir.SiteConfigPath, req.Config, "application/json", siteConfigCache); err != nil {
		return err
	}
	logf("wrote the config of %s for %s to %s", req.Site, req.Run.Name(), where+strings.TrimPrefix(ir.SiteConfigPath, "/"))
	return nil
}

// uploadSite puts every file below dir in bucket under hex, siteUploads
// at a time, and returns how many. It refuses a symbolic link, as the
// build's digest does. fallback is the site's, relative to dir.
func uploadSite(ctx context.Context, cloud Cloud, bucket, hex, dir, fallback string) (int, error) {
	var files []string
	err := filepath.WalkDir(dir, func(p string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.Type()&fs.ModeSymlink != 0:
			return fmt.Errorf("gcp: %s is a symbolic link; a site's build writes files", p)
		case entry.IsDir():
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return 0, err
	}
	var (
		mu    sync.Mutex
		first error
		wg    sync.WaitGroup
	)
	work := make(chan string)
	for range siteUploads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for rel := range work {
				err := uploadFile(ctx, cloud, bucket, hex, dir, rel, fallback)
				mu.Lock()
				if err != nil && first == nil {
					first = err
				}
				mu.Unlock()
			}
		}()
	}
	for _, rel := range files {
		work <- rel
	}
	close(work)
	wg.Wait()
	return len(files), first
}

// uploadFile puts one file of a site, rel below dir, in bucket under hex,
// with the Cache-Control its name and the site's fallback give it.
func uploadFile(ctx context.Context, cloud Cloud, bucket, hex, dir, rel, fallback string) error {
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		return err
	}
	return cloud.WriteSiteObject(ctx, bucket, hex+"/"+rel, data, siteContentType(rel), ir.SiteFileCacheControl(rel, fallback))
}

// siteContentType is the content type a file of a site is served with,
// by its extension; application/octet-stream when the extension says
// nothing.
func siteContentType(name string) string {
	if t := mime.TypeByExtension(path.Ext(name)); t != "" {
		return t
	}
	return "application/octet-stream"
}
