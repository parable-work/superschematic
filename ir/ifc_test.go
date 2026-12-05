package ir

import (
	"strings"
	"testing"
)

func TestValidateClassificationPoliciesAndTables(t *testing.T) {
	s := NewSchema("hr-db", SchemaKindDB)
	s.ClassificationPolicies = []*ClassificationPolicyDef{
		{ClassName: "PersonnelPolicy", Name: "personnel", Levels: []string{"none", "internal", "confidential"}},
	}
	s.Types["CandidateNote"] = &TypeDef{
		Name: "CandidateNote",
		Role: RoleDBTable,
		Classification: &ClassificationDef{
			Policy:             "PersonnelPolicy",
			Field:              "sensitivity",
			Monotonic:          true,
			OverridePermission: "personnel.declassify",
		},
	}
	if errs := s.Validate(); len(errs) != 0 {
		t.Fatalf("expected valid schema, got %v", errs)
	}
	if got := s.ClassificationPolicy("PersonnelPolicy"); got == nil || got.Name != "personnel" {
		t.Fatalf("ClassificationPolicy(className) = %v, want personnel", got)
	}
	if got := s.ClassificationPolicy("personnel"); got == nil || got.LevelIndex("confidential") != 2 {
		t.Fatalf("ClassificationPolicy(name) = %v", got)
	}
	if got := s.ClassificationTables(); len(got) != 1 || got[0].Name != "CandidateNote" {
		t.Fatalf("ClassificationTables = %v", got)
	}
}

func TestValidateClassificationErrors(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(*Schema)
		wantErr string
	}{
		{
			name: "empty levels",
			setup: func(s *Schema) {
				s.ClassificationPolicies = []*ClassificationPolicyDef{{Name: "p"}}
			},
			wantErr: "must declare at least one level",
		},
		{
			name: "duplicate levels",
			setup: func(s *Schema) {
				s.ClassificationPolicies = []*ClassificationPolicyDef{{Name: "p", Levels: []string{"none", "none"}}}
			},
			wantErr: "more than once",
		},
		{
			name: "duplicate policy name",
			setup: func(s *Schema) {
				s.ClassificationPolicies = []*ClassificationPolicyDef{
					{Name: "p", Levels: []string{"none"}},
					{Name: "p", Levels: []string{"none", "secret"}},
				}
			},
			wantErr: "duplicate classification policy",
		},
		{
			name: "both field and level",
			setup: func(s *Schema) {
				s.Types["T"] = &TypeDef{
					Name:           "T",
					Role:           RoleDBTable,
					Classification: &ClassificationDef{Policy: "p", Field: "f", Level: "secret"},
				}
			},
			wantErr: "exactly one of field or level",
		},
		{
			name: "monotonic without field",
			setup: func(s *Schema) {
				s.Types["T"] = &TypeDef{
					Name:           "T",
					Role:           RoleDBTable,
					Classification: &ClassificationDef{Policy: "p", Level: "secret", Monotonic: true},
				}
			},
			wantErr: "monotonic requires field",
		},
		{
			name: "overridePermission without monotonic",
			setup: func(s *Schema) {
				s.Types["T"] = &TypeDef{
					Name:           "T",
					Role:           RoleDBTable,
					Classification: &ClassificationDef{Policy: "p", Field: "f", OverridePermission: "x.y"},
				}
			},
			wantErr: "overridePermission requires monotonic",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSchema("db", SchemaKindDB)
			tc.setup(s)
			errs := s.Validate()
			if len(errs) == 0 {
				t.Fatalf("expected error containing %q, got none", tc.wantErr)
			}
			var joined []string
			for _, e := range errs {
				joined = append(joined, e.Error())
			}
			if !strings.Contains(strings.Join(joined, "\n"), tc.wantErr) {
				t.Fatalf("errors %v do not contain %q", joined, tc.wantErr)
			}
		})
	}
}

func TestExternalEgressAutonomy(t *testing.T) {
	if got := DefaultAutonomy(AgentClassExternalEgress); got != AutonomyAsk {
		t.Fatalf("DefaultAutonomy(externalEgress) = %q, want %q", got, AutonomyAsk)
	}
	if err := ValidateOperationAutonomy(&OperationAutonomy{Class: AgentClassExternalEgress}); err != nil {
		t.Fatalf("ValidateOperationAutonomy(externalEgress) = %v, want nil", err)
	}
}
