package codegen

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestContainsTypeSegment(t *testing.T) {
	tests := []struct {
		name     string
		typeName string
		term     string
		want     bool
	}{
		{name: "exact match", typeName: "uuid", term: "uuid", want: true},
		{name: "dot-qualified package", typeName: "uuid.uuid", term: "uuid", want: true},
		{name: "full Go import path", typeName: "github.com/google/uuid.uuid", term: "uuid", want: true},
		{name: "pointer type", typeName: "*uuid.uuid", term: "uuid", want: true},
		{name: "substring should not match", typeName: "non_uuid_helper", term: "uuid", want: false},
		{name: "prefix should not match", typeName: "uuidgen", term: "uuid", want: false},
		{name: "suffix should not match", typeName: "myuuid", term: "uuid", want: false},
		{name: "embedded should not match", typeName: "nouuidhere", term: "uuid", want: false},
		{name: "duration exact", typeName: "duration", term: "duration", want: true},
		{name: "time.duration", typeName: "time.duration", term: "duration", want: true},
		{name: "duration substring no match", typeName: "nondurationthing", term: "duration", want: false},
		{name: "empty type name", typeName: "", term: "uuid", want: false},
		{name: "empty term", typeName: "uuid", term: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := containsTypeSegment(tt.typeName, tt.term)
			if got != tt.want {
				t.Errorf("containsTypeSegment(%q, %q) = %v, want %v", tt.typeName, tt.term, got, tt.want)
			}
		})
	}
}

func TestApplyTypeStringTraits_UUIDFalsePositive(t *testing.T) {
	traits := ScalarTraits{}
	applyTypeStringTraits(&traits, "non_uuid_helper")
	if traits.IsUUIDLike {
		t.Error("non_uuid_helper should not set IsUUIDLike")
	}
}

func TestApplyTypeStringTraits_UUIDLegitimate(t *testing.T) {
	tests := []struct {
		name     string
		typeName string
	}{
		{name: "bare uuid", typeName: "uuid"},
		{name: "uuid.UUID", typeName: "uuid.UUID"},
		{name: "pointer", typeName: "*uuid.UUID"},
		{name: "full import path", typeName: "github.com/google/uuid.UUID"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			traits := ScalarTraits{}
			applyTypeStringTraits(&traits, tt.typeName)
			if !traits.IsUUIDLike {
				t.Errorf("applyTypeStringTraits(%q) should set IsUUIDLike", tt.typeName)
			}
		})
	}
}

func TestApplyTypeStringTraits_DateTimeLegitimate(t *testing.T) {
	tests := []struct {
		name     string
		typeName string
	}{
		{name: "go time", typeName: "time.Time"},
		{name: "python datetime", typeName: "datetime.datetime"},
		{name: "bare python datetime", typeName: "datetime"},
		{name: "typescript date", typeName: "JSDate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			traits := ScalarTraits{}
			applyTypeStringTraits(&traits, tt.typeName)
			if !traits.IsDateTimeLike {
				t.Errorf("applyTypeStringTraits(%q) should set IsDateTimeLike", tt.typeName)
			}
		})
	}
}

func TestApplyTypeStringTraits_DateTimeFalsePositive(t *testing.T) {
	traits := ScalarTraits{}
	applyTypeStringTraits(&traits, "not_datetime_helper")
	if traits.IsDateTimeLike {
		t.Error("not_datetime_helper should not set IsDateTimeLike")
	}
}

func TestBuildScalarTraits_Int64MappingIsIntegerLike(t *testing.T) {
	tokens := BuildScalarTokens("Generic.Int64")
	traits := BuildScalarTraits(&ir.ScalarDef{
		Name:              "Generic.Int64",
		LanguagePrimitive: ir.LanguageNumber,
		TypeMappings:      map[string]string{"sql": "BIGINT"},
	}, tokens, "")

	if !traits.IsIntegerLike {
		t.Error("Generic.Int64 should be integer-like")
	}
}

func TestApplyTypeStringTraits_DurationFalsePositive(t *testing.T) {
	traits := ScalarTraits{}
	applyTypeStringTraits(&traits, "nondurationthing")
	if traits.IsDurationLike {
		t.Error("nondurationthing should not set IsDurationLike")
	}
}

