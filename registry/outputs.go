package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/jsonschemas"
)

// Target languages accepted in the outputs block (the TargetLanguage enum in
// @superschematic/schema-config).
const (
	LangGo         = "go"
	LangTypeScript = "typescript"
	LangPython     = "python"
	LangRust       = "rust"
)

var knownTargetLanguages = map[string]bool{
	LangGo:         true,
	LangTypeScript: true,
	LangPython:     true,
	LangRust:       true,
}

// languageNames spells each target language for messages.
var languageNames = map[string]string{
	LangGo:         "Go",
	LangTypeScript: "TypeScript",
	LangPython:     "Python",
	LangRust:       "Rust",
}

// LanguageName returns the display name of a target language ("Rust" for
// "rust"), or lang itself when it is not one.
func LanguageName(lang string) string {
	if name, ok := languageNames[lang]; ok {
		return name
	}
	return lang
}

// sdkTypesUse says what the SDK of each language does with the types
// package of the same language, for the error that refuses an SDK whose
// types are not enabled.
var sdkTypesUse = map[string]string{
	LangGo:         "the Go SDK's methods take and return the Go types",
	LangTypeScript: "the TypeScript SDK decodes responses and validates inputs with the TypeScript types",
	LangPython:     "the Python SDK validates with the Python types and skips validation without them",
	LangRust:       "the Rust SDK depends on the Rust types crate and its methods take and return its types",
}

// apiTypes gives, for each API server language, the target language of the
// types package the server imports and what it does with it, for the error
// that refuses an API whose types are not enabled.
var apiTypes = map[string]struct{ lang, use string }{
	APILanguageGo:         {LangGo, "the Go API server decodes requests into the Go types and its handler interfaces take and return them"},
	APILanguageRust:       {LangRust, "the Rust API server's crate depends on the Rust types crate"},
	APILanguageTypeScript: {LangTypeScript, "the TypeScript API server validates requests with the TypeScript types and its handler interfaces take and return them"},
}

// TargetOutputConfig is a per-language enable switch.
type TargetOutputConfig struct {
	Enabled bool `json:"enabled"`
}

// APIOutputConfig configures the REST API server output.
type APIOutputConfig struct {
	Enabled bool `json:"enabled"`

	// Language is the API server implementation language (GO, RUST, or
	// TYPESCRIPT). Defaults to GO when omitted.
	Language string `json:"language,omitempty"`

	// Protocol is the API wire protocol. Defaults to REST_JSON when omitted.
	Protocol string `json:"protocol,omitempty"`

	// ScaffoldsOutputDir is where route-impl scaffolds are written, relative
	// to the service directory. Empty disables scaffold generation.
	ScaffoldsOutputDir string `json:"scaffoldsOutputDir,omitempty"`

	// MCP serves the API's visible @mcp operations as MCP tools at POST
	// /api/mcp (D81). A TypeScript API, a Rust one (D116) and a Go one
	// (#660) serve it.
	MCP bool `json:"mcp,omitempty"`

	// MCPConfirmationKey is the @envVars Secret<string> the MCP endpoint
	// signs its confirmations with (D93), by the type that declares the
	// field and the field's name, as a stack names the secret and
	// outputs.sql.encryption.key names its own: "McpKeys.MCP_CONFIRMATION_KEY".
	// The API's @envVars class holds it. A build whose endpoint serves a
	// tool that asks needs it; ParseOutputs refuses it without mcp.
	MCPConfirmationKey string `json:"mcpConfirmationKey,omitempty"`

	// MCPInstructions is domain-level instructions returned to MCP clients
	// during initialize when MCP is enabled. ParseOutputs refuses it without
	// mcp or when blank.
	MCPInstructions string `json:"mcpInstructions,omitempty"`

	// ConformanceTrace arms the router's conformance seams (#928): the
	// trace middleware, the operation markers, the auth gate guards, and
	// the router's read of SUPERSCHEMATIC_CONFORMANCE_TRACE. Off, the
	// generated router never references the conformance runtime.
	ConformanceTrace bool `json:"conformanceTrace,omitempty"`

	// Subscriptions configures live subscription transport and resilience
	// settings for @subscribable operations (#927).
	Subscriptions *APISubscriptionsConfig `json:"subscriptions,omitempty"`

	// Standalone writes the API's standalone package beside its server
	// (#1098), at <out>/standalone/<service>: the entry of a self-contained
	// ES module for Node, the script that bundles it, and the two documents
	// a host reads without running it, openapi.json and mcp-manifest.json.
	// A TypeScript API alone takes it; ParseOutputs refuses it on another.
	Standalone bool `json:"standalone,omitempty"`
}

// MinSubscriptionQueueBytes is the smallest outputs.api.subscriptions.maxQueueBytes:
// the least the TypeScript and Rust runtimes hold for a stream.
const MinSubscriptionQueueBytes = 256

