package tswriter

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

var identifierPattern = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

// httpMethodMembers maps IR HTTP methods to HttpMethod enum members.
var httpMethodMembers = map[string]string{
	"GET": "GET", "POST": "POST", "PUT": "PUT", "PATCH": "PATCH", "DELETE": "DELETE",
}

// emitOperationSet renders an operation-set class: a class with method
// stubs, middleware decorators, and an Authenticated or Encrypted base.
func (e *emitter) emitOperationSet(set *ir.OperationSet) {
	owner := "operation set " + set.Name
	if set.Description != "" {
		e.failf("%s: descriptions have no TypeScript authoring form", owner)
	}
	if set.IsIdentityRoutes() {
		e.emitIdentityRoutesSet(set, owner)
		return
	}
	if set.IsBehaviorOperations() {
		e.emitBehaviorOperationsSet(set, owner)
		return
	}
	if set.IsGraphOperations() {
		e.emitGraphOperationsSet(set, owner)
		return
	}
	if set.IsRowFeatureOperations() {
		e.emitRowFeatureOperationsSet(set, owner)
		return
	}
	if set.IsTriageOperations() {
		e.emitTriageOperationsSet(set, owner)
		return
	}
	if set.IsAccessGrantsOperations() {
		e.emitAccessGrantsOperationsSet(set, owner)
		return
	}
	if set.IsShareLinkOperations() {
		e.emitShareOperationsSet(set, owner, "shareLinkOperations", set.ShareLinkOperations.Type, set.ShareLinkOperations.Path)
		return
	}
	if set.IsInvitationOperations() {
		e.emitShareOperationsSet(set, owner, "invitationOperations", set.InvitationOperations.Type, set.InvitationOperations.Path)
		return
	}
	if set.IsErasureOperations() {
		e.emitErasureOperationsSet(set, owner)
		return
	}
	if set.IsImporter() {
		e.emitImporterSet(set, owner)
		return
	}
	if set.IsModerationOperations() {
		e.emitModerationOperationsSet(set, owner)
		return
	}
	if set.IsWebhookEndpointOperations() {
		e.emitWebhookEndpointOperationsSet(set, owner)
		return
	}
	if set.IsMCPEvents() {
		e.emitMCPEventsSet(set, owner)
		return
	}
	if set.Auth || len(set.Permissions) > 0 || set.Public {
		e.failf("%s: a class-level @auth, @requirePermission or @publicRoute applies only to a @behaviorOperations, @graphOperations, @rowFeatureOperations, @triageOperations, @accessGrantsOperations, @shareLinkOperations, @invitationOperations or @webhookEndpointOperations set", owner)
	}

	heritage := e.operationSetHeritage(set, owner)

	e.body.WriteString("\n")
	e.comment("", set.Comment)
	e.emitMiddlewareDecorators("", set.Middleware)
	e.emitServiceCallersDecorator("", set.ServiceCallers)
	e.emitOperationSetMCPDecorator(set.MCP)
	e.emitExtensionDecorators("", set.Extensions, registry.TargetOperationSet, owner)

	fmt.Fprintf(&e.body, "export class %s%s {\n", e.ident(set.Name, "operation set"), heritage)

	for i, op := range set.Operations {
		if i > 0 {
			e.body.WriteString("\n")
		}
		e.emitOperation(set.Name, op)
	}
	e.body.WriteString("}\n")
}

// operationSetHeritage is the extends clause of a class with methods. The
// Authenticated base is in the IR only as each operation's auth, so a class
// written without it would open every operation that names no permission.
func (e *emitter) operationSetHeritage(set *ir.OperationSet, owner string) string {
	auth := false
	for i, op := range set.Operations {
		if i == 0 {
			auth = op.Auth
		} else if op.Auth != auth {
			e.failf("%s: operations mix authenticated and unauthenticated access; TypeScript carries auth on the class base", owner)
		}
	}
	if auth && set.Encrypted {
		e.failf("%s: a class extends either Authenticated or Encrypted, not both", owner)
	}
	if auth {
		return " extends " + e.use("Authenticated")
	}
	if set.Encrypted {
		return " extends " + e.use("Encrypted")
	}
	return ""
}

// emitIdentityRoutesSet renders a user model route set (D50): its
// decorator, with the config keys that differ from the defaults, on a class
// with no members. Its operations are the loader's, which the writer leaves
// out (withoutExpansion), so the reader expands it again.
func (e *emitter) emitIdentityRoutesSet(set *ir.OperationSet, owner string) {
	if len(set.Operations) > 0 {
		e.failf("%s: a @userSessions or @userAdministration class has no methods; write the set the loader has not filled", owner)
	}
	if set.UserSessions != nil && set.UserAdministration != nil {
		e.failf("%s: a class takes @userSessions or @userAdministration, not both", owner)
	}
	if set.Encrypted || set.ServiceCallers != nil {
		e.failf("%s: a route set takes no Encrypted base and no service clause", owner)
	}

	e.body.WriteString("\n")
	e.comment("", set.Comment)
	if cfg := set.UserSessions; cfg != nil {
		var keys []string
		if cfg.Path != "" {
			keys = append(keys, "path: "+quote(cfg.Path))
		}
		if cfg.NoLogin {
			keys = append(keys, "login: false")
		}
		if cfg.NoPasswords {
			keys = append(keys, "passwords: false")
		}
		if cfg.Register {
			keys = append(keys, "register: true")
		}
		if cfg.Registration != "" && cfg.Registration != ir.IdentityRegistrationOpen {
			keys = append(keys, "registration: "+quote(cfg.Registration))
		}
		if len(cfg.DefaultRoles) > 0 {
			keys = append(keys, "defaultRoles: ["+quotedList(cfg.DefaultRoles)+"]")
		}
		if first := cfg.FirstUser; first != nil {
			keys = append(keys, "firstUser: { role: "+quote(first.Role)+", permissions: ["+quotedList(first.Permissions)+"] }")
		}
		if cfg.APIKeys {
			keys = append(keys, "apiKeys: true")
		}
		if o := cfg.OAuth; o != nil {
			keys = append(keys, "oauth: "+oauthLiteral(o))
		}
		switch cfg.EmailConfirmation {
		case ir.IdentityEmailConfirmationCode:
			keys = append(keys, "emailConfirmation: true")
		case ir.IdentityEmailConfirmationTrusted:
			keys = append(keys, "emailConfirmation: "+quote(ir.IdentityEmailConfirmationTrusted))
		}
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("userSessions"), optionalObjectLiteral(keys))
	}
	if cfg := set.UserAdministration; cfg != nil {
		var keys []string
		if cfg.Path != "" {
			keys = append(keys, "path: "+quote(cfg.Path))
		}
		if cfg.APIKeys {
			keys = append(keys, "apiKeys: true")
		}
		if cfg.OAuth {
			keys = append(keys, "oauth: true")
		}
		if cfg.Review != nil {
			keys = append(keys, "review: { permission: "+quote(cfg.Review.Permission)+" }")
		}
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("userAdministration"), optionalObjectLiteral(keys))
	}
	e.emitMiddlewareDecorators("", set.Middleware)
	e.emitExtensionDecorators("", set.Extensions, registry.TargetOperationSet, owner)
	fmt.Fprintf(&e.body, "export class %s {}\n", e.ident(set.Name, "operation set"))
}

