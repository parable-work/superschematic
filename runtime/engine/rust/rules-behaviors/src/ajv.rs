//! Check a behavior against the config and parameter schemas embedded
//! in its declaration (D58, D103). Keep the diagnostics of the two
//! callers, the schema loader and the operation registry, distinct.
//!
//! The keywords: `type` (a name or a list), `properties`, `required`,
//! `additionalProperties` (false or a schema), `minProperties`,
//! `maxProperties`, `propertyNames`, `minimum`, `maximum`, `multipleOf`, `minLength` and
//! `maxLength` (in code points), `pattern` ([`matches`], the subset of
//! ECMAScript patterns the declarations write), `format` (`uri`, checked
//! for a scheme), `enum`, `const`, `oneOf`, `anyOf`, `allOf`, `not`, `if` with `then` and `else`,
//! `items`, `prefixItems`, `minItems`, `maxItems` and `uniqueItems`. Every
//! failure is reported, as `allErrors` has ajv do: a `oneOf` that no branch
//! matches lists each branch's failures before its own, and a `then` its
//! failures beside the `if`'s own. The issues come sorted as the engine
//! sorts them: by pointer, keyword and message, each by code point.
//!
//! A keyword outside the list is passed over, as ajv's `strict: false`
//! passes over one it does not know. A test walks the embedded schemas
//! and checks that the walker covers their keywords and patterns.

use std::cell::RefCell;
use std::collections::VecDeque;
use std::rc::Rc;

use serde_json::Value;
use superschematic_rules::SchemaIssue;

use crate::schema::{self, Issues};

/// Whose words a failure is written in.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Words {
    /// The behavior registry's, for an operation's parameters:
    /// `must NOT have additional properties: x`, `must be equal to one of
    /// the allowed values: "a", "b"`.
    Params,
    /// The schema loader's, for a config: `unknown key "x"`, `must be one
    /// of "a", "b"`.
    Config,
}

// Validation always follows the schema. Keep earlier diagnostic conventions
// for duplicate indexes, mistyped array elements and enum wording. They are
// observable in refusals and recordings across hosts.
#[derive(Clone, Copy)]
struct Diagnostics<'a> {
    words: Words,
    behavior: Option<&'a str>,
}

impl<'a> Diagnostics<'a> {
    fn for_file(file: &'a Value, words: Words) -> Self {
        Self {
            words,
            behavior: file.get("name").and_then(Value::as_str),
        }
    }

    fn duplicates(
        self,
        keywords: &serde_json::Map<String, Value>,
        items: &[Value],
    ) -> Option<(usize, usize)> {
        let kind = keywords
            .get("items")
            .and_then(|item| item.get("type"))
            .and_then(Value::as_str);
        match (self.behavior, kind) {
            // These untyped enums were checked pairwise, from the end.
            (Some("Dependencies" | "Rollups"), None) => schema::duplicate_pair(items),
            // The untyped outcomes in Reactions compare raw JSON values.
            (Some("Reactions"), None) => schema::duplicate_by(items, PartialEq::eq),
            // Revisions reports the earlier index first even for typed lists.
            (Some("Revisions"), kind) => {
                let pair = if kind == Some("string") {
                    schema::duplicate(items)
                } else {
                    schema::duplicate_value(items)
                };
                pair.map(|(j, i)| (i, j))
            }
            // The string-only checks skip non-strings. Their type failures are
            // emitted by the item schema, without a second duplicate issue.
            (
                Some(
                    "Budget" | "Constants" | "Derived" | "Formulas" | "Lease" | "Presence"
                    | "Provenance" | "Retries" | "Rollups" | "StateRules" | "Timers" | "Workflow",
                ),
                Some("string"),
            ) => schema::duplicate(items),
            _ => schema::duplicate_value(items),
        }
    }
}

/// A declaration file's text read once as JSON, which a behavior keeps in a
/// `OnceLock` of its own; null for text that is no JSON.
pub(crate) fn file(text: &str) -> Value {
    serde_json::from_str(text).unwrap_or(Value::Null)
}

/// The paramsSchema a declaration file gives an operation; `None` for an
/// operation it does not declare or one with no schema.
pub(crate) fn params_schema<'f>(file: &'f Value, operation: &str) -> Option<&'f Value> {
    file.get("operations")?
        .as_array()?
        .iter()
        .find(|declared| declared.get("name").and_then(Value::as_str) == Some(operation))?
        .get("paramsSchema")
}

/// The issues an operation's parameters break of its paramsSchema in a
/// declaration file, in the registry's words; none for an operation with
/// no schema.
pub(crate) fn params_issues(file: &Value, operation: &str, params: &Value) -> Vec<SchemaIssue> {
    let mut found = Issues::default();
    params_issues_into(file, operation, params, &mut found);
    found.into_issues()
}

/// Collect the schema and any additional, configuration-dependent issues
/// together so they can be sorted once by path, keyword and message.
pub(crate) fn params_issues_into(
    file: &Value,
    operation: &str,
    params: &Value,
    found: &mut Issues,
) {
    if let Some(schema) = params_schema(file, operation) {
        params_member_issues_into(file, schema, params, "", found);
    } else if !params.is_object()
        && matches!(
            file.get("name").and_then(Value::as_str),
            Some("Derived" | "Formulas" | "Provenance" | "Revisions")
        )
    {
        // These four check the parameter envelope even for a direct trait
        // call with an unknown operation. Dispatch rejects the name first.
        found.push("", "type", "must be object");
    }
}

/// Check a parameter or nested member in the same context as the operation.
pub(crate) fn params_member_issues_into(
    file: &Value,
    schema: &Value,
    value: &Value,
    at: &str,
    found: &mut Issues,
) {
    check(
        schema,
        value,
        at,
        Diagnostics::for_file(file, Words::Params),
        found,
    );
}

