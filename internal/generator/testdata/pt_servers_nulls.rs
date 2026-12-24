use serde_json::json;
use types_crate::validators::{
    parse_page_tree_copy_input_bytes, parse_page_tree_move_to_input, parse_page_tree_move_to_input_bytes,
};
use types_crate::{PageTreeCopyInput, PageTreeMoveToInput};

use superschematic_schema_runtime::UnknownFields::Refuse;

#[test]
fn absent_null_and_a_value_are_three_states() {
    for (text, parent) in [
        (r#"{}"#, None),
        (r#"{"parent":null}"#, Some(None)),
        (r#"{"parent":"p"}"#, Some(Some("p".to_owned()))),
    ] {
        let read: PageTreeMoveToInput = serde_json::from_str(text).unwrap();
        assert_eq!(read, PageTreeMoveToInput { after: None, before: None, parent: parent.clone() });
        assert_eq!(serde_json::to_string(&read).unwrap(), text);
        assert_eq!(parse_page_tree_move_to_input_bytes(text.as_bytes(), Refuse).unwrap(), read);
        assert_eq!(parse_page_tree_move_to_input(serde_json::from_str(text).unwrap(), Refuse).unwrap(), read);
        let copied: PageTreeCopyInput = parse_page_tree_copy_input_bytes(text.as_bytes(), Refuse).unwrap();
        assert_eq!(copied.parent, parent);
    }
}

#[test]
fn a_parameter_that_takes_no_null_reads_it_as_absent() {
    let read: PageTreeMoveToInput = serde_json::from_str(r#"{"parent":null,"before":null}"#).unwrap();
    assert_eq!(serde_json::to_value(&read).unwrap(), json!({ "parent": null }));
}

#[test]
fn a_value_is_held_to_its_rules() {
    assert!(parse_page_tree_move_to_input_bytes(br#"{"parent":""}"#, Refuse).is_err());
    assert!(parse_page_tree_move_to_input_bytes(br#"{"parent":1}"#, Refuse).is_err());
}
