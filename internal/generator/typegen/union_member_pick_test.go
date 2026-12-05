package typegen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// triggerUnionSchema declares Trigger, a union with no discriminator whose
// members fix kind with a default (a tag, not @internalMetadata):
// NewMessageTrigger holds a MessageInput with required fields, and
// ExistingMessageTrigger a required messageId.
func triggerUnionSchema() *ir.Schema {
	schema := ir.NewSchema("trigger-unions", ir.SchemaKindGeneral)
	kind := func(tag string) *ir.FieldDef {
		return &ir.FieldDef{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Default: &tag}
	}
	schema.Types["MessageInput"] = &ir.TypeDef{Name: "MessageInput", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "parts", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
		{Name: "idempotencyKey", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "regarding", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	schema.Types["NewMessageTrigger"] = &ir.TypeDef{Name: "NewMessageTrigger", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		kind("new_message"),
		{Name: "message", TypeRef: ir.TypeRef{Name: "MessageInput"}, Required: true},
	}}
	schema.Types["ExistingMessageTrigger"] = &ir.TypeDef{Name: "ExistingMessageTrigger", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		kind("existing_message"),
		{Name: "messageId", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	schema.Unions["Trigger"] = &ir.UnionDef{Name: "Trigger", Types: []string{"NewMessageTrigger", "ExistingMessageTrigger"}}
	schema.Types["StartRun"] = &ir.TypeDef{Name: "StartRun", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "trigger", TypeRef: ir.TypeRef{Name: "Trigger"}, Required: true},
	}}
	return schema
}

// generateTriggerUnions generates triggerUnionSchema with
// go.union_member_pick set to value ("" leaves it out) and returns the
// output and its unions.go.
func generateTriggerUnions(t *testing.T, value string) (*ModuleOutput, string) {
	t.Helper()
	n := naming.Default()
	n.Go.UnionMemberPick = value
	output, err := Generate(triggerUnionSchema(), Options{
		SchemaName: "trigger-unions",
		ModulePath: "example.com/schemas/types/go/trigger-unions",
		Naming:     n,
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatalf("write types: %v", err)
	}
	unions, err := os.ReadFile(filepath.Join(dir, "unions.go"))
	if err != nil {
		t.Fatal(err)
	}
	return output, string(unions)
}

// TestGoUnionMemberPickDefaultsToTheRead: with go.union_member_pick left
// out, or "read" written out, Trigger's UnmarshalJSON picks by the
// structural predicate and renders the same unions.go, so a new_message
// payload whose message leaves out required fields reads as no member.
func TestGoUnionMemberPickDefaultsToTheRead(t *testing.T) {
	output, unions := generateTriggerUnions(t, "")
	if !strings.Contains(unions, `switch unionPickMember("Trigger", payload) {`) || strings.Contains(unions, "unionMemberCandidates") {
		t.Fatalf("by default Trigger's UnmarshalJSON does not pick by the structural predicate:\n%s", unions)
	}
	if _, written := generateTriggerUnions(t, naming.GoUnionMemberPickRead); written != unions {
		t.Error(`go.union_member_pick = "read" written out renders another unions.go than the default`)
	}
	runGeneratedModuleTest(t, output, "read_union", `package types

import (
	"encoding/json"
	"testing"
)

func TestAnIncompleteMessageReadsAsNoMember(t *testing.T) {
	var w TriggerWrapper
	err := json.Unmarshal([]byte(`+"`"+`{"kind":"new_message","message":{"parts":["hi"]}}`+"`"+`), &w)
	if err == nil || err.Error() != "decode Trigger union: no member reads the payload" {
		t.Fatalf("decoded as %T, err %v", w.Value, err)
	}
}
`)
}

// TestGoUnionMemberPickDecode pins Trigger's UnmarshalJSON under
// go.union_member_pick = "decode". Run, a new_message payload whose message
// leaves out required fields decodes as NewMessageTrigger, through a
// StartRun too, and Validate names each missing nested field; a payload
// whose tag names the other member, with that member's keys missing,
// decodes as that member; and a payload no candidate decodes into, or whose
// tag no member fixes, is refused.
func TestGoUnionMemberPickDecode(t *testing.T) {
	output, unions := generateTriggerUnions(t, naming.GoUnionMemberPickDecode)
	for _, want := range []string{
		`for _, index := range unionMemberCandidates("Trigger", payload) {`,
		"func unionMemberCandidates(name string, payload map[string]any) []int {",
	} {
		if !strings.Contains(unions, want) {
			t.Fatalf("unions.go lacks %q:\n%s", want, unions)
		}
	}
	if strings.Contains(unions, `switch unionPickMember("Trigger", payload) {`) {
		t.Fatalf("Trigger's UnmarshalJSON still picks by the structural predicate:\n%s", unions)
	}
	runGeneratedModuleTest(t, output, "decode_union", `package types

import (
	"encoding/json"
	"testing"
)

func decodeTrigger(t *testing.T, payload string) (Trigger, error) {
	t.Helper()
	var w TriggerWrapper
	err := json.Unmarshal([]byte(payload), &w)
	return w.Value, err
}

func TestAnIncompleteMessageDecodesAndValidateNamesTheMissingFields(t *testing.T) {
	payload := `+"`"+`{"kind":"new_message","message":{"parts":["hi"]}}`+"`"+`
	got, err := decodeTrigger(t, payload)
	if err != nil {
		t.Fatal(err)
	}
	member, ok := got.(NewMessageTrigger)
	if !ok || len(member.Message.Parts) != 1 {
		t.Fatalf("decoded as %#v", got)
	}
	errs := (TriggerWrapper{Value: got}).Validate()
	for _, field := range []string{"idempotencyKey", "regarding"} {
		if len(errs.GetNestedErrors("message").GetFieldErrors(field)) == 0 {
			t.Fatalf("Validate = %v, want an error at message.%s", errs, field)
		}
	}
	var run StartRun
	if err := json.Unmarshal([]byte(`+"`"+`{"trigger":`+"`"+`+payload+`+"`"+`}`+"`"+`), &run); err != nil {
		t.Fatalf("decode StartRun: %v", err)
	}
	if errs := run.Validate(); len(errs.GetNestedErrors("trigger").GetNestedErrors("message").GetFieldErrors("idempotencyKey")) == 0 {
		t.Fatalf("StartRun Validate = %v", errs)
	}
}

func TestTheTagPicksTheMember(t *testing.T) {
	got, err := decodeTrigger(t, `+"`"+`{"kind":"existing_message","message":{"parts":["hi"]}}`+"`"+`)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got.(ExistingMessageTrigger); !ok {
		t.Fatalf("decoded as %T", got)
	}
	got, err = decodeTrigger(t, `+"`"+`{"messageId":"m-1"}`+"`"+`)
	if err != nil {
		t.Fatal(err)
	}
	if member, ok := got.(ExistingMessageTrigger); !ok || member.MessageId != "m-1" {
		t.Fatalf("decoded as %#v", got)
	}
}

func TestAPayloadNoCandidateDecodesIsRefused(t *testing.T) {
	for _, payload := range []string{
		`+"`"+`{"kind":"new_message","message":"hi"}`+"`"+`,
		`+"`"+`{"kind":"poll"}`+"`"+`,
	} {
		if got, err := decodeTrigger(t, payload); err == nil || err.Error() != "decode Trigger union: no member reads the payload" {
			t.Fatalf("%s: decoded as %T, err %v", payload, got, err)
		}
	}
	if got, err := decodeTrigger(t, `+"`"+`null`+"`"+`); err == nil || err.Error() != "decode Trigger union: expected object payload" {
		t.Fatalf("null: decoded as %T, err %v", got, err)
	}
}
`)
}
