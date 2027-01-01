use types_crate::validators::parse_update_webhook_endpoint_input_bytes;
use types_crate::UpdateWebhookEndpointInput;

use superschematic_schema_runtime::UnknownFields::Refuse;

#[test]
fn a_null_description_is_none_and_an_absent_one_stays() {
    for (text, description) in [
        (r#"{}"#, None),
        (r#"{"description":null}"#, Some(None)),
        (r#"{"description":"d"}"#, Some(Some("d".to_owned()))),
    ] {
        let read: UpdateWebhookEndpointInput =
            parse_update_webhook_endpoint_input_bytes(text.as_bytes(), Refuse).unwrap();
        assert_eq!(read.description, description);
        assert_eq!(serde_json::to_string(&read).unwrap(), text);
    }
}
