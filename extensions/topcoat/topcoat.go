// Package topcoat is the Topcoat extension: for an API service whose server
// is Rust, outputs.topcoat writes a crate a Topcoat (https://github.com/tokio-rs/topcoat)
// app depends on, beside the API crate.
//
// The crate mounts the service's JSON API in the app's router, calls each
// operation in-process from a page, a shard or a procedure by its route's
// rules (the caller admitted as the route admits it, the arguments checked
// as the router checks them, D43), save a webhook and one the service
// mounts itself, offers a guard per operation, and mirrors each type such
// a call returns as a Topcoat record, which a page can hand the browser. A
// form per input type such a call takes, nested objects and lists
// included, parses what the browser sends by the input type's rules (D14)
// and renders its fields at their paths with the attributes those rules
// give them, a list's rows with buttons that add and remove them, and a
// form per such call with arguments a form submits does the same by the
// router's rules, a GET's a filter read from the query. A procedure
// per operation lets browser code call it, its arguments and its result
// records, its refusal a record the browser reads, under its route's
// traffic controls. An operation whose route a browser's request cannot
// meet, a webhook's or one only a service may call, has none. A detail and
// a table component per record render it as HTML, labeled by the schema's
// titles and its types' @display. When outputs.topcoat.pages asks for
// them, pages under a prefix list, show, create, edit, delete and act on
// each resource the operations' REST paths describe, through those calls,
// forms and components, with a layout, a nav and an index. A paged
// operation's call, form, procedure and list take and return its page
// (D60); a value that refers to an item is a select of the items in a form
// and its item's label in a component, from the operation that lists them
// (D61); and a search argument is a form's search box (D62).
//
// The package uses only the public registry, generator and ir packages, as
// an out-of-tree extension would.
package topcoat

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/generator"

	"github.com/parable-work/superschematic/registry"
)

// OutputKey is the schema.config outputs key the extension reads.
const OutputKey = "topcoat"

// TopcoatVersion is the Topcoat release the generated crate depends on.
const TopcoatVersion = "0.10"

// Extension registers the topcoat generator.
type Extension struct{}

// Name implements registry.Extension.
func (Extension) Name() string { return "topcoat" }

// NamingKeys implements registry.NamingReader: the keys of the naming file
// the crate is written from (D203). NamingReads are they.
func (Extension) NamingKeys() []string { return slices.Clone(NamingReads) }

// NamingReads are the top-level keys and tables of the naming file the
// topcoat generator reads, beside its own [extension.topcoat] table:
// rust_crate_prefix names the crate, scalar_rust_crate the scalar crate it
// depends on, and [paths] (Options.Paths) where that crate sits. The Rust
// API crate it calls, generator.RustAPIOf and RustAPIOfService, is read
// as the API's own build reads it, under the API kind's keys. So a binary
// that links the extension still bounds what a build of each kind reads,
// and a Tasks service's schema input is the same with it as without it.
var NamingReads = []string{"paths", "rust_crate_prefix", "scalar_rust_crate"}

// Register implements registry.Extension.
func (Extension) Register(r *registry.Registry) error {
	table, err := decodeTable(r.ExtensionConfig("topcoat"))
	if err != nil {
		return err
	}
	return r.RegisterGenerator(registry.GeneratorSpec{
		Name:                  "topcoat",
		Extension:             "topcoat",
		Kinds:                 []string{"API"},
		OutputKey:             OutputKey,
		OutputSchema:          OutputSchema,
		RendersFieldBehaviors: true,
		Dirs: func(c registry.GenerateContext) []string {
			return []string{Dir(c.Options.OutputRoot, c.Config.Name)}
		},
		Enabled: func(c registry.GenerateContext) (bool, string) {
			return enabled(c, table)
		},
		Generate: func(c registry.GenerateContext) error {
			return generate(c, table)
		},
	})
}

// Table is the decoded [extension.topcoat] table of superschematic.toml.
// Services lists services whose crate is written as if their config
// enabled outputs.topcoat, which a binary without the extension never
// reads: a project builds the same configs with the core binary and with
// this one. They are the services one Topcoat app hosts (D61, amended): a
// listed service's reference whose options operation is a listed API
// dependency's calls that dependency's crate in-process. APIPrefixes sets
// the default JSON API mount prefix of the listed services it names, as
// outputs.topcoat.apiPrefix would. PagesPrefixes turns on the pages of
// the listed services it names, each under its prefix, as
// outputs.topcoat.pages would, and PagesLive their live lists, as
// outputs.topcoat.pages.live would. PagesIdentity is
// outputs.topcoat.pages.identity of those pages, nil when the table leaves
// it out, which is on.
type Table struct {
	Services      []string
	APIPrefixes   map[string]string
	PagesPrefixes map[string]string
	PagesLive     bool
	PagesIdentity *IdentityPagesConfig
}

