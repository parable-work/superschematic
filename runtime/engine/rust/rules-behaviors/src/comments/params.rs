//! Validate the operations and signals supported on a table against the
//! Comments declaration. Draft content also has runtime checks in drafts.

use serde_json::Value;
use superschematic_rules::SchemaIssue;

use super::{file, LEFT_OUT_OPERATIONS};
use crate::{ajv, schema::Issues};

fn supported(operation: &str) -> bool {
    !LEFT_OUT_OPERATIONS
        .iter()
        .any(|(name, _)| *name == operation)
}

pub(super) fn params_issues(operation: &str, params: &Value) -> Vec<SchemaIssue> {
    let operations = file()["operations"]
        .as_array()
        .into_iter()
        .flatten()
        .filter(|op| op["name"].as_str().is_some_and(supported));
    check(operations, operation, params)
}

pub(super) fn signal_issues(name: &str, data: &Value) -> Vec<SchemaIssue> {
    // Only read signals come directly from a caller. Operations emit draft.
    let signals = file()["signals"]
        .as_array()
        .into_iter()
        .flatten()
        .filter(|signal| signal["access"] == "read");
    check(signals, name, data)
}

fn check<'a>(
    entries: impl Iterator<Item = &'a Value> + Clone,
    name: &str,
    params: &Value,
) -> Vec<SchemaIssue> {
    let Some(given) = params.as_object() else {
        return vec![SchemaIssue::new("", "must be object")];
    };
    let Some(entry) = entries.clone().find(|entry| entry["name"] == name) else {
        return Vec::new();
    };
    let schema = &entry["paramsSchema"];
    let mut found = Issues::default();
    ajv::params_member_issues_into(file(), schema, params, "", &mut found);
    // A misplaced parameter historically reports both the unknown key
    // and any errors in its value. Use its first supported declaration
    // (listMessages gives the default limit) only on that error path.
    for (key, value) in given {
        if schema["properties"].get(key).is_some() {
            continue;
        }
        if let Some(member) = entries
            .clone()
            .find_map(|entry| entry["paramsSchema"]["properties"].get(key))
        {
            ajv::params_member_issues_into(file(), member, value, &format!("/{key}"), &mut found);
        }
    }
    found.into_issues()
}

