package conformance

import (
	"maps"
	"slices"
	"strings"
	"unicode"

	ir "github.com/parable-work/superschematic/ir"
)

// Model is the independent formal model derived solely from the compiled
// Schema IR set. The replay checker evaluates traces strictly against this
// model without consulting any generated server or ORM helper code.
type Model struct {
	// Schemas holds the source schemas in load order.
	Schemas []*ir.Schema

	// Tables maps both schema TypeDef.Name and SQL table name (lowercased)
	// to its extracted TableModel.
	Tables map[string]*TableModel

	// Operations maps canonical route ("METHOD /api/path"), normalized path
	// templates, and operation names to their OperationModel.
	Operations map[string]*OperationModel

	// HasTenancy is true if any loaded schema declares multi-tenancy.
	HasTenancy bool

	// HasAccessGrants is true if any loaded schema declares @accessGrants.
	HasAccessGrants bool

	// HasProtectedOperations is true if any loaded API schema declares at
	// least one operation requiring auth or permissions.
	HasProtectedOperations bool

	// SanitizedErrorCodes is the closed alphabet of RFC 9457 and schema-declared
	// error codes accepted by Inv_SanitizedErrors.
	SanitizedErrorCodes map[string]bool
}

// TableModel captures the conformance-relevant invariants of one DB table.
type TableModel struct {
	SchemaName    string
	TypeName      string
	SQLName       string
	TenantScoped  bool
	TenantGlobal  bool
	HasAudience   bool
	Audience      *ir.AudienceDef
	StateMachines map[string]*ir.StateMachine
	Fences        map[string]*ir.Fence
}

// OperationModel captures the auth/permission contract of one API operation.
type OperationModel struct {
	Service             string
	SetName             string
	OperationName       string
	Method              string
	Path                string
	Public              bool
	RequiresAuth        bool
	RequiredPermissions []string
}

// DefaultSanitizedErrorCodes is the closed RFC 9457 / runtime error code
// alphabet independently maintained by the conformance checker.
var DefaultSanitizedErrorCodes = []string{
	"bad_request",
	"invalid_input",
	"unauthorized",
	"forbidden",
	"service_unauthorized",
	"service_forbidden",
	"not_found",
	"method_not_allowed",
	"conflict",
	"gone",
	"precondition_failed",
	"payload_too_large",
	"unsupported_media_type",
	"unprocessable_entity",
	"too_many_requests",
	"internal",
	"internal_error",
	"not_implemented",
	"service_unavailable",
	"gateway_timeout",
	"invalid_signature",
	"client_too_old",
	"idempotency_conflict",
	"idempotency_in_progress",
	"invalid_state_transition",
	"fence_conflict",
	"version_conflict",
	"permission_denied",
	"authentication_required",
	"rate_limited",
	"validation_failed",
	// Identity runtime closed codes (from ir/identity_routes.go).
	ir.IdentityCodeUnauthorized,
	ir.IdentityCodeForbidden,
	ir.IdentityCodeCrossOrigin,
	ir.IdentityCodeConflict,
	ir.IdentityCodeNotFound,
	ir.IdentityCodeInvalidPermission,
	ir.IdentityCodeNotPending,
	ir.IdentityCodeInvalidCredentials,
	ir.IdentityCodePendingApproval,
}

