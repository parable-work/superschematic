use serde_json::{json, Value};
use types_crate::validators::{
    parse_card_place_bytes, parse_restore_card_input_bytes, parse_update_card_input, parse_update_card_input_bytes,
};
use types_crate::{CardPlace, CardStage, RestoreCardInput, UpdateCardInput};

use superschematic_schema_runtime::UnknownFields::Refuse;

/// Every column that may be null, its member null or left out of the body.
const MEMBERS: [&str; 12] = [
    "parentId", "note", "passcode", "body", "stage", "estimate", "points", "pinned", "dueOn", "remindAt", "tags",
    "data",
];

/// Both parsers and serde read text as one value, which is written as it was
/// read.
fn read(text: &str) -> UpdateCardInput {
    let read: UpdateCardInput = serde_json::from_str(text).unwrap();
    assert_eq!(
        parse_update_card_input_bytes(text.as_bytes(), Refuse).unwrap(),
        read,
        "{text}"
    );
    assert_eq!(
        parse_update_card_input(serde_json::from_str(text).unwrap(), Refuse).unwrap(),
        read,
        "{text}"
    );
    let (written, sent): (Value, Value) = (
        serde_json::to_value(&read).unwrap(),
        serde_json::from_str(text).unwrap(),
    );
    assert_eq!(written, sent);
    read
}

#[test]
fn a_null_of_each_column_is_apart_from_absent() {
    let absent = read("{}");
    for member in MEMBERS {
        assert_ne!(read(&json!({member: null}).to_string()), absent, "{member}");
    }
    assert_eq!((absent.stage, absent.tags, absent.data), (None, None, None));
    let cleared = read(r#"{"stage":null,"tags":null,"data":null}"#);
    assert_eq!(
        (cleared.stage, cleared.tags, cleared.data),
        (Some(None), Some(None), Some(Value::Null))
    );
    let written = read(r#"{"stage":"final","tags":[],"data":0}"#);
    assert_eq!(
        (written.stage, written.tags, written.data),
        (Some(Some(CardStage::Final)), Some(Some(vec![])), Some(json!(0)))
    );
}

#[test]
fn a_column_that_is_never_null_reads_a_null_as_absent() {
    let read = parse_update_card_input_bytes(br#"{"title":null,"priority":null}"#, Refuse).unwrap();
    assert_eq!(serde_json::to_value(&read).unwrap(), json!({}));
}

#[test]
fn a_restore_says_keep_the_top_or_a_place() {
    for (text, note) in [
        (r#"{}"#, None),
        (r#"{"note":null}"#, Some(None)),
        (r#"{"note":"n"}"#, Some(Some("n".to_owned()))),
    ] {
        let read: RestoreCardInput = parse_restore_card_input_bytes(text.as_bytes(), Refuse).unwrap();
        assert_eq!(read.note, note);
        assert_eq!(serde_json::to_string(&read).unwrap(), text);
    }
}

#[test]
fn a_body_that_is_an_answer_too_has_one_option() {
    let read: CardPlace = parse_card_place_bytes(br#"{"parentId":null,"note":"n"}"#, Refuse).unwrap();
    assert_eq!(
        read,
        CardPlace {
            parent_id: None,
            note: Some("n".to_owned())
        }
    );
}

#[test]
fn a_value_is_held_to_its_rules() {
    for text in [
        r#"{"note":"more than twenty characters"}"#,
        r#"{"points":-1}"#,
        r#"{"tags":["a","b","c","d"]}"#,
        r#"{"stage":"lost"}"#,
        r#"{"body":{"type":"paragraph"}}"#,
        r#"{"dueOn":"soon"}"#,
    ] {
        assert!(
            parse_update_card_input_bytes(text.as_bytes(), Refuse).is_err(),
            "{text}"
        );
        assert!(
            parse_update_card_input(serde_json::from_str(text).unwrap(), Refuse).is_err(),
            "{text}"
        );
    }
}