// APISubscriptionsConfig configures outputs.api.subscriptions (#927).
type APISubscriptionsConfig struct {
	// SSE enables per-route Server-Sent Events (default true when nil).
	SSE *bool `json:"sse,omitempty"`

	// MultiplexWebSocket is the optional single-socket multiplexed WebSocket
	// endpoint path (for example "/api/subscriptions"). Empty disables it.
	MultiplexWebSocket string `json:"multiplexWebSocket,omitempty"`

	// MaxSubsPerConnection caps concurrent active subscriptions on a single
	// multiplexed WebSocket connection. Nil means 64.
	MaxSubsPerConnection *int `json:"maxSubsPerConnection,omitempty"`

	// DrainJitterMs spreads closed("server_draining") frames uniformly over
	// [0, DrainJitterMs] on SIGTERM/SIGINT so clients do not reconnect in lockstep.
	DrainJitterMs *int `json:"drainJitterMs,omitempty"`

	// SingleflightAuthCacheMs configures an optional short-TTL singleflight
	// cache window in milliseconds for hot connect/auth lookups (such as
	// TeamAuthenticator). Defaults to 0 (disabled).
	SingleflightAuthCacheMs *int `json:"singleflightAuthCacheMs,omitempty"`

	// MaxQueueFrames and MaxQueueBytes bound what a stream, or a
	// multiplexed socket, holds that its client has not read yet: past
	// either the server ends it with closed("slow_consumer"). Nil keeps
	// the runtime's default, 256 frames and 1 MiB.
	MaxQueueFrames *int `json:"maxQueueFrames,omitempty"`
	MaxQueueBytes  *int `json:"maxQueueBytes,omitempty"`
}

// SQLOutputConfig configures the DB kind's sql output. The DDL and the ORM
// are implied by the kind; this block places and owns the generated
// projection view migrations.
type SQLOutputConfig struct {
	// MigrationsDir is where the projection view migrations are written,
	// relative to the service directory. Empty keeps them under
	// <out>/sql/<service>/projections/migrations.
	MigrationsDir string `json:"migrationsDir,omitempty"`

	// ViewOwner is the Postgres role the migrations create the views as
	// (SET ROLE around the view DDL). Empty creates them as the runner.
	ViewOwner string `json:"viewOwner,omitempty"`

	// ViewOwners maps a projection pool schema name to the Postgres role the
	// migrations create that pool's views as, overriding ViewOwner for that
	// pool. Pools absent from the map fall back to ViewOwner.
	ViewOwners map[string]string `json:"viewOwners,omitempty"`

	// SourceSchema is the Postgres schema that holds the tables the views
	// read; the views select schema.table. Empty leaves the tables
	// unqualified.
	SourceSchema string `json:"sourceSchema,omitempty"`

	// Dialects are the databases the service is built for (D27): postgres,
	// and sqlite for sqlite/create.sql and SQLite migration plans. Unset is
	// ["postgres"]. ParseOutputs refuses a list without postgres, since the
	// DB kind always generates the Go ORM, which runs on Postgres.
	Dialects []string `json:"dialects,omitempty"`

	// Encryption names the key of the schema's Encrypted<T> fields (D85).
	// Nil for a service without one; a schema with one needs it.
	Encryption *SQLEncryptionConfig `json:"encryption,omitempty"`

	// SystemActor is who the ORMs' asSystem (TypeScript) and AsSystem (Go)
	// act as (D87). Nil acts as DefaultSystemActorID, named
	// DefaultSystemActorName.
	SystemActor *SQLSystemActorConfig `json:"systemActor,omitempty"`

	// RequireUpdatedBy makes an update of a table with an updatedBy field
	// need an acting user, as a create of a table with createdBy does
	// (D87): the ORMs refuse one without a user where they would leave a
	// nullable updatedBy as it was.
	RequireUpdatedBy bool `json:"requireUpdatedBy,omitempty"`

	// ImportPermission is the permission a write that names its own time
	// needs (#1043, #1044): a TypeScript repository's createOne that gives
	// a row's createdAt and updatedAt, and a save, a commit or a merge of
	// one of the database's version graphs that gives its time. Empty lets
	// nobody: such a write is refused, never written at the clock's time.
	ImportPermission string `json:"importPermission,omitempty"`

	// Search is the database's search index (#740).
	Search *SQLSearchConfig `json:"search,omitempty"`

	// ConformanceTrace arms the repositories' conformance seams (#928):
	// reads of @tenantScoped and @audience tables, and writes of those and
	// of @stateMachine and @fenced tables, record trace steps when a
	// conformance sink is installed. The repositories are the DB
	// service's, which has no outputs.api, so the switch is its own.
	ConformanceTrace bool `json:"conformanceTrace,omitempty"`

	// BehaviorWake places the database's behavior wake table (#1095). Nil
	// writes no wake table and no wake trigger.
	BehaviorWake *SQLBehaviorWakeConfig `json:"behaviorWake,omitempty"`

	// RowRuleViews are the Postgres security_barrier views that hold a
	// table's rows to a row rule for a reader of the database's SQL
	// (#1097), by the table's type. Nil writes none.
	RowRuleViews map[string]SQLRowRuleViewConfig `json:"rowRuleViews,omitempty"`

	// DefaultRowRulePermission, when non-empty, generates a permission-only
	// security_barrier row-rule view (<table>_row_rule) for every eligible
	// DB table not already listed in RowRuleViews. Overrides
	// [sql].default_row_rule_permission in superschematic.toml when set.
	DefaultRowRulePermission string `json:"defaultRowRulePermission,omitempty"`
}