// emitBehaviorOperationsSet renders a table's behavior operations (D103):
// @behaviorOperations with the table, which the document's imports name,
// and the set's clause, service clause and middleware, on an abstract class
// with no members. Its operations are the loader's, which the writer
// leaves out (withoutExpansion), so the reader expands it again.
func (e *emitter) emitBehaviorOperationsSet(set *ir.OperationSet, owner string) {
	if len(set.Operations) > 0 {
		e.failf("%s: a @behaviorOperations class has no members; write the set the loader has not filled", owner)
	}
	if set.Encrypted {
		e.failf("%s: a @behaviorOperations class is not Encrypted", owner)
	}
	table := set.BehaviorOperations.Type
	imported := false
	for _, imp := range e.doc.Imports {
		if slices.Contains(imp.Types, table) {
			e.importSymbol(imp.Package, table)
			imported = true
			break
		}
	}
	if !imported {
		e.failf("%s: the table %s is not covered by the document's imports", owner, table)
	}

	e.body.WriteString("\n")
	e.comment("", set.Comment)
	var options []string
	if set.BehaviorOperations.MCP != nil {
		options = append(options, "mcp: "+behaviorOperationsMCPLiteral(set.BehaviorOperations.MCP))
	}
	if batch := set.BehaviorOperations.Batch; len(batch) > 0 {
		var entries []string
		for _, name := range slices.Sorted(maps.Keys(batch)) {
			entries = append(entries, tsObjectKey(name)+": "+batchLiteral(batch[name]))
		}
		options = append(options, "batch: { "+strings.Join(entries, ", ")+" }")
	}
	if literal := optionalObjectLiteral(options); literal != "" {
		fmt.Fprintf(&e.body, "@%s(%s, %s)\n", e.use("behaviorOperations"), e.ident(table, "table"), literal)
	} else {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("behaviorOperations"), e.ident(table, "table"))
	}
	if set.Auth {
		fmt.Fprintf(&e.body, "@%s\n", e.use("auth"))
	}
	if len(set.Permissions) > 0 {
		fmt.Fprintf(&e.body, "@%s([%s])\n", e.use("requirePermission"), quotedList(set.Permissions))
	}
	if set.Public {
		fmt.Fprintf(&e.body, "@%s\n", e.use("publicRoute"))
	}
	e.emitServiceCallersDecorator("", set.ServiceCallers)
	e.emitMiddlewareDecorators("", set.Middleware)
	e.emitExtensionDecorators("", set.Extensions, registry.TargetOperationSet, owner)
	fmt.Fprintf(&e.body, "export abstract class %s {}\n", e.ident(set.Name, "operation set"))
}

// batchLiteral renders a batch option (#819): true, or the most rows a
// request may name.
func batchLiteral(batch *ir.BatchConfig) string {
	if batch == nil || batch.Max == 0 {
		return "true"
	}
	return fmt.Sprintf("{ max: %d }", batch.Max)
}

