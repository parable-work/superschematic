//! Attribute a write of a computed field to the caller or the last
//! behavior that wrote it. Each behavior keeps its own override records.

use serde_json::{Map, Value};
use superschematic_rules::Change;

use crate::values;

pub(crate) struct Write<'a> {
    before: Option<&'a Map<String, Value>>,
    writer: &'a str,
    attribution: Option<&'a Map<String, Value>>,
}

impl<'a> Write<'a> {
    pub fn of(change: &Change<'a>, subject: &'a str) -> Option<Self> {
        let (before, writer, attribution) = match change {
            Change::Create => (None, subject, None),
            Change::Update { before, .. } | Change::Restore { before } => {
                (Some(*before), subject, None)
            }
            Change::Operation {
                before: Some(before),
                use_id,
                attribution,
                ..
            } => (Some(*before), *use_id, *attribution),
            _ => return None,
        };
        Some(Self {
            before,
            writer,
            attribution,
        })
    }

    pub fn created(&self) -> bool {
        self.before.is_none()
    }

    // A create without a value sets no override. Clearing an existing
    // value is a write, just like replacing it.
    pub fn writer(&self, own: &Map<String, Value>, name: &str) -> Option<&'a str> {
        if (self.created() && !values::held(own, name))
            || values::equal(
                self.before.and_then(|before| before.get(name)),
                own.get(name),
            )
        {
            return None;
        }
        Some(
            self.attribution
                .and_then(|by| by.get(name))
                .and_then(|entry| entry.get("behavior"))
                .and_then(Value::as_str)
                .unwrap_or(self.writer),
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn a_write_honors_attribution_fallback_and_the_difference_between_a_create_and_a_clear() {
        let before = json!({"amount": 1, "reason": "old", "same": true});
        let before = before.as_object().unwrap();
        let own = json!({"amount": 2, "reason": null, "same": true});
        let own = own.as_object().unwrap();
        let attribution = json!({"amount":{"behavior":"Writer"}});
        let change = Change::Operation {
            use_id: "Fallback",
            operation: "edit",
            params: &Value::Null,
            before: Some(before),
            attribution: attribution.as_object(),
        };
        let write = Write::of(&change, "caller").unwrap();
        assert_eq!(write.writer(own, "amount"), Some("Writer"));
        assert_eq!(write.writer(own, "reason"), Some("Fallback"));
        assert_eq!(write.writer(own, "same"), None);

        let restore = Write::of(&Change::Restore { before }, "caller").unwrap();
        assert_eq!(restore.writer(own, "reason"), Some("caller"));
        let create = Write::of(&Change::Create, "caller").unwrap();
        assert_eq!(create.writer(own, "reason"), None);
        assert_eq!(create.writer(own, "amount"), Some("caller"));
        assert!(Write::of(&Change::Heard, "caller").is_none());
    }
}
