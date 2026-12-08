//! The login field's own `Validate` rules (#1035), ready to check a login:
//! the descriptor's `user.loginRules`. A store holds the scalar's parse of
//! a login to them before it writes one, as the column's `CHECK` does in
//! Postgres. A login it only looks up is not held to them, so a user whose
//! login an earlier schema took still signs in.

use regex::Regex;
use superschematic_schema_runtime::translate_pattern;

use super::descriptor::LoginRules;

/// A descriptor's login rules, compiled. The default holds a login to
/// nothing.
#[derive(Clone, Debug, Default)]
pub struct CompiledLoginRules {
    min_length: Option<usize>,
    max_length: Option<usize>,
    pattern: Option<Regex>,
}

impl CompiledLoginRules {
    /// Reads `rules`, `None` for none. It refuses a minimum above the
    /// maximum, a pattern without its JavaScript form or the other way
    /// round, and a pattern that does not compile, with the reason.
    pub fn compile(rules: Option<&LoginRules>) -> Result<CompiledLoginRules, String> {
        let Some(rules) = rules else {
            return Ok(CompiledLoginRules::default());
        };
        if let (Some(min), Some(max)) = (rules.min_length, rules.max_length) {
            if min > max {
                return Err("user.loginRules.minLength is above maxLength".to_owned());
            }
        }
        let pattern = match (rules.pattern.as_deref(), rules.pattern_java_script.as_ref()) {
            (None, None) => None,
            (Some(source), Some(javascript)) => {
                if source.is_empty() {
                    return Err("user.loginRules.pattern is empty".to_owned());
                }
                if javascript.source.is_empty() {
                    return Err("user.loginRules.patternJavaScript.source is empty".to_owned());
                }
                Some(
                    Regex::new(&translate_pattern(source))
                        .map_err(|err| format!("user.loginRules.pattern: {err}"))?,
                )
            }
            _ => return Err(
                "user.loginRules.pattern and patternJavaScript are present together or not at all"
                    .to_owned(),
            ),
        };
        Ok(CompiledLoginRules {
            min_length: rules.min_length.map(|n| n as usize),
            max_length: rules.max_length.map(|n| n as usize),
            pattern,
        })
    }

    /// Why the rules refuse `login`, the scalar's parse of one, or `None`
    /// when they take it. A length counts characters, code points as every
    /// validator counts them, and the pattern matches anywhere unless it
    /// anchors itself.
    pub fn refusal(&self, login: &str) -> Option<String> {
        let length = login.chars().count();
        if let Some(min) = self.min_length {
            if length < min {
                return Some(format!("the login must be at least {min} characters"));
            }
        }
        if let Some(max) = self.max_length {
            if length > max {
                return Some(format!("the login must be at most {max} characters"));
            }
        }
        match &self.pattern {
            Some(pattern) if !pattern.is_match(login) => {
                Some("the login does not match the pattern its schema declares".to_owned())
            }
            _ => None,
        }
    }
}
