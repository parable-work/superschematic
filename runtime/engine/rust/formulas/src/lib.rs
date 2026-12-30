//! Runs the source of a Formulas field (#1314): one JavaScript function of
//! an object of its inputs. The behaviors' core runs no function; it lists a
//! row's stale fields with their inputs (`pending`) and takes the values
//! back (`settle`). A field that gives its source in place of a function's
//! name is computed here, by a Rust host that has this evaluator.
//!
//! The source runs in QuickJS built to WebAssembly, the engine the
//! TypeScript evaluator (`@superschematic/formulas`) and the Go one
//! (`runtime/formulas/go`) run too, byte for byte, so one source and one
//! set of inputs give one value on every host.
//! It has no authority of the host's: no clock, no randomness, no network,
//! no file, no code built from text, and globals it cannot change. Every
//! call is an engine of its own, set to the state it had after it started,
//! so no call sees anything of another's.
//!
//! A call ends. The engine counts its steps, a turn of a loop or a function
//! entered, and stops when none is left; it counts the depth of its calls;
//! and it holds a heap of a set size. Each is a count and no clock, so a
//! source stops at the same place on every host. What it stopped at is the
//! field's error ([`Failure`]).
//!
//! `engine/quickjs.wasm` is made from quickjs-wasi's by this crate's tool,
//! `superschematic-formulas-engine`, which says what it adds.

mod engine;

use std::fmt;

use serde_json::{Map, Value};

use superschematic_rules::formulas::{FormulaError, FormulaRunner};

use engine::{Asked, Call};

/// The steps one call may take when a host names none: a second at the
/// most.
pub const DEFAULT_STEPS: u64 = 200_000_000;
/// The heap one call may hold when a host names none.
pub const DEFAULT_MEMORY_LIMIT_BYTES: usize = 32 * 1024 * 1024;
/// The most heap a host may give a call.
pub const MAX_MEMORY_LIMIT_BYTES: usize = 64 * 1024 * 1024;
/// The longest value a call may give, as JSON text, when a host names none.
pub const DEFAULT_MAX_RESULT_BYTES: usize = 1024 * 1024;
/// How deep a value's lists and objects may lie in one another.
pub const MAX_NESTING: usize = 100;

// The longest message a failure carries, in characters: what settle's
// errors take. The engine's own prelude holds what a source threw to it.
const MAX_MESSAGE: usize = 2000;

/// What a call may take. A value of zero is taken as one.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Options {
    /// The steps: a function entered, a turn of a loop, and 32 bytes copied
    /// at once each take one.
    pub steps: u64,
    /// The heap in bytes, [`MAX_MEMORY_LIMIT_BYTES`] at most.
    pub memory_limit_bytes: usize,
    /// The longest value as JSON text, in bytes.
    pub max_result_bytes: usize,
}

impl Default for Options {
    fn default() -> Self {
        Options {
            steps: DEFAULT_STEPS,
            memory_limit_bytes: DEFAULT_MEMORY_LIMIT_BYTES,
            max_result_bytes: DEFAULT_MAX_RESULT_BYTES,
        }
    }
}

/// The classes of a failure, which Formulas' `settle` takes as the class of
/// a field's error.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum FailureClass {
    /// The source does not compile, or is no function.
    Compile,
    /// The function threw.
    Threw,
    /// It ran past its steps.
    Timeout,
    /// It asked for more heap than its limit.
    Memory,
    /// It gave what no field holds, such as `NaN`, a function or a promise.
    Result,
}

impl FailureClass {
    /// The class as `settle` takes it.
    pub fn as_str(self) -> &'static str {
        match self {
            FailureClass::Compile => "compile",
            FailureClass::Threw => "threw",
            FailureClass::Timeout => "timeout",
            FailureClass::Memory => "memory",
            FailureClass::Result => "result",
        }
    }
}

impl fmt::Display for FailureClass {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

/// Why a source gave no value. The same source and inputs fail the same way
/// again, so a host settles the field with it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Failure {
    pub class: FailureClass,
    pub message: String,
}

/// Why a call gave nothing.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Error {
    /// What the source did.
    Failed(Failure),
    /// What the host lacked, such as the memory or the thread the engine
    /// runs in. It says nothing of the source, so a host settles nothing
    /// and leaves the field stale.
    Host(String),
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Error::Failed(failure) => write!(f, "{}: {}", failure.class, failure.message),
            Error::Host(message) => write!(f, "the formula engine did not run: {message}"),
        }
    }
}

impl std::error::Error for Error {}

impl From<Error> for FormulaError {
    fn from(error: Error) -> Self {
        match error {
            Error::Failed(failure) => FormulaError::Failed {
                class: failure.class.as_str().to_owned(),
                message: failure.message,
            },
            Error::Host(message) => FormulaError::Host(message),
        }
    }
}

/// The evaluator as the Rust hosts of the behaviors take one.
impl FormulaRunner for Evaluator {
    fn check(&self, source: &str) -> Result<(), FormulaError> {
        Evaluator::check(self, source).map_err(FormulaError::from)
    }

    fn evaluate(&self, source: &str, inputs: &Map<String, Value>) -> Result<Value, FormulaError> {
        Evaluator::evaluate(self, source, inputs).map_err(FormulaError::from)
    }
}

/// Runs formula sources. One evaluator serves any number of threads.
#[derive(Clone, Copy, Debug)]
pub struct Evaluator {
    options: Options,
}