func behaviorOperationsMCPLiteral(mcp *ir.BehaviorOperationsMCP) string {
	var parts []string
	if mcp.Hidden {
		parts = append(parts, "hidden: true", "reason: "+quote(mcp.Reason))
	} else {
		if mcp.InvocationPolicy != "" {
			parts = append(parts, "invocationPolicy: "+quote(mcp.InvocationPolicy))
		}
		if mcp.WriteInvocationPolicy != "" {
			parts = append(parts, "writeInvocationPolicy: "+quote(mcp.WriteInvocationPolicy))
		}
	}
	if len(mcp.Behaviors) > 0 {
		var entries []string
		for _, key := range slices.Sorted(maps.Keys(mcp.Behaviors)) {
			entries = append(entries, tsObjectKey(key)+": "+behaviorOperationMCPLiteral(mcp.Behaviors[key]))
		}
		parts = append(parts, "behaviors: { "+strings.Join(entries, ", ")+" }")
	}
	if len(mcp.Operations) > 0 {
		var entries []string
		for _, key := range slices.Sorted(maps.Keys(mcp.Operations)) {
			entries = append(entries, tsObjectKey(key)+": "+behaviorOperationMCPLiteral(mcp.Operations[key]))
		}
		parts = append(parts, "operations: { "+strings.Join(entries, ", ")+" }")
	}
	if len(parts) == 0 {
		return "{}"
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func behaviorOperationMCPLiteral(rule *ir.BehaviorOperationMCP) string {
	if rule == nil {
		return "{ hidden: false }"
	}
	if rule.Hidden {
		return "{ hidden: true, reason: " + quote(rule.Reason) + " }"
	}
	var parts []string
	if rule.InvocationPolicy != "" {
		parts = append(parts, "invocationPolicy: "+quote(rule.InvocationPolicy))
	}
	if rule.WriteInvocationPolicy != "" {
		parts = append(parts, "writeInvocationPolicy: "+quote(rule.WriteInvocationPolicy))
	}
	if len(parts) == 0 {
		return "{ hidden: false }"
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func tsObjectKey(key string) string {
	if identifierPattern.MatchString(key) {
		return key
	}
	return quote(key)
}

// emitGraphOperationsSet renders a version graph's operations (D138):
// @graphOperations with the root, which the document's imports name, and
// the options the set writes, and the set's clause, service clause and
// middleware, on an abstract class with no members. Its operations are the
// loader's, which the writer leaves out (withoutExpansion), so the reader
// expands it again.
func (e *emitter) emitGraphOperationsSet(set *ir.OperationSet, owner string) {
	if len(set.Operations) > 0 {
		e.failf("%s: a @graphOperations class has no members; write the set the loader has not filled", owner)
	}
	if set.Encrypted {
		e.failf("%s: a @graphOperations class is not Encrypted", owner)
	}
	cfg := set.GraphOperations
	imported := false
	for _, imp := range e.doc.Imports {
		if slices.Contains(imp.Types, cfg.Type) {
			e.importSymbol(imp.Package, cfg.Type)
			imported = true
			break
		}
	}
	if !imported {
		e.failf("%s: the root %s is not covered by the document's imports", owner, cfg.Type)
	}
	var options []string
	if len(cfg.Operations) > 0 {
		options = append(options, "operations: ["+quotedList(cfg.Operations)+"]")
	}
	if len(cfg.Permissions) > 0 {
		var entries []string
		for _, operation := range slices.Sorted(maps.Keys(cfg.Permissions)) {
			entries = append(entries, operation+": ["+quotedList(cfg.Permissions[operation])+"]")
		}
		options = append(options, "permissions: { "+strings.Join(entries, ", ")+" }")
	}
	if len(cfg.By) > 0 {
		options = append(options, "by: ["+quotedList(cfg.By)+"]")
	}
	if cfg.OverridePermission != "" {
		options = append(options, "overridePermission: "+quote(cfg.OverridePermission))
	}

	e.body.WriteString("\n")
	e.comment("", set.Comment)
	if literal := optionalObjectLiteral(options); literal != "" {
		fmt.Fprintf(&e.body, "@%s(%s, %s)\n", e.use("graphOperations"), e.ident(cfg.Type, "table"), literal)
	} else {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("graphOperations"), e.ident(cfg.Type, "table"))
	}
	if set.Auth {
		fmt.Fprintf(&e.body, "@%s\n", e.use("auth"))
	}
	if len(set.Permissions) > 0 {
		fmt.Fprintf(&e.body, "@%s([%s])\n", e.use("requirePermission"), quotedList(set.Permissions))
	}
	if set.Public {
		fmt.Fprintf(&e.body, "@%s\n", e.use("publicRoute"))
	}
	e.emitServiceCallersDecorator("", set.ServiceCallers)
	e.emitMiddlewareDecorators("", set.Middleware)
	e.emitExtensionDecorators("", set.Extensions, registry.TargetOperationSet, owner)
	fmt.Fprintf(&e.body, "export abstract class %s {}\n", e.ident(set.Name, "operation set"))
}

// emitRowFeatureOperationsSet renders a table's references and files as
// routes (#723): @rowFeatureOperations with the table, which the
// document's imports name, and the options the set writes, and the set's
// clause, service clause and middleware, on an abstract class with no
// members. Its operations are the loader's, which the writer leaves out
// (withoutExpansion), so the reader expands it again.
func (e *emitter) emitRowFeatureOperationsSet(set *ir.OperationSet, owner string) {
	if len(set.Operations) > 0 {
		e.failf("%s: a @rowFeatureOperations class has no members; write the set the loader has not filled", owner)
	}
	if set.Encrypted {
		e.failf("%s: a @rowFeatureOperations class is not Encrypted", owner)
	}
	cfg := set.RowFeatureOperations
	imported := false
	for _, imp := range e.doc.Imports {
		if slices.Contains(imp.Types, cfg.Type) {
			e.importSymbol(imp.Package, cfg.Type)
			imported = true
			break
		}
	}
	if !imported {
		e.failf("%s: the table %s is not covered by the document's imports", owner, cfg.Type)
	}
	var options []string
	if len(cfg.Operations) > 0 {
		options = append(options, "operations: ["+quotedList(cfg.Operations)+"]")
	}
	if len(cfg.Permissions) > 0 {
		var entries []string
		for _, operation := range slices.Sorted(maps.Keys(cfg.Permissions)) {
			entries = append(entries, operation+": ["+quotedList(cfg.Permissions[operation])+"]")
		}
		options = append(options, "permissions: { "+strings.Join(entries, ", ")+" }")
	}
	if cfg.Bucket != "" {
		options = append(options, "bucket: "+quote(cfg.Bucket))
	}

	e.body.WriteString("\n")
	e.comment("", set.Comment)
	if literal := optionalObjectLiteral(options); literal != "" {
		fmt.Fprintf(&e.body, "@%s(%s, %s)\n", e.use("rowFeatureOperations"), e.ident(cfg.Type, "table"), literal)
	} else {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("rowFeatureOperations"), e.ident(cfg.Type, "table"))
	}
	if set.Auth {
		fmt.Fprintf(&e.body, "@%s\n", e.use("auth"))
	}
	if len(set.Permissions) > 0 {
		fmt.Fprintf(&e.body, "@%s([%s])\n", e.use("requirePermission"), quotedList(set.Permissions))
	}
	if set.Public {
		fmt.Fprintf(&e.body, "@%s\n", e.use("publicRoute"))
	}
	e.emitServiceCallersDecorator("", set.ServiceCallers)
	e.emitMiddlewareDecorators("", set.Middleware)
	e.emitExtensionDecorators("", set.Extensions, registry.TargetOperationSet, owner)
	fmt.Fprintf(&e.body, "export abstract class %s {}\n", e.ident(set.Name, "operation set"))
}

// emitTriageOperationsSet renders the inbound path's triage as routes
// (#746): @triageOperations with the party table, which the document's
// imports name, and refersTo, a type of the document, and the set's
// clause, service clause and middleware, on an abstract class with no
// members. Its operations are the loader's, which the writer leaves out
// (withoutExpansion), so the reader expands it again.
func (e *emitter) emitTriageOperationsSet(set *ir.OperationSet, owner string) {
	if len(set.Operations) > 0 {
		e.failf("%s: a @triageOperations class has no members; write the set the loader has not filled", owner)
	}
	if set.Encrypted {
		e.failf("%s: a @triageOperations class is not Encrypted", owner)
	}
	cfg := set.TriageOperations
	imported := false
	for _, imp := range e.doc.Imports {
		if slices.Contains(imp.Types, cfg.Party) {
			e.importSymbol(imp.Package, cfg.Party)
			imported = true
			break
		}
	}
	if !imported {
		e.failf("%s: the party table %s is not covered by the document's imports", owner, cfg.Party)
	}
	var options []string
	if cfg.RefersTo != "" {
		options = append(options, "refersTo: "+e.ident(cfg.RefersTo, "type"))
	}

	e.body.WriteString("\n")
	e.comment("", set.Comment)
	if literal := optionalObjectLiteral(options); literal != "" {
		fmt.Fprintf(&e.body, "@%s(%s, %s)\n", e.use("triageOperations"), e.ident(cfg.Party, "table"), literal)
	} else {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("triageOperations"), e.ident(cfg.Party, "table"))
	}
	if set.Auth {
		fmt.Fprintf(&e.body, "@%s\n", e.use("auth"))
	}
	if len(set.Permissions) > 0 {
		fmt.Fprintf(&e.body, "@%s([%s])\n", e.use("requirePermission"), quotedList(set.Permissions))
	}
	if set.Public {
		fmt.Fprintf(&e.body, "@%s\n", e.use("publicRoute"))
	}
	e.emitServiceCallersDecorator("", set.ServiceCallers)
	e.emitMiddlewareDecorators("", set.Middleware)
	e.emitExtensionDecorators("", set.Extensions, registry.TargetOperationSet, owner)
	fmt.Fprintf(&e.body, "export abstract class %s {}\n", e.ident(set.Name, "operation set"))
}

// emitImporterSet renders @importer<Table>({ ... }) (#820).
func (e *emitter) emitImporterSet(set *ir.OperationSet, owner string) {
	if len(set.Operations) > 0 {
		e.failf("%s: an @importer class has no members; write the set the loader has not filled", owner)
	}
	if set.Encrypted {
		e.failf("%s: an @importer class is not Encrypted", owner)
	}
	cfg := set.Importer
	imported := false
	for _, imp := range e.doc.Imports {
		if slices.Contains(imp.Types, cfg.Type) {
			e.importSymbol(imp.Package, cfg.Type)
			imported = true
			break
		}
	}
	if !imported {
		e.failf("%s: the table %s of its @importer is not covered by the document's imports", owner, cfg.Type)
	}
	list := func(names []string) string {
		quoted := make([]string, len(names))
		for i, name := range names {
			quoted[i] = quote(name)
		}
		return "[" + strings.Join(quoted, ", ") + "]"
	}
	key := list(cfg.Key)
	if len(cfg.Key) == 1 {
		key = quote(cfg.Key[0])
	}
	options := []string{"key: " + key, "fields: " + list(cfg.Fields)}
	text := func(name, value string) {
		if value != "" {
			options = append(options, name+": "+quote(value))
		}
	}
	number := func(name string, value int64) {
		if value != 0 {
			options = append(options, fmt.Sprintf("%s: %d", name, value))
		}
	}
	text("path", cfg.Path)
	text("bucket", cfg.Bucket)
	number("maxBytes", cfg.MaxBytes)
	number("maxLines", int64(cfg.MaxLines))
	number("maxLineBytes", int64(cfg.MaxLineBytes))
	if cfg.RetentionSeconds != 0 {
		options = append(options, fmt.Sprintf(`retention: "%ds"`, cfg.RetentionSeconds))
	}
	text("readPermission", cfg.ReadPermission)
	if len(cfg.By) > 0 {
		options = append(options, "by: "+list(cfg.By))
	}
	text("overridePermission", cfg.OverridePermission)

	e.body.WriteString("\n")
	e.comment("", set.Comment)
	fmt.Fprintf(&e.body, "@%s<%s>({ %s })\n", e.use("importer"), e.ident(cfg.Type, "table"), strings.Join(options, ", "))
	if set.Auth {
		fmt.Fprintf(&e.body, "@%s\n", e.use("auth"))
	}
	if len(set.Permissions) > 0 {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("requirePermission"), list(set.Permissions))
	}
	e.emitServiceCallersDecorator("", set.ServiceCallers)
	e.emitMiddlewareDecorators("", set.Middleware)
	e.emitExtensionDecorators("", set.Extensions, registry.TargetOperationSet, owner)
	fmt.Fprintf(&e.body, "export abstract class %s {}\n", e.ident(set.Name, "operation set"))
}