// decodeTable decodes the [extension.topcoat] table, refusing a key it
// does not declare. api_prefix is a path or a table of each listed
// service's default JSON API mount prefix. pages_prefix is a path, the
// prefix of the one service the table lists, or a table of the listed
// services whose pages are on, each with its prefix:
// `pages_prefix = { "shop-orders" = "/console" }`.
// Two services' pages never share a prefix, nor is one's under another's:
// an app that links both crates would register a page twice, which
// Topcoat's router refuses, or put one console's layout around the
// other's pages. pages_live = true turns on the live lists of the pages
// pages_prefix turns on; pages_identity = false turns off their sign-in,
// account, users and roles pages, whose sign-up page pages_identity = {
// sign_up = true } turns on.
func decodeTable(table map[string]any) (Table, error) {
	var out Table
	var apiPrefix any
	var prefix any
	// pagesKey is the first, in order, of the keys that set the pages
	// pages_prefix turns on, which a table without pages_prefix refuses.
	var pagesKey string
	d := registry.ExtensionTable{Name: OutputKey}
	d.Unknown = func(key string) error {
		return fmt.Errorf("[extension.topcoat]: unknown key %q (the table takes services, api_prefix, pages_prefix, pages_live and pages_identity)", key)
	}
	d.Field("services", func(value any) error {
		list, ok := value.([]any)
		if !ok {
			return fmt.Errorf("[extension.topcoat] services must be a list of service names, got %T", value)
		}
		for _, item := range list {
			name, ok := item.(string)
			if !ok {
				return fmt.Errorf("[extension.topcoat] services must be a list of service names, got %T in it", item)
			}
			out.Services = append(out.Services, name)
		}
		return nil
	})
	d.Field("api_prefix", func(value any) error { apiPrefix = value; return nil })
	d.Field("pages_prefix", func(value any) error { prefix = value; return nil })
	d.Field("pages_live", func(value any) error {
		live, ok := value.(bool)
		if !ok {
			return fmt.Errorf("[extension.topcoat] pages_live must be true or false, got %T", value)
		}
		out.PagesLive = live
		if live && pagesKey == "" {
			pagesKey = "pages_live"
		}
		return nil
	})
	d.Field("pages_identity", func(value any) error {
		identity, err := identityTable(value)
		if err != nil {
			return err
		}
		out.PagesIdentity = identity
		pagesKey = "pages_identity"
		return nil
	})
	if err := d.Decode(table); err != nil {
		return out, err
	}
	if apiPrefix != nil {
		prefixes, err := apiPrefixes(apiPrefix, out.Services)
		if err != nil {
			return out, err
		}
		out.APIPrefixes = prefixes
	}
	if prefix == nil {
		switch pagesKey {
		case "":
		case "pages_live":
			return out, fmt.Errorf("[extension.topcoat] pages_live turns on the live lists of the pages pages_prefix turns on, and the table has no pages_prefix")
		default:
			return out, fmt.Errorf("[extension.topcoat] %s sets the pages pages_prefix turns on, and the table has no pages_prefix", pagesKey)
		}
		return out, nil
	}
	prefixes, err := pagesPrefixes(prefix, out.Services)
	if err != nil {
		return out, err
	}
	for _, service := range slices.Sorted(maps.Keys(prefixes)) {
		pagePrefix := prefixes[service]
		for _, apiService := range slices.Sorted(maps.Keys(out.APIPrefixes)) {
			mount := out.APIPrefixes[apiService]
			if under(pagePrefix, mount) || under(mount, pagePrefix) {
				return out, fmt.Errorf("[extension.topcoat]: %s's pages_prefix %q overlaps %s's api_prefix %q", service, pagePrefix, apiService, mount)
			}
		}
	}
	out.PagesPrefixes = prefixes
	return out, nil
}