// BuildModel extracts the independent conformance model from one or more
// compiled ir.Schema values.
func BuildModel(schemas []*ir.Schema) *Model {
	m := &Model{
		Schemas:             schemas,
		Tables:              make(map[string]*TableModel),
		Operations:          make(map[string]*OperationModel),
		SanitizedErrorCodes: make(map[string]bool),
	}
	for _, code := range DefaultSanitizedErrorCodes {
		if code != "" {
			m.SanitizedErrorCodes[code] = true
		}
	}

	for _, s := range schemas {
		if s == nil {
			continue
		}
		if s.HasTenancy() {
			m.HasTenancy = true
		}
		if s.AccessGrantsTable() != nil {
			m.HasAccessGrants = true
		}

		for _, td := range s.Types {
			if td == nil || td.Role != ir.RoleDBTable {
				continue
			}
			sqlName := td.SQLName
			if sqlName == "" {
				sqlName = toSnakeCase(td.Name)
			}
			tm := &TableModel{
				SchemaName:    s.Name,
				TypeName:      td.Name,
				SQLName:       sqlName,
				TenantScoped:  td.TenantScoped,
				TenantGlobal:  td.TenantGlobal,
				HasAudience:   td.Audience != nil,
				Audience:      td.Audience,
				StateMachines: make(map[string]*ir.StateMachine),
				Fences:        make(map[string]*ir.Fence),
			}
			for _, sm := range td.StateMachines {
				if sm != nil && sm.Field != "" {
					tm.StateMachines[sm.Field] = sm
				}
			}
			for _, f := range td.Fences {
				if f != nil && f.Field != "" {
					tm.Fences[f.Field] = f
				}
			}
			m.Tables[td.Name] = tm
			m.Tables[strings.ToLower(td.Name)] = tm
			m.Tables[sqlName] = tm
			m.Tables[strings.ToLower(sqlName)] = tm
		}

		for _, set := range s.OperationSets {
			if set == nil {
				continue
			}
			for _, op := range set.Operations {
				if op == nil {
					continue
				}
				perms := append([]string(nil), op.Permissions...)
				if len(perms) == 0 && len(set.Permissions) > 0 && !op.Public {
					perms = append([]string(nil), set.Permissions...)
				}
				isPublic := op.Public || (set.Public && !op.HasUserClause())
				requiresAuth := !isPublic && (op.HasUserClause() || set.Auth || len(perms) > 0 || ir.EffectiveServiceCallers(set, op) != nil)
				if requiresAuth {
					m.HasProtectedOperations = true
				}
				method := strings.ToUpper(strings.TrimSpace(op.HTTPMethod))
				path := normalizeOperationPath(op.RestPath)
				om := &OperationModel{
					Service:             s.Name,
					SetName:             set.Name,
					OperationName:       op.Name,
					Method:              method,
					Path:                path,
					Public:              isPublic,
					RequiresAuth:        requiresAuth,
					RequiredPermissions: perms,
				}
				if method != "" && path != "" {
					m.Operations[method+" "+path] = om
					if !strings.HasPrefix(path, "/api/") && path != "/api" {
						m.Operations[method+" /api"+path] = om
					}
				}
				if op.Name != "" {
					m.Operations[op.Name] = om
					if set.Name != "" {
						m.Operations[set.Name+"."+op.Name] = om
					}
				}
				if op.Docs != nil {
					for _, de := range op.Docs.Errors {
						if isSafeErrorCode(de.Code) {
							m.SanitizedErrorCodes[de.Code] = true
						}
					}
				}
				for _, ie := range ir.IdentityOperationErrors(op.Name) {
					if isSafeErrorCode(ie.Code) {
						m.SanitizedErrorCodes[ie.Code] = true
					}
				}
			}
		}
	}

	return m
}

// LookupTable resolves a table by TypeName or SQL table name.
func (m *Model) LookupTable(name string) *TableModel {
	if m == nil || name == "" {
		return nil
	}
	if tm, ok := m.Tables[name]; ok {
		return tm
	}
	return m.Tables[strings.ToLower(name)]
}

// LookupOperation resolves an API operation by route ("METHOD /path") or name.
func (m *Model) LookupOperation(route, operation string) *OperationModel {
	if m == nil {
		return nil
	}
	if operation != "" {
		if om, ok := m.Operations[operation]; ok {
			return om
		}
	}
	if route == "" {
		return nil
	}
	if om, ok := m.Operations[route]; ok {
		return om
	}
	// Match concrete request paths (e.g. "GET /api/orders/123") against
	// parameterized route templates ("GET /api/orders/{id}").
	method, path, ok := strings.Cut(strings.TrimSpace(route), " ")
	if !ok {
		return nil
	}
	method = strings.ToUpper(method)
	path = stripQuery(path)
	if om, found := m.Operations[method+" "+path]; found {
		return om
	}
	for _, key := range slices.Sorted(maps.Keys(m.Operations)) {
		om := m.Operations[key]
		if om.Method != method || om.Path == "" {
			continue
		}
		if matchRouteTemplate(om.Path, path) || matchRouteTemplate("/api"+om.Path, path) {
			return om
		}
	}
	return nil
}

// IsSanitizedErrorCode checks independently whether code belongs to the closed
// RFC 9457 / schema alphabet and contains no raw DB/SQL leak markers.
func (m *Model) IsSanitizedErrorCode(code string) bool {
	if !isSafeErrorCode(code) {
		return false
	}
	if m != nil && m.SanitizedErrorCodes[code] {
		return true
	}
	return false
}

func isSafeErrorCode(code string) bool {
	if code == "" || len(code) > 64 {
		return false
	}
	lower := strings.ToLower(code)
	leakMarkers := []string{
		"sqlstate",
		"sqlite",
		"postgres",
		"pg_",
		"constraint",
		"duplicate key",
		"violates",
		"relation ",
		"column ",
		"syntax error",
		"panic",
	}
	for _, marker := range leakMarkers {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	for _, r := range code {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !isAlnum && r != '_' && r != '-' && r != '.' {
			return false
		}
	}
	return true
}

func normalizeOperationPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

func stripQuery(p string) string {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		return p[:i]
	}
	return p
}

func matchRouteTemplate(template, concrete string) bool {
	tSegs := strings.Split(strings.Trim(template, "/"), "/")
	cSegs := strings.Split(strings.Trim(concrete, "/"), "/")
	if len(tSegs) != len(cSegs) {
		return false
	}
	for i := range tSegs {
		ts := tSegs[i]
		cs := cSegs[i]
		if (strings.HasPrefix(ts, "{") && strings.HasSuffix(ts, "}")) || strings.HasPrefix(ts, ":") {
			if cs == "" {
				return false
			}
			continue
		}
		if ts != cs {
			return false
		}
	}
	return true
}

func toSnakeCase(s string) string {
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