// emitModerationOperationsSet renders @moderationOperations(Table, { ... }) (#931).
func (e *emitter) emitModerationOperationsSet(set *ir.OperationSet, owner string) {
	if len(set.Operations) > 0 {
		e.failf("%s: a @moderationOperations class has no members; write the set the loader has not filled", owner)
	}
	if set.Encrypted {
		e.failf("%s: a @moderationOperations class is not Encrypted", owner)
	}
	cfg := set.ModerationOperations
	imported := false
	for _, imp := range e.doc.Imports {
		if slices.Contains(imp.Types, cfg.Table) {
			e.importSymbol(imp.Package, cfg.Table)
			imported = true
			break
		}
	}
	if !imported {
		e.failf("%s: the moderation target table %s is not covered by the document's imports", owner, cfg.Table)
	}
	var options []string
	if cfg.OwnerPermission != "" {
		options = append(options, "ownerPermission: "+quote(cfg.OwnerPermission))
	}

	e.body.WriteString("\n")
	e.comment("", set.Comment)
	if literal := optionalObjectLiteral(options); literal != "" {
		fmt.Fprintf(&e.body, "@%s(%s, %s)\n", e.use("moderationOperations"), e.ident(cfg.Table, "table"), literal)
	} else {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("moderationOperations"), e.ident(cfg.Table, "table"))
	}
	if set.Auth {
		fmt.Fprintf(&e.body, "@%s\n", e.use("auth"))
	}
	if len(set.Permissions) > 0 {
		fmt.Fprintf(&e.body, "@%s([%s])\n", e.use("requirePermission"), quotedList(set.Permissions))
	}
	if set.Public {
		fmt.Fprintf(&e.body, "@%s\n", e.use("publicRoute"))
	}
	e.emitServiceCallersDecorator("", set.ServiceCallers)
	e.emitMiddlewareDecorators("", set.Middleware)
	e.emitExtensionDecorators("", set.Extensions, registry.TargetOperationSet, owner)
	fmt.Fprintf(&e.body, "export abstract class %s {}\n", e.ident(set.Name, "operation set"))
}

// optionalObjectLiteral renders keys, each "key: value", as an object
// literal, or nothing when there are none, for a decorator whose argument
// is optional.
func optionalObjectLiteral(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	return "{ " + strings.Join(keys, ", ") + " }"
}