/// `\S`: the text holds a code point that is not white space.
pub(super) fn has_text(text: &str) -> bool {
    text.chars().any(|c| !c.is_whitespace())
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    // found lists the issues as `<pointer>: <message>`, in order.
    fn found(issues: Vec<SchemaIssue>) -> Vec<String> {
        issues
            .into_iter()
            .map(|issue| format!("{}: {}", issue.path, issue.message))
            .collect()
    }

    #[test]
    fn the_patterns_hold_strings_as_their_regexes_do() {
        let post = &ajv::params_schema(file(), "post").unwrap()["properties"];
        let blocks = &post["blocks"]["items"]["oneOf"];
        let reference = &blocks[0]["properties"];
        let attachment = &blocks[3]["properties"];
        let media =
            &file()["configSchema"]["properties"]["attachments"]["properties"]["mediaTypes"];
        let no_space = |s: &str| ajv::valid(&post["mentions"]["items"], &json!(s));
        let is_id = |s: &str| ajv::valid(&reference["id"], &json!(s));
        let is_schema_name = |s: &str| ajv::valid(&reference["schema"], &json!(s));
        let is_media_type = |s: &str| ajv::valid(&attachment["mediaType"], &json!(s));
        let is_media_range = |s: &str| ajv::valid(&media["items"], &json!(s));
        let is_file_name = |s: &str| ajv::valid(&attachment["name"], &json!(s));
        let is_uri = |s: &str| ajv::valid(&attachment["uri"], &json!(s));
        let is_sha256 = |s: &str| ajv::valid(&attachment["sha256"], &json!(s));
        assert!(has_text(" a ") && !has_text(" \t\n") && !has_text(""));
        assert!(no_space("role:leads") && !no_space("a b") && !no_space(""));
        assert!(is_id("r1") && is_id("a.b:c-d_e") && !is_id("-r1") && !is_id(""));
        assert!(is_schema_name("Review") && !is_schema_name("1Review"));
        assert!(is_media_type("image/png") && !is_media_type("image/*"));
        assert!(is_media_range("image/*") && is_media_range("text/plain"));
        assert!(is_file_name("a b.txt") && !is_file_name("  ") && !is_file_name("a/b"));
        assert!(is_uri("https://x") && is_uri("bucket:files/7c1e") && !is_uri("https:"));
        assert!(is_sha256(&"a".repeat(64)) && !is_sha256(&"A".repeat(64)));
    }

    #[test]
    fn a_block_of_a_kind_meets_that_kinds_schema() {
        let check = |block: Value| params_issues("post", &json!({"body": "x", "blocks": [block]}));
        assert!(check(json!({"kind": "ref", "schema": "Review", "id": "r1"})).is_empty());
        let issues = check(json!({"kind": "ref", "schema": "Review"}));
        let listed = found(issues);
        assert!(listed.contains(&"/blocks/0: must have required property 'id'".to_owned()));
        assert!(listed.contains(&"/blocks/0: must match exactly one schema in oneOf".to_owned()));
    }

    #[test]
    fn comments_use_the_same_whitespace_rule_as_drafts() {
        let post = |body: &str| params_issues("post", &json!({"body": body, "mentions": [body]}));
        assert_eq!(
            found(post("\u{0085}")),
            [
                "/body: must match pattern \"\\S\"",
                "/mentions/0: must match pattern \"^\\S+$\"",
            ]
        );
        assert!(post("\u{feff}").is_empty());
    }

    #[test]
    fn misplaced_members_keep_their_value_diagnostics() {
        assert_eq!(
            found(params_issues(
                "edit",
                &json!({"message": 1, "postedAt": -1})
            )),
            [
                ": must NOT have additional properties: postedAt",
                "/postedAt: must be >= 0",
            ]
        );
        assert_eq!(
            found(signal_issues("viewing", &json!({"thread": 0}))),
            [
                ": must NOT have additional properties: thread",
                "/thread: must be >= 1",
            ]
        );
    }

    #[test]
    fn table_checks_skip_operations_and_signals_outside_the_table() {
        for (operation, _) in LEFT_OUT_OPERATIONS {
            assert!(params_issues(operation, &json!({"extra": 1})).is_empty());
            assert_eq!(
                found(params_issues(operation, &Value::Null)),
                [": must be object"]
            );
        }
        assert!(signal_issues("draft", &json!({"extra": 1})).is_empty());
        assert_eq!(
            found(signal_issues("draft", &Value::Null)),
            [": must be object"]
        );
    }

    #[test]
    fn a_posts_parameters_meet_its_schema() {
        assert_eq!(
            found(params_issues("post", &json!({"body": "", "replyTo": 1}))),
            [
                ": must NOT have additional properties: replyTo",
                "/body: must NOT have fewer than 1 characters",
                "/body: must match pattern \"\\S\"",
            ]
        );
        assert_eq!(
            found(params_issues(
                "post",
                &json!({"body": "x", "mentions": ["a", "a"]})
            )),
            ["/mentions: must NOT have duplicate items (items ## 1 and 0 are identical)"]
        );
        assert_eq!(
            found(params_issues("post", &json!({"body": "x", "thread": 0}))),
            ["/thread: must be >= 1"]
        );
    }

    #[test]
    fn post_and_list_bounds_are_enforced_at_their_paths() {
        let mentions: Vec<String> = (0..51).map(|i| format!("person{i}")).collect();
        assert_eq!(
            found(params_issues(
                "post",
                &json!({"body": "x".repeat(40001), "mentions": mentions})
            )),
            [
                "/body: must NOT have more than 40000 characters",
                "/mentions: must NOT have more than 50 items",
            ]
        );
        assert_eq!(
            found(params_issues(
                "post",
                &json!({"body": "x", "mentions": ["", "x".repeat(257)]})
            )),
            [
                "/mentions/0: must NOT have fewer than 1 characters",
                "/mentions/0: must match pattern \"^\\S+$\"",
                "/mentions/1: must NOT have more than 256 characters",
            ]
        );
        for (operation, limit) in [("listMessages", 100), ("listEdits", 500)] {
            let check = |limit| {
                let mut params = json!({"limit": limit});
                if operation == "listEdits" {
                    params["message"] = json!(1);
                }
                found(params_issues(operation, &params))
            };
            assert!(check(limit).is_empty());
            assert_eq!(check(limit + 1), [format!("/limit: must be <= {limit}")]);
            assert_eq!(check(0), ["/limit: must be >= 1"]);
        }
    }

    #[test]
    fn a_time_is_a_posts_and_a_resolves_alone_and_a_whole_number_from_zero() {
        assert!(params_issues("post", &json!({"body": "x", "postedAt": 0})).is_empty());
        assert!(params_issues("resolve", &json!({"thread": 1, "resolvedAt": 7})).is_empty());
        assert_eq!(
            found(params_issues(
                "post",
                &json!({"body": "x", "postedAt": "2026-01-01", "resolvedAt": 7})
            )),
            [
                ": must NOT have additional properties: resolvedAt",
                "/postedAt: must be integer",
            ]
        );
        assert_eq!(
            found(params_issues(
                "resolve",
                &json!({"thread": 1, "resolvedAt": -1, "postedAt": 7})
            )),
            [
                ": must NOT have additional properties: postedAt",
                "/resolvedAt: must be >= 0",
            ]
        );
        assert_eq!(
            found(params_issues(
                "post",
                &json!({"body": "x", "postedAt": 1.5})
            )),
            ["/postedAt: must be integer"]
        );
        for (operation, params) in [
            ("reopen", json!({"thread": 1, "resolvedAt": 7})),
            ("begin", json!({"postedAt": 7})),
            ("finish", json!({"message": 1, "postedAt": 7})),
            ("edit", json!({"message": 1, "body": "x", "postedAt": 7})),
        ] {
            let listed = found(params_issues(operation, &params));
            assert_eq!(listed.len(), 1, "{operation}: {listed:?}");
            assert!(
                listed[0].starts_with(": must NOT have additional properties: "),
                "{operation}: {listed:?}"
            );
        }
    }

    #[test]
    fn a_configs_import_permission_and_reopen_on_reply_meet_its_schema() {
        assert!(ajv::config_issues(
            file(),
            &json!({"importPermission": "import", "reopenOnReply": true})
        )
        .is_empty());
        assert_eq!(
            found(ajv::config_issues(
                file(),
                &json!({"importPermission": "", "reopenOnReply": "yes"})
            )),
            [
                "/importPermission: must NOT have fewer than 1 characters",
                "/reopenOnReply: must be boolean",
            ]
        );
        assert_eq!(
            found(ajv::config_issues(
                file(),
                &json!({"importPermission": true})
            )),
            ["/importPermission: must be string"]
        );
    }
}