/// The issues a config breaks of a declaration file's configSchema, in
/// the schema loader's words.
pub(crate) fn config_issues(file: &Value, config: &Value) -> Vec<SchemaIssue> {
    let mut found = Issues::default();
    if let Some(schema) = file.get("configSchema") {
        check(
            schema,
            config,
            "",
            Diagnostics::for_file(file, Words::Config),
            &mut found,
        );
    }
    found.into_issues()
}

/// Refuse a malformed config before any behavior-specific checks.
pub(crate) fn check_config(
    file: &Value,
    raw: &Value,
) -> Result<(), superschematic_rules::ConfigError> {
    let issues = config_issues(file, raw);
    if issues.is_empty() {
        Ok(())
    } else {
        Err(superschematic_rules::ConfigError::Schema(issues))
    }
}

/// The issues a value breaks of a schema, in the engine's order.
pub(crate) fn issues(schema: &Value, value: &Value, words: Words) -> Vec<SchemaIssue> {
    let mut found = Issues::default();
    check(
        schema,
        value,
        "",
        Diagnostics {
            words,
            behavior: None,
        },
        &mut found,
    );
    found.into_issues()
}

/// Whether a value meets a schema.
pub(crate) fn valid(schema: &Value, value: &Value) -> bool {
    let mut found = Issues::default();
    check(
        schema,
        value,
        "",
        Diagnostics {
            words: Words::Params,
            behavior: None,
        },
        &mut found,
    );
    found.is_empty()
}

// check adds what a value at `at` breaks of a schema.
fn check(
    schema: &Value,
    value: &Value,
    at: &str,
    diagnostics: Diagnostics<'_>,
    found: &mut Issues,
) {
    let Some(keywords) = schema.as_object() else {
        if schema == &Value::Bool(false) {
            found.push(at, "false schema", "boolean schema is false");
        }
        return;
    };
    if let Some(types) = keywords.get("type") {
        if !type_matches(types, value) {
            let names: Vec<&str> = match types {
                Value::Array(names) => names.iter().filter_map(Value::as_str).collect(),
                other => other.as_str().into_iter().collect(),
            };
            found.push(at, "type", format!("must be {}", names.join(",")));
        }
    }
    if let Some(constant) = keywords.get("const") {
        if !crate::values::equal(Some(constant), Some(value)) {
            found.push(at, "const", "must be equal to constant");
        }
    }
    if let Some(Value::Array(allowed)) = keywords.get("enum") {
        check_enum(allowed, value, at, diagnostics, found);
    }
    match value {
        Value::Number(number) => number_keywords(keywords, number, at, found),
        Value::String(text) => string_keywords(keywords, text, at, diagnostics, found),
        Value::Array(items) => array_keywords(keywords, items, at, diagnostics, found),
        Value::Object(members) => object_keywords(keywords, members, at, diagnostics, found),
        _ => {}
    }
    if keywords
        .get("not")
        .is_some_and(|schema| valid(schema, value))
    {
        found.push(at, "not", "must NOT be valid");
    }
    if let Some(Value::Array(branches)) = keywords.get("allOf") {
        for branch in branches {
            check(branch, value, at, diagnostics, found);
        }
    }
    if let Some(Value::Array(branches)) = keywords.get("oneOf") {
        let mut failures = Vec::new();
        let mut passing = 0;
        for branch in branches {
            let mut branch_found = Issues::default();
            check(branch, value, at, diagnostics, &mut branch_found);
            if branch_found.is_empty() {
                passing += 1;
            } else {
                failures.push(branch_found);
            }
        }
        if passing == 0 {
            for failed in failures {
                found.extend(failed);
            }
            found.push(at, "oneOf", "must match exactly one schema in oneOf");
        } else if passing > 1 {
            found.push(at, "oneOf", "must match exactly one schema in oneOf");
        }
    }
    if let Some(Value::Array(branches)) = keywords.get("anyOf") {
        check_any_of(branches, value, at, diagnostics, found);
    }
    if let Some(condition) = keywords.get("if") {
        let (branch, name) = if valid(condition, value) {
            (keywords.get("then"), "then")
        } else {
            (keywords.get("else"), "else")
        };
        if let Some(branch) = branch {
            let mut branch_found = Issues::default();
            check(branch, value, at, diagnostics, &mut branch_found);
            if !branch_found.is_empty() {
                found.extend(branch_found);
                found.push(at, "if", format!("must match \"{name}\" schema"));
            }
        }
    }
}

fn check_enum(
    allowed: &[Value],
    value: &Value,
    at: &str,
    diagnostics: Diagnostics<'_>,
    found: &mut Issues,
) {
    if !allowed
        .iter()
        .any(|one| crate::values::equal(Some(one), Some(value)))
    {
        let listed = allowed
            .iter()
            .map(|one| serde_json::to_string(one).unwrap_or_default())
            .collect::<Vec<_>>()
            .join(", ");
        match diagnostics.words {
            // listProposals reports just the type for a non-string state.
            Words::Params
                if diagnostics.behavior == Some("Revisions")
                    && at == "/state"
                    && !value.is_string() => {}
            Words::Params => found.push(
                at,
                "enum",
                format!("must be equal to one of the allowed values: {listed}"),
            ),
            Words::Config if diagnostics.behavior == Some("Formulas") && at.ends_with("/fold") => {
                found.push(at, "enum", "must be equal to one of the allowed values")
            }
            Words::Config => found.push(at, "enum", format!("must be one of {listed}")),
        }
    }
}

fn check_any_of(
    branches: &[Value],
    value: &Value,
    at: &str,
    diagnostics: Diagnostics<'_>,
    found: &mut Issues,
) {
    let mut failures = Vec::new();
    for branch in branches {
        let mut branch_found = Issues::default();
        check(branch, value, at, diagnostics, &mut branch_found);
        if branch_found.is_empty() {
            return;
        }
        failures.push(branch_found);
    }
    for failed in failures {
        found.extend(failed);
    }
    found.push(at, "anyOf", "must match a schema in anyOf");
}