// emitOperation renders one operation method stub with its decorators.
func (e *emitter) emitOperation(setName string, op *ir.FieldDef) {
	owner := fmt.Sprintf("%s.%s", setName, op.Name)
	e.checkOperationField(op, owner)

	e.comment("  ", op.Comment)
	if op.Docs != nil {
		fmt.Fprintf(&e.body, "  @%s(%s)\n", e.useAs("@superschematic/api", "docs", "apiDocs"), operationDocsLiteral(op.Docs))
	}
	if op.Icon != "" {
		fmt.Fprintf(&e.body, "  @%s(%s)\n", e.useAs("@superschematic/api", "icon", "apiIcon"), quote(op.Icon))
	}
	if op.MCP != nil {
		fmt.Fprintf(&e.body, "  @%s(%s)\n", e.use("mcp"), operationMCPLiteral(op.MCP))
	}
	if op.Autonomy != nil {
		// What the operation is to an agent run's autonomy policy (D158).
		args := quote(op.Autonomy.Class)
		if op.Autonomy.Mode != "" {
			args += ", " + quote(op.Autonomy.Mode)
		}
		fmt.Fprintf(&e.body, "  @%s(%s)\n", e.use("autonomy"), args)
	}

	if op.HTTPMethod != "" {
		member, ok := httpMethodMembers[op.HTTPMethod]
		if !ok {
			e.failf("%s: unsupported HTTP method %q", owner, op.HTTPMethod)
			member = "GET"
		}
		args := fmt.Sprintf("%s.%s", e.use("HttpMethod"), member)
		if op.RestPath != "" {
			args += ", " + quote(op.RestPath)
		}
		fmt.Fprintf(&e.body, "  @%s(%s)\n", e.use("rest"), args)
	} else if op.RestPath != "" {
		e.failf("%s: a REST path without an HTTP method has no TypeScript authoring form", owner)
	}
	if len(op.Permissions) > 0 {
		perms := make([]string, len(op.Permissions))
		for i, p := range op.Permissions {
			perms[i] = quote(p)
		}
		fmt.Fprintf(&e.body, "  @%s([%s])\n", e.use("requirePermission"), strings.Join(perms, ", "))
	}
	if op.RequireOwnership {
		fmt.Fprintf(&e.body, "  @%s\n", e.use("requireOwnership"))
	}
	if op.LinkAccess {
		fmt.Fprintf(&e.body, "  @%s()\n", e.use("linkAccess"))
	}
	e.emitServiceCallersDecorator("  ", op.ServiceCallers)
	if op.ManualRouteRegistration {
		fmt.Fprintf(&e.body, "  @%s\n", e.use("manualRouteRegistration"))
	}
	if stream := op.HTTPBinaryStream; stream != nil {
		// A stream success body, not the envelope (D167).
		config := "contentType: " + quote(stream.ContentType)
		if len(stream.ResponseHeaders) > 0 {
			headers := make([]string, len(stream.ResponseHeaders))
			for i, header := range stream.ResponseHeaders {
				headers[i] = quote(header)
			}
			config += ", responseHeaders: [" + strings.Join(headers, ", ") + "]"
		}
		fmt.Fprintf(&e.body, "  @%s({ %s })\n", e.use("httpBinaryStream"), config)
	}
	if op.TableOperation != nil {
		// The loader fills what the decorator leaves unsaid (D106); the
		// row rule (D108) and member-list options (#814) are the author's.
		var parts []string
		if op.TableOperation.Member != "" {
			parts = append(parts, "member: "+quote(op.TableOperation.Member))
		}
		if op.TableOperation.Of != "" {
			parts = append(parts, "of: "+quote(op.TableOperation.Of))
		}
		if op.TableOperation.Max > 0 {
			parts = append(parts, fmt.Sprintf("max: %d", op.TableOperation.Max))
		}
		if len(op.TableOperation.By) > 0 {
			by := make([]string, len(op.TableOperation.By))
			for i, member := range op.TableOperation.By {
				by[i] = quote(member)
			}
			parts = append(parts, "by: ["+strings.Join(by, ", ")+"]")
			if op.TableOperation.OverridePermission != "" {
				parts = append(parts, "overridePermission: "+quote(op.TableOperation.OverridePermission))
			}
		}
		if op.TableOperation.Batch != nil {
			parts = append(parts, "batch: "+batchLiteral(op.TableOperation.Batch))
		}
		if op.TableOperation.Export {
			parts = append(parts, "export: true")
		}
		if op.TableOperation.Deleted {
			parts = append(parts, "deleted: true")
		}
		fmt.Fprintf(&e.body, "  @%s(%s)\n", e.use("tableOperation"), optionalObjectLiteral(parts))
	}
	if op.Page != nil {
		// Both limits, as the loader filled them in (D60), and the order of
		// a request that sends none when the author wrote it (D60, amended).
		sort := ""
		if op.Page.DefaultSort != "" {
			sort = ", defaultSort: " + quote(op.Page.DefaultSort)
		}
		fmt.Fprintf(&e.body, "  @%s({ defaultLimit: %d, maxLimit: %d%s })\n", e.use("paginated"), op.Page.DefaultLimit, op.Page.MaxLimit, sort)
	}
	if op.Subscribable != nil {
		e.emitSubscribableDecorator("  ", owner, op.Subscribable)
	}
	if op.MCPEvent != nil {
		e.emitMCPEventDecorator("  ", op.MCPEvent)
	}
	e.emitMiddlewareDecorators("  ", op.Middleware)
	e.emitIdempotentDecorator("  ", op.Idempotent)
	e.emitExtensionDecorators("  ", op.Extensions, registry.TargetOperation, owner)

	params := make([]string, 0, len(op.Arguments))
	for _, arg := range op.Arguments {
		argOwner := fmt.Sprintf("%s(%s)", owner, arg.Name)
		if arg.Comment != "" || arg.Description != "" {
			e.failf("%s: argument comments and descriptions have no TypeScript authoring form", argOwner)
		}
		item := ""
		if arg.Sort != nil {
			// SortBy names the item the operation lists.
			item = e.renderTypeName(op.TypeRef.Name, argOwner)
		}
		params = append(params, fmt.Sprintf("%s: %s", e.ident(arg.Name, "argument"), e.argumentTypeExpr(arg, item, op.Page != nil, argOwner)))
	}

	if op.Filter != nil {
		// FilterBy names the item the operation lists, the fields a
		// caller may filter by (D106) and the paths to related rows'
		// fields, by name (#811); the loader fills the rest.
		fields := []string{}
		var paths []string
		for _, field := range op.Filter.Fields {
			if field.Path != "" {
				paths = append(paths, e.ident(field.Name, "filter path")+": "+quote(field.Path))
				continue
			}
			fields = append(fields, quote(field.Name))
		}
		item := e.renderTypeName(op.TypeRef.Name, owner)
		typeArgs := fmt.Sprintf("%s, [%s]", item, strings.Join(fields, ", "))
		switch {
		case len(paths) > 0:
			typeArgs += ", { " + strings.Join(paths, "; ") + " }"
		case op.Filter.Or:
			typeArgs += ", {}"
		}
		if op.Filter.Or {
			// The groups of which one must hold (#816).
			typeArgs += ", { " + ir.FilterOr + ": true }"
		}
		params = append(params, fmt.Sprintf("%s: %s<%s>", e.ident(op.Filter.Argument, "argument"), e.use("FilterBy"), typeArgs))
	}

	returnExpr := e.operationReturnExpr(op, owner)
	fmt.Fprintf(&e.body, "  %s(%s): %s {\n", e.ident(op.Name, "operation"), strings.Join(params, ", "), returnExpr)
	e.body.WriteString("    throw new Error(\"schema declaration only\");\n  }\n")
}

// operationReturnExpr renders an operation's return type expression.
func (e *emitter) operationReturnExpr(op *ir.FieldDef, owner string) string {
	if op.TypeRef.IsMap {
		e.failf("%s: map-typed returns have no TypeScript authoring form", owner)
		return "never"
	}
	if op.FileDownload != nil {
		// A FileDownload result (D81) names no type.
		if op.TypeRef != (ir.TypeRef{}) || op.Encrypted || !op.Required {
			e.failf("%s: a FileDownload result with a type, encrypted or nullable has no TypeScript authoring form", owner)
		}
		return e.fileDownloadExpr(op.FileDownload)
	}
	expr := e.renderTypeName(op.TypeRef.Name, owner) + arraySuffix(op.TypeRef)
	if op.Encrypted {
		expr = fmt.Sprintf("%s<%s>", e.use("EncryptedField"), expr)
	}
	if !op.Required {
		expr = fmt.Sprintf("%s<%s>", e.use("Nullable"), expr)
	}
	return expr
}

// emitMiddlewareDecorators renders @rateLimit/@bodyLimit/@timeout.
func (e *emitter) emitMiddlewareDecorators(indent string, mw *ir.MiddlewareConfig) {
	if mw == nil {
		return
	}
	if mw.RateLimit != nil {
		if mw.RateLimitKey != "" {
			fmt.Fprintf(&e.body, "%s@%s({ requestsPerMinute: %d, key: %q })\n", indent, e.use("rateLimit"), *mw.RateLimit, mw.RateLimitKey)
		} else {
			fmt.Fprintf(&e.body, "%s@%s({ requestsPerMinute: %d })\n", indent, e.use("rateLimit"), *mw.RateLimit)
		}
	}
	if mw.BodyLimit != nil {
		fmt.Fprintf(&e.body, "%s@%s({ megabytes: %d })\n", indent, e.use("bodyLimit"), *mw.BodyLimit)
	}
	if mw.Timeout != nil {
		fmt.Fprintf(&e.body, "%s@%s({ seconds: %d })\n", indent, e.use("timeout"), *mw.Timeout)
	}
}

// emitServiceCallersDecorator renders @requireService or @allowService. Each
// name in from becomes the API service's sentinel, imported from its
// package, as the reader resolves it.
func (e *emitter) emitServiceCallersDecorator(indent string, clause *ir.ServiceCallers) {
	if clause == nil {
		return
	}
	var decorator string
	switch clause.Mode {
	case ir.ServiceCallersRequire:
		decorator = e.use("requireService")
	case ir.ServiceCallersAllow:
		decorator = e.use("allowService")
	default:
		e.failf("service clause mode %q is not require or allow", clause.Mode)
		return
	}
	if len(clause.From) == 0 {
		fmt.Fprintf(&e.body, "%s@%s()\n", indent, decorator)
		return
	}
	handles := make([]string, len(clause.From))
	for i, name := range clause.From {
		handles[i] = tsutil.ToClassName(name)
		e.importSymbol(naming.Active().NpmServicePackage(name), handles[i])
	}
	fmt.Fprintf(&e.body, "%s@%s({ from: [%s] })\n", indent, decorator, strings.Join(handles, ", "))
}

