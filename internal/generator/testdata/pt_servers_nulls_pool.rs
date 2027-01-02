use types_crate::validators::parse_account_pool_pick_input_bytes;
use types_crate::AccountPoolPickInput;

use superschematic_schema_runtime::UnknownFields::Refuse;

/// A null member of pick's match names the accounts whose field holds no
/// value: the member of an object a parameter holds is told from an absent
/// one as a parameter itself is.
#[test]
fn a_null_member_of_a_nested_object_is_apart_from_absent() {
    for (text, rank) in [
        (r#"{"match":{}}"#, None),
        (r#"{"match":{"rank":null}}"#, Some(None)),
        (r#"{"match":{"rank":2}}"#, Some(Some(2))),
    ] {
        let read: AccountPoolPickInput = parse_account_pool_pick_input_bytes(text.as_bytes(), Refuse).unwrap();
        assert_eq!(read.r#match.as_ref().unwrap().rank, rank, "{text}");
        assert_eq!(serde_json::to_string(&read).unwrap(), text);
    }
}