// type_matches says whether a value is of a type a schema names: integer
// is a whole number, as ajv reads 2.0.
fn type_matches(types: &Value, value: &Value) -> bool {
    let one = |name: &str| match name {
        "string" => value.is_string(),
        "integer" => value.as_number().is_some_and(|number| {
            number.is_i64()
                || number.is_u64()
                || number
                    .as_f64()
                    .is_some_and(|n| n.is_finite() && n.fract() == 0.0)
        }),
        "number" => value.is_number(),
        "boolean" => value.is_boolean(),
        "object" => value.is_object(),
        "array" => value.is_array(),
        "null" => value.is_null(),
        _ => true,
    };
    match types {
        Value::String(name) => one(name),
        Value::Array(names) => names.iter().filter_map(Value::as_str).any(one),
        _ => true,
    }
}

// limit is a bound as a message writes it: its own text, as JavaScript
// prints an integer.
fn limit(bound: &Value) -> String {
    bound.to_string()
}

fn number_keywords(
    keywords: &serde_json::Map<String, Value>,
    number: &serde_json::Number,
    at: &str,
    found: &mut Issues,
) {
    let n = number.as_f64().unwrap_or_default();
    if let Some(minimum) = keywords.get("minimum").filter(|bound| bound.is_number()) {
        if n < minimum.as_f64().unwrap_or_default() {
            found.push(at, "minimum", format!("must be >= {}", limit(minimum)));
        }
    }
    if let Some(maximum) = keywords.get("maximum").filter(|bound| bound.is_number()) {
        if n > maximum.as_f64().unwrap_or_default() {
            found.push(at, "maximum", format!("must be <= {}", limit(maximum)));
        }
    }
    if let Some(step) = keywords.get("multipleOf").filter(|n| n.is_number()) {
        if let Some(by) = step.as_f64().filter(|by| *by > 0.0) {
            // Budget uses a whole number of milliseconds. Preserve the
            // remainder check even when n / by rounds to an integer.
            let multiple = if by.fract() == 0.0 {
                n % by == 0.0
            } else {
                (n / by).fract() == 0.0
            };
            if !multiple {
                found.push(
                    at,
                    "multipleOf",
                    format!("must be multiple of {}", limit(step)),
                );
            }
        }
    }
}

fn string_keywords(
    keywords: &serde_json::Map<String, Value>,
    text: &str,
    at: &str,
    diagnostics: Diagnostics<'_>,
    found: &mut Issues,
) {
    let length = schema::length(text);
    if let Some(min) = keywords.get("minLength").and_then(Value::as_u64) {
        if (length as u64) < min {
            found.push(
                at,
                "minLength",
                format!("must NOT have fewer than {min} characters"),
            );
        }
    }
    if let Some(max) = keywords.get("maxLength").and_then(Value::as_u64) {
        if (length as u64) > max {
            found.push(
                at,
                "maxLength",
                format!("must NOT have more than {max} characters"),
            );
        }
    }
    if let Some(pattern) = keywords.get("pattern").and_then(Value::as_str) {
        let whitespace = if diagnostics.behavior == Some("Comments") {
            Whitespace::Unicode
        } else {
            Whitespace::Ecma
        };
        if !matches_with(pattern, text, whitespace) {
            found.push(at, "pattern", format!("must match pattern \"{pattern}\""));
        }
    }
    if keywords.get("format").and_then(Value::as_str) == Some("uri") && !is_uri(text) {
        found.push(at, "format", "must match format \"uri\"");
    }
}

// is_uri says whether a text begins with a scheme, a letter then letters,
// digits, +, - or ., and a colon, and holds no space.
fn is_uri(text: &str) -> bool {
    let Some((scheme, rest)) = text.split_once(':') else {
        return false;
    };
    let mut chars = scheme.chars();
    chars.next().is_some_and(|c| c.is_ascii_alphabetic())
        && chars.all(|c| c.is_ascii_alphanumeric() || matches!(c, '+' | '-' | '.'))
        && !rest.is_empty()
        && !text.chars().any(char::is_whitespace)
}

fn array_keywords(
    keywords: &serde_json::Map<String, Value>,
    items: &[Value],
    at: &str,
    diagnostics: Diagnostics<'_>,
    found: &mut Issues,
) {
    if let Some(min) = keywords.get("minItems").and_then(Value::as_u64) {
        if (items.len() as u64) < min {
            found.push(
                at,
                "minItems",
                format!("must NOT have fewer than {min} items"),
            );
        }
    }
    if let Some(max) = keywords.get("maxItems").and_then(Value::as_u64) {
        if (items.len() as u64) > max {
            found.push(
                at,
                "maxItems",
                format!("must NOT have more than {max} items"),
            );
        }
    }
    if keywords.get("uniqueItems") == Some(&Value::Bool(true)) {
        if let Some((j, i)) = diagnostics.duplicates(keywords, items) {
            found.push(
                at,
                "uniqueItems",
                format!("must NOT have duplicate items (items ## {j} and {i} are identical)"),
            );
        }
    }
    let prefix = keywords
        .get("prefixItems")
        .and_then(Value::as_array)
        .map_or(&[][..], Vec::as_slice);
    for (index, item) in items.iter().enumerate() {
        let schema = match prefix.get(index) {
            Some(schema) => Some(schema),
            None => keywords.get("items"),
        };
        if let Some(schema) = schema {
            check(schema, item, &format!("{at}/{index}"), diagnostics, found);
        }
    }
}