// apiPrefixes is the default JSON API mount prefix of each listed service
// api_prefix configures.
func apiPrefixes(value any, services []string) (map[string]string, error) {
	prefixes := map[string]string{}
	switch value := value.(type) {
	case string:
		if err := CheckAPIPrefix(value); err != nil {
			return nil, fmt.Errorf("[extension.topcoat] api_prefix: %w", err)
		}
		if len(services) > 1 {
			return nil, fmt.Errorf("[extension.topcoat] api_prefix %q would mount the JSON APIs of %d services at one path; give each service its own: api_prefix = { %q = %q, ... }",
				value, len(services), services[0], value)
		}
		for _, service := range services {
			prefixes[service] = value
		}
	case map[string]any:
		for _, service := range slices.Sorted(maps.Keys(value)) {
			if !slices.Contains(services, service) {
				return nil, fmt.Errorf("[extension.topcoat] api_prefix names %q, which services does not list", service)
			}
			prefix, ok := value[service].(string)
			if !ok {
				return nil, fmt.Errorf("[extension.topcoat] api_prefix.%s must be a path, got %T", service, value[service])
			}
			if err := CheckAPIPrefix(prefix); err != nil {
				return nil, fmt.Errorf("[extension.topcoat] api_prefix.%s: %w", service, err)
			}
			for _, other := range slices.Sorted(maps.Keys(prefixes)) {
				if prefixes[other] == prefix {
					return nil, fmt.Errorf("[extension.topcoat] api_prefix: %s and %s share %q; give each a distinct path", other, service, prefix)
				}
			}
			prefixes[service] = prefix
		}
	default:
		return nil, fmt.Errorf("[extension.topcoat] api_prefix must be a path or a table of each service's path, got %T", value)
	}
	return prefixes, nil
}

// identityTable decodes pages_identity: true or false, or a table whose
// sign_up turns on the sign-up page.
func identityTable(value any) (*IdentityPagesConfig, error) {
	switch value := value.(type) {
	case bool:
		return &IdentityPagesConfig{Enabled: value}, nil
	case map[string]any:
		out := &IdentityPagesConfig{Enabled: true}
		for _, key := range slices.Sorted(maps.Keys(value)) {
			on, ok := value[key].(bool)
			switch {
			case key != "sign_up":
				return nil, fmt.Errorf("[extension.topcoat] pages_identity: unknown key %q (the table takes sign_up)", key)
			case !ok:
				return nil, fmt.Errorf("[extension.topcoat] pages_identity.sign_up must be true or false, got %T", value[key])
			}
			out.SignUp = on
		}
		return out, nil
	}
	return nil, fmt.Errorf("[extension.topcoat] pages_identity must be true or false, or a table such as { sign_up = true }, got %T", value)
}

// pagesPrefixes is the prefix of each listed service whose pages
// pages_prefix turns on.
func pagesPrefixes(value any, services []string) (map[string]string, error) {
	prefixes := map[string]string{}
	switch value := value.(type) {
	case string:
		if err := CheckPagesPrefix(value); err != nil {
			return nil, fmt.Errorf("[extension.topcoat] pages_prefix: %w", err)
		}
		if len(services) > 1 {
			return nil, fmt.Errorf("[extension.topcoat] pages_prefix %q would serve the pages of %d services at one path, and an app that links two of their crates registers each page twice; give each service its own: pages_prefix = { %q = %q, ... }",
				value, len(services), services[0], value)
		}
		for _, service := range services {
			prefixes[service] = value
		}
	case map[string]any:
		for _, service := range slices.Sorted(maps.Keys(value)) {
			if !slices.Contains(services, service) {
				return nil, fmt.Errorf("[extension.topcoat] pages_prefix names %q, which services does not list", service)
			}
			prefix, ok := value[service].(string)
			if !ok {
				return nil, fmt.Errorf("[extension.topcoat] pages_prefix.%s must be a path, got %T", service, value[service])
			}
			if err := CheckPagesPrefix(prefix); err != nil {
				return nil, fmt.Errorf("[extension.topcoat] pages_prefix.%s: %w", service, err)
			}
			for _, other := range slices.Sorted(maps.Keys(prefixes)) {
				if taken := prefixes[other]; under(prefix, taken) || under(taken, prefix) {
					return nil, fmt.Errorf("[extension.topcoat] pages_prefix: %s's %q and %s's %q overlap, and an app that links both crates would serve one's pages inside the other's; give each a path of its own", other, taken, service, prefix)
				}
			}
			prefixes[service] = prefix
		}
	default:
		return nil, fmt.Errorf("[extension.topcoat] pages_prefix must be a path or a table of each service's path, got %T", value)
	}
	return prefixes, nil
}

