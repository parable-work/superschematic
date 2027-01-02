package sqlgen

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Populate every standalone declaration, including any newly added one,
// without relying on a schema fixture that happens to use that feature.
func TestTriggerSources(t *testing.T) {
	var out DDLOutput
	v := reflect.ValueOf(&out).Elem()
	defs := map[string]TriggerDefinition{}
	for i := range v.NumField() {
		f := v.Field(i)
		if f.Kind() != reflect.Slice || !reflect.PointerTo(f.Type().Elem()).Implements(reflect.TypeFor[TriggerDefinition]()) {
			continue
		}
		name := v.Type().Field(i).Name
		f.Set(reflect.MakeSlice(f.Type(), 1, 1))
		f.Index(0).FieldByName("Origin").SetString(name)
		defs[name] = f.Index(0).Addr().Interface().(TriggerDefinition)
	}
	out.ErasureFenceHelper = &ErasureFenceHelper{Origin: "ErasureFenceHelper"}
	for _, file := range []string{"templates/create.tmpl", "templates/drop.tmpl"} {
		data, err := templatesFS.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for field := range defs {
			if !strings.Contains(string(data), "."+field+" ") {
				t.Errorf("%s does not include %s", file, field)
			}
		}
	}

	common := strings.Fields("EnqueueTriggers SubscriptionTriggers ChangeTriggers TargetChangeTriggers StateGuards Fences ErasureFenceHelper ErasureFenceTriggers AudienceTriggers AudienceCascades TeamMemberChecks TeamMemberClears DirectoryGuards AuditImmutabilities")
	refs := strings.Fields("ReferencesClears AttachmentsReleases ReferencesDocuments MentionsTriggers")
	search := strings.Fields("SearchTriggers SearchChildTriggers")
	for _, tc := range []struct {
		order TriggerOrder
		want  []string
	}{
		{PostgresTriggerOrder, slices.Concat(common, refs, search)},
		{SQLiteTriggerOrder, slices.Concat(common, search, refs)},
	} {
		var got []string
		for _, s := range out.TriggerSources(tc.order) {
			got = append(got, s.Origin)
			if s.Helper != nil {
				if s.Helper != out.ErasureFenceHelper || s.Definition != nil {
					t.Errorf("unexpected helper %+v", s)
				}
			} else if s.Definition == nil || s.Definition != defs[s.Origin] {
				t.Errorf("wrong declaration for %s", s.Origin)
			}
		}
		if len(got) != len(defs)+1 || !slices.Equal(got, tc.want) {
			t.Errorf("order %d for %d declarations and a helper: got %v, want %v", tc.order, len(defs), got, tc.want)
		}
	}
}
