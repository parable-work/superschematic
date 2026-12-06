package registry

import (
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
)

// safePathAnswer is an extension's answer to a body TriggerSyncInput's
// decoder refuses.
var safePathAnswer = apigen.InputDecodeAnswer{
	InputType:   "TriggerSyncInput",
	Extension:   "vendor",
	ImportPath:  "example.com/vendor/decodeanswers",
	PackageName: "decodeanswers",
	Func:        "SafePath",
}

// TestRegisterInputDecodeAnswer: an answer is kept under its input type and
// handed out as a copy; a second answer for the type, one that names no
// extension, one that fails Validate and one after Finalize are refused.
func TestRegisterInputDecodeAnswer(t *testing.T) {
	reg := New(naming.Default())
	if got := reg.InputDecodeAnswers(); len(got) != 0 {
		t.Fatalf("InputDecodeAnswers() = %v before any registration", got)
	}
	if err := reg.RegisterInputDecodeAnswer(safePathAnswer); err != nil {
		t.Fatal(err)
	}
	got := reg.InputDecodeAnswers()
	if got["TriggerSyncInput"] != safePathAnswer || len(got) != 1 {
		t.Fatalf("InputDecodeAnswers() = %v", got)
	}
	delete(got, "TriggerSyncInput")
	if len(reg.InputDecodeAnswers()) != 1 {
		t.Fatal("InputDecodeAnswers() shares its map with the registry")
	}
	if !slices.Contains(reg.Extensions(), "vendor") {
		t.Fatalf("Extensions() = %v, want the answer's extension", reg.Extensions())
	}
	for _, tc := range []struct {
		name   string
		answer apigen.InputDecodeAnswer
		want   string
	}{
		{"a second answer for the type", func() apigen.InputDecodeAnswer { a := safePathAnswer; a.Extension = "other"; return a }(), "extension vendor registered the input decode answer for TriggerSyncInput; extension other cannot"},
		{"no extension", func() apigen.InputDecodeAnswer {
			a := safePathAnswer
			a.InputType = "Other"
			a.Extension = ""
			return a
		}(), "names no extension"},
		{"an unexported function", func() apigen.InputDecodeAnswer {
			a := safePathAnswer
			a.InputType = "Other"
			a.Func = "safePath"
			return a
		}(), "exported"},
		{"no input type", func() apigen.InputDecodeAnswer { a := safePathAnswer; a.InputType = ""; return a }(), "input type"},
	} {
		if err := reg.RegisterInputDecodeAnswer(tc.answer); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err %v, want one containing %q", tc.name, err, tc.want)
		}
	}
	finalizeWithCoreGenerators(t, reg)
	late := safePathAnswer
	late.InputType = "LateInput"
	if err := reg.RegisterInputDecodeAnswer(late); err == nil || !strings.Contains(err.Error(), "after Finalize") {
		t.Fatalf("a registration after Finalize: %v", err)
	}
}