// SQLBehaviorWakeConfig is outputs.sql.behaviorWake (#1095): where the
// wake table of the database a DB service's tables live in is kept.
type SQLBehaviorWakeConfig struct {
	// Schema is the coordination schema that holds the wake table,
	// "<schema>"."behavior_wake", which every schema of the database
	// shares. It is a lowercase Postgres schema name, at most 63 bytes,
	// that neither starts with pg_ nor is information_schema.
	Schema string `json:"schema"`
}

// SQLRowRuleViewConfig is one entry of outputs.sql.rowRuleViews (#1097):
// the row rule a table's view holds its rows to, written as an operation's
// @tableOperation writes one (D108). At least one of By or OverridePermission
// must be set: omitting By yields a permission-only view gated on
// app.subject and OverridePermission.
type SQLRowRuleViewConfig struct {
	// By are the members of the row that name who may reach it: a member
	// that holds a subject, a list of ids, a path through the table's
	// relations, or seat:<name>, a seat of its Seats behavior.
	By []string `json:"by,omitempty"`
	// OverridePermission is the permission whose holder By does not hold
	// back; when By is empty, every caller must hold this permission.
	OverridePermission string `json:"overridePermission,omitempty"`
}

// SQLSearchConfig is outputs.sql.search (#740).
type SQLSearchConfig struct {
	// FoldDiacritics folds the index's words and a search's query, so a
	// word finds its accented forms: on Postgres through unaccent, on
	// SQLite through FTS5's remove_diacritics.
	FoldDiacritics bool `json:"foldDiacritics,omitempty"`

	// Environment copies the index rows of the database's @searchable
	// tables into its environment's search index, which the stack's
	// search database holds: its tables' triggers enqueue every write of
	// a row, and its grants table's every write of a grant, for its
	// worker to copy. Postgres alone.
	Environment bool `json:"environment,omitempty"`

	// EnvironmentIndex makes the database hold its environment's search
	// index, environment_search_index, which a stack names it for with
	// @stack({ search }). Postgres alone.
	EnvironmentIndex bool `json:"environmentIndex,omitempty"`
}

// SQLSystemActorConfig is outputs.sql.systemActor (D87): the user ID the
// ORMs stamp createdBy, updatedBy and deletedBy with for a write no
// request's caller makes, a job's or a worker's, and the name an app shows
// for it. The audit fields hold a user's ID with no foreign key, so the ID
// needs no row of the user table.
type SQLSystemActorConfig struct {
	// ID is a UUID, hyphenated.
	ID string `json:"id"`
	// Name is DefaultSystemActorName when empty.
	Name string `json:"name,omitempty"`
}

// The system actor the ORMs act as unless outputs.sql.systemActor names
// another (D87): the fixed ID the generated Go APIs export as SystemUserID.
const (
	DefaultSystemActorID   = "00000000-0000-4000-8000-000000000000"
	DefaultSystemActorName = "system"
)

// SystemActor is outputs.sql.systemActor with its unset members defaulted,
// and whether the service sets it.
func (o *Outputs) SystemActor() (actor SQLSystemActorConfig, set bool) {
	actor = SQLSystemActorConfig{ID: DefaultSystemActorID, Name: DefaultSystemActorName}
	if o == nil || o.SQL == nil || o.SQL.SystemActor == nil {
		return actor, false
	}
	actor.ID = o.SQL.SystemActor.ID
	if o.SQL.SystemActor.Name != "" {
		actor.Name = o.SQL.SystemActor.Name
	}
	return actor, true
}

// RequireUpdatedBy is outputs.sql.requireUpdatedBy.
func (o *Outputs) RequireUpdatedBy() bool {
	return o != nil && o.SQL != nil && o.SQL.RequireUpdatedBy
}

// ImportPermission is outputs.sql.importPermission, or "" (#1043, #1044).
func (o *Outputs) ImportPermission() string {
	if o == nil || o.SQL == nil {
		return ""
	}
	return o.SQL.ImportPermission
}

// SQLEncryptionConfig is outputs.sql.encryption (D85): where the keys of a
// DB service's Encrypted<T> fields come from.
type SQLEncryptionConfig struct {
	// Key is the @envVars Secret<string> that holds the keys, by the type
	// that declares the field and the field's name, as a stack names the
	// secret: "FieldKeys.FINANCES_DB_KEY". Every API whose servers, jobs
	// and workers open the service's ORM must hold it in its @envVars, so
	// each reads the one secret each environment sets.
	Key string `json:"key"`
}

// SplitEncryptionKey is the declaring type and the field a key of the form
// SQLEncryptionConfig.Key names, and whether it has that form: a type
// name, a dot and a field name.
func SplitEncryptionKey(key string) (typeName, field string, ok bool) {
	typeName, field, ok = strings.Cut(key, ".")
	return typeName, field, ok && identifier(typeName) && identifier(field)
}

