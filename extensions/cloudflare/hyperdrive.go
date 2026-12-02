package cloudflare

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The Hyperdrive platform (D92): a database deployable whose DB service
// lists postgres first is a database of a Postgres outside Cloudflare, such
// as Neon, Supabase or Cloud SQL, which the target's Workers reach through a
// Hyperdrive config: a pool Cloudflare keeps near the database, and a
// connection string it hands each Worker that binds it. The config holds
// the origin's address and its user's password, which Cloudflare never
// gives back, so it lives outside the graph, as a Secrets Store secret does
// (section 18.4): the person creates it once, in the dashboard or with
// wrangler, and names its id in the database's settings, `hyperdrive`. No
// node is the database's: the origin is the person's, and so are its
// backups and its size.
//
// A sql edge from a server, a job or a worker on Workers derives the
// config's binding, `hyperdrive: {binding, config}`, which the Workers
// platform writes as the version's hyperdrive binding beside the field's
// variables; the Worker connects as the config's user, who reads and writes
// the database. The migration runner migrates the origin from the deploying
// machine with its connection string, which the shell holds in
// OriginEnv(<db>), after checking that the config names the same database
// and does not cache reads unless the settings say it may (migrations.go).
// The origin's DDL creates pgvector's extension when a table has a vector
// column (D84), which Neon, Supabase and Cloud SQL ship.

// HyperdrivePlatform places a database on a Postgres outside Cloudflare,
// reached through a Hyperdrive config.
const HyperdrivePlatform = "cloudflare.hyperdrive"

// The connectors of a sql edge to a database on Hyperdrive, from a server
// on Workers, a job on Cron Triggers and a worker on the drainer platform:
// each derives the config's binding.
const (
	HyperdriveConnector        = "cloudflare.workers-hyperdrive"
	CronHyperdriveConnector    = "cloudflare.cron-hyperdrive"
	DrainerHyperdriveConnector = "cloudflare.drainer-hyperdrive"
)

// OriginEnvPrefix begins the variable of the deploying machine's shell
// that holds a database's origin connection string, which the migration
// runner migrates the database with.
const OriginEnvPrefix = "HYPERDRIVE_ORIGIN_"

// OriginEnv is the variable that holds the origin connection string of the
// DB service db, in upper snake case: `HYPERDRIVE_ORIGIN_FINANCES_DB`. A
// generated CI's deploy job reads it from the GitHub secret of that name
// with the stack's and the environment's after it (ci.go).
func OriginEnv(db string) string { return OriginEnvPrefix + screaming(db) }

// NodeModulesDate is the compatibility date from which workerd gives a
// Worker Node's modules with no flag (nodejs_compat's default date). A
// version that binds a Hyperdrive config or runs the identity runtime
// imports Node's modules, so one whose date is earlier names nodejs_compat.
const NodeModulesDate = "2026-08-04"

// hyperdriveSettings is the schema of a database's settings on Hyperdrive:
// the default id of its Hyperdrive config (`hyperdrive`, 32 hexadecimal digits
// from the dashboard or wrangler), an optional per-API or per-deployable map
// of least-privilege Hyperdrive config ids (`hyperdriveByAPI`, D92), and
// `caching`, whether the config may serve a read from its cache, off unless
// it says so.
const hyperdriveSettings = `{
  "type": "object",
  "properties": {
    "hyperdrive": {"type": "string", "pattern": "^[0-9a-f]{32}$"},
    "hyperdriveByAPI": {
      "type": "object",
      "propertyNames": {"minLength": 1},
      "additionalProperties": {"type": "string", "pattern": "^[0-9a-f]{32}$"}
    },
    "caching": {"type": "boolean"}
  },
  "additionalProperties": false
}`

// hyperdrivePlatform is the Hyperdrive platform's spec.
func hyperdrivePlatform() registry.PlatformSpec {
	return registry.PlatformSpec{
		Name:     HyperdrivePlatform,
		Kind:     ir.DeployableDatabase,
		Dialects: []string{registry.SQLDialectPostgres},
		Settings: json.RawMessage(hyperdriveSettings),
		// The name a person gives the database's Hyperdrive config, as
		// every name in the account is the stack's and the environment's.
		NameOf: func(ctx registry.PlatformContext) any {
			return accountName(ctx.Environment, ctx.Deployable.Name)
		},
		AddressOf: func(registry.PlatformContext) any { return nil },
		Lower:     lowerHyperdrive,
	}
}