fn object_keywords(
    keywords: &serde_json::Map<String, Value>,
    members: &serde_json::Map<String, Value>,
    at: &str,
    diagnostics: Diagnostics<'_>,
    found: &mut Issues,
) {
    if let Some(Value::Array(required)) = keywords.get("required") {
        for name in required.iter().filter_map(Value::as_str) {
            if !members.contains_key(name) {
                found.push(
                    at,
                    "required",
                    format!("must have required property '{name}'"),
                );
            }
        }
    }
    if let Some(min) = keywords.get("minProperties").and_then(Value::as_u64) {
        if (members.len() as u64) < min {
            found.push(
                at,
                "minProperties",
                format!("must NOT have fewer than {min} properties"),
            );
        }
    }
    if let Some(max) = keywords.get("maxProperties").and_then(Value::as_u64) {
        if (members.len() as u64) > max {
            found.push(
                at,
                "maxProperties",
                format!("must NOT have more than {max} properties"),
            );
        }
    }
    if let Some(names) = keywords.get("propertyNames") {
        for name in members.keys() {
            let mut name_found = Issues::default();
            check(
                names,
                &Value::from(name.as_str()),
                at,
                diagnostics,
                &mut name_found,
            );
            if !name_found.is_empty() {
                found.extend(name_found);
                found.push(at, "propertyNames", "property name must be valid");
            }
        }
    }
    let properties = keywords.get("properties").and_then(Value::as_object);
    for (name, member) in members {
        let path = schema::member(at, name);
        match properties.and_then(|properties| properties.get(name)) {
            Some(schema) => check(schema, member, &path, diagnostics, found),
            None => match keywords.get("additionalProperties") {
                Some(Value::Bool(false)) => match diagnostics.words {
                    Words::Params => found.push(
                        at,
                        "additionalProperties",
                        format!("must NOT have additional properties: {name}"),
                    ),
                    Words::Config => found.push(
                        at,
                        "additionalProperties",
                        format!("unknown key {}", schema::quoted(name)),
                    ),
                },
                Some(schema @ Value::Object(_)) => check(schema, member, &path, diagnostics, found),
                _ => {}
            },
        }
    }
}

// A pattern and the interpretation of whitespace determine its parse.
// Keep the working set local to a thread (one instance on hostless Wasm).
// Bound both the entry count and the source bytes: Collaborative field
// schemas can supply arbitrary patterns. Neither a value being checked nor
// its match result belongs in this cache.
const MAX_PATTERNS: usize = 64;
const MAX_PATTERN_BYTES: usize = 256;

// Comments has historically matched `char::is_whitespace`. All other
// patterns use ECMAScript WhiteSpace and LineTerminator.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Whitespace {
    Ecma,
    Unicode,
}

struct CachedPattern {
    whitespace: Whitespace,
    source: String,
    parsed: Option<Rc<Node>>,
}

thread_local! {
    static PATTERNS: RefCell<VecDeque<CachedPattern>> = const { RefCell::new(VecDeque::new()) };
}

fn compiled(pattern: &str, whitespace: Whitespace) -> Option<Rc<Node>> {
    let parse = || Parser::new(pattern, whitespace).parse().map(Rc::new);
    if pattern.len() > MAX_PATTERN_BYTES {
        return parse();
    }
    PATTERNS.with_borrow_mut(|patterns| {
        if let Some(entry) = patterns
            .iter()
            .rev()
            .find(|entry| entry.source == pattern && entry.whitespace == whitespace)
        {
            return entry.parsed.clone();
        }
        let parsed = parse();
        if patterns.len() == MAX_PATTERNS {
            patterns.pop_front();
        }
        patterns.push_back(CachedPattern {
            whitespace,
            source: pattern.to_owned(),
            parsed: parsed.clone(),
        });
        parsed
    })
}

/// Whether a text matches a pattern of the subset of ECMAScript patterns
/// the core runs: `^` and `$`, `.`, literal characters and escapes, classes
/// with ranges (`[A-Za-z0-9_-]`, `[^\x00\r\n]`), groups with alternatives
/// (`(a|b)`, `(?:a|b)`), and the quantifiers `?`, `*`, `+`, `{n}`, `{n,}` and
/// `{m,n}`. The escapes, inside a class and outside one, are the sets `\d`,
/// `\w` and `\s` and their complements `\D`, `\W` and `\S` (`\s` is
/// ECMAScript's white space and line terminators), the characters `\t`, `\n`,
/// `\v`, `\f`, `\r`, `\0`, `\xHH` and `\uHHHH`, and an escaped mark (`\.`,
/// `\-`). Without `^` or `$` a pattern matches anywhere, as `RegExp.test`
/// does. A pattern outside the subset, an escaped letter the list does not
/// name among them, matches nothing; a test of each declaration and of each
/// built-in scalar holds against it, and `check` refuses a `Collaborative`
/// field whose schema has one (tests/patterns.json holds its copy of the
/// subset to this one).
#[cfg(test)]
fn matches(pattern: &str, text: &str) -> bool {
    matches_with(pattern, text, Whitespace::Ecma)
}

fn matches_with(pattern: &str, text: &str, whitespace: Whitespace) -> bool {
    let Some(node) = compiled(pattern, whitespace) else {
        return false;
    };
    let chars: Vec<char> = text.chars().collect();
    (0..=chars.len()).any(|start| {
        let mut ends = Vec::new();
        node.ends(&chars, start, &mut ends);
        !ends.is_empty()
    })
}

/// Whether a pattern is in the subset [`matches`] runs.
#[cfg(test)]
fn runs(pattern: &str) -> bool {
    Parser::new(pattern, Whitespace::Ecma).parse().is_some()
}