func identifier(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		letter := r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !letter && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// EncryptionKey is outputs.sql.encryption.key, or "".
func (o *Outputs) EncryptionKey() string {
	if o == nil || o.SQL == nil || o.SQL.Encryption == nil {
		return ""
	}
	return o.SQL.Encryption.Key
}

// MCPConfirmationKey is outputs.api.mcpConfirmationKey, or "" (D93).
func (o *Outputs) MCPConfirmationKey() string {
	if o == nil || o.API == nil {
		return ""
	}
	return o.API.MCPConfirmationKey
}

// APIConformanceTrace is outputs.api.conformanceTrace on an enabled API
// output (#928).
func (o *Outputs) APIConformanceTrace() bool {
	return o != nil && o.API != nil && o.API.Enabled && o.API.ConformanceTrace
}

// SQLConformanceTrace is outputs.sql.conformanceTrace (#928).
func (o *Outputs) SQLConformanceTrace() bool {
	return o != nil && o.SQL != nil && o.SQL.ConformanceTrace
}

// APIStandalone is outputs.api.standalone on an enabled API output (#1098).
func (o *Outputs) APIStandalone() bool {
	return o != nil && o.API != nil && o.API.Enabled && o.API.Standalone
}

// SQLBehaviorWakeSchema is outputs.sql.behaviorWake.schema, or "" for a
// service with no wake table (#1095).
func (o *Outputs) SQLBehaviorWakeSchema() string {
	if o == nil || o.SQL == nil || o.SQL.BehaviorWake == nil {
		return ""
	}
	return o.SQL.BehaviorWake.Schema
}

// SQLRowRuleViews returns a copy of outputs.sql.rowRuleViews, by table
// type; nil when unset (#1097).
func (o *Outputs) SQLRowRuleViews() map[string]SQLRowRuleViewConfig {
	if o == nil || o.SQL == nil || len(o.SQL.RowRuleViews) == 0 {
		return nil
	}
	out := make(map[string]SQLRowRuleViewConfig, len(o.SQL.RowRuleViews))
	for name, view := range o.SQL.RowRuleViews {
		out[name] = SQLRowRuleViewConfig{By: slices.Clone(view.By), OverridePermission: view.OverridePermission}
	}
	return out
}

// SQLDefaultRowRulePermission returns outputs.sql.defaultRowRulePermission,
// or "" when unset.
func (o *Outputs) SQLDefaultRowRulePermission() string {
	if o == nil || o.SQL == nil {
		return ""
	}
	return o.SQL.DefaultRowRulePermission
}

// MCPInstructions is outputs.api.mcpInstructions, or "".
func (o *Outputs) MCPInstructions() string {
	if o == nil || o.API == nil {
		return ""
	}
	return o.API.MCPInstructions
}

// APISubscriptions returns outputs.api.subscriptions, or nil when unset (#927).
func (o *Outputs) APISubscriptions() *APISubscriptionsConfig {
	if o == nil || o.API == nil {
		return nil
	}
	return o.API.Subscriptions
}

// SubscriptionsSSEEnabled reports whether per-route SSE is enabled (default true).
func (o *Outputs) SubscriptionsSSEEnabled() bool {
	if s := o.APISubscriptions(); s != nil && s.SSE != nil {
		return *s.SSE
	}
	return true
}

// SubscriptionsMultiplexWebSocket returns outputs.api.subscriptions.multiplexWebSocket, or "".
func (o *Outputs) SubscriptionsMultiplexWebSocket() string {
	if s := o.APISubscriptions(); s != nil {
		return s.MultiplexWebSocket
	}
	return ""
}

// SubscriptionsMaxSubsPerConnection returns outputs.api.subscriptions.maxSubsPerConnection, or 64.
func (o *Outputs) SubscriptionsMaxSubsPerConnection() int {
	if s := o.APISubscriptions(); s != nil && s.MaxSubsPerConnection != nil {
		return *s.MaxSubsPerConnection
	}
	return 64
}

// SubscriptionsDrainJitterMs returns outputs.api.subscriptions.drainJitterMs, or 0.
func (o *Outputs) SubscriptionsDrainJitterMs() int {
	if s := o.APISubscriptions(); s != nil && s.DrainJitterMs != nil {
		return *s.DrainJitterMs
	}
	return 0
}

// SubscriptionsSingleflightAuthCacheMs returns outputs.api.subscriptions.singleflightAuthCacheMs, or 0.
func (o *Outputs) SubscriptionsSingleflightAuthCacheMs() int {
	if s := o.APISubscriptions(); s != nil && s.SingleflightAuthCacheMs != nil {
		return *s.SingleflightAuthCacheMs
	}
	return 0
}

// SubscriptionsMaxQueueFrames returns outputs.api.subscriptions.maxQueueFrames,
// or 0 for the runtime's default.
func (o *Outputs) SubscriptionsMaxQueueFrames() int {
	if s := o.APISubscriptions(); s != nil && s.MaxQueueFrames != nil {
		return *s.MaxQueueFrames
	}
	return 0
}

// SubscriptionsMaxQueueBytes returns outputs.api.subscriptions.maxQueueBytes,
// or 0 for the runtime's default.
func (o *Outputs) SubscriptionsMaxQueueBytes() int {
	if s := o.APISubscriptions(); s != nil && s.MaxQueueBytes != nil {
		return *s.MaxQueueBytes
	}
	return 0
}

// SQL dialects outputs.sql.dialects may list (the SqlDialect type in
// @superschematic/schema-config), in the order messages name them.
const (
	SQLDialectPostgres = "postgres"
	SQLDialectSQLite   = "sqlite"
)

// SQLDialectNames lists every SQL dialect.
var SQLDialectNames = []string{SQLDialectPostgres, SQLDialectSQLite}

// checkSQLDialects refuses an outputs.sql.dialects list with an unknown or
// repeated dialect, or without postgres.
func checkSQLDialects(dialects []string) error {
	seen := map[string]bool{}
	for _, dialect := range dialects {
		if !slices.Contains(SQLDialectNames, dialect) {
			return fmt.Errorf("outputs.sql.dialects: unknown dialect %q (want %s)", dialect, strings.Join(SQLDialectNames, " or "))
		}
		if seen[dialect] {
			return fmt.Errorf("outputs.sql.dialects lists %s twice", dialect)
		}
		seen[dialect] = true
	}
	if !seen[SQLDialectPostgres] {
		return errors.New("outputs.sql.dialects must list postgres: the DB kind always generates the Go ORM, which runs on Postgres")
	}
	return nil
}

// API server language and protocol values.
const (
	APILanguageGo         = "GO"
	APILanguageRust       = "RUST"
	APILanguageTypeScript = "TYPESCRIPT"
	APIProtocolREST       = "REST_JSON"
)

// Outputs is the typed interpretation of SchemaConfig.Outputs (the
// SchemaOutputs shape declared by @superschematic/schema-config). The loader carries
// the block as raw data; the generators own its meaning.
type Outputs struct {
	// Types holds per-language type-library switches.
	Types map[string]TargetOutputConfig `json:"types,omitempty"`

	// API configures the REST API server output.
	API *APIOutputConfig `json:"api,omitempty"`

	// SDK holds per-language client SDK switches.
	SDK map[string]TargetOutputConfig `json:"sdk,omitempty"`

	// SQL configures the DB kind's sql output.
	SQL *SQLOutputConfig `json:"sql,omitempty"`

	// CI holds the options of each CI renderer a Stack service's workflow
	// is written by, keyed by the renderer's name (D47).
	CI map[string]CIOptions `json:"ci,omitempty"`

	// Server controls whether a Stack generates server entrypoints,
	// Dockerfiles, and missing implementation scaffolds. Nil (omitted)
	// defaults to enabled; set `{ enabled: false }` for stacks whose services
	// ship their own hand-authored binaries and Dockerfiles.
	Server *TargetOutputConfig `json:"server,omitempty"`

	// Raw holds every key of the block verbatim so extension generators can
	// decode their own section with DecodeOutput.
	Raw map[string]json.RawMessage `json:"-"`
}

// EngineOutputKey is outputs.engine, which configured the engine a DB
// service's engine types ran on (D58) and which ErrEngineOutputs refuses.
const EngineOutputKey = "engine"

// ErrEngineOutputs is the refusal of outputs.engine (D103). It set the
// namespace, mount, access policy, event retention and MCP tool options of
// the engine that kept a DB service's engine types, its types that
// composed a behavior with @behavior. A DB type is a table now, which
// composes its behaviors by implements and field types: an API serves
// their operations through @behaviorOperations, under its own permissions,
// and an operation's @mcp sets its tool's invocation policy.
var ErrEngineOutputs = errors.New("outputs.engine configured the engine a DB service's engine types ran on (D58), and a DB type is a table, which composes its behaviors by implements and field types (D103): an API serves their operations through @behaviorOperations, and an operation's @mcp sets its tool's invocationPolicy; remove outputs.engine")

// ParseOutputs decodes the raw outputs block from schema.config into its
// typed form, rejecting keys no registered generator claims, sections that
// fail their generator's OutputSchema, unknown target languages, an API
// server or SDK whose language has no types output (each imports that
// package), and a CI renderer outputs.ci names that is not registered. The Go ORM's need for the Go types depends on the kind, so
// generator.Run and generator.ExpectedOutputDirs check it.
func ParseOutputs(raw map[string]any, reg *Registry) (*Outputs, error) {
	if raw == nil {
		return &Outputs{}, nil
	}

	if _, ok := raw[EngineOutputKey]; ok {
		return nil, ErrEngineOutputs
	}
	known := reg.OutputKeys()
	for _, key := range slices.Sorted(maps.Keys(raw)) {
		if !slices.Contains(known, key) {
			return nil, fmt.Errorf("outputs block has unknown key %q (expected %s)", key, strings.Join(known, ", "))
		}
	}

	data, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("encoding outputs block: %w", err)
	}

	outputs := &Outputs{}
	if err := json.Unmarshal(data, &outputs.Raw); err != nil {
		return nil, fmt.Errorf("decoding outputs block: %w", err)
	}
	if err := reg.validateOutputSections(outputs.Raw); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, outputs); err != nil {
		return nil, fmt.Errorf("decoding outputs block: %w", err)
	}
	if section, ok := outputs.Raw["ci"]; ok {
		if outputs.CI, err = parseCIOutputs(section, reg); err != nil {
			return nil, err
		}
	}

	for _, lang := range slices.Sorted(maps.Keys(outputs.Types)) {
		if !knownTargetLanguages[lang] {
			return nil, fmt.Errorf("outputs.types has unknown target language %q", lang)
		}
	}
	for _, lang := range slices.Sorted(maps.Keys(outputs.SDK)) {
		if !knownTargetLanguages[lang] {
			return nil, fmt.Errorf("outputs.sdk has unknown target language %q", lang)
		}
		if value := outputs.sdkMember(lang, sdkMCPDispatchKey); value != nil {
			if lang != LangRust {
				return nil, fmt.Errorf("outputs.sdk.%s sets %s, which only the Rust SDK takes: its crate then carries a typed call for each tool, which the other SDKs' tool documents bind at run time", lang, sdkMCPDispatchKey)
			}
			if _, ok := value.(bool); !ok {
				return nil, fmt.Errorf("outputs.sdk.rust.%s must be true or false", sdkMCPDispatchKey)
			}
		}
		if value := outputs.sdkMember(lang, sdkUIKey); value != nil {
			if lang != LangTypeScript {
				return nil, fmt.Errorf("outputs.sdk.%s sets %s, which only the TypeScript SDK takes: its form and record models are TypeScript, for a Site (#699)", lang, sdkUIKey)
			}
			if _, ok := value.(bool); !ok {
				return nil, fmt.Errorf("outputs.sdk.typescript.%s must be true or false", sdkUIKey)
			}
		}
		value := outputs.sdkMember(lang, sdkLazyValidationKey)
		if value == nil {
			continue
		}
		if lang != LangTypeScript {
			return nil, fmt.Errorf("outputs.sdk.%s sets %s, which only the TypeScript SDK takes: it loads superscalar's WebAssembly core in a browser (D82)", lang, sdkLazyValidationKey)
		}
		if _, ok := value.(bool); !ok {
			return nil, fmt.Errorf("outputs.sdk.typescript.%s must be true or false", sdkLazyValidationKey)
		}
	}
	// The API server and each SDK import the types package of their
	// language, which only outputs.types generates. The API language is
	// read after its default; an unsupported one is left to the API
	// generator, which names the supported ones.
	outputs.applyAPIDefaults()
	var missingTypes []error
	if outputs.APIEnabled() {
		if need, ok := apiTypes[outputs.API.Language]; ok && !outputs.TypesEnabled(need.lang) {
			missingTypes = append(missingTypes, fmt.Errorf("outputs.api with language %s needs outputs.types.%s: %s", outputs.API.Language, need.lang, need.use))
		}
	}
	for _, lang := range outputs.EnabledSDKLanguages() {
		if !outputs.TypesEnabled(lang) {
			missingTypes = append(missingTypes, fmt.Errorf("outputs.sdk.%s needs outputs.types.%s: %s", lang, lang, sdkTypesUse[lang]))
		}
	}
	if err := errors.Join(missingTypes...); err != nil {
		return nil, err
	}
	// The standalone package bundles the TypeScript API's package (#1098).
	if outputs.APIStandalone() && outputs.API.Language != APILanguageTypeScript {
		return nil, fmt.Errorf("outputs.api.standalone is set and outputs.api.language is %s: the standalone bundle is the TypeScript API's package bundled for Node; set language to %s, or remove standalone", outputs.API.Language, APILanguageTypeScript)
	}
	// The MCP endpoint's confirmation key names a secret as the encryption
	// key does (D93).
	if key := outputs.MCPConfirmationKey(); key != "" {
		if !outputs.API.MCP {
			return nil, fmt.Errorf("outputs.api.mcpConfirmationKey is set and outputs.api.mcp is off: only the MCP endpoint signs confirmations; turn mcp on, or remove the key (D93)")
		}
		if _, _, ok := SplitEncryptionKey(key); !ok {
			return nil, fmt.Errorf("outputs.api.mcpConfirmationKey %q must name an @envVars Secret<string> by its declaring type and field, such as \"McpKeys.MCP_CONFIRMATION_KEY\" (D93)", key)
		}
	}
	if apiMap, ok := raw["api"].(map[string]any); ok {
		if _, set := apiMap["mcpInstructions"]; set {
			if outputs.API == nil || !outputs.API.MCP {
				return nil, fmt.Errorf("outputs.api.mcpInstructions is set and outputs.api.mcp is off: only the MCP endpoint sends instructions; turn mcp on, or remove mcpInstructions")
			}
			if strings.TrimSpace(outputs.API.MCPInstructions) == "" {
				return nil, fmt.Errorf("outputs.api.mcpInstructions must be a non-empty string")
			}
		}
		if rawSubs, set := apiMap["subscriptions"]; set && rawSubs != nil {
			subBytes, err := json.Marshal(rawSubs)
			if err != nil {
				return nil, fmt.Errorf("outputs.api.subscriptions: %w", err)
			}
			dec := json.NewDecoder(bytes.NewReader(subBytes))
			dec.DisallowUnknownFields()
			var subs APISubscriptionsConfig
			if err := dec.Decode(&subs); err != nil {
				return nil, fmt.Errorf("outputs.api.subscriptions: %w", err)
			}
			if subs.MultiplexWebSocket != "" {
				if !strings.HasPrefix(subs.MultiplexWebSocket, "/") || strings.ContainsAny(subs.MultiplexWebSocket, " \t\r\n?#") {
					return nil, fmt.Errorf("outputs.api.subscriptions.multiplexWebSocket %q must be an absolute URL path starting with '/' and containing no whitespace, query, or fragment", subs.MultiplexWebSocket)
				}
			}
			if subs.MaxSubsPerConnection != nil && *subs.MaxSubsPerConnection < 1 {
				return nil, fmt.Errorf("outputs.api.subscriptions.maxSubsPerConnection must be at least 1, not %d", *subs.MaxSubsPerConnection)
			}
			if subs.DrainJitterMs != nil && *subs.DrainJitterMs < 0 {
				return nil, fmt.Errorf("outputs.api.subscriptions.drainJitterMs must be at least 0, not %d", *subs.DrainJitterMs)
			}
			if subs.SingleflightAuthCacheMs != nil && *subs.SingleflightAuthCacheMs < 0 {
				return nil, fmt.Errorf("outputs.api.subscriptions.singleflightAuthCacheMs must be at least 0, not %d", *subs.SingleflightAuthCacheMs)
			}
			// The TypeScript and Rust runtimes hold at least one frame
			// and 256 bytes whatever they are given; a smaller bound is
			// refused here, so the three languages keep the same one.
			if subs.MaxQueueFrames != nil && *subs.MaxQueueFrames < 1 {
				return nil, fmt.Errorf("outputs.api.subscriptions.maxQueueFrames must be at least 1, not %d", *subs.MaxQueueFrames)
			}
			if subs.MaxQueueBytes != nil && *subs.MaxQueueBytes < MinSubscriptionQueueBytes {
				return nil, fmt.Errorf("outputs.api.subscriptions.maxQueueBytes must be at least %d, not %d", MinSubscriptionQueueBytes, *subs.MaxQueueBytes)
			}
		}
	}

	// outputs.sql is read strictly: a misspelt key would otherwise leave
	// the migrations in the output root or the views owned by the runner
	// without a word.
	if section, ok := outputs.Raw["sql"]; ok {
		dec := json.NewDecoder(bytes.NewReader(section))
		dec.DisallowUnknownFields()
		var sql SQLOutputConfig
		if err := dec.Decode(&sql); err != nil {
			return nil, fmt.Errorf("outputs.sql: %w", err)
		}
		// An empty list is given and lacks postgres; only an absent one
		// takes the default.
		if sql.Dialects != nil {
			if err := checkSQLDialects(sql.Dialects); err != nil {
				return nil, err
			}
		}
		if e := sql.Encryption; e != nil {
			if _, _, ok := SplitEncryptionKey(e.Key); !ok {
				return nil, fmt.Errorf("outputs.sql.encryption.key %q must name an @envVars Secret<string> by its declaring type and field, such as \"FieldKeys.FINANCES_DB_KEY\"", e.Key)
			}
		}
		// A permission is compared by its name: one with a space around
		// it is a name no caller holds, so nobody would import and
		// nothing would say why.
		if p := sql.ImportPermission; p != strings.TrimSpace(p) {
			return nil, fmt.Errorf("outputs.sql.importPermission %q must not have surrounding whitespace", p)
		}
		// A wake table with no schema is one nobody reads: an empty name is
		// refused here, and the name's shape where the DDL is written
		// (sqlgen).
		if w := sql.BehaviorWake; w != nil && w.Schema == "" {
			return nil, fmt.Errorf("outputs.sql.behaviorWake.schema must name the Postgres schema that holds the database's wake table")
		}
		for _, name := range slices.Sorted(maps.Keys(sql.RowRuleViews)) {
			view := sql.RowRuleViews[name]
			if len(view.By) == 0 && view.OverridePermission == "" {
				return nil, fmt.Errorf("outputs.sql.rowRuleViews.%s must set by, overridePermission, or both", name)
			}
			for _, member := range view.By {
				if member == "" {
					return nil, fmt.Errorf("outputs.sql.rowRuleViews.%s.by must not contain an empty member", name)
				}
			}
			if p := view.OverridePermission; p != strings.TrimSpace(p) {
				return nil, fmt.Errorf("outputs.sql.rowRuleViews.%s.overridePermission %q must not have surrounding whitespace", name, p)
			}
		}
		if p := sql.DefaultRowRulePermission; p != "" {
			if p != strings.TrimSpace(p) || strings.ContainsAny(p, " \t\n\r\x00") {
				return nil, fmt.Errorf("outputs.sql.defaultRowRulePermission %q must not contain whitespace or control characters", p)
			}
		}
	}

	return outputs, nil
}

