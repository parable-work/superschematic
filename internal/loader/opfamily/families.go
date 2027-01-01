// Package opfamily lists the operation sets the loader fills. One order
// governs database selection, TypeScript decorator recognition and the
// checks and expansions that precede verification.
package opfamily

import (
	"github.com/parable-work/superschematic/internal/loader/accessgrantsops"
	"github.com/parable-work/superschematic/internal/loader/batchops"
	"github.com/parable-work/superschematic/internal/loader/behaviorops"
	"github.com/parable-work/superschematic/internal/loader/erasureops"
	"github.com/parable-work/superschematic/internal/loader/graphops"
	"github.com/parable-work/superschematic/internal/loader/importops"
	"github.com/parable-work/superschematic/internal/loader/moderationops"
	"github.com/parable-work/superschematic/internal/loader/rowfeatureops"
	"github.com/parable-work/superschematic/internal/loader/shareops"
	"github.com/parable-work/superschematic/internal/loader/triageops"
	"github.com/parable-work/superschematic/internal/loader/verify"
	"github.com/parable-work/superschematic/internal/loader/webhookops"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

type marker struct {
	decorator string
	origin    string
	is        func(*ir.OperationSet) bool
	why       string
}

// Message describes a class-level refusal. The TypeScript walker supplies
// its location and verification supplies the same wording as for data files.
type Message func(*ir.OperationSet, verify.OperationsProblem) string

// A step can serve several decorators (share links and invitations), or
// add to existing operations without introducing a new class.
type step struct {
	markers []marker
	message Message
	check   func(*ir.Schema, verify.Input) *verify.Result
	expand  func(*ir.Schema, *ir.Schema, *registry.Registry) ([]string, error)
	// Importers also add external view types. Data formats may have none yet.
	imports bool
}

var steps = []step{
	{
		markers: []marker{{"behaviorOperations", ir.OriginBehavior, (*ir.OperationSet).IsBehaviorOperations, "whose tables its @behaviorOperations sets name"}},
		message: verify.BehaviorOperationsMessage,
		check:   verify.CheckBehaviorOperations,
		expand:  behaviorops.Expand,
	},
	// Add create parameters after behavior operations and before graphs.
	{check: verify.CheckTableCreateBehaviors, expand: behaviorops.ExpandCreateBehaviors},
	{
		markers: []marker{{"graphOperations", ir.OriginGraphOperations, (*ir.OperationSet).IsGraphOperations, "whose version graphs its @graphOperations sets serve"}},
		message: verify.GraphOperationsMessage,
		check:   verify.CheckGraphOperations,
		expand:  graphops.Expand,
	},
	{
		markers: []marker{{"rowFeatureOperations", ir.OriginRowFeatures, (*ir.OperationSet).IsRowFeatureOperations, "whose tables' references and files its @rowFeatureOperations sets serve"}},
		message: verify.RowFeatureOperationsMessage,
		check:   verify.CheckRowFeatureOperations,
		expand:  rowfeatureops.Expand,
	},
	{
		markers: []marker{{"triageOperations", ir.OriginTriage, (*ir.OperationSet).IsTriageOperations, "whose inbound path's triage its @triageOperations set serves"}},
		message: verify.TriageOperationsMessage,
		check:   verify.CheckTriageOperations,
		expand:  triageops.Expand,
	},
	{
		markers: []marker{{"accessGrantsOperations", ir.OriginAccessGrantsOperations, (*ir.OperationSet).IsAccessGrantsOperations, "whose active grants its @accessGrantsOperations set lists"}},
		message: verify.AccessGrantsOperationsMessage,
		check:   verify.CheckAccessGrantsOperations,
		expand:  accessgrantsops.Expand,
	},
	{
		markers: []marker{
			{"shareLinkOperations", ir.OriginShareLinkOperations, (*ir.OperationSet).IsShareLinkOperations, "whose tables' share links its @shareLinkOperations sets serve"},
			{"invitationOperations", ir.OriginInvitationOperations, (*ir.OperationSet).IsInvitationOperations, "whose tables' invitations its @invitationOperations sets serve"},
		},
		message: verify.ShareOperationsMessage,
		check:   verify.CheckShareOperations,
		expand:  shareops.Expand,
	},
	{
		markers: []marker{{"erasureOperations", ir.OriginErasure, (*ir.OperationSet).IsErasureOperations, "whose @erasureRoot tables its @erasureOperations sets erase"}},
		message: verify.ErasureOperationsMessage,
		check:   verify.CheckErasureOperations,
		expand:  erasureops.Expand,
	},
	{
		markers: []marker{{"moderationOperations", ir.OriginModeration, (*ir.OperationSet).IsModerationOperations, "whose reportable tables and moderation tables its @moderationOperations set serves"}},
		message: verify.ModerationOperationsMessage,
		check:   verify.CheckModerationOperations,
		expand:  moderationops.Expand,
	},
	{
		markers: []marker{{"webhookEndpointOperations", ir.OriginWebhookEndpoints, (*ir.OperationSet).IsWebhookEndpointOperations, "whose webhook subscriptions keep the endpoints its @webhookEndpointOperations set serves"}},
		message: verify.WebhookEndpointOperationsMessage,
		check:   verify.CheckWebhookEndpointOperations,
		expand: func(api, db *ir.Schema, _ *registry.Registry) ([]string, error) {
			return webhookops.Expand(api, db), nil
		},
	},
	{
		markers: []marker{{"importer", ir.OriginImporter, (*ir.OperationSet).IsImporter, "whose tables its @importer classes write"}},
		message: func(set *ir.OperationSet, problem verify.OperationsProblem) string {
			// Keep the importer diagnostic API independent of verify.
			problems := [...]importops.Problem{
				verify.OperationsAuthenticated: importops.Authenticated,
				verify.OperationsEncrypted:     importops.Encrypted,
				verify.OperationsMember:        importops.Member,
			}
			return importops.Message(set, problems[problem])
		},
		check:   verify.CheckImporters,
		imports: true,
	},
	// Importer lines may be exported. Batch and export need their sets
	// populated before their own operations are added.
	{check: verify.CheckBatchOperations, expand: func(api, db *ir.Schema, _ *registry.Registry) ([]string, error) { return batchops.Expand(api, db), nil }},
	{check: verify.CheckBehaviorWorkers, expand: behaviorops.ExpandWorkers},
}

// DatabaseReason retains the last matching set's wording. Importers
// historically took precedence regardless of where they were declared.
func DatabaseReason(sets []*ir.OperationSet) string {
	var why string
	for _, set := range sets {
		for _, family := range steps {
			for _, m := range family.markers {
				if m.is(set) {
					if m.origin == ir.OriginImporter {
						return m.why
					}
					why = m.why
				}
			}
		}
	}
	return why
}

// ForClass returns the diagnostics for the first matching class decorator.
func ForClass(set *ir.OperationSet) Message {
	for _, family := range steps {
		for _, m := range family.markers {
			if m.is(set) {
				return family.message
			}
		}
	}
	return nil
}

// Priority returns the order in which the walker recognizes the API
// package's decorators. Members of one family tie and keep source order.
func Priority(name string) (int, bool) {
	for i, family := range steps {
		for _, m := range family.markers {
			if m.decorator == name {
				return i, true
			}
		}
	}
	return 0, false
}

// Expand runs each check before its expansion. A refused step still
// allows the full verification pass to collect all diagnostics. An
// expansion or scalar error halts the load immediately.
func Expand(schema *ir.Schema, in *verify.Input, reg *registry.Registry, hydrate func() error) ([]error, error) {
	var refused []error
	for i := range steps {
		step := &steps[i]
		if step.imports && in.ExternalTypes == nil && len(schema.Importers()) > 0 {
			in.ExternalTypes = map[string]*ir.TypeDef{}
		}
		if err := step.check(schema, *in).Err(); err != nil {
			refused = append(refused, err)
			continue
		}
		var added []string
		if step.imports {
			added = importops.Expand(schema, in.Database, in.ExternalTypes, reg)
		} else {
			var err error
			added, err = step.expand(schema, in.Database, reg)
			if err != nil {
				return nil, err
			}
		}
		if len(added) > 0 {
			if err := hydrate(); err != nil {
				return nil, err
			}
		}
	}
	return refused, nil
}