// emitOperationSetMCPDecorator renders a class-level @mcp({ ... }) policy
// declaration on an operation set of @tableOperation methods (D111, #683).
func (e *emitter) emitOperationSetMCPDecorator(mcp *ir.OperationSetMCP) {
	if mcp == nil {
		return
	}
	vals := mcp.Values()
	if len(vals) == 0 {
		return
	}
	parts := make([]string, 0, len(vals))
	for _, kv := range vals {
		parts = append(parts, kv[0]+": "+quote(kv[1]))
	}
	fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("mcp"), objectLiteral(parts))
}

// checkOperationField rejects FieldDef metadata that has no authoring form
// on an operation method.
func (e *emitter) checkOperationField(op *ir.FieldDef, owner string) {
	rest := *op
	rest.Name = ""
	rest.Comment = ""
	rest.Docs = nil
	rest.MCP = nil
	rest.Autonomy = nil
	rest.Icon = ""
	rest.TypeRef = ir.TypeRef{}
	rest.Required = false
	rest.Auth = false
	rest.Encrypted = false
	rest.HTTPMethod = ""
	rest.RestPath = ""
	rest.Permissions = nil
	rest.RequireOwnership = false
	rest.LinkAccess = false
	rest.ServiceCallers = nil
	rest.ManualRouteRegistration = false
	rest.Page = nil
	rest.Filter = nil
	rest.TableOperation = nil
	rest.FileDownload = nil
	rest.HTTPBinaryStream = nil
	rest.Subscribable = nil
	rest.MCPEvent = nil
	rest.Middleware = nil
	rest.Idempotent = nil
	rest.Arguments = nil
	rest.Extensions = nil
	if !reflect.DeepEqual(&rest, &ir.FieldDef{}) {
		e.failf("%s: carries metadata with no TypeScript authoring form on an operation", owner)
	}
}