// validateOutputSections checks each section of the outputs block against
// the OutputSchema of the generator that claims its key, in registration
// order so the first error is stable.
func (r *Registry) validateOutputSections(sections map[string]json.RawMessage) error {
	for _, name := range r.generatorOrder {
		spec := r.generators[name]
		section, ok := sections[spec.OutputKey]
		if !ok || spec.compiledOutput == nil {
			continue
		}
		if err := jsonschemas.Validate(spec.compiledOutput, section); err != nil {
			return fmt.Errorf("outputs.%s: %w", spec.OutputKey, err)
		}
	}
	return nil
}

// DecodeOutput decodes outputs.<key> into v. A missing key leaves v
// untouched and returns nil.
func DecodeOutput(o *Outputs, key string, v any) error {
	if o == nil {
		return nil
	}
	section, ok := o.Raw[key]
	if !ok {
		return nil
	}
	if err := json.Unmarshal(section, v); err != nil {
		return fmt.Errorf("decoding outputs.%s: %w", key, err)
	}
	return nil
}

func (o *Outputs) applyAPIDefaults() {
	if o == nil || o.API == nil || !o.API.Enabled {
		return
	}
	if o.API.Protocol == "" {
		o.API.Protocol = APIProtocolREST
	}
	if o.API.Language == "" {
		o.API.Language = APILanguageGo
	}
}