impl Evaluator {
    /// An evaluator with the default limits.
    ///
    /// # Errors
    ///
    /// As [`Evaluator::with`].
    pub fn new() -> Result<Self, Error> {
        Self::with(Options::default())
    }

    /// An evaluator with the limits given. The first in a process compiles
    /// the engine, half a second; the rest share it.
    ///
    /// # Errors
    ///
    /// [`Error::Host`] when this host cannot run the engine, or when the
    /// heap asked for is more than [`MAX_MEMORY_LIMIT_BYTES`].
    pub fn with(options: Options) -> Result<Self, Error> {
        let evaluator = Self::deferred(options)?;
        engine::start()?;
        Ok(evaluator)
    }

    /// As [`Evaluator::with`], with the engine compiled at the first call: a
    /// server whose schemas give no source never compiles it.
    ///
    /// # Errors
    ///
    /// [`Error::Host`] when the heap asked for is more than
    /// [`MAX_MEMORY_LIMIT_BYTES`].
    pub fn deferred(options: Options) -> Result<Self, Error> {
        if options.memory_limit_bytes > MAX_MEMORY_LIMIT_BYTES {
            return Err(Error::Host(format!(
                "a call's heap is at most {MAX_MEMORY_LIMIT_BYTES} bytes, not {}",
                options.memory_limit_bytes
            )));
        }
        Ok(Evaluator {
            options: Options {
                steps: options.steps.clamp(1, i64::MAX as u64),
                memory_limit_bytes: options.memory_limit_bytes.max(1),
                max_result_bytes: options.max_result_bytes.max(1),
            },
        })
    }

    /// The limits a call has.
    pub fn options(&self) -> Options {
        self.options
    }

    /// Whether a source is one a row can be computed with: it compiles, and
    /// it is a function. A define asks this, so a schema whose source does
    /// not compile is refused before any row meets it.
    ///
    /// # Errors
    ///
    /// Why it is not, or that the host could not say.
    pub fn check(&self, source: &str) -> Result<(), Error> {
        self.answer(&Call {
            source,
            inputs: None,
        })
        .map(drop)
    }

    /// The value a source's function gives for an object of its inputs;
    /// null when it gives none.
    ///
    /// # Errors
    ///
    /// Why it gave none.
    pub fn evaluate(&self, source: &str, inputs: &Map<String, Value>) -> Result<Value, Error> {
        let inputs = serde_json::to_string(inputs)
            .map_err(|error| Error::Host(format!("the inputs are no JSON: {error}")))?;
        let text = self.answer(&Call {
            source,
            inputs: Some(&inputs),
        })?;
        if text.len() > self.options.max_result_bytes {
            return Err(failed(
                FailureClass::Result,
                format!(
                    "the function gave a value longer than {} bytes of JSON",
                    self.options.max_result_bytes
                ),
            ));
        }
        if nesting(&text) > MAX_NESTING {
            return Err(failed(
                FailureClass::Result,
                format!("the function gave a value nested more than {MAX_NESTING} deep"),
            ));
        }
        serde_json::from_str(&text)
            .map_err(|error| Error::Host(format!("the engine's answer is no JSON: {error}")))
    }

    fn answer(&self, call: &Call<'_>) -> Result<String, Error> {
        match engine::ask(call, &self.options)? {
            Asked::Gave(text) => Ok(text),
            // A host with no type stripper reads JavaScript alone, and the
            // engine names a token and not the language.
            Asked::Failed(FailureClass::Compile, message) if message.starts_with("SyntaxError") => {
                Err(failed(
                    FailureClass::Compile,
                    format!("{message} (this host runs JavaScript: a source with TypeScript's types does not compile)"),
                ))
            }
            Asked::Failed(class, message) => Err(failed(class, message)),
        }
    }
}

fn failed(class: FailureClass, message: impl Into<String>) -> Error {
    let mut message: String = message.into();
    if let Some((cut, _)) = message.char_indices().nth(MAX_MESSAGE) {
        message.truncate(cut);
        message.pop();
        message.push('\u{2026}');
    }
    Error::Failed(Failure { class, message })
}

// nesting is how deep the lists and objects of a JSON text lie in one
// another, 1 for a list of numbers.
fn nesting(json: &str) -> usize {
    let (mut depth, mut deepest) = (0_usize, 0_usize);
    let (mut text, mut escaped) = (false, false);
    for byte in json.bytes() {
        match (text, byte) {
            (true, _) if escaped => escaped = false,
            (true, b'\\') => escaped = true,
            (_, b'"') => text = !text,
            (false, b'[' | b'{') => {
                depth += 1;
                deepest = deepest.max(depth);
            }
            (false, b']' | b'}') => depth = depth.saturating_sub(1),
            _ => {}
        }
    }
    deepest
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn nesting_counts_lists_and_objects_and_no_bracket_in_a_text() {
        for (json, deep) in [
            ("1", 0),
            ("[1]", 1),
            ("[[1],[[2]]]", 3),
            (r#"{"a":"[[[","b":{"c":"\"[["}}"#, 2),
        ] {
            assert_eq!(nesting(json), deep, "{json}");
        }
    }

    #[test]
    fn a_long_message_is_cut_at_what_settle_takes() {
        let Error::Failed(failure) = failed(FailureClass::Compile, "\u{e9}".repeat(3000)) else {
            panic!("a failure");
        };
        assert_eq!(failure.message.chars().count(), MAX_MESSAGE);
        assert!(failure.message.ends_with('\u{2026}'));
    }
}