// hyperdriveConfigOf is the default id of the Hyperdrive config a database's
// settings name, or "".
func hyperdriveConfigOf(d ir.ResolvedDeployable) string {
	id, _ := d.Settings["hyperdrive"].(string)
	return id
}

// hyperdriveByAPIOf returns the per-API (or per-deployable) Hyperdrive config
// id map configured on d, or nil when unset.
func hyperdriveByAPIOf(d ir.ResolvedDeployable) map[string]string {
	raw, ok := d.Settings["hyperdriveByAPI"]
	if !ok || raw == nil {
		return nil
	}
	switch m := raw.(type) {
	case map[string]string:
		if len(m) == 0 {
			return nil
		}
		return maps.Clone(m)
	case map[string]any:
		if len(m) == 0 {
			return nil
		}
		out := make(map[string]string, len(m))
		for k, v := range m {
			if s, ok := v.(string); ok && s != "" {
				out[k] = s
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return nil
}

// hyperdriveConfigsOf returns every distinct Hyperdrive config id named by d's
// settings (the default hyperdrive first when set, followed by hyperdriveByAPI
// values in sorted key order).
func hyperdriveConfigsOf(d ir.ResolvedDeployable) []string {
	var out []string
	add := func(id string) {
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	add(hyperdriveConfigOf(d))
	byAPI := hyperdriveByAPIOf(d)
	for _, k := range slices.Sorted(maps.Keys(byAPI)) {
		add(byAPI[k])
	}
	return out
}

// hyperdriveConfigLabel formats d's referenced Hyperdrive config ids for log
// and error messages.
func hyperdriveConfigLabel(d ir.ResolvedDeployable) string {
	configs := hyperdriveConfigsOf(d)
	if len(configs) == 1 {
		return "Hyperdrive config " + configs[0]
	}
	return "Hyperdrive configs " + strings.Join(configs, ", ")
}

// hyperdriveConfigFor resolves the Hyperdrive config id that caller deployable
// from binds when connecting to database to:
//   - an explicit entry for from.Name in hyperdriveByAPI wins (matching a
//     single-API server, a specific job or worker, or an explicit multi-API
//     server override);
//   - otherwise each API in from.Services resolves to hyperdriveByAPI[svc.Name]
//     falling back to the default hyperdrive setting; all served APIs must
//     agree on one non-empty config id.
func hyperdriveConfigFor(env registry.StackEnvironment, from, to ir.ResolvedDeployable) (string, error) {
	def := hyperdriveConfigOf(to)
	byAPI := hyperdriveByAPIOf(to)
	if len(byAPI) == 0 {
		if def == "" {
			return "", registry.Unrealizable("%s", noHyperdriveConfig(env, to))
		}
		return def, nil
	}
	if id := byAPI[from.Name]; id != "" {
		return id, nil
	}
	if len(from.Services) == 0 {
		if def != "" {
			return def, nil
		}
		return "", registry.Unrealizable("database %s is on %s, and environment %s's settings of it name no Hyperdrive config for %s %s (hyperdriveByAPI does not name %s and hyperdrive is unset); add %s to hyperdriveByAPI or set a default hyperdrive: \"<id>\"",
			to.Name, HyperdrivePlatform, env.Name, from.Kind, from.Name, from.Name, from.Name)
	}
	var chosen, chosenAPI string
	var missing, conflicts []string
	for _, svc := range from.Services {
		id := byAPI[svc.Name]
		if id == "" {
			id = def
		}
		if id == "" {
			missing = append(missing, svc.Name)
			continue
		}
		if chosen == "" {
			chosen = id
			chosenAPI = svc.Name
		} else if id != chosen {
			conflicts = append(conflicts, fmt.Sprintf("%s -> %s", svc.Name, id))
		}
	}
	if len(conflicts) > 0 {
		parts := append([]string{fmt.Sprintf("%s -> %s", chosenAPI, chosen)}, conflicts...)
		return "", registry.Unrealizable("database %s has conflicting Hyperdrive configs for %s %s (%s): one Worker binds one Hyperdrive config per database; run those APIs on separate servers or map %s in hyperdriveByAPI",
			to.Name, from.Kind, from.Name, strings.Join(parts, ", "), from.Name)
	}
	if len(missing) > 0 {
		if chosen != "" {
			return "", registry.Unrealizable("database %s maps %s to Hyperdrive config %s in hyperdriveByAPI, while %s has none and hyperdrive is unset, and %s %s serves both: run them on separate servers, set hyperdrive, or map %s in hyperdriveByAPI",
				to.Name, chosenAPI, chosen, strings.Join(missing, ", "), from.Kind, from.Name, from.Name)
		}
		return "", registry.Unrealizable("database %s is on %s, and environment %s's settings of it name no Hyperdrive config for %s %s (%s): hyperdriveByAPI does not name it and hyperdrive is unset; add it to hyperdriveByAPI or set a default hyperdrive: \"<id>\"",
			to.Name, HyperdrivePlatform, env.Name, from.Kind, from.Name, strings.Join(missing, ", "))
	}
	return chosen, nil
}

// lowerHyperdrive lowers a database on Hyperdrive to no node, and refuses,
// as unrealizable, a database whose settings name no Hyperdrive config, one
// that hosts more than one DB service, which one config cannot reach, and
// one in a parameterized environment, whose members would share the
// origin's database and migrate it under each other.
func lowerHyperdrive(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	if len(env.Parameters) > 0 {
		return registry.Lowered{}, registry.Unrealizable("database %s is on %s in environment %s, whose members, one per value of %s, would share its origin's database and each migrate it: a Hyperdrive config reaches one database the person made; give a parameterized environment a database of its own per member, on D1 with sqlite listed first, or leave the database out of it",
			d.Name, HyperdrivePlatform, env.Name, strings.Join(env.Parameters, ", "))
	}
	if len(d.Services) != 1 {
		var hosted []string
		for _, s := range d.Services {
			hosted = append(hosted, s.Name)
		}
		return registry.Lowered{}, registry.Unrealizable("database %s hosts %s, and a Hyperdrive config reaches one database of its origin; give each DB service a database of its own", d.Name, strings.Join(hosted, ", "))
	}
	if len(hyperdriveConfigsOf(d)) == 0 {
		return registry.Lowered{}, registry.Unrealizable("%s", noHyperdriveConfig(env, d))
	}
	return registry.Lowered{}, nil
}

// noHyperdriveConfig says that database d of env names no Hyperdrive
// config, and how to make one: what the platform's lowering and each
// connector to it refuse.
func noHyperdriveConfig(env registry.StackEnvironment, d ir.ResolvedDeployable) string {
	db := d.Name
	if len(d.Services) == 1 {
		db = d.Services[0].Name
	}
	return fmt.Sprintf("database %s is on %s, a Postgres outside Cloudflare that Workers reach through a Hyperdrive config, and environment %s's settings of it name none: create one for the origin's database, with caching off, in the dashboard (Storage & databases, Hyperdrive) or with `wrangler hyperdrive create %v --connection-string=\"$%s\" --caching-disabled`, and set its id in the settings, hyperdrive: \"<id>\"",
		d.Name, HyperdrivePlatform, env.Name, literalText(d.ResourceName), OriginEnv(db))
}

// connectHyperdrive derives the Hyperdrive binding a Worker reaches its
// database through (D92): `hyperdrive: {binding, config}`, the binding
// named after the edge's field and the config resolved for ctx.From from
// hyperdriveByAPI or the default hyperdrive setting. The Workers platform
// writes it as the version's `{type: "hyperdrive", name, id}` binding. The
// edge needs no resource: the Worker connects as the config's user.
func connectHyperdrive(ctx registry.ConnectorContext) (registry.Connected, error) {
	id, err := hyperdriveConfigFor(ctx.Environment, ctx.From, ctx.To)
	if err != nil {
		return registry.Connected{}, err
	}
	return registry.Connected{Value: ir.DatabaseConnection{Hyperdrive: &ir.HyperdriveConnection{
		Binding: ctx.Edge.Field,
		Config:  id,
	}}}, nil
}