/// `\d`.
const DIGIT: &[(char, char)] = &[('0', '9')];
/// `\w`.
const WORD: &[(char, char)] = &[('0', '9'), ('A', 'Z'), ('_', '_'), ('a', 'z')];
/// `\s`: ECMAScript's WhiteSpace and LineTerminator, tab, line feed, line
/// tabulation, form feed and carriage return among them, and the space
/// separators of Unicode's category Zs.
const fn spaces(unicode: bool) -> [(char, char); 10] {
    [
        ('\t', '\r'),
        (' ', ' '),
        ('\u{a0}', '\u{a0}'),
        ('\u{1680}', '\u{1680}'),
        ('\u{2000}', '\u{200a}'),
        ('\u{2028}', '\u{2029}'),
        ('\u{202f}', '\u{202f}'),
        ('\u{205f}', '\u{205f}'),
        ('\u{3000}', '\u{3000}'),
        if unicode {
            ('\u{85}', '\u{85}')
        } else {
            ('\u{feff}', '\u{feff}')
        },
    ]
}
const UNICODE_SPACE: &[(char, char)] = &spaces(true);
const SPACE: &[(char, char)] = &spaces(false);
/// What `.` does not match: ECMAScript's line terminators.
const LINE_TERMINATORS: &[(char, char)] = &[('\n', '\n'), ('\r', '\r'), ('\u{2028}', '\u{2029}')];

/// An escape's meaning: a set (`\d`, `\S`) or one character (`\n`, `\.`).
enum Escaped {
    /// A set's ranges, and whether the escape is its complement.
    Set(&'static [(char, char)], bool),
    Char(char),
}

/// The ranges of every character outside `ranges`.
fn complement(ranges: &[(char, char)]) -> Vec<(char, char)> {
    let mut sorted = ranges.to_vec();
    sorted.sort_unstable();
    let mut out = Vec::new();
    let mut next = Some('\0');
    for (lo, hi) in sorted {
        let Some(from) = next else {
            break;
        };
        if from < lo {
            out.push((from, before(lo)));
        }
        if hi >= from {
            next = after(hi);
        }
    }
    if let Some(from) = next {
        out.push((from, char::MAX));
    }
    out
}

// before is the character before c, which is not '\0'; the surrogates are no
// characters.
fn before(c: char) -> char {
    match c {
        '\u{e000}' => '\u{d7ff}',
        c => char::from_u32(c as u32 - 1).unwrap_or(c),
    }
}

// after is the character after c, None after the last.
fn after(c: char) -> Option<char> {
    match c {
        '\u{d7ff}' => Some('\u{e000}'),
        char::MAX => None,
        c => char::from_u32(c as u32 + 1),
    }
}

/// A pattern's parsed form.
#[derive(Clone, Debug)]
enum Node {
    /// Alternatives, each a sequence.
    Alt(Vec<Vec<Node>>),
    /// One character of a set.
    Class(Vec<(char, char)>, bool),
    Start,
    End,
    Repeat(Box<Node>, usize, Option<usize>),
}

impl Node {
    // ends adds every position a match from `at` may end at.
    fn ends(&self, chars: &[char], at: usize, out: &mut Vec<usize>) {
        match self {
            Node::Alt(branches) => {
                for branch in branches {
                    sequence_ends(branch, chars, at, out);
                }
            }
            Node::Class(ranges, negated) => {
                if let Some(c) = chars.get(at) {
                    let inside = ranges.iter().any(|(lo, hi)| lo <= c && c <= hi);
                    if inside != *negated {
                        out.push(at + 1);
                    }
                }
            }
            Node::Start => {
                if at == 0 {
                    out.push(at);
                }
            }
            Node::End => {
                if at == chars.len() {
                    out.push(at);
                }
            }
            Node::Repeat(node, min, max) => {
                // Breadth first by count: the positions after `count`
                // repeats, each kept once past the minimum, so a repeat
                // that consumes nothing ends.
                let mut current = vec![at];
                let mut seen: Vec<usize> = Vec::new();
                let mut count = 0;
                loop {
                    if count >= *min {
                        for end in &current {
                            if !seen.contains(end) {
                                seen.push(*end);
                                out.push(*end);
                            }
                        }
                    }
                    if max.is_some_and(|max| count >= max) || count > chars.len() + *min {
                        break;
                    }
                    let mut next = Vec::new();
                    for start in &current {
                        node.ends(chars, *start, &mut next);
                    }
                    next.sort_unstable();
                    next.dedup();
                    count += 1;
                    if count > *min {
                        next.retain(|end| !seen.contains(end));
                    }
                    if next.is_empty() {
                        break;
                    }
                    current = next;
                }
            }
        }
    }
}

fn sequence_ends(sequence: &[Node], chars: &[char], at: usize, out: &mut Vec<usize>) {
    let mut current = vec![at];
    for node in sequence {
        let mut next = Vec::new();
        for start in &current {
            node.ends(chars, *start, &mut next);
        }
        next.sort_unstable();
        next.dedup();
        if next.is_empty() {
            return;
        }
        current = next;
    }
    out.extend(current);
}

struct Parser {
    space: &'static [(char, char)],
    chars: Vec<char>,
    at: usize,
}

impl Parser {
    fn new(pattern: &str, whitespace: Whitespace) -> Self {
        Parser {
            space: match whitespace {
                Whitespace::Ecma => SPACE,
                Whitespace::Unicode => UNICODE_SPACE,
            },
            chars: pattern.chars().collect(),
            at: 0,
        }
    }

    fn parse(mut self) -> Option<Node> {
        let node = self.alternatives()?;
        (self.at == self.chars.len()).then_some(node)
    }

    fn alternatives(&mut self) -> Option<Node> {
        let mut branches = vec![self.sequence()?];
        while self.chars.get(self.at) == Some(&'|') {
            self.at += 1;
            branches.push(self.sequence()?);
        }
        Some(Node::Alt(branches))
    }

    fn sequence(&mut self) -> Option<Vec<Node>> {
        let mut out = Vec::new();
        while let Some(&c) = self.chars.get(self.at) {
            if c == '|' || c == ')' {
                break;
            }
            let atom = self.atom()?;
            out.push(self.quantified(atom)?);
        }
        Some(out)
    }