// A wall date-time (Temporal.LocalDateTime) names no instant: its traits
// say so whether they come from its definition or from its name alone,
// which holds "datetime".
func TestLocalDateTimeIsNoInstant(t *testing.T) {
	def := &ir.ScalarDef{
		Name:              "Temporal.LocalDateTime",
		LanguagePrimitive: ir.LanguageString,
		TypeMappings:      map[string]string{"go": "TemporalLocalDateTime", "json_schema": "string", "sql": "TIMESTAMP"},
	}
	for name, traits := range map[string]ScalarTraits{
		"from its definition": BuildScalarTraits(def, BuildScalarTokens(def.Name), ""),
		"from its name":       GuessScalarTraits(def.Name),
	} {
		if !traits.IsLocalDateTimeLike || traits.IsDateTimeLike || traits.IsDateLike || traits.IsTimeLike {
			t.Errorf("%s: %+v, want a wall date-time and no instant, date or time of day", name, traits)
		}
	}
	if !GuessScalarTraits("Temporal.DateTime").IsDateTimeLike || GuessScalarTraits("Temporal.DateTime").IsLocalDateTimeLike {
		t.Error("Temporal.DateTime is an instant and no wall date-time")
	}
	now := DefaultNow
	if IsDefaultNow(def.Name, &now, def) {
		t.Error(`"now" is no default of a wall date-time, which has no zone to read the insert's instant in`)
	}
}

func TestDeclaredScalarTraitsIgnoreName(t *testing.T) {
	for _, leaf := range []string{"Date", "DateTime", "LocalDateTime", "Time", "DateTimeText", "UserIDLabel", "UUID", "ID", "Int64", "Duration", "Milliseconds", "JSON", "Location", "Email", "Url", "Uri", "Slug", "Name"} {
		name := "Custom." + leaf
		def := &ir.ScalarDef{Name: name, LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "TEXT"}}
		if got := ScalarTraitsFor(name, def); got != (ScalarTraits{IsStringLike: true}) {
			t.Errorf("%s declared as text got %+v", name, got)
		}
		if got := ScalarTraitsFor(name, nil); got == (ScalarTraits{}) {
			t.Errorf("%s without a definition lost its legacy traits", name)
		}
	}
	if got := ScalarTraitsFor("Custom.UUID", &ir.ScalarDef{Name: "Custom.UUID"}); got != (ScalarTraits{}) {
		t.Errorf("an empty definition acquired traits %+v", got)
	}
}

func TestDeclaredScalarMappingsDriveFallbackTypes(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		primitive             ir.LanguagePrimitive
		mapping, format, want string
	}{
		{"Custom.UUID", ir.LanguageString, "TEXT", "", "str"},
		{"Custom.DateTime", ir.LanguageString, "TEXT", "", "str"},
		{"Custom.Int", ir.LanguageNumber, "DOUBLE PRECISION", "", "num"},
		{"Custom.Date", ir.LanguageString, "UUID", "", "uuid"},
		{"Custom.Clock", ir.LanguageString, "TIMESTAMPTZ", "", "time"},
		{"Custom.Document", ir.LanguageString, "JSONB", "", "json"},
		{"Custom.Count", ir.LanguageNumber, "BIGINT", "", "int"},
		{"Custom.Identifier", ir.LanguageString, "", "uuid", "uuid"},
		{"Custom.Instant", ir.LanguageString, "", "date-time", "time"},
	} {
		def := &ir.ScalarDef{Name: tc.name, LanguagePrimitive: tc.primitive, TypeMappings: map[string]string{"sql": tc.mapping}, Format: tc.format}
		schema := ir.NewSchema("custom", ir.SchemaKindGeneral)
		schema.Scalars[tc.name] = def
		got := ExtractScalars(schema, ExtractionConfig{Language: testSyntax.Language, PrimitiveMapper: testSyntax.InferType})
		if got[0].TargetType != tc.want {
			t.Errorf("%s got %s, want %s", tc.name, got[0].TargetType, tc.want)
		}
	}
}

func TestDeclaredTemporalMappingDisambiguatesHostType(t *testing.T) {
	for _, tc := range []struct {
		goType, pythonType, sql, format string
		want                            ScalarTraits
	}{
		{"", "datetime.time", "", "", ScalarTraits{IsTimeLike: true}},
		{"*time.Time", "", "", "date", ScalarTraits{IsDateLike: true}},
		{"time.Time", "", "DATE", "", ScalarTraits{IsDateLike: true}},
		{"", "datetime.datetime", "TIMESTAMP(3) WITHOUT TIME ZONE", "", ScalarTraits{IsLocalDateTimeLike: true}},
		{"", "datetime.datetime", "TIMESTAMP(3) WITH TIME ZONE", "", ScalarTraits{IsDateTimeLike: true}},
	} {
		def := &ir.ScalarDef{Name: "Custom.Value", TypeMappings: map[string]string{"sql": tc.sql, "go": tc.goType, "python": tc.pythonType}, Format: tc.format}
		if got := ScalarTraitsFor(def.Name, def); got != tc.want {
			t.Errorf("mappings %v format %s: got %+v, want %+v", def.TypeMappings, tc.format, got, tc.want)
		}
	}
}
