use std::path::PathBuf;

use serde_json::Value;
use superschematic_ifc::evaluate_command_json;

#[test]
fn ifc_parity_vectors() {
    let path =
        PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("../../../http/testdata/ifc_parity.json");
    let raw = std::fs::read_to_string(&path).expect("read ifc_parity.json");
    let doc: Value = serde_json::from_str(&raw).expect("parse ifc_parity.json");
    let policies = doc["policies"].clone();
    let cases = doc["cases"].as_array().expect("cases array");
    assert!(!cases.is_empty());

    for case in cases {
        let name = case["name"].as_str().expect("case name");
        let mut command = case["command"].clone();
        if let Some(obj) = command.as_object_mut() {
            if !obj.contains_key("policies") && obj["op"] != "eligible_approvers" {
                obj.insert("policies".to_owned(), policies.clone());
            }
        }
        let bytes = serde_json::to_vec(&command).expect("encode command");
        let actual = evaluate_command_json(&bytes).unwrap_or_else(|e| {
            panic!("case {name}: unexpected error {e:?}");
        });
        assert_eq!(actual, case["expect"], "case {name} mismatch");
    }
}