    fn atom(&mut self) -> Option<Node> {
        let c = *self.chars.get(self.at)?;
        self.at += 1;
        Some(match c {
            '^' => Node::Start,
            '$' => Node::End,
            '(' => {
                // `(?:` opens a group that captures nothing, which reads as
                // a group does: a match has no captures here.
                if self.chars.get(self.at..self.at + 2) == Some(&['?', ':']) {
                    self.at += 2;
                }
                let inner = self.alternatives()?;
                if self.chars.get(self.at) != Some(&')') {
                    return None;
                }
                self.at += 1;
                inner
            }
            '[' => self.class()?,
            '\\' => self.escape()?,
            '.' => Node::Class(LINE_TERMINATORS.to_vec(), true),
            '?' | '*' | '+' | '{' | ')' => return None,
            c => Node::Class(vec![(c, c)], false),
        })
    }

    fn escape(&mut self) -> Option<Node> {
        Some(match self.escaped()? {
            Escaped::Set(ranges, negated) => Node::Class(ranges.to_vec(), negated),
            Escaped::Char(c) => Node::Class(vec![(c, c)], false),
        })
    }

    // escaped reads an escape after its backslash, inside a class or outside
    // one: None for an escaped letter or digit the subset does not name,
    // which ECMAScript reads as something else (`\b`, `\1`, `\p{L}`).
    fn escaped(&mut self) -> Option<Escaped> {
        let c = *self.chars.get(self.at)?;
        self.at += 1;
        Some(match c {
            'd' => Escaped::Set(DIGIT, false),
            'D' => Escaped::Set(DIGIT, true),
            'w' => Escaped::Set(WORD, false),
            'W' => Escaped::Set(WORD, true),
            's' => Escaped::Set(self.space, false),
            'S' => Escaped::Set(self.space, true),
            't' => Escaped::Char('\t'),
            'n' => Escaped::Char('\n'),
            'v' => Escaped::Char('\u{b}'),
            'f' => Escaped::Char('\u{c}'),
            'r' => Escaped::Char('\r'),
            '0' if !self.chars.get(self.at).is_some_and(char::is_ascii_digit) => {
                Escaped::Char('\0')
            }
            'x' => Escaped::Char(self.hex(2)?),
            'u' => Escaped::Char(self.hex(4)?),
            c if c.is_ascii_alphanumeric() => return None,
            c => Escaped::Char(c),
        })
    }

    // hex reads a character of exactly `digits` hex digits.
    fn hex(&mut self, digits: usize) -> Option<char> {
        let text: String = self.chars.get(self.at..self.at + digits)?.iter().collect();
        if !text.chars().all(|c| c.is_ascii_hexdigit()) {
            return None;
        }
        self.at += digits;
        char::from_u32(u32::from_str_radix(&text, 16).ok()?)
    }

    fn class(&mut self) -> Option<Node> {
        let negated = self.chars.get(self.at) == Some(&'^');
        if negated {
            self.at += 1;
        }
        let mut ranges = Vec::new();
        loop {
            let c = *self.chars.get(self.at)?;
            self.at += 1;
            if c == ']' {
                break;
            }
            let lo = self.class_atom(c)?;
            if self.chars.get(self.at) == Some(&'-')
                && self.chars.get(self.at + 1).is_some_and(|next| *next != ']')
            {
                let next = *self.chars.get(self.at + 1)?;
                self.at += 2;
                // A range of a set (`[\d-z]`) is no range ECMAScript's
                // unicode mode takes, nor one whose ends are out of order.
                let (Escaped::Char(lo), Escaped::Char(hi)) = (lo, self.class_atom(next)?) else {
                    return None;
                };
                if lo > hi {
                    return None;
                }
                ranges.push((lo, hi));
            } else {
                match lo {
                    Escaped::Set(set, false) => ranges.extend_from_slice(set),
                    Escaped::Set(set, true) => ranges.extend(complement(set)),
                    Escaped::Char(c) => ranges.push((c, c)),
                }
            }
        }
        Some(Node::Class(ranges, negated))
    }

    // class_atom reads a class's member that begins with c, read already.
    fn class_atom(&mut self, c: char) -> Option<Escaped> {
        if c == '\\' {
            self.escaped()
        } else {
            Some(Escaped::Char(c))
        }
    }

