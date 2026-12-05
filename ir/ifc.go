package ir

import (
	"fmt"
	"slices"
	"strings"
)

// Information-flow control (IFC) and egress confidentiality policies (#924).

// IFC egress enforcement modes configured on @agents("definitions").
const (
	// IfcModeEnforce rejects egress widening or classification downgrades with 403.
	IfcModeEnforce = "enforce"
	// IfcModeAskDeclassify holds violating egress behind a parameter-hash-bound
	// AgentApproval (428) routed only to authorized principals.
	IfcModeAskDeclassify = "ask-declassify"
	// IfcModeAuditOnly logs violations to @accessLog without blocking execution.
	IfcModeAuditOnly = "audit-only"
)

// IfcModes lists the valid IFC egress enforcement modes.
var IfcModes = []string{IfcModeEnforce, IfcModeAskDeclassify, IfcModeAuditOnly}

// IsIfcMode reports whether mode is a valid IFC enforcement mode.
func IsIfcMode(mode string) bool {
	return slices.Contains(IfcModes, mode)
}

// ClassificationPolicyDef is a schema-level ordered confidentiality policy
// declared with @classificationPolicy({ name, levels }) on an empty DB class (#924).
type ClassificationPolicyDef struct {
	// ClassName is the TypeScript class name declaring the policy (e.g. "PersonnelPolicy").
	// Optional in data forms (JSON/YAML); defaults to Name when absent.
	ClassName string `json:"className,omitempty" yaml:"className,omitempty"`

	// Name is the stable policy identifier (e.g. "personnel").
	Name string `json:"name" yaml:"name"`

	// Levels lists the strictly ordered levels from least to most confidential.
	Levels []string `json:"levels" yaml:"levels"`

	// Comment stores any node-attached comment from the source declaration.
	Comment string `json:"comment,omitempty" yaml:"comment,omitempty"`
}

// LevelIndex returns the zero-based index of level in p.Levels, or -1 if absent.
func (p *ClassificationPolicyDef) LevelIndex(level string) int {
	if p == nil {
		return -1
	}
	return slices.Index(p.Levels, level)
}

// ClassificationDef is the @classification<T>({ policy, field?, level?, monotonic?, overridePermission? })
// declaration on a DB table (#924).
type ClassificationDef struct {
	// Policy names the @classificationPolicy governing this table, by class name or policy name.
	Policy string `json:"policy" yaml:"policy"`

	// Field names the row field holding the classification level; mutually exclusive with Level.
	Field string `json:"field,omitempty" yaml:"field,omitempty"`

	// Level names a static classification level applied to every row; mutually exclusive with Field.
	Level string `json:"level,omitempty" yaml:"level,omitempty"`

	// Monotonic prevents lowering the row's classification field unless the caller holds OverridePermission.
	Monotonic bool `json:"monotonic,omitempty" yaml:"monotonic,omitempty"`

	// OverridePermission names the permission required to lower a monotonic classification field.
	OverridePermission string `json:"overridePermission,omitempty" yaml:"overridePermission,omitempty"`
}

// ClassificationPolicy resolves a policy by policy Name or ClassName, or returns nil.
func (s *Schema) ClassificationPolicy(nameOrClass string) *ClassificationPolicyDef {
	if s == nil || nameOrClass == "" {
		return nil
	}
	for _, p := range s.ClassificationPolicies {
		if p == nil {
			continue
		}
		if p.Name == nameOrClass || (p.ClassName != "" && p.ClassName == nameOrClass) {
			return p
		}
	}
	return nil
}

// ClassificationTables returns the schema's @classification tables, in name order.
func (s *Schema) ClassificationTables() []*TypeDef {
	var out []*TypeDef
	for _, name := range s.typeNames() {
		if td := s.Types[name]; td != nil && td.Classification != nil {
			out = append(out, td)
		}
	}
	return out
}

// validateClassificationPolicies validates schema-level @classificationPolicy declarations.
func (s *Schema) validateClassificationPolicies() []error {
	if len(s.ClassificationPolicies) == 0 {
		return nil
	}
	var errs []error
	seenNames := map[string]bool{}
	seenClasses := map[string]bool{}
	for i, p := range s.ClassificationPolicies {
		if p == nil {
			errs = append(errs, fmt.Errorf("classificationPolicies[%d] is nil", i))
			continue
		}
		if strings.TrimSpace(p.Name) == "" {
			errs = append(errs, fmt.Errorf("classificationPolicies[%d]: policy name must not be empty", i))
		} else if seenNames[p.Name] {
			errs = append(errs, fmt.Errorf("duplicate classification policy %q", p.Name))
		} else {
			seenNames[p.Name] = true
		}
		if p.ClassName != "" {
			if seenClasses[p.ClassName] {
				errs = append(errs, fmt.Errorf("duplicate classification policy class %q", p.ClassName))
			}
			seenClasses[p.ClassName] = true
		}
		if len(p.Levels) == 0 {
			errs = append(errs, fmt.Errorf("classification policy %q must declare at least one level", p.Name))
			continue
		}
		seenLevels := map[string]bool{}
		for _, lvl := range p.Levels {
			if strings.TrimSpace(lvl) == "" {
				errs = append(errs, fmt.Errorf("classification policy %q contains an empty level name", p.Name))
				continue
			}
			if seenLevels[lvl] {
				errs = append(errs, fmt.Errorf("classification policy %q lists level %q more than once", p.Name, lvl))
				continue
			}
			seenLevels[lvl] = true
		}
	}
	return errs
}

// validateClassification validates what td.Classification alone decides.
func validateClassification(td *TypeDef) []error {
	c := td.Classification
	if c == nil {
		return nil
	}
	var errs []error
	if strings.TrimSpace(c.Policy) == "" {
		errs = append(errs, fmt.Errorf("%s: @classification requires policy", td.Name))
	}
	hasField := strings.TrimSpace(c.Field) != ""
	hasLevel := strings.TrimSpace(c.Level) != ""
	if hasField == hasLevel {
		errs = append(errs, fmt.Errorf("%s: @classification requires exactly one of field or level", td.Name))
	}
	if c.Monotonic && !hasField {
		errs = append(errs, fmt.Errorf("%s: @classification monotonic requires field (a static level cannot change at runtime)", td.Name))
	}
	if strings.TrimSpace(c.OverridePermission) != "" && !c.Monotonic {
		errs = append(errs, fmt.Errorf("%s: @classification overridePermission requires monotonic: true", td.Name))
	}
	if td.AccessGrants != nil || td.AccessLog != nil {
		errs = append(errs, fmt.Errorf("%s: @classification marks a table of the application's rows, not the access tables", td.Name))
	}
	return errs
}