// operationDocsLiteral renders an @docs record as the object literal the
// decorator takes. Optional keys are written only when set, and
// mappingStatus only when it is not the default.
func operationDocsLiteral(docs *ir.OperationDocs) string {
	parts := []string{
		"title: " + quote(docs.Title),
		"description: " + quote(docs.Description),
		"capability: " + quote(docs.Capability),
		"lifecycle: " + quote(string(docs.Lifecycle)),
		"visibility: " + quote(string(docs.Visibility)),
	}
	if docs.Audience != "" {
		parts = append(parts, "audience: "+quote(string(docs.Audience)))
	}
	if docs.MappingStatus != "" && docs.MappingStatus != ir.DocsMappingStatusMapped {
		parts = append(parts, "mappingStatus: "+quote(string(docs.MappingStatus)))
	}
	if docs.Replacement != "" {
		parts = append(parts, "replacement: "+quote(docs.Replacement))
	}
	if docs.Sunset != "" {
		parts = append(parts, "sunset: "+quote(docs.Sunset))
	}
	if docs.ReplayMode != "" {
		parts = append(parts, "replayMode: "+quote(string(docs.ReplayMode)))
	}
	if len(docs.IdempotencyKeyPointers) > 0 {
		parts = append(parts, "idempotencyKeyPointers: "+stringListLiteral(docs.IdempotencyKeyPointers))
	}
	if len(docs.ExpectedRevisionPointers) > 0 {
		parts = append(parts, "expectedRevisionPointers: "+stringListLiteral(docs.ExpectedRevisionPointers))
	}
	if docs.UseWhen != "" {
		parts = append(parts, "useWhen: "+quote(docs.UseWhen))
	}
	if docs.DoNotUseWhen != "" {
		parts = append(parts, "doNotUseWhen: "+quote(docs.DoNotUseWhen))
	}
	if docs.Success != "" {
		parts = append(parts, "success: "+quote(docs.Success))
	}
	if len(docs.Errors) > 0 {
		entries := make([]string, len(docs.Errors))
		for i, docError := range docs.Errors {
			entries[i] = fmt.Sprintf("{ code: %s, description: %s, commonCorrection: %s }",
				quote(docError.Code), quote(docError.Description), quote(docError.CommonCorrection))
		}
		parts = append(parts, "errors: ["+strings.Join(entries, ", ")+"]")
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// operationMCPLiteral renders an @mcp record as the object literal the
// decorator takes: { handle, <policy key>?, additive?, _meta? } for a visible tool,
// { hidden: true, reason } for a hidden one. The invocation policy is
// written under the key the record carries.
func operationMCPLiteral(mcp *ir.OperationMCP) string {
	if mcp.Hidden {
		return "{ hidden: true, reason: " + quote(mcp.HiddenReason) + " }"
	}
	parts := []string{"handle: " + quote(mcp.Handle)}
	if mcp.Invocation.Value != "" {
		parts = append(parts, mcp.Invocation.Key+": "+quote(mcp.Invocation.Value))
	}
	if mcp.Additive {
		parts = append(parts, "additive: true")
	}
	if mcp.Task != nil {
		parts = append(parts, "task: "+mcpTaskLiteral(mcp.Task))
	}
	if len(mcp.Meta) > 0 {
		parts = append(parts, "_meta: "+valueLiteral(mcp.Meta))
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func stringListLiteral(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = quote(value)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// valueLiteral renders a decoded JSON value as a TypeScript literal: object
// keys sorted, quoted when they are not identifiers.
func valueLiteral(value any) string {
	switch v := value.(type) {
	case map[string]any:
		if len(v) == 0 {
			return "{}"
		}
		keys := slices.Sorted(maps.Keys(v))
		parts := make([]string, len(keys))
		for i, key := range keys {
			name := key
			if !identifierPattern.MatchString(key) {
				name = quote(key)
			}
			parts[i] = name + ": " + valueLiteral(v[key])
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = valueLiteral(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case string:
		return quote(v)
	case json.Number:
		return v.String()
	case float64:
		return formatFloat(v)
	case bool:
		return strconv.FormatBool(v)
	case nil:
		return "null"
	default:
		return quote(fmt.Sprint(v))
	}
}

// emitIdempotentDecorator renders @idempotent (D140), with the ttl as a
// duration of seconds and required when it is set.
func (e *emitter) emitIdempotentDecorator(indent string, config *ir.IdempotentConfig) {
	if config == nil {
		return
	}
	var members []string
	if config.TTLSeconds > 0 {
		members = append(members, fmt.Sprintf("ttl: %q", fmt.Sprintf("%ds", config.TTLSeconds)))
	}
	if config.Required {
		members = append(members, "required: true")
	}
	if len(members) == 0 {
		fmt.Fprintf(&e.body, "%s@%s()\n", indent, e.use("idempotent"))
		return
	}
	fmt.Fprintf(&e.body, "%s@%s({ %s })\n", indent, e.use("idempotent"), strings.Join(members, ", "))
}

// emitSubscribableDecorator renders @subscribable (#696), importing each
// watched table class from the document's imports.
func (e *emitter) emitSubscribableDecorator(indent, owner string, config *ir.SubscribableConfig) {
	if config == nil {
		return
	}
	var members []string
	if len(config.Watches) > 0 {
		watches := make([]string, len(config.Watches))
		for i, table := range config.Watches {
			imported := false
			for _, imp := range e.doc.Imports {
				if slices.Contains(imp.Types, table) {
					e.importSymbol(imp.Package, table)
					imported = true
					break
				}
			}
			if !imported {
				if _, local := e.doc.Types[table]; !local {
					e.failf("%s: @subscribable watch %s is not covered by the document's imports", owner, table)
				}
			}
			watches[i] = e.ident(table, "table")
			// A watches entry that names a key (#1052): { table, key?, by? }.
			for _, keyed := range config.WatchKeys {
				if keyed.Table != table {
					continue
				}
				entry := []string{"table: " + watches[i]}
				if keyed.Key != "" {
					entry = append(entry, "key: "+quote(keyed.Key))
				}
				if len(keyed.By) > 0 {
					by := make([]string, len(keyed.By))
					for j, member := range keyed.By {
						by[j] = quote(member.Member) + ": " + quote(member.Param)
					}
					entry = append(entry, "by: { "+strings.Join(by, ", ")+" }")
				}
				watches[i] = "{ " + strings.Join(entry, ", ") + " }"
				break
			}
		}
		members = append(members, "watches: ["+strings.Join(watches, ", ")+"]")
	}
	if config.Mode != "" {
		members = append(members, "mode: "+quote(config.Mode))
	}
	if config.CursorField != "" {
		members = append(members, "cursorField: "+quote(config.CursorField))
	}
	if config.MaxBackfillRows != nil {
		members = append(members, fmt.Sprintf("maxBackfillRows: %d", *config.MaxBackfillRows))
	}
	if config.RetentionWindowSeconds != nil {
		members = append(members, fmt.Sprintf("retentionWindowSeconds: %d", *config.RetentionWindowSeconds))
	}
	if config.MaxStreamsPerCaller != nil {
		members = append(members, fmt.Sprintf("maxStreamsPerCaller: %d", *config.MaxStreamsPerCaller))
	}
	if config.MinIntervalMs != nil {
		members = append(members, fmt.Sprintf("minIntervalMs: %d", *config.MinIntervalMs))
	}
	if config.MaxLifetimeSeconds != nil {
		members = append(members, fmt.Sprintf("maxLifetimeSeconds: %d", *config.MaxLifetimeSeconds))
	}
	if config.RerunIntervalSeconds != nil {
		members = append(members, fmt.Sprintf("rerunIntervalSeconds: %d", *config.RerunIntervalSeconds))
	}
	if config.MCPEvent != nil {
		members = append(members, "mcpEvent: "+subscribableMCPEventLiteral(config.MCPEvent))
	}
	if len(members) == 0 {
		fmt.Fprintf(&e.body, "%s@%s()\n", indent, e.use("subscribable"))
		return
	}
	fmt.Fprintf(&e.body, "%s@%s({ %s })\n", indent, e.use("subscribable"), strings.Join(members, ", "))
}

func (e *emitter) emitMCPEventsSet(set *ir.OperationSet, owner string) {
	e.body.WriteString("\n")
	e.comment("", set.Comment)
	e.importSymbol("@superschematic/api", "mcpEvents")
	tableExpr := e.ident(set.MCPEvents.Table, "table")
	for _, imp := range e.doc.Imports {
		if slices.Contains(imp.Types, set.MCPEvents.Table) {
			e.importSymbol(imp.Package, set.MCPEvents.Table)
			break
		}
	}
	fmt.Fprintf(&e.body, "@mcpEvents(%s)\n", tableExpr)
	if set.Public {
		fmt.Fprintf(&e.body, "@%s\n", e.use("publicRoute"))
	}
	if set.Auth {
		fmt.Fprintf(&e.body, "@%s\n", e.use("auth"))
	}
	if len(set.Permissions) > 0 {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("requirePermission"), stringListLiteral(set.Permissions))
	}
	e.emitMiddlewareDecorators("", set.Middleware)
	e.emitServiceCallersDecorator("", set.ServiceCallers)
	fmt.Fprintf(&e.body, "export class %s%s {\n", e.ident(set.Name, "operation set"), e.operationSetHeritage(set, owner))
	for i, op := range set.Operations {
		if i > 0 {
			e.body.WriteString("\n")
		}
		e.emitOperation(set.Name, op)
	}
	e.body.WriteString("}\n")
}

func (e *emitter) emitMCPEventDecorator(indent string, cfg *ir.MCPEventConfig) {
	parts := []string{
		"name: " + quote(cfg.Name),
		"event: " + quote(cfg.Event),
	}
	if cfg.Description != "" {
		parts = append(parts, "description: "+quote(cfg.Description))
	}
	if len(cfg.Modes) > 0 {
		parts = append(parts, "modes: "+stringListLiteral(cfg.Modes))
	}
	if cfg.RetentionSeconds != nil {
		parts = append(parts, fmt.Sprintf("retentionSeconds: %d", *cfg.RetentionSeconds))
	}
	if cfg.WebhookMaxTTLSeconds != nil {
		parts = append(parts, fmt.Sprintf("webhookMaxTtlSeconds: %d", *cfg.WebhookMaxTTLSeconds))
	}
	fmt.Fprintf(&e.body, "%s@%s({ %s })\n", indent, e.use("mcpEvent"), strings.Join(parts, ", "))
}

func mcpTaskLiteral(cfg *ir.MCPTaskConfig) string {
	var parts []string
	if cfg.Mode != "" {
		parts = append(parts, "mode: "+quote(cfg.Mode))
	}
	if cfg.PollIntervalMs != nil {
		parts = append(parts, fmt.Sprintf("pollIntervalMs: %d", *cfg.PollIntervalMs))
	}
	if cfg.TTLSeconds != nil {
		parts = append(parts, fmt.Sprintf("ttlSeconds: %d", *cfg.TTLSeconds))
	}
	if cfg.Cancellable != nil {
		parts = append(parts, "cancellable: "+strconv.FormatBool(*cfg.Cancellable))
	}
	if len(parts) == 0 {
		return "{}"
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func subscribableMCPEventLiteral(cfg *ir.SubscribableMCPEventConfig) string {
	parts := []string{"name: " + quote(cfg.Name)}
	if cfg.Description != "" {
		parts = append(parts, "description: "+quote(cfg.Description))
	}
	if len(cfg.Modes) > 0 {
		parts = append(parts, "modes: "+stringListLiteral(cfg.Modes))
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// oauthLiteral renders @userSessions' oauth (#695): true for every
// default, otherwise the members the config sets.
func oauthLiteral(o *ir.IdentityOAuthConfig) string {
	var keys []string
	if o.AccessTokenTTLSeconds != 0 {
		keys = append(keys, fmt.Sprintf("accessTokenTtlSeconds: %d", o.AccessTokenTTLSeconds))
	}
	if o.RefreshTokenTTLSeconds != 0 {
		keys = append(keys, fmt.Sprintf("refreshTokenTtlSeconds: %d", o.RefreshTokenTTLSeconds))
	}
	if o.GrantMaxTTLSeconds != 0 {
		keys = append(keys, fmt.Sprintf("grantMaxTtlSeconds: %d", o.GrantMaxTTLSeconds))
	}
	if c := o.Clients; c != nil && (c.MetadataDocuments != nil || c.Registration != nil) {
		var clients []string
		if c.MetadataDocuments != nil {
			clients = append(clients, fmt.Sprintf("metadataDocuments: %t", *c.MetadataDocuments))
		}
		if c.Registration != nil {
			clients = append(clients, fmt.Sprintf("registration: %t", *c.Registration))
		}
		keys = append(keys, "clients: { "+strings.Join(clients, ", ")+" }")
	}
	if o.ConsentPath != "" {
		keys = append(keys, "consentPath: "+quote(o.ConsentPath))
	}
	if o.SignInPath != "" {
		keys = append(keys, "signInPath: "+quote(o.SignInPath))
	}
	if len(keys) == 0 {
		return "true"
	}
	return "{ " + strings.Join(keys, ", ") + " }"
}

// emitAccessGrantsOperationsSet renders the active grants as a route
// (#735): @accessGrantsOperations with its permission, and the set's
// clause, service clause and middleware, on an abstract class with no
// members. Its operation is the loader's, which the writer leaves out
// (withoutExpansion), so the reader expands it again.
func (e *emitter) emitAccessGrantsOperationsSet(set *ir.OperationSet, owner string) {
	if len(set.Operations) > 0 {
		e.failf("%s: an @accessGrantsOperations class has no members; write the set the loader has not filled", owner)
	}
	if set.Encrypted {
		e.failf("%s: an @accessGrantsOperations class is not Encrypted", owner)
	}
	var options []string
	if p := set.AccessGrantsOperations.Permission; p != "" {
		options = append(options, "permission: "+strconv.Quote(p))
	}

	e.body.WriteString("\n")
	e.comment("", set.Comment)
	fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("accessGrantsOperations"), optionalObjectLiteral(options))
	if set.Auth {
		fmt.Fprintf(&e.body, "@%s\n", e.use("auth"))
	}
	if len(set.Permissions) > 0 {
		fmt.Fprintf(&e.body, "@%s([%s])\n", e.use("requirePermission"), quotedList(set.Permissions))
	}
	if set.Public {
		fmt.Fprintf(&e.body, "@%s\n", e.use("publicRoute"))
	}
	e.emitServiceCallersDecorator("", set.ServiceCallers)
	e.emitMiddlewareDecorators("", set.Middleware)
	e.emitExtensionDecorators("", set.Extensions, registry.TargetOperationSet, owner)
	fmt.Fprintf(&e.body, "export abstract class %s {}\n", e.ident(set.Name, "operation set"))
}

// emitShareOperationsSet renders a table's share links or its invitations as
// routes (#1360): the decorator with the table, which the document's imports
// name, and its path, and the set's clause, service clause and middleware,
// on an abstract class with no members. Its operations are the loader's,
// which the writer leaves out (withoutExpansion), so the reader expands it
// again.
func (e *emitter) emitShareOperationsSet(set *ir.OperationSet, owner, decorator, table, path string) {
	if len(set.Operations) > 0 {
		e.failf("%s: a @%s class has no members; write the set the loader has not filled", owner, decorator)
	}
	if set.Encrypted {
		e.failf("%s: a @%s class is not Encrypted", owner, decorator)
	}
	if set.Public {
		e.failf("%s: a @%s class is no @publicRoute", owner, decorator)
	}
	imported := false
	for _, imp := range e.doc.Imports {
		if slices.Contains(imp.Types, table) {
			e.importSymbol(imp.Package, table)
			imported = true
			break
		}
	}
	if !imported {
		e.failf("%s: the table %s is not covered by the document's imports", owner, table)
	}
	args := e.ident(table, "table")
	if path != "" {
		args += ", { path: " + strconv.Quote(path) + " }"
	}
	e.body.WriteString("\n")
	e.comment("", set.Comment)
	fmt.Fprintf(&e.body, "@%s(%s)\n", e.use(decorator), args)
	if set.Auth {
		fmt.Fprintf(&e.body, "@%s\n", e.use("auth"))
	}
	if len(set.Permissions) > 0 {
		fmt.Fprintf(&e.body, "@%s([%s])\n", e.use("requirePermission"), quotedList(set.Permissions))
	}
	e.emitServiceCallersDecorator("", set.ServiceCallers)
	e.emitMiddlewareDecorators("", set.Middleware)
	e.emitExtensionDecorators("", set.Extensions, registry.TargetOperationSet, owner)
	fmt.Fprintf(&e.body, "export abstract class %s {}\n", e.ident(set.Name, "operation set"))
}

// emitWebhookEndpointOperationsSet renders webhook endpoints as routes
// (#821): the decorator with the table that keeps them, which the document's
// imports name, and its options, and the set's clause, service clause and
// middleware, on an abstract class with no members. Its operations are the
// loader's, which the writer leaves out (withoutExpansion), so the reader
// expands it again.
func (e *emitter) emitWebhookEndpointOperationsSet(set *ir.OperationSet, owner string) {
	if len(set.Operations) > 0 {
		e.failf("%s: a @webhookEndpointOperations class has no members; write the set the loader has not filled", owner)
	}
	if set.Encrypted {
		e.failf("%s: a @webhookEndpointOperations class is not Encrypted", owner)
	}
	if set.Public {
		e.failf("%s: a @webhookEndpointOperations class is no @publicRoute", owner)
	}
	cfg := set.WebhookEndpointOperations
	imported := false
	for _, imp := range e.doc.Imports {
		if slices.Contains(imp.Types, cfg.Table) {
			e.importSymbol(imp.Package, cfg.Table)
			imported = true
			break
		}
	}
	if !imported {
		e.failf("%s: the table %s is not covered by the document's imports", owner, cfg.Table)
	}
	args := e.ident(cfg.Table, "table")
	if cfg.ManagePermission != "" {
		args += ", { managePermission: " + strconv.Quote(cfg.ManagePermission) + " }"
	}
	e.body.WriteString("\n")
	e.comment("", set.Comment)
	fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("webhookEndpointOperations"), args)
	if set.Auth {
		fmt.Fprintf(&e.body, "@%s\n", e.use("auth"))
	}
	if len(set.Permissions) > 0 {
		fmt.Fprintf(&e.body, "@%s([%s])\n", e.use("requirePermission"), quotedList(set.Permissions))
	}
	e.emitServiceCallersDecorator("", set.ServiceCallers)
	e.emitMiddlewareDecorators("", set.Middleware)
	e.emitExtensionDecorators("", set.Extensions, registry.TargetOperationSet, owner)
	fmt.Fprintf(&e.body, "export abstract class %s {}\n", e.ident(set.Name, "operation set"))
}

func (e *emitter) emitErasureOperationsSet(set *ir.OperationSet, owner string) {
	if len(set.Operations) > 0 {
		e.failf("%s: an @erasureOperations class has no members; write the set the loader has not filled", owner)
	}
	if set.Encrypted {
		e.failf("%s: an @erasureOperations class is not Encrypted", owner)
	}
	e.body.WriteString("\n")
	e.comment("", set.Comment)
	fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("erasureOperations"), set.ErasureOperations.Root)
	if set.Auth {
		fmt.Fprintf(&e.body, "@%s\n", e.use("auth"))
	}
	if len(set.Permissions) > 0 {
		fmt.Fprintf(&e.body, "@%s([%s])\n", e.use("requirePermission"), quotedList(set.Permissions))
	}
	if set.Public {
		fmt.Fprintf(&e.body, "@%s\n", e.use("publicRoute"))
	}
	e.emitServiceCallersDecorator("", set.ServiceCallers)
	e.emitMiddlewareDecorators("", set.Middleware)
	e.emitExtensionDecorators("", set.Extensions, registry.TargetOperationSet, owner)
	fmt.Fprintf(&e.body, "export abstract class %s {}\n", e.ident(set.Name, "operation set"))
}