// TypesEnabled reports whether the type library for lang is enabled.
func (o *Outputs) TypesEnabled(lang string) bool {
	return o != nil && o.Types[lang].Enabled
}

// SDKEnabled reports whether the client SDK for lang is enabled.
func (o *Outputs) SDKEnabled(lang string) bool {
	return o != nil && o.SDK[lang].Enabled
}

// sdkLazyValidationKey is the member of outputs.sdk.typescript that loads
// the SDK's validators lazily (D82).
const sdkLazyValidationKey = "lazyValidation"

// SDKLazyValidation reports whether outputs.sdk.typescript sets
// lazyValidation: the TypeScript SDK loads its types package's validators
// and parsers, and superscalar's WebAssembly core with them, on its first
// call (D82).
func (o *Outputs) SDKLazyValidation() bool {
	lazy, _ := o.sdkMember(LangTypeScript, sdkLazyValidationKey).(bool)
	return lazy
}

// sdkUIKey is the member of outputs.sdk.typescript that writes the API's
// form and record models beside its SDK (#699).
const sdkUIKey = "ui"

// SDKUI reports whether outputs.sdk.typescript sets ui: the build writes
// the API's form and record models, typed from its schema, and React's
// components over them, as a package beside its TypeScript SDK (#699),
// which a Site that calls the API imports.
func (o *Outputs) SDKUI() bool {
	if !o.SDKEnabled(LangTypeScript) {
		return false
	}
	ui, _ := o.sdkMember(LangTypeScript, sdkUIKey).(bool)
	return ui
}

