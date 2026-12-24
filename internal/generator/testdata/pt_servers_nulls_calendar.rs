use types_crate::DeskCalendarSetOpeningHoursInput;

#[test]
fn absent_null_and_a_value_are_three_states() {
    for text in [r#"{}"#, r#"{"hours":null}"#, r#"{"timeZone":null}"#, r#"{"timeZone":"Europe/Berlin"}"#] {
        let read: DeskCalendarSetOpeningHoursInput = serde_json::from_str(text).unwrap();
        assert_eq!(serde_json::to_string(&read).unwrap(), text);
    }
}