// under reports whether path is prefix or under it.
func under(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// DefaultAPIPrefix is where the JSON API is mounted when the config names
// no apiPrefix.
const DefaultAPIPrefix = "/api"

// CheckAPIPrefix refuses a JSON API mount prefix that cannot be served
// under Topcoat: one that does not start with a slash or ends with one,
// holds a parameter or invalid segment, or is under /_superschematic.
func CheckAPIPrefix(prefix string) error {
	switch {
	case !strings.HasPrefix(prefix, "/"):
		return fmt.Errorf("the API prefix %q must start with /", prefix)
	case strings.HasSuffix(prefix, "/"):
		return fmt.Errorf("the API prefix %q must not end with /", prefix)
	case strings.ContainsAny(prefix, "{}"):
		return fmt.Errorf("the API prefix %q must hold no parameter", prefix)
	}
	if under(prefix, "/_superschematic") {
		return fmt.Errorf("the API prefix %q is under /_superschematic, which the crate serves itself", prefix)
	}
	for _, segment := range strings.Split(prefix[1:], "/") {
		if !pageWord(segment) {
			return fmt.Errorf("the API prefix %q holds %q, which is no path segment (letters, digits and -._~)", prefix, segment)
		}
	}
	return nil
}

// OutputSchema is the JSON Schema of outputs.topcoat.
var OutputSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "enabled": {"type": "boolean"},
    "apiPrefix": {"type": "string", "description": "The path the JSON API is mounted under by default (default /api): it starts with /, ends without one, and is not under /_superschematic."},
    "records": {"type": "boolean", "description": "Mirror each type an in-process call returns as a Topcoat record (default true)."},
    "forms": {"type": "boolean", "description": "A form per input type an in-process call takes, and per in-process call with arguments a form submits (default true)."},
    "procedures": {"type": "boolean", "description": "A procedure per operation the browser calls, its arguments and result records (default true; needs records)."},
    "views": {"type": "boolean", "description": "Components that render each record as a description list and a table (default true; needs records)."},
    "pages": {
      "type": "object",
      "additionalProperties": false,
      "description": "A page per resource the operations describe, under a prefix, with a layout and a nav (default off; needs records, forms and views).",
      "properties": {
        "enabled": {"type": "boolean"},
        "prefix": {"type": "string", "description": "The path the pages are served under (default /console): it starts with /, ends without one, and is not under /api or /_superschematic."},
        "live": {"type": "boolean", "description": "A list's filter updates its table in place through a Topcoat shard, for an app that loads Topcoat's runtime (default false)."},
        "identity": {
          "description": "Sign-in, sign-out, account, users and roles pages, when the API authenticates with the identity runtime (default true): true or false, or an object whose signUp adds the sign-up page.",
          "oneOf": [
            {"type": "boolean"},
            {
              "type": "object",
              "additionalProperties": false,
              "properties": {
                "enabled": {"type": "boolean"},
                "signUp": {"type": "boolean", "description": "A sign-up page, which the API's @userSessions({ register: true }) turns on too (default false)."}
              }
            }
          ]
        }
      }
    }
  }
}`)

// Config is the decoded outputs.topcoat.
type Config struct {
	Enabled bool `json:"enabled"`
	// APIPrefix is the default JSON API mount prefix; empty uses /api.
	APIPrefix string `json:"apiPrefix,omitempty"`
	// Records, Forms, Procedures and Views are nil when the section leaves
	// them out, which is on.
	Records    *bool `json:"records,omitempty"`
	Forms      *bool `json:"forms,omitempty"`
	Procedures *bool `json:"procedures,omitempty"`
	Views      *bool `json:"views,omitempty"`
	// Pages are off when the section leaves them out.
	Pages *PagesConfig `json:"pages,omitempty"`
}

// MountPrefix is the default path the crate's setup mounts the JSON API under.
func (c Config) MountPrefix() string {
	if c.APIPrefix != "" {
		return c.APIPrefix
	}
	return DefaultAPIPrefix
}

// WritesRecords reports whether the crate mirrors the operations' result
// types as records.
func (c Config) WritesRecords() bool { return c.Records == nil || *c.Records }

// WritesForms reports whether the crate has a form per input type an
// in-process call takes, and per call with arguments a form submits.
func (c Config) WritesForms() bool { return c.Forms == nil || *c.Forms }

// WritesProcedures reports whether the crate has a procedure per
// operation. A procedure's arguments and result are records, so it needs
// them.
func (c Config) WritesProcedures() bool {
	return c.WritesRecords() && (c.Procedures == nil || *c.Procedures)
}

// WritesViews reports whether the crate has the display components of
// each record. They render records, so they need them.
func (c Config) WritesViews() bool {
	return c.WritesRecords() && (c.Views == nil || *c.Views)
}

// WritesPages reports whether the crate has a page per resource the
// operations describe.
func (c Config) WritesPages() bool { return c.Pages != nil && c.Pages.Enabled }

// PagesLive reports whether a list's filter updates its table in place
// through a shard, for an app that loads Topcoat's runtime.
func (c Config) PagesLive() bool { return c.WritesPages() && c.Pages.Live }

// PagesIdentity reports whether the pages include sign-in, sign-out, the
// account, users and roles: on unless pages.identity is false. The API
// must also authenticate with the identity runtime (identity_pages.go).
func (c Config) PagesIdentity() bool {
	return c.WritesPages() && (c.Pages.Identity == nil || c.Pages.Identity.Enabled)
}

// PagesSignUp reports whether pages.identity asks for the sign-up page.
func (c Config) PagesSignUp() bool {
	return c.PagesIdentity() && c.Pages.Identity != nil && c.Pages.Identity.SignUp
}

// PagesPrefix is the path the pages are served under.
func (c Config) PagesPrefix() string {
	if c.Pages != nil && c.Pages.Prefix != "" {
		return c.Pages.Prefix
	}
	return DefaultPagesPrefix
}

// check validates outputs.topcoat: apiPrefix syntax, pages dependencies
// and prefix, and non-overlap between apiPrefix and pages.prefix.
func (c Config) check() error {
	if c.APIPrefix != "" {
		if err := CheckAPIPrefix(c.APIPrefix); err != nil {
			return fmt.Errorf("outputs.topcoat.apiPrefix: %w", err)
		}
	}
	if !c.WritesPages() {
		return nil
	}
	if !c.WritesForms() || !c.WritesViews() {
		return fmt.Errorf("outputs.topcoat.pages needs the forms and the display components, which records: false, forms: false or views: false leaves out")
	}
	if err := CheckPagesPrefix(c.PagesPrefix()); err != nil {
		return fmt.Errorf("outputs.topcoat.pages.prefix: %w", err)
	}
	if under(c.PagesPrefix(), c.MountPrefix()) || under(c.MountPrefix(), c.PagesPrefix()) {
		return fmt.Errorf("outputs.topcoat.pages.prefix %q overlaps outputs.topcoat.apiPrefix %q", c.PagesPrefix(), c.MountPrefix())
	}
	return nil
}

// Dir is where the crate is written for a service.
func Dir(outputRoot, service string) string {
	return filepath.Join(outputRoot, "topcoat", service)
}

// configOf decodes the service's outputs.topcoat. Without the section, a
// service table lists is enabled with every default; any other is the
// zero Config.
func configOf(c registry.GenerateContext, table Table) (Config, error) {
	var cfg Config
	if c.Outputs == nil || c.Outputs.Raw[OutputKey] == nil {
		cfg.Enabled = slices.Contains(table.Services, c.Config.Name)
		if apiPrefix, ok := table.APIPrefixes[c.Config.Name]; cfg.Enabled && ok {
			cfg.APIPrefix = apiPrefix
		}
		if prefix, ok := table.PagesPrefixes[c.Config.Name]; cfg.Enabled && ok {
			cfg.Pages = &PagesConfig{Enabled: true, Prefix: prefix, Live: table.PagesLive, Identity: table.PagesIdentity}
		}
		return cfg, nil
	}
	if err := registry.DecodeOutput(c.Outputs, OutputKey, &cfg); err != nil {
		return cfg, err
	}
	return cfg, cfg.check()
}

// enabled runs the generator for a service whose outputs.topcoat is
// enabled, or which [extension.topcoat] lists, and whose API server is
// Rust, from its config or from build --api-language RUST. A service that
// builds its server in another language skips the output, so one config
// serves a Go build and a Rust one.
func enabled(c registry.GenerateContext, table Table) (bool, string) {
	cfg, err := configOf(c, table)
	if err != nil {
		// A config the section's schema admits but the extension refuses,
		// pages without forms or a prefix they cannot be served under, is
		// the build's error, which generate returns.
		return true, ""
	}
	if !cfg.Enabled {
		return false, "topcoat: outputs.topcoat.enabled is false"
	}
	if api := c.Outputs.API; api == nil || !api.Enabled || api.Language != registry.APILanguageRust {
		return false, "topcoat: the API server is not Rust (outputs.api.language RUST, or build --api-language RUST)"
	}
	return true, ""
}

func generate(c registry.GenerateContext, table Table) error {
	cfg, err := configOf(c, table)
	if err != nil {
		return err
	}
	api, err := generator.RustAPIOf(c)
	if err != nil {
		return err
	}
	if api == nil {
		c.Skip(OutputKey)
		return nil
	}
	data, err := newCrate(c, api, cfg, table)
	if err != nil {
		return err
	}
	warnSharedLabels(data, c.Logf)
	dir := Dir(c.Options.OutputRoot, c.Config.Name)
	if err := data.write(dir); err != nil {
		return err
	}
	c.Done(OutputKey, dir)
	return nil
}