// sdkMCPDispatchKey is the member of outputs.sdk.rust that adds the tool
// dispatch to the Rust SDK.
const sdkMCPDispatchKey = "mcpDispatch"

// RustSDKMCPDispatch reports whether outputs.sdk.rust sets mcpDispatch:
// the Rust SDK's crate carries src/tool_dispatch.rs, a typed call for each
// tool of tools/schema.json by its name, for an MCP server written in Rust
// that serves the SDK's tools through the SDK.
func (o *Outputs) RustSDKMCPDispatch() bool {
	dispatch, _ := o.sdkMember(LangRust, sdkMCPDispatchKey).(bool)
	return dispatch
}

// sdkMember returns the member key of outputs.sdk.<lang> as written, or
// nil.
func (o *Outputs) sdkMember(lang, key string) any {
	if o == nil || o.Raw["sdk"] == nil {
		return nil
	}
	var sdk map[string]map[string]any
	if err := json.Unmarshal(o.Raw["sdk"], &sdk); err != nil {
		return nil
	}
	return sdk[lang][key]
}

// SQLMigrationsDir returns outputs.sql.migrationsDir, relative to the
// service directory ("" when unset).
func (o *Outputs) SQLMigrationsDir() string {
	if o == nil || o.SQL == nil {
		return ""
	}
	return o.SQL.MigrationsDir
}

