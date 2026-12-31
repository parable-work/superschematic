package codegen

import (
	"encoding/json"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestCheckJSONKeepsEveryDigit: a number that JavaScript and the other readers
// of floating numbers would change is a text, and any other is a number.
func TestCheckJSONKeepsEveryDigit(t *testing.T) {
	zeros := strings.Repeat("0", 400)
	for number, asText := range map[string]bool{
		"0": false, "0.000": false, "-12.5": false, "123456789012345": false, "0.1": false,
		"1" + zeros[:300]: false, "1234567890123456": true, "-1.234567890123456": true,
		"1" + zeros: true, "0." + zeros + "1": true,
	} {
		check := &ir.CheckDef{Name: "it", Message: "No.", Require: &ir.CheckCondition{Fields: map[string]*ir.CheckTest{
			"total": {Eq: &ir.CheckOperand{Literal: json.Number(number)}},
		}}}
		want := `{"total":{"eq":` + number + `}}`
		if asText {
			want = `{"total":{"eq":"` + number + `"}}`
		}
		if got, err := CheckJSON(check, nil, true); err != nil || !strings.Contains(got, want) {
			t.Errorf("%.24s of %d characters: got %.80s, %v; want %.80s", number, len(number), got, err, want)
		}
	}
}