    fn quantified(&mut self, atom: Node) -> Option<Node> {
        let Some(&c) = self.chars.get(self.at) else {
            return Some(atom);
        };
        let (min, max) = match c {
            '?' => (0, Some(1)),
            '*' => (0, None),
            '+' => (1, None),
            '{' => {
                let close = self.chars[self.at..].iter().position(|c| *c == '}')? + self.at;
                let inner: String = self.chars[self.at + 1..close].iter().collect();
                let bounds = match inner.split_once(',') {
                    Some((lo, "")) => (lo.parse().ok()?, None),
                    Some((lo, hi)) => (lo.parse().ok()?, Some(hi.parse().ok()?)),
                    None => {
                        let n = inner.parse().ok()?;
                        (n, Some(n))
                    }
                };
                self.at = close;
                bounds
            }
            _ => return Some(atom),
        };
        self.at += 1;
        Some(Node::Repeat(Box::new(atom), min, max))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn negation_and_multiples_report_only_the_failing_keywords() {
        let schema = json!({"type":"number","multipleOf":60000, "not": {"enum": [0, 1]}});
        assert!(valid(&schema, &json!(60000.0)));
        assert!(valid(&schema, &json!(-120000)));
        assert_eq!(
            issues(&schema, &json!(1), Words::Config),
            vec![
                SchemaIssue::new("", "must be multiple of 60000"),
                SchemaIssue::new("", "must NOT be valid"),
            ]
        );
        assert_eq!(
            issues(&schema, &json!("wrong"), Words::Params),
            vec![SchemaIssue::new("", "must be number"),]
        );
        assert!(valid(&json!({"not":false}), &Value::Null));
        assert!(!valid(&json!({"not":{}}), &Value::Null));
    }

    #[test]
    fn embedded_schemas_use_supported_keywords_and_patterns() {
        fn visit(name: &str, schema: &Value) {
            if schema.is_boolean() {
                return;
            }
            let object = schema
                .as_object()
                .unwrap_or_else(|| panic!("{name}: {schema}"));
            for (key, value) in object {
                match key.as_str() {
                    "properties" => {
                        for child in value.as_object().expect("properties").values() {
                            visit(name, child);
                        }
                    }
                    "allOf" | "anyOf" | "oneOf" | "prefixItems" => {
                        for child in value.as_array().expect("schema list") {
                            visit(name, child);
                        }
                    }
                    "items"
                    | "additionalProperties"
                    | "propertyNames"
                    | "if"
                    | "then"
                    | "else"
                    | "not" => visit(name, value),
                    "pattern" => assert!(runs(value.as_str().expect("pattern")), "{name}: {value}"),
                    "format" => assert_eq!(value, "uri", "{name}"),
                    "type"
                    | "const"
                    | "enum"
                    | "required"
                    | "minProperties"
                    | "maxProperties"
                    | "minimum"
                    | "maximum"
                    | "multipleOf"
                    | "minLength"
                    | "maxLength"
                    | "minItems"
                    | "maxItems"
                    | "uniqueItems"
                    | "description"
                    | "x-superschematic-scalar" => {}
                    _ => panic!("{name}: unhandled schema keyword {key}"),
                }
            }
        }
        for text in crate::DECLARATIONS {
            let declaration = file(text);
            let name = declaration["name"].as_str().expect("name");
            for (key, schema) in declaration.as_object().unwrap() {
                if key.ends_with("Schema") {
                    visit(name, schema);
                }
            }
            for operation in declaration["operations"].as_array().into_iter().flatten() {
                if let Some(params) = operation.get("paramsSchema") {
                    visit(name, params);
                }
            }
        }
    }

    #[test]
    fn repeated_checks_reuse_only_the_parse_of_the_same_pattern() {
        let pattern = "^\u{1f642}.$";
        let mut schema = json!({"type": "string", "pattern": pattern});
        assert!(valid(&schema, &json!("\u{1f642}\u{1f680}")));
        let parsed = PATTERNS.with_borrow(|patterns| {
            patterns
                .iter()
                .find(|entry| entry.source == pattern && entry.whitespace == Whitespace::Ecma)
                .and_then(|entry| entry.parsed.clone())
                .expect("cached by validation")
        });
        assert!(!valid(&schema, &json!("\u{1f642}ab")));
        assert!(Rc::ptr_eq(
            &parsed,
            &compiled(pattern, Whitespace::Ecma).unwrap()
        ));

        // The same schema node can be edited. Failed parses are reusable
        // as well, and must keep refusing every value.
        schema["pattern"] = json!("[");
        for text in ["[", "", "\u{1f642}x"] {
            assert!(!valid(&schema, &json!(text)));
        }
        PATTERNS.with_borrow(|patterns| {
            assert_eq!(
                patterns.iter().filter(|entry| entry.source == "[").count(),
                1
            );
        });
        schema["pattern"] = json!("^ab$");
        assert!(valid(&schema, &json!("ab")));
        assert!(!valid(&schema, &json!("\u{1f642}x")));
    }

    #[test]
    fn patterns_are_bounded_and_large_patterns_still_run() {
        PATTERNS.with_borrow_mut(VecDeque::clear);
        let first = compiled("^first$", Whitespace::Ecma).unwrap();
        for n in 0..MAX_PATTERNS {
            assert!(matches(&format!("^{n}$"), &n.to_string()));
        }
        PATTERNS.with_borrow(|patterns| assert_eq!(patterns.len(), MAX_PATTERNS));
        assert!(!Rc::ptr_eq(
            &first,
            &compiled("^first$", Whitespace::Ecma).unwrap()
        ));

        let text = "\u{1f680}".repeat(MAX_PATTERN_BYTES / 4);
        let pattern = format!("^{text}$");
        assert!(matches(&pattern, &text));
        assert!(!matches(&pattern, "other"));
        PATTERNS.with_borrow(|patterns| {
            assert!(patterns.iter().all(|entry| entry.source != pattern));
        });
    }

    #[test]
    fn a_pattern_of_the_declarations_matches_as_a_regexp_does() {
        assert!(matches("^[A-Z]{3}$", "GBP"));
        assert!(!matches("^[A-Z]{3}$", "GB"));
        assert!(!matches("^[A-Z]{3}$", "GBPX"));
        assert!(matches("^[a-z][A-Za-z0-9]{0,63}$", "lines"));
        assert!(!matches("^[a-z][A-Za-z0-9]{0,63}$", "Lines"));
        assert!(matches("^[A-Za-z][A-Za-z0-9_+/-]*$", "Europe/London"));
        assert!(matches("^[A-Za-z][A-Za-z0-9_+/-]*$", "Etc/GMT+5"));
        let hhmm = "^(([01][0-9]|2[0-3]):[0-5][0-9]|24:00)$";
        for good in ["00:00", "09:30", "23:59", "24:00"] {
            assert!(matches(hhmm, good), "{good}");
        }
        for bad in ["24:01", "9:30", "25:00", "12:60", ""] {
            assert!(!matches(hhmm, bad), "{bad}");
        }
        assert!(matches("^[A-Za-z0-9._:-]{1,255}$", "Refund:rf-1.0"));
        assert!(!matches("^[A-Za-z0-9._:-]{1,255}$", "a b"));
        assert!(matches("^[0-9]{4}$", "4242"));
        assert!(matches("^\\d{4}$", "4242"));
        assert!(matches("b", "abc"));
        assert!(!matches("^[A-Z", "A"));
        // Temporal.Period's pattern, which groups without capturing.
        let period = "^P(?:[0-9]{1,9}Y)?(?:[0-9]{1,9}M)?(?:[0-9]{1,9}W)?(?:[0-9]{1,9}D)?(?:T(?:[0-9]{1,9}H)?(?:[0-9]{1,9}M)?(?:[0-9]{1,9}(?:\\.[0-9]{1,9})?S)?)?$";
        for good in ["P7D", "P1Y6M", "P2W", "PT30M", "P1DT12H", "PT1.5S", "P1DT"] {
            assert!(matches(period, good), "{good}");
        }
        for bad in ["soon", "-P1D", "p7d", "P1.5D", "7D", "P1D2M", "PT1,5S"] {
            assert!(!matches(period, bad), "{bad}");
        }
        assert!(!matches("^(?a)$", "a"));
    }

    #[test]
    fn issues_come_in_ajvs_words_and_order() {
        let schema = json!({
            "type": "object", "additionalProperties": false, "required": ["quantity", "reason"],
            "properties": {
                "quantity": {"type": "integer", "minimum": 1},
                "reason": {"type": "string", "minLength": 1, "maxLength": 3},
                "kind": {"type": "string", "enum": ["a", "b"]},
                "when": {"oneOf": [{"type": "integer"}, {"type": "null"}]}
            }
        });
        let listed = |value: Value, words| -> Vec<(String, String)> {
            issues(&schema, &value, words)
                .into_iter()
                .map(|issue| (issue.path, issue.message))
                .collect()
        };
        assert_eq!(
            listed(
                json!({"quantity": 0, "reason": "long", "x": 1, "kind": "c", "when": "now"}),
                Words::Params
            ),
            [
                ("".into(), "must NOT have additional properties: x".into()),
                (
                    "/kind".into(),
                    "must be equal to one of the allowed values: \"a\", \"b\"".into()
                ),
                ("/quantity".into(), "must be >= 1".into()),
                (
                    "/reason".into(),
                    "must NOT have more than 3 characters".into()
                ),
                (
                    "/when".into(),
                    "must match exactly one schema in oneOf".into()
                ),
                ("/when".into(), "must be integer".into()),
                ("/when".into(), "must be null".into()),
            ]
        );
        assert_eq!(
            listed(json!({"x": 1}), Words::Config),
            [
                ("".into(), "unknown key \"x\"".into()),
                ("".into(), "must have required property 'quantity'".into()),
                ("".into(), "must have required property 'reason'".into()),
            ]
        );
        assert!(valid(&schema, &json!({"quantity": 2.0, "reason": "ok"})));
    }

    // The five rows of #1168: Text.Markdown's pattern, `\s` alone and
    // between letters, and Git.PathPattern's class of escapes.
    #[test]
    fn comment_whitespace_does_not_change_the_cached_ecmascript_pattern() {
        for pattern in [r"\S", r"[^\s]"] {
            for (text, non_space) in [("\u{85}", true), ("\u{feff}", false)] {
                assert_eq!(matches(pattern, text), non_space);
                assert_eq!(matches_with(pattern, text, Whitespace::Unicode), !non_space);
                assert_eq!(matches(pattern, text), non_space);
            }
        }
    }

    #[test]
    fn a_pattern_with_white_space_matches_as_a_regexp_does() {
        assert!(matches("^[\\s\\S]*$", "Hello, world."));
        assert!(matches("^[\\s\\S]*$", "sSs"));
        assert!(matches("^\\s*$", " "));
        assert!(matches("^a\\sb$", "a b"));
        assert!(matches("^!?/[^\\x00\\r\\n]+$", "/src/main"));
        assert!(!matches("^!?/[^\\x00\\r\\n]+$", "/src\nmain"));
        // An escaped letter the subset does not name, inside a class as
        // outside one, makes a pattern one the core does not run.
        assert!(!runs("^[\\q]$"));
        assert!(!matches("^[\\q]$", "q"));
        assert!(!runs("^\\q$"));
    }

    // Each case of tests/patterns.json, which the Go check's copy of the
    // subset is held to as well.
    #[test]
    fn the_shared_pattern_cases_match_as_a_regexp_does() {
        let file: Value =
            serde_json::from_str(include_str!("../tests/patterns.json")).expect("patterns.json");
        let cases = file["cases"].as_array().expect("cases");
        assert!(!cases.is_empty());
        for case in cases {
            let pattern = case["pattern"].as_str().expect("pattern");
            assert_eq!(runs(pattern), case["runs"] == json!(true), "{pattern}");
            for text in case["matches"].as_array().into_iter().flatten() {
                let text = text.as_str().expect("text");
                assert!(matches(pattern, text), "{pattern} matches {text:?}");
            }
            for text in case["misses"].as_array().into_iter().flatten() {
                let text = text.as_str().expect("text");
                assert!(!matches(pattern, text), "{pattern} misses {text:?}");
            }
        }
    }

    // A field's schema carries its scalar's pattern (Collaborative's
    // FieldSpec.schema), so every built-in scalar's pattern is one the core
    // runs and takes the scalar's examples, as superscalar's catalog lists
    // them.
    #[test]
    fn every_built_in_scalars_pattern_runs_and_takes_its_examples() {
        let mut patterns = 0;
        for def in superscalar::Registry::builtin().defs() {
            let Some(pattern) = def.pattern else {
                continue;
            };
            patterns += 1;
            assert!(runs(pattern), "{}: {pattern}", def.canonical);
            for example in def.examples {
                assert!(
                    matches(pattern, example),
                    "{}: {pattern} takes {example:?}",
                    def.canonical
                );
            }
        }
        assert!(patterns >= 30, "{patterns} built-in patterns");
    }

    #[test]
    fn a_complement_covers_every_other_character() {
        assert_eq!(complement(DIGIT), [('\0', '/'), (':', char::MAX)]);
        assert_eq!(complement(&[('\0', char::MAX)]), []);
        assert_eq!(complement(&[]), [('\0', char::MAX)]);
        assert_eq!(
            complement(&[('\u{e000}', '\u{e000}')]),
            [('\0', '\u{d7ff}'), ('\u{e001}', char::MAX)]
        );
    }
}