// SQLViewOwner returns outputs.sql.viewOwner ("" when unset).
func (o *Outputs) SQLViewOwner() string {
	if o == nil || o.SQL == nil {
		return ""
	}
	return o.SQL.ViewOwner
}

// SQLViewOwners returns a copy of outputs.sql.viewOwners (nil when unset).
func (o *Outputs) SQLViewOwners() map[string]string {
	if o == nil || o.SQL == nil || len(o.SQL.ViewOwners) == 0 {
		return nil
	}
	return maps.Clone(o.SQL.ViewOwners)
}

// SQLSourceSchema returns outputs.sql.sourceSchema ("" when unset).
func (o *Outputs) SQLSourceSchema() string {
	if o == nil || o.SQL == nil {
		return ""
	}
	return o.SQL.SourceSchema
}

// SQLDialects returns outputs.sql.dialects, or ["postgres"] when unset.
func (o *Outputs) SQLDialects() []string {
	if o == nil || o.SQL == nil || o.SQL.Dialects == nil {
		return []string{SQLDialectPostgres}
	}
	return append([]string(nil), o.SQL.Dialects...)
}

// SQLDialect reports whether outputs.sql.dialects lists dialect.
func (o *Outputs) SQLDialect(dialect string) bool {
	return slices.Contains(o.SQLDialects(), dialect)
}

// CIRenderers returns the names of the CI renderers outputs.ci names,
// sorted.
func (o *Outputs) CIRenderers() []string {
	if o == nil {
		return nil
	}
	return keysOf(o.CI)
}

// APIEnabled reports whether the REST API server output is enabled.
func (o *Outputs) APIEnabled() bool {
	return o != nil && o.API != nil && o.API.Enabled
}

// EnabledTypeLanguages returns the sorted list of languages with type output enabled.
func (o *Outputs) EnabledTypeLanguages() []string {
	return enabledLanguages(o.Types)
}

// EnabledSDKLanguages returns the sorted list of languages with SDK output enabled.
func (o *Outputs) EnabledSDKLanguages() []string {
	return enabledLanguages(o.SDK)
}

func enabledLanguages(m map[string]TargetOutputConfig) []string {
	var langs []string
	for lang, cfg := range m {
		if cfg.Enabled {
			langs = append(langs, lang)
		}
	}
	sort.Strings(langs)
	return langs
}
