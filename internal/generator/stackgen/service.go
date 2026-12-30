package stackgen

import (
	"fmt"
	"slices"
	"sort"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Service reads what resolution needs to know about one service
// (docs/stack-model.md, section 6.10) from its IR and the outputs block of
// its config:
//
//   - authDb, dependencies, calls and buckets from ir.Schema. The IR keeps
//     authDb's name, and the handle it held names a DB service;
//   - an API's outputs.api.language and a DB's outputs.sql.dialects;
//   - an API's operations, each with what admits a caller to it
//     (stack.OperationsOf), against which the resolver checks each edge to
//     the API (D37);
//   - an API's @envVars type, read as the env loaders read it
//     (envgen), with each field's Secret, Default and InheritedFrom;
//   - an API's jobs, each a deployable of the stack (D52);
//   - an API's workers, each a deployable of the stack, and a DB's
//     queues, which a worker's queue is one of (D53);
//   - an API's derivers, each a deployable of the stack, and a DB's
//     tables that implement Derived, which a deriver fills (D146);
//   - an API's apps, each a deployable of the stack, with the extensions
//     its build needs (D78);
//   - an API's provider slots and the runtime provider packages its
//     config lists (D159). The runtime features it uses need the registry
//     and its databases, and RuntimeFeaturesOf reads them.
//
// dependencies are the schemas the service imports types from, by service
// name, so that the default of an imported enum field reads as its value.
func Service(schema *ir.Schema, outputs *registry.Outputs, dependencies map[string]*ir.Schema) (stack.Service, error) {
	svc := stack.Service{
		Name:         schema.Name,
		Kind:         schema.Kind,
		Dependencies: schema.Dependencies,
		Calls:        schema.Calls,
		Buckets:      schema.Buckets,
		MemoryStores: schema.MemoryStores,
	}
	if schema.AuthDB != "" {
		svc.AuthDB = &ir.ServiceRef{Name: schema.AuthDB, Kind: ir.SchemaKindDB}
	}
	switch schema.Kind {
	case ir.SchemaKindAPI:
		if outputs.APIEnabled() {
			svc.Language = outputs.API.Language
		}
		config, err := configOf(schema, dependencies)
		if err != nil {
			return stack.Service{}, err
		}
		svc.Config = config
		svc.ClientVersions = schema.ClientVersions
		for _, set := range schema.OperationSets {
			if set != nil && set.UserSessions != nil && set.UserSessions.OAuth != nil {
				svc.OAuth = true
				break
			}
		}
		if svc.ProviderSlots, err = schema.ProviderSlotsOf(); err != nil {
			return stack.Service{}, err
		}
		svc.Providers = schema.Providers
		svc.Operations = stack.OperationsOf(schema)
		if schema.HasSubscribableOperations() {
			svc.Subscribable = true
			svc.MaxSubscriptionLifetimeSeconds = schema.MaxSubscribableLifetimeSeconds()
		}
		for _, job := range schema.Jobs {
			if job != nil {
				fact := *job
				fact.Comment = ""
				svc.Jobs = append(svc.Jobs, fact)
			}
		}
		for _, worker := range schema.Workers {
			if worker != nil {
				fact := *worker
				fact.Comment = ""
				svc.Workers = append(svc.Workers, fact)
			}
		}
		for _, deriver := range schema.Derivers {
			if deriver != nil {
				fact := *deriver
				fact.Comment = ""
				svc.Derivers = append(svc.Derivers, fact)
			}
		}
		for _, app := range schema.Apps {
			if app != nil {
				fact := *app
				fact.Comment = ""
				svc.Apps = append(svc.Apps, fact)
			}
		}
	case ir.SchemaKindDB:
		svc.Dialects = outputs.SQLDialects()
		svc.Vectors = hasVectorColumns(schema)
		svc.Rules = apigen.DeclaresTableBehaviors(schema)
		svc.VersionGraph = apigen.DeclaresVersionGraph(schema)
		_, _, svc.FormulaSources = schema.FindFormulaSource()
		svc.FieldKeys = outputs.EncryptionKey()
		svc.Searchable = len(schema.SearchableTables()) > 0
		svc.SearchEnvironment = schema.SearchesEnvironment()
		svc.EnvironmentIndex = schema.EnvironmentSearchIndex() != nil
		for _, td := range schema.Queues() {
			svc.Queues = append(svc.Queues, td.Name)
			if td.BehaviorQueue != nil {
				if svc.BehaviorQueues == nil {
					svc.BehaviorQueues = map[string]ir.BehaviorQueue{}
				}
				svc.BehaviorQueues[td.Name] = ir.BehaviorQueue{Row: td.BehaviorQueue.Row, Kind: td.BehaviorQueue.Kind}
			}
			if td.SQLName != "" {
				if svc.QueueTables == nil {
					svc.QueueTables = map[string]string{}
				}
				svc.QueueTables[td.Name] = sqlutil.QueueTableName(td)
			}
			if td.Queue.Dedupes() {
				if svc.QueueKeys == nil {
					svc.QueueKeys = map[string][]string{}
				}
				svc.QueueKeys[td.Name] = sqlutil.QueueKeyColumns(td)
			}
		}
		svc.DerivedTables = codegen.DerivedTables(schema)
		svc.DerivedModels = codegen.DerivedModels(schema)
		if trust := schema.NotifierTable(ir.NotifierChannelTrust); trust != nil && trust.SeedRows != nil {
			for _, row := range trust.SeedRows.Rows {
				if kind, ok := row["channelKind"].(string); ok && kind != "" && !slices.Contains(svc.ChannelTrustKinds, kind) {
					svc.ChannelTrustKinds = append(svc.ChannelTrustKinds, kind)
				}
			}
			sort.Strings(svc.ChannelTrustKinds)
		}
	case ir.SchemaKindSite:
		// Its calls are the APIs its code calls from the browser; where its
		// code is, the stack's build reads with SiteOf (D55).
	}
	return svc, nil
}

// hasVectorColumns reports whether a table or queue of schema has a vector(n)
// or vector(n)[] column (D84).
func hasVectorColumns(schema *ir.Schema) bool {
	scalarTypes := sqlutil.ScalarSQLTypes(schema)
	for _, td := range append(sqlutil.TableTypes(schema), schema.Queues()...) {
		for _, fd := range td.Fields {
			col := sqlutil.ColumnType(schema, fd, scalarTypes)
			if sqlutil.IsVectorType(col) || sqlutil.IsVectorArrayType(col) {
				return true
			}
		}
	}
	return false
}

// configOf reads a service's @envVars type, or nil when it has none.
func configOf(schema *ir.Schema, dependencies map[string]*ir.Schema) (*stack.Config, error) {
	contract, err := envgen.GenerateWithOptions(schema, envgen.Options{SchemaName: schema.Name, Dependencies: dependencies})
	if err != nil {
		return nil, fmt.Errorf("service %s: @envVars: %w", schema.Name, err)
	}
	if contract == nil {
		return nil, nil
	}
	declaredBy := map[string]string{}
	if td := schema.Types[contract.TypeName]; td != nil {
		for _, field := range td.Fields {
			declaredBy[field.Name] = field.InheritedFrom
		}
	}
	config := &stack.Config{Type: contract.TypeName}
	for _, f := range contract.Fields {
		field := stack.ConfigField{
			Name:          f.Key,
			Required:      f.Required,
			Secret:        f.Secret,
			InheritedFrom: declaredBy[f.Key],
		}
		if f.HasDefault {
			value := f.DefaultValue
			field.Default = &value
		}
		config.Fields = append(config.Fields, field)
	}
	return config, nil
}
