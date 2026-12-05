package verify

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestCheckIFCValid(t *testing.T) {
	s := ir.NewSchema("hr-db", ir.SchemaKindDB)
	s.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID"}
	s.Enums["Sensitivity"] = &ir.EnumDef{
		Name: "Sensitivity",
		Values: []ir.EnumValueDef{
			{Name: "NONE", SerializedAs: "none"},
			{Name: "INTERNAL", SerializedAs: "internal"},
			{Name: "CONFIDENTIAL", SerializedAs: "confidential"},
		},
	}
	s.ClassificationPolicies = []*ir.ClassificationPolicyDef{
		{ClassName: "PersonnelPolicy", Name: "personnel", Levels: []string{"none", "internal", "confidential"}},
	}
	s.Types["CandidateNote"] = &ir.TypeDef{
		Name: "CandidateNote",
		Role: ir.RoleDBTable,
		Classification: &ir.ClassificationDef{
			Policy:             "PersonnelPolicy",
			Field:              "sensitivity",
			Monotonic:          true,
			OverridePermission: "personnel.declassify",
		},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "sensitivity", TypeRef: ir.TypeRef{Name: "Sensitivity"}, Required: true},
		},
	}
	s.Types["SecretRoster"] = &ir.TypeDef{
		Name: "SecretRoster",
		Role: ir.RoleDBTable,
		Classification: &ir.ClassificationDef{
			Policy: "personnel",
			Level:  "confidential",
		},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
		},
	}

	res := &Result{}
	checkIFC(s, res)
	if res.Err() != nil {
		t.Fatalf("expected valid IFC schema, got %v", res.Err())
	}
}

func TestCheckIFCErrors(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(*ir.Schema)
		wantErr string
	}{
		{
			name: "unknown policy",
			setup: func(s *ir.Schema) {
				s.Types["Note"] = &ir.TypeDef{
					Name:           "Note",
					Role:           ir.RoleDBTable,
					Classification: &ir.ClassificationDef{Policy: "MissingPolicy", Level: "secret"},
				}
			},
			wantErr: "names no @classificationPolicy",
		},
		{
			name: "unknown static level",
			setup: func(s *ir.Schema) {
				s.ClassificationPolicies = []*ir.ClassificationPolicyDef{
					{Name: "personnel", Levels: []string{"none", "internal"}},
				}
				s.Types["Note"] = &ir.TypeDef{
					Name:           "Note",
					Role:           ir.RoleDBTable,
					Classification: &ir.ClassificationDef{Policy: "personnel", Level: "top_secret"},
				}
			},
			wantErr: `level "top_secret" is not declared`,
		},
		{
			name: "missing field",
			setup: func(s *ir.Schema) {
				s.ClassificationPolicies = []*ir.ClassificationPolicyDef{
					{Name: "personnel", Levels: []string{"none", "internal"}},
				}
				s.Types["Note"] = &ir.TypeDef{
					Name:           "Note",
					Role:           ir.RoleDBTable,
					Classification: &ir.ClassificationDef{Policy: "personnel", Field: "sensitivity"},
				}
			},
			wantErr: `field "sensitivity" is not a field of Note`,
		},
		{
			name: "non-string non-enum field",
			setup: func(s *ir.Schema) {
				s.ClassificationPolicies = []*ir.ClassificationPolicyDef{
					{Name: "personnel", Levels: []string{"none", "internal"}},
				}
				s.Types["Note"] = &ir.TypeDef{
					Name:           "Note",
					Role:           ir.RoleDBTable,
					Classification: &ir.ClassificationDef{Policy: "personnel", Field: "sensitivity"},
					Fields: []*ir.FieldDef{
						{Name: "sensitivity", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
					},
				}
			},
			wantErr: "must be string or an enum",
		},
		{
			name: "invalid ifcMode default on agent definitions",
			setup: func(s *ir.Schema) {
				bad := "bogus"
				s.Types["Agent"] = &ir.TypeDef{
					Name:   "Agent",
					Role:   ir.RoleDBTable,
					Agents: &ir.AgentsDef{Part: ir.AgentDefinitions},
					Fields: []*ir.FieldDef{
						{Name: "ifcMode", TypeRef: ir.TypeRef{Name: "string"}, Default: &bad},
					},
				}
			},
			wantErr: `ifcMode default "bogus" is none of`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := ir.NewSchema("db", ir.SchemaKindDB)
			tc.setup(s)
			res := &Result{}
			checkIFC(s, res)
			if res.Err() == nil || !strings.Contains(res.Err().Error(), tc.wantErr) {
				t.Fatalf("got %v, want error containing %q", res.Err(), tc.wantErr)
			}
		})
	}
}
