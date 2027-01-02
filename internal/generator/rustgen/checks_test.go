package rustgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/checktest"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// checksCrateTest runs in the generated crate: it judges each value with
// the validator of the JSON form, and with validate() of the typed value.
const checksCrateTest = `use superschematic_schema_runtime::{UnknownFields::Allow, ValidationErrors};
use TYPES_CRATE::validators::{parse_row, parse_row_bytes, validate_part, validate_row};
use TYPES_CRATE::{Part, Row};

fn lines(errors: &ValidationErrors) -> Vec<String> {
    let mut lines: Vec<String> =
        errors.flatten().iter().flat_map(|(path, errors)| errors.iter().map(move |error| format!("{path}: {}", error.validator))).collect();
    lines.sort();
    lines
}

#[test]
fn report() {
    let values: Vec<serde_json::Value> = serde_json::from_str(&std::env::var("CHECK_VALUES").unwrap()).unwrap();
    let judged = |judge: fn(&serde_json::Value) -> ValidationErrors| values.iter().map(|value| lines(&judge(value))).collect::<Vec<_>>();
    let (row, part) = (judged(validate_row), judged(validate_part));
    for (index, value) in values.iter().enumerate() {
        let typed: Row = serde_json::from_value(value.clone()).unwrap();
        let mut broken: Vec<String> =
            typed.validate().iter().flat_map(|(path, errors)| errors.iter().map(move |error| format!("{path}: {}", error.validator))).collect();
        broken.sort();
        assert_eq!(broken, row[index], "the typed value of {value}");
        serde_json::from_value::<Part>(value.clone()).unwrap();
        // Both parses refuse what the validator refuses.
        assert_eq!(parse_row(value.clone(), Allow).is_err(), !row[index].is_empty(), "{value}");
        assert_eq!(parse_row_bytes(value.to_string().as_bytes(), Allow).is_err(), !row[index].is_empty(), "{value}");
    }
    std::fs::write(std::env::var("CHECK_REPORT").unwrap(), serde_json::json!({"Row": row, "Part": part}).to_string()).unwrap();
}
`

// grantCrateTest judges values of a table's type, whose relations hold the
// related row.
const grantCrateTest = `use serde_json::{json, Value};
use TYPES_CRATE::validators::validate_grant;

fn refused(change: Value) -> Vec<String> {
    let ada = json!({"id": "7d9f2c1a-0b3e-4f55-8c1d-2e3f4a5b6c7d", "email": "ada@example.com"});
    let ben = json!({"id": "7d9f2c1a-0b3e-4f55-8c1d-2e3f4a5b6c7e", "email": "ben@example.com"});
    let mut grant = json!({"scope": "personal", "requester": ada, "approver": ben, "member": ada, "createdFor": "2025-06-01T00:00:00Z"});
    for (key, value) in change.as_object().unwrap() {
        grant[key] = if value == "ada" { ada.clone() } else { value.clone() };
    }
    validate_grant(&grant).flatten().iter().map(|(path, errors)| format!("{path}: {}", errors[0].message)).collect()
}

#[test]
fn a_grant_is_held_to_its_checks() {
    let none: Vec<String> = Vec::new();
    assert_eq!(refused(json!({})), none);
    assert_eq!(refused(json!({"approver": "ada"})), ["approver: Nobody approves their own access."]);
    assert_eq!(refused(json!({"approver": null})), none);
    assert_eq!(refused(json!({"startsAt": "2026-01-02T00:00:00Z", "endsAt": "2026-01-01T00:00:00Z"})), ["endsAt: It has to end after it starts."]);
    assert_eq!(refused(json!({"note": {}})), ["note.link: Write a note or link one.", "note.text: Write a note or link one."]);
    // The column of extra stores a null as no value.
    assert_eq!(refused(json!({"createdFor": "2026-02-01T00:00:00Z", "tags": [], "extra": null})), none);
    let proof = ["extra", "tags", "token"].map(|field| format!("{field}: Choose one: a token, more to say, or tags."));
    assert_eq!(refused(json!({"createdFor": "2026-02-01T00:00:00Z", "tags": [], "extra": 0})), proof);
}
`

func runChecksCrate(t *testing.T, name string, schema *ir.Schema, test, source string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping cargo test in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available")
	}
	output, err := Generate(schema, Options{SchemaName: name, Naming: rustTable(naming.RustOff, naming.RustOn), Clock: codegen.FixedClock(time.Unix(0, 0).UTC())})
	if err != nil {
		t.Fatal(err)
	}
	targetDir := os.Getenv("CARGO_TARGET_DIR")
	if targetDir == "" {
		targetDir = t.TempDir()
	}
	cargoTestGeneratedCrate(t, cargoPath, output, targetDir, test, strings.ReplaceAll(source, "TYPES_CRATE", strings.ReplaceAll(output.CrateName, "-", "_")))
}

// TestGeneratedChecksAnswerAsTheVectors runs the generated validators on
// each value of testdata/check_vectors.json with every check of it.
func TestGeneratedChecksAnswerAsTheVectors(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report.json")
	t.Setenv("CHECK_VALUES", checktest.Values(t))
	t.Setenv("CHECK_REPORT", report)
	runChecksCrate(t, checktest.Service, checktest.Schema(t), "checks", checksCrateTest)
	got, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	checktest.Compare(t, got)
}

// TestGeneratedChecksOfATable: a relation compares by the id of the row it
// holds, and the checks of a nested object stand under its field.
func TestGeneratedChecksOfATable(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-checks-db"))
	if err != nil {
		t.Fatal(err)
	}
	schema.Kind = ir.SchemaKindGeneral // The types alone, without the repositories.
	for _, td := range schema.Types {
		if td.Role == ir.RoleDBTable {
			td.Role = ir.RoleEmbeddedStruct
		}
	}
	runChecksCrate(t, "fixture-checks-db", schema, "grant", grantCrateTest)
}
