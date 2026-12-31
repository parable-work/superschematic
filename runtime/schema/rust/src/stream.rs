//! Single-pass zero-DOM streaming JSON field readers and typed rule checks
//! for generated `parse_<type>_bytes` functions.
//!
//! Instead of building an intermediate `serde_json::Value` DOM, validating over
//! `Map<String, Value>`, and re-decoding via `serde_json::from_value`, these
//! `DeserializeSeed` helpers stream JSON tokens straight into typed field slots
//! while preserving exact validation parity (including wrong-type error
//! collection, duplicate-key last-wins semantics, `@default` handling, and
//! `serde_json`'s `arbitrary_precision` feature).

use std::borrow::Cow;
use std::fmt;
use std::sync::OnceLock;

use serde::de::{
    self, Deserialize, DeserializeOwned, DeserializeSeed, Deserializer, IgnoredAny, MapAccess,
    SeqAccess, Visitor,
};

use crate::errors::{ScalarResult, ValidationError, ValidationErrors};
use crate::parse::ParseError;
use crate::rules::{decimal_digits_str, Rule};
use crate::text::code_points;

/// Result of visiting the top-level JSON value of an object payload.
pub enum RawObject<T> {
    Object(T),
    NotAnObject,
}

/// Zero-copy JSON object key: borrows unescaped UTF-8 directly from the input
/// slice and allocates only when the key contains JSON escapes.
pub struct BorrowedStr<'de>(pub Cow<'de, str>);

impl<'de> BorrowedStr<'de> {
    #[inline]
    pub fn as_str(&self) -> &str {
        self.0.as_ref()
    }

    #[inline]
    pub fn into_owned(self) -> String {
        self.0.into_owned()
    }
}

impl<'de> Deserialize<'de> for BorrowedStr<'de> {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        struct BorrowedStrVisitor;

        impl<'de> Visitor<'de> for BorrowedStrVisitor {
            type Value = BorrowedStr<'de>;

            fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
                formatter.write_str("a string key")
            }

            fn visit_borrowed_str<E: de::Error>(self, v: &'de str) -> Result<Self::Value, E> {
                Ok(BorrowedStr(Cow::Borrowed(v)))
            }

            fn visit_str<E: de::Error>(self, v: &str) -> Result<Self::Value, E> {
                Ok(BorrowedStr(Cow::Owned(v.to_owned())))
            }

            fn visit_string<E: de::Error>(self, v: String) -> Result<Self::Value, E> {
                Ok(BorrowedStr(Cow::Owned(v)))
            }
        }

        deserializer.deserialize_str(BorrowedStrVisitor)
    }
}

/// Parses raw JSON bytes with a top-level object visitor, rejecting malformed
/// syntax or trailing tokens with [`ParseError::Decode`] and non-object JSON
/// values with [`ParseError::NotAnObject`].
pub fn parse_object_bytes<'de, V, T>(bytes: &'de [u8], visitor: V) -> Result<T, ParseError>
where
    V: Visitor<'de, Value = RawObject<T>>,
{
    let mut de = serde_json::Deserializer::from_slice(bytes);
    let raw = de.deserialize_any(visitor).map_err(ParseError::Decode)?;
    de.end().map_err(ParseError::Decode)?;
    match raw {
        RawObject::Object(v) => Ok(v),
        RawObject::NotAnObject => Err(ParseError::NotAnObject),
    }
}

/// Parses raw JSON bytes using an [`ObjectVal`] `DeserializeSeed`, rejecting
/// malformed syntax or trailing tokens with [`ParseError::Decode`] and
/// non-object JSON values with [`ParseError::NotAnObject`].
pub fn parse_object_seed<'de, S, T>(bytes: &'de [u8], seed: S) -> Result<T, ParseError>
where
    S: DeserializeSeed<'de, Value = ObjectVal<T>>,
{
    let mut de = serde_json::Deserializer::from_slice(bytes);
    let raw = seed.deserialize(&mut de).map_err(ParseError::Decode)?;
    de.end().map_err(ParseError::Decode)?;
    match raw {
        ObjectVal::Object(v) => Ok(v),
        ObjectVal::Absent | ObjectVal::Null | ObjectVal::WrongType => Err(ParseError::NotAnObject),
    }
}

/// Drains any non-object JSON token inside a top-level `Visitor` and returns
/// [`RawObject::NotAnObject`].
#[inline]
pub fn drain_seq_not_object<'de, A, T>(mut seq: A) -> Result<RawObject<T>, A::Error>
where
    A: SeqAccess<'de>,
{
    while seq.next_element::<IgnoredAny>()?.is_some() {}
    Ok(RawObject::NotAnObject)
}

/// Records an unknown top-level key in first-seen order without duplicates,
/// matching `serde_json::Map` key deduplication.
#[inline]
pub fn record_unknown(unknown: &mut Vec<String>, key: BorrowedStr<'_>) {
    let s = key.as_str();
    if !unknown.iter().any(|existing| existing == s) {
        unknown.push(key.into_owned());
    }
}

/// Orders recorded unknown keys identically to `serde_json::Map::keys()`:
/// sorted when `serde_json` uses `BTreeMap` (default) and insertion-ordered
/// when a downstream crate enables `serde_json/preserve_order`.
#[inline]
pub fn finalize_unknown(unknown: &mut [String]) {
    if unknown.len() > 1 && map_sorts_keys() {
        unknown.sort();
    }
}

fn map_sorts_keys() -> bool {
    static SORTS: OnceLock<bool> = OnceLock::new();
    *SORTS.get_or_init(|| {
        let mut map = serde_json::Map::new();
        map.insert("z".to_owned(), serde_json::Value::Null);
        map.insert("a".to_owned(), serde_json::Value::Null);
        map.keys().next().map(String::as_str) == Some("a")
    })
}

/// Decodes a string-typed scalar (such as a UUID, DateTime, or Decimal newtype)
/// directly from `&str` without constructing a `serde_json::Value`.
#[inline]
pub fn decode_str<T: DeserializeOwned>(text: &str) -> Result<T, ParseError> {
    T::deserialize(de::value::StrDeserializer::<serde_json::Error>::new(text))
        .map_err(ParseError::Decode)
}

/// Decodes a `@default` JSON literal directly into `T`.
#[inline]
pub fn decode_default<T: DeserializeOwned>(default_json: &str) -> Result<T, ParseError> {
    serde_json::from_str(default_json).map_err(ParseError::Decode)
}

/// Reports a decode failure for a JSON number that passed integer validation
/// (for example `1.0` or a `u64` exceeding `i64::MAX`) when deserializing into
/// `i64`.
#[inline]
pub fn decode_int_fail<T>(number: f64) -> Result<T, ParseError> {
    Err(ParseError::Decode(de::Error::custom(format!(
        "invalid integer value: {number}"
    ))))
}

/// Reports a decode failure when a field passed validation with a non-matching
/// JSON type (for example a wrong type on an optional map).
#[inline]
pub fn decode_type_fail<T>(expected: &str) -> Result<T, ParseError> {
    Err(ParseError::Decode(de::Error::custom(format!(
        "invalid type: expected {expected}"
    ))))
}

/// Wraps nested validation errors into a single `object` error matching
/// [`crate::require_object`].
pub fn require_object_errors(nested: ValidationErrors) -> ScalarResult {
    if nested.is_empty() {
        return Ok(());
    }
    let message = serde_json::to_string(&nested).unwrap_or_default();
    Err(vec![ValidationError::new("object", message)])
}

/// Scans raw JSON object bytes to extract the string value of `tag_key`
/// without allocating a `serde_json::Value` DOM. Rejects malformed JSON with
/// [`ParseError::Decode`] and non-object JSON values with
/// [`ParseError::NotAnObject`].
pub fn find_discriminator_str<'de>(
    bytes: &'de [u8],
    tag_key: &str,
) -> Result<Option<Cow<'de, str>>, ParseError> {
    struct TagValueSeed;
    impl<'de> DeserializeSeed<'de> for TagValueSeed {
        type Value = Option<Cow<'de, str>>;

        fn deserialize<D: Deserializer<'de>>(
            self,
            deserializer: D,
        ) -> Result<Self::Value, D::Error> {
            struct V;
            impl<'de> Visitor<'de> for V {
                type Value = Option<Cow<'de, str>>;

                fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                    f.write_str("a JSON value")
                }

                fn visit_borrowed_str<E: de::Error>(self, v: &'de str) -> Result<Self::Value, E> {
                    Ok(Some(Cow::Borrowed(v)))
                }

                fn visit_str<E: de::Error>(self, v: &str) -> Result<Self::Value, E> {
                    Ok(Some(Cow::Owned(v.to_owned())))
                }

                fn visit_string<E: de::Error>(self, v: String) -> Result<Self::Value, E> {
                    Ok(Some(Cow::Owned(v)))
                }

                fn visit_unit<E: de::Error>(self) -> Result<Self::Value, E> {
                    Ok(None)
                }

                fn visit_none<E: de::Error>(self) -> Result<Self::Value, E> {
                    Ok(None)
                }

                fn visit_bool<E: de::Error>(self, _: bool) -> Result<Self::Value, E> {
                    Ok(None)
                }

                fn visit_i64<E: de::Error>(self, _: i64) -> Result<Self::Value, E> {
                    Ok(None)
                }

                fn visit_u64<E: de::Error>(self, _: u64) -> Result<Self::Value, E> {
                    Ok(None)
                }

                fn visit_f64<E: de::Error>(self, _: f64) -> Result<Self::Value, E> {
                    Ok(None)
                }

                fn visit_seq<A: SeqAccess<'de>>(self, seq: A) -> Result<Self::Value, A::Error> {
                    drain_seq(seq)?;
                    Ok(None)
                }

                fn visit_map<A: MapAccess<'de>>(self, map: A) -> Result<Self::Value, A::Error> {
                    drain_map(map)?;
                    Ok(None)
                }
            }
            deserializer.deserialize_any(V)
        }
    }

    struct TagObjectVisitor<'a> {
        tag_key: &'a str,
    }
    impl<'de> Visitor<'de> for TagObjectVisitor<'_> {
        type Value = RawObject<Option<Cow<'de, str>>>;

        fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
            formatter.write_str("a JSON object")
        }

        fn visit_bool<E: de::Error>(self, _: bool) -> Result<Self::Value, E> {
            Ok(RawObject::NotAnObject)
        }
        fn visit_i64<E: de::Error>(self, _: i64) -> Result<Self::Value, E> {
            Ok(RawObject::NotAnObject)
        }
        fn visit_u64<E: de::Error>(self, _: u64) -> Result<Self::Value, E> {
            Ok(RawObject::NotAnObject)
        }
        fn visit_f64<E: de::Error>(self, _: f64) -> Result<Self::Value, E> {
            Ok(RawObject::NotAnObject)
        }
        fn visit_str<E: de::Error>(self, _: &str) -> Result<Self::Value, E> {
            Ok(RawObject::NotAnObject)
        }
        fn visit_unit<E: de::Error>(self) -> Result<Self::Value, E> {
            Ok(RawObject::NotAnObject)
        }
        fn visit_none<E: de::Error>(self) -> Result<Self::Value, E> {
            Ok(RawObject::NotAnObject)
        }
        fn visit_seq<A: SeqAccess<'de>>(self, seq: A) -> Result<Self::Value, A::Error> {
            drain_seq_not_object(seq)
        }
        fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<Self::Value, A::Error> {
            let mut found: Option<Cow<'de, str>> = None;
            while let Some(key) = map.next_key::<BorrowedStr<'de>>()? {
                if key.as_str() == self.tag_key {
                    found = map.next_value_seed(TagValueSeed)?;
                } else {
                    let _ = map.next_value::<IgnoredAny>()?;
                }
            }
            Ok(RawObject::Object(found))
        }
    }

    parse_object_bytes(bytes, TagObjectVisitor { tag_key })
}

/// Checks `@validate` rules applicable to a JSON string (`minLength`,
/// `maxLength`, `pattern`, `precision`, `scale`) directly on `&str`.
pub fn check_str_rules(errors: &mut ValidationErrors, path: &str, text: &str, rules: &[Rule]) {
    for rule in rules {
        match *rule {
            Rule::MinLength(min, message) if code_points(text) < min => {
                errors.add(path, "minLength", message);
            }
            Rule::MaxLength(max, message) if code_points(text) > max => {
                errors.add(path, "maxLength", message);
            }
            Rule::In(members, message) if !members.contains(&text) => {
                errors.add(path, "in", message);
            }
            Rule::Pattern(pattern, message) if !pattern.is_match(text) => {
                errors.add(path, "pattern", message);
            }
            Rule::Precision(max, message)
                if decimal_digits_str(text).is_some_and(|(whole, _)| whole > max) =>
            {
                errors.add(path, "precision", message);
            }
            Rule::Scale(max, message)
                if decimal_digits_str(text).is_some_and(|(_, fraction)| fraction > max) =>
            {
                errors.add(path, "scale", message);
            }
            _ => {}
        }
    }
}

/// Checks `@validate` rules applicable to a JSON number (`min`, `max`) directly
/// on `f64`.
pub fn check_num_rules(errors: &mut ValidationErrors, path: &str, number: f64, rules: &[Rule]) {
    for rule in rules {
        match *rule {
            Rule::Min(min, message) if number < min => {
                errors.add(path, "min", message);
            }
            Rule::Max(max, message) if number > max => {
                errors.add(path, "max", message);
            }
            _ => {}
        }
    }
}

/// Checks `serde_json`'s `arbitrary_precision` internal number wrapper map.
fn try_arbitrary_precision_number<'de, A: MapAccess<'de>>(
    mut map: A,
) -> Result<Option<String>, A::Error> {
    if let Some(key) = map.next_key::<BorrowedStr<'de>>()? {
        if key.as_str() == "$serde_json::private::Number" {
            let raw: String = map.next_value()?;
            while map.next_entry::<IgnoredAny, IgnoredAny>()?.is_some() {}
            return Ok(Some(raw));
        }
        let _ = map.next_value::<IgnoredAny>()?;
        while map.next_entry::<IgnoredAny, IgnoredAny>()?.is_some() {}
    }
    Ok(None)
}

/// Drains a JSON object map without constructing a `serde_json::Value`.
#[inline]
pub fn drain_map<'de, A: MapAccess<'de>>(mut map: A) -> Result<(), A::Error> {
    while map.next_entry::<IgnoredAny, IgnoredAny>()?.is_some() {}
    Ok(())
}

/// Drains a JSON array sequence without constructing a `serde_json::Value`.
#[inline]
pub fn drain_seq<'de, A: SeqAccess<'de>>(mut seq: A) -> Result<(), A::Error> {
    while seq.next_element::<IgnoredAny>()?.is_some() {}
    Ok(())
}

/// Streamed state of a string-typed JSON field.
#[derive(Debug, Default)]
pub enum StringVal {
    #[default]
    Absent,
    Null,
    Value(String),
    WrongType,
}

impl StringVal {
    #[inline]
    pub fn is_absent(&self) -> bool {
        matches!(self, Self::Absent)
    }

    #[inline]
    pub fn is_absent_or_null(&self) -> bool {
        matches!(self, Self::Absent | Self::Null)
    }

    #[inline]
    pub fn is_null(&self) -> bool {
        matches!(self, Self::Null)
    }
}

/// `DeserializeSeed` reading a JSON string directly without `serde_json::Value`.
#[derive(Clone, Copy, Default)]
pub struct StringSlot;

impl<'de> DeserializeSeed<'de> for StringSlot {
    type Value = StringVal;

    fn deserialize<D: Deserializer<'de>>(self, deserializer: D) -> Result<Self::Value, D::Error> {
        struct V;
        impl<'de> Visitor<'de> for V {
            type Value = StringVal;

            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("a JSON value")
            }

            fn visit_str<E: de::Error>(self, v: &str) -> Result<Self::Value, E> {
                Ok(StringVal::Value(v.to_owned()))
            }

            fn visit_string<E: de::Error>(self, v: String) -> Result<Self::Value, E> {
                Ok(StringVal::Value(v))
            }

            fn visit_unit<E: de::Error>(self) -> Result<Self::Value, E> {
                Ok(StringVal::Null)
            }

            fn visit_none<E: de::Error>(self) -> Result<Self::Value, E> {
                Ok(StringVal::Null)
            }

            fn visit_bool<E: de::Error>(self, _: bool) -> Result<Self::Value, E> {
                Ok(StringVal::WrongType)
            }

            fn visit_i64<E: de::Error>(self, _: i64) -> Result<Self::Value, E> {
                Ok(StringVal::WrongType)
            }

            fn visit_u64<E: de::Error>(self, _: u64) -> Result<Self::Value, E> {
                Ok(StringVal::WrongType)
            }

            fn visit_f64<E: de::Error>(self, _: f64) -> Result<Self::Value, E> {
                Ok(StringVal::WrongType)
            }

            fn visit_seq<A: SeqAccess<'de>>(self, seq: A) -> Result<Self::Value, A::Error> {
                drain_seq(seq)?;
                Ok(StringVal::WrongType)
            }

            fn visit_map<A: MapAccess<'de>>(self, map: A) -> Result<Self::Value, A::Error> {
                drain_map(map)?;
                Ok(StringVal::WrongType)
            }
        }
        deserializer.deserialize_any(V)
    }
}

/// Streamed state of an integer-typed JSON field (`i64`).
#[derive(Debug, Default)]
pub enum IntVal {
    #[default]
    Absent,
    Null,
    Int(i64),
    /// Passes `expect_integer` and numeric range validation (e.g. `1.0` or
    /// `u64 > i64::MAX`), then fails decode into `i64` with `ParseError::Decode`.
    DecodeFail(f64),
    WrongType,
}

impl IntVal {
    #[inline]
    pub fn is_absent(&self) -> bool {
        matches!(self, Self::Absent)
    }

    #[inline]
    pub fn is_absent_or_null(&self) -> bool {
        matches!(self, Self::Absent | Self::Null)
    }

    #[inline]
    pub fn is_null(&self) -> bool {
        matches!(self, Self::Null)
    }

    #[inline]
    pub fn as_validation_f64(&self) -> Option<f64> {
        match *self {
            #[allow(clippy::cast_precision_loss)]
            Self::Int(v) => Some(v as f64),
            Self::DecodeFail(v) => Some(v),
            _ => None,
        }
    }
}

/// `DeserializeSeed` reading a JSON integer directly without `serde_json::Value`.
#[derive(Clone, Copy, Default)]
pub struct IntSlot;

impl<'de> DeserializeSeed<'de> for IntSlot {
    type Value = IntVal;

    fn deserialize<D: Deserializer<'de>>(self, deserializer: D) -> Result<Self::Value, D::Error> {
        struct V;
        impl<'de> Visitor<'de> for V {
            type Value = IntVal;

            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("a JSON value")
            }

            fn visit_i64<E: de::Error>(self, v: i64) -> Result<Self::Value, E> {
                Ok(IntVal::Int(v))
            }

            fn visit_u64<E: de::Error>(self, v: u64) -> Result<Self::Value, E> {
                match i64::try_from(v) {
                    Ok(i) => Ok(IntVal::Int(i)),
                    #[allow(clippy::cast_precision_loss)]
                    Err(_) => Ok(IntVal::DecodeFail(v as f64)),
                }
            }

            fn visit_f64<E: de::Error>(self, v: f64) -> Result<Self::Value, E> {
                if v.is_finite() && v.fract() == 0.0 {
                    Ok(IntVal::DecodeFail(v))
                } else {
                    Ok(IntVal::WrongType)
                }
            }

            fn visit_unit<E: de::Error>(self) -> Result<Self::Value, E> {
                Ok(IntVal::Null)
            }

            fn visit_none<E: de::Error>(self) -> Result<Self::Value, E> {
                Ok(IntVal::Null)
            }

            fn visit_bool<E: de::Error>(self, _: bool) -> Result<Self::Value, E> {
                Ok(IntVal::WrongType)
            }

            fn visit_str<E: de::Error>(self, _: &str) -> Result<Self::Value, E> {
                Ok(IntVal::WrongType)
            }

            fn visit_seq<A: SeqAccess<'de>>(self, seq: A) -> Result<Self::Value, A::Error> {
                drain_seq(seq)?;
                Ok(IntVal::WrongType)
            }

            fn visit_map<A: MapAccess<'de>>(self, map: A) -> Result<Self::Value, A::Error> {
                if let Some(raw) = try_arbitrary_precision_number(map)? {
                    if let Ok(i) = raw.parse::<i64>() {
                        return Ok(IntVal::Int(i));
                    }
                    if let Ok(u) = raw.parse::<u64>() {
                        #[allow(clippy::cast_precision_loss)]
                        return Ok(IntVal::DecodeFail(u as f64));
                    }
                    if let Ok(f) = raw.parse::<f64>() {
                        if f.is_finite() && f.fract() == 0.0 {
                            return Ok(IntVal::DecodeFail(f));
                        }
                    }
                }
                Ok(IntVal::WrongType)
            }
        }
        deserializer.deserialize_any(V)
    }
}

/// Streamed state of a floating-point JSON field (`f64`).
#[derive(Debug, Default)]
pub enum FloatVal {
    #[default]
    Absent,
    Null,
    Value(f64),
    WrongType,
}

impl FloatVal {
    #[inline]
    pub fn is_absent(&self) -> bool {
        matches!(self, Self::Absent)
    }

    #[inline]
    pub fn is_absent_or_null(&self) -> bool {
        matches!(self, Self::Absent | Self::Null)
    }

    #[inline]
    pub fn is_null(&self) -> bool {
        matches!(self, Self::Null)
    }
}

/// `DeserializeSeed` reading a JSON finite number directly without `serde_json::Value`.
#[derive(Clone, Copy, Default)]
pub struct FloatSlot;

impl<'de> DeserializeSeed<'de> for FloatSlot {
    type Value = FloatVal;

    fn deserialize<D: Deserializer<'de>>(self, deserializer: D) -> Result<Self::Value, D::Error> {
        struct V;
        impl<'de> Visitor<'de> for V {
            type Value = FloatVal;

            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("a JSON value")
            }

            #[allow(clippy::cast_precision_loss)]
            fn visit_i64<E: de::Error>(self, v: i64) -> Result<Self::Value, E> {
                Ok(FloatVal::Value(v as f64))
            }

            #[allow(clippy::cast_precision_loss)]
            fn visit_u64<E: de::Error>(self, v: u64) -> Result<Self::Value, E> {
                Ok(FloatVal::Value(v as f64))
            }

            fn visit_f64<E: de::Error>(self, v: f64) -> Result<Self::Value, E> {
                if v.is_finite() {
                    Ok(FloatVal::Value(v))
                } else {
                    Ok(FloatVal::WrongType)
                }
            }

            fn visit_unit<E: de::Error>(self) -> Result<Self::Value, E> {
                Ok(FloatVal::Null)
            }

            fn visit_none<E: de::Error>(self) -> Result<Self::Value, E> {
                Ok(FloatVal::Null)
            }

            fn visit_bool<E: de::Error>(self, _: bool) -> Result<Self::Value, E> {
                Ok(FloatVal::WrongType)
            }

            fn visit_str<E: de::Error>(self, _: &str) -> Result<Self::Value, E> {
                Ok(FloatVal::WrongType)
            }

            fn visit_seq<A: SeqAccess<'de>>(self, seq: A) -> Result<Self::Value, A::Error> {
                drain_seq(seq)?;
                Ok(FloatVal::WrongType)
            }

            fn visit_map<A: MapAccess<'de>>(self, map: A) -> Result<Self::Value, A::Error> {
                if let Some(raw) = try_arbitrary_precision_number(map)? {
                    if let Ok(f) = raw.parse::<f64>() {
                        if f.is_finite() {
                            return Ok(FloatVal::Value(f));
                        }
                    }
                }
                Ok(FloatVal::WrongType)
            }
        }
        deserializer.deserialize_any(V)
    }
}

/// Streamed state of a boolean JSON field.
#[derive(Debug, Default)]
pub enum BoolVal {
    #[default]
    Absent,
    Null,
    Value(bool),
    WrongType,
}

impl BoolVal {
    #[inline]
    pub fn is_absent(&self) -> bool {
        matches!(self, Self::Absent)
    }

    #[inline]
    pub fn is_absent_or_null(&self) -> bool {
        matches!(self, Self::Absent | Self::Null)
    }

    #[inline]
    pub fn is_null(&self) -> bool {
        matches!(self, Self::Null)
    }
}

/// `DeserializeSeed` reading a JSON boolean directly without `serde_json::Value`.
#[derive(Clone, Copy, Default)]
pub struct BoolSlot;

impl<'de> DeserializeSeed<'de> for BoolSlot {
    type Value = BoolVal;

    fn deserialize<D: Deserializer<'de>>(self, deserializer: D) -> Result<Self::Value, D::Error> {
        struct V;
        impl<'de> Visitor<'de> for V {
            type Value = BoolVal;

            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("a JSON value")
            }

            fn visit_bool<E: de::Error>(self, v: bool) -> Result<Self::Value, E> {
                Ok(BoolVal::Value(v))
            }

            fn visit_unit<E: de::Error>(self) -> Result<Self::Value, E> {
                Ok(BoolVal::Null)
            }

            fn visit_none<E: de::Error>(self) -> Result<Self::Value, E> {
                Ok(BoolVal::Null)
            }

            fn visit_i64<E: de::Error>(self, _: i64) -> Result<Self::Value, E> {
                Ok(BoolVal::WrongType)
            }

            fn visit_u64<E: de::Error>(self, _: u64) -> Result<Self::Value, E> {
                Ok(BoolVal::WrongType)
            }

            fn visit_f64<E: de::Error>(self, _: f64) -> Result<Self::Value, E> {
                Ok(BoolVal::WrongType)
            }

            fn visit_str<E: de::Error>(self, _: &str) -> Result<Self::Value, E> {
                Ok(BoolVal::WrongType)
            }

            fn visit_seq<A: SeqAccess<'de>>(self, seq: A) -> Result<Self::Value, A::Error> {
                drain_seq(seq)?;
                Ok(BoolVal::WrongType)
            }

            fn visit_map<A: MapAccess<'de>>(self, map: A) -> Result<Self::Value, A::Error> {
                drain_map(map)?;
                Ok(BoolVal::WrongType)
            }
        }
        deserializer.deserialize_any(V)
    }
}

/// Streamed state of a string-backed enum JSON field (zero `String` allocation).
#[derive(Debug, Default)]
pub enum EnumVal<E> {
    #[default]
    Absent,
    Null,
    Value(E),
    WrongType,
    InvalidEnum,
}

impl<E> EnumVal<E> {
    #[inline]
    pub fn is_absent(&self) -> bool {
        matches!(self, Self::Absent)
    }

    #[inline]
    pub fn is_absent_or_null(&self) -> bool {
        matches!(self, Self::Absent | Self::Null)
    }

    #[inline]
    pub fn is_null(&self) -> bool {
        matches!(self, Self::Null)
    }
}

/// `DeserializeSeed` matching a JSON string directly against an enum's wire
/// values with zero heap allocation.
pub struct EnumSlot<E> {
    parse: fn(&str) -> Option<E>,
}

impl<E> Clone for EnumSlot<E> {
    fn clone(&self) -> Self {
        *self
    }
}

impl<E> Copy for EnumSlot<E> {}

impl<E> EnumSlot<E> {
    #[inline]
    pub const fn new(parse: fn(&str) -> Option<E>) -> Self {
        Self { parse }
    }
}

impl<'de, E> DeserializeSeed<'de> for EnumSlot<E> {
    type Value = EnumVal<E>;

    fn deserialize<D: Deserializer<'de>>(self, deserializer: D) -> Result<Self::Value, D::Error> {
        struct V<E>(fn(&str) -> Option<E>);
        impl<'de, E> Visitor<'de> for V<E> {
            type Value = EnumVal<E>;

            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("a JSON value")
            }

            fn visit_str<Err: de::Error>(self, v: &str) -> Result<Self::Value, Err> {
                match (self.0)(v) {
                    Some(member) => Ok(EnumVal::Value(member)),
                    None => Ok(EnumVal::InvalidEnum),
                }
            }

            fn visit_unit<Err: de::Error>(self) -> Result<Self::Value, Err> {
                Ok(EnumVal::Null)
            }

            fn visit_none<Err: de::Error>(self) -> Result<Self::Value, Err> {
                Ok(EnumVal::Null)
            }

            fn visit_bool<Err: de::Error>(self, _: bool) -> Result<Self::Value, Err> {
                Ok(EnumVal::WrongType)
            }

            fn visit_i64<Err: de::Error>(self, _: i64) -> Result<Self::Value, Err> {
                Ok(EnumVal::WrongType)
            }

            fn visit_u64<Err: de::Error>(self, _: u64) -> Result<Self::Value, Err> {
                Ok(EnumVal::WrongType)
            }

            fn visit_f64<Err: de::Error>(self, _: f64) -> Result<Self::Value, Err> {
                Ok(EnumVal::WrongType)
            }

            fn visit_seq<A: SeqAccess<'de>>(self, seq: A) -> Result<Self::Value, A::Error> {
                drain_seq(seq)?;
                Ok(EnumVal::WrongType)
            }

            fn visit_map<A: MapAccess<'de>>(self, map: A) -> Result<Self::Value, A::Error> {
                drain_map(map)?;
                Ok(EnumVal::WrongType)
            }
        }
        deserializer.deserialize_any(V(self.parse))
    }
}

/// Streamed state of a 1D list JSON field.
#[derive(Debug, Default)]
pub enum ListVal<T> {
    #[default]
    Absent,
    Null,
    Items(Vec<T>),
    WrongType,
}

impl<T> ListVal<T> {
    #[inline]
    pub fn is_absent(&self) -> bool {
        matches!(self, Self::Absent)
    }

    #[inline]
    pub fn is_absent_or_null(&self) -> bool {
        matches!(self, Self::Absent | Self::Null)
    }
}

/// `DeserializeSeed` streaming a JSON array directly into `Vec<S::Value>`.
#[derive(Clone, Copy)]
pub struct ListSlot<S>(pub S);

impl<'de, S> DeserializeSeed<'de> for ListSlot<S>
where
    S: DeserializeSeed<'de> + Copy,
{
    type Value = ListVal<S::Value>;

    fn deserialize<D: Deserializer<'de>>(self, deserializer: D) -> Result<Self::Value, D::Error> {
        struct V<S>(S);
        impl<'de, S> Visitor<'de> for V<S>
        where
            S: DeserializeSeed<'de> + Copy,
        {
            type Value = ListVal<S::Value>;

            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("a JSON value")
            }

            fn visit_seq<A: SeqAccess<'de>>(self, mut seq: A) -> Result<Self::Value, A::Error> {
                let mut items = Vec::with_capacity(seq.size_hint().unwrap_or(0));
                while let Some(item) = seq.next_element_seed(self.0)? {
                    items.push(item);
                }
                Ok(ListVal::Items(items))
            }

            fn visit_unit<E: de::Error>(self) -> Result<Self::Value, E> {
                Ok(ListVal::Null)
            }

            fn visit_none<E: de::Error>(self) -> Result<Self::Value, E> {
                Ok(ListVal::Null)
            }

            fn visit_bool<E: de::Error>(self, _: bool) -> Result<Self::Value, E> {
                Ok(ListVal::WrongType)
            }

            fn visit_i64<E: de::Error>(self, _: i64) -> Result<Self::Value, E> {
                Ok(ListVal::WrongType)
            }

            fn visit_u64<E: de::Error>(self, _: u64) -> Result<Self::Value, E> {
                Ok(ListVal::WrongType)
            }

            fn visit_f64<E: de::Error>(self, _: f64) -> Result<Self::Value, E> {
                Ok(ListVal::WrongType)
            }

            fn visit_str<E: de::Error>(self, _: &str) -> Result<Self::Value, E> {
                Ok(ListVal::WrongType)
            }

            fn visit_map<A: MapAccess<'de>>(self, map: A) -> Result<Self::Value, A::Error> {
                drain_map(map)?;
                Ok(ListVal::WrongType)
            }
        }
        deserializer.deserialize_any(V(self.0))
    }
}

/// Streamed state of a nested JSON object field.
#[derive(Debug, Default)]
pub enum ObjectVal<T> {
    #[default]
    Absent,
    Null,
    Object(T),
    WrongType,
}

impl<T> ObjectVal<T> {
    #[inline]
    pub fn is_absent(&self) -> bool {
        matches!(self, Self::Absent)
    }

    #[inline]
    pub fn is_absent_or_null(&self) -> bool {
        matches!(self, Self::Absent | Self::Null)
    }

    #[inline]
    pub fn is_null(&self) -> bool {
        matches!(self, Self::Null)
    }
}

/// Streamed state of a string-keyed JSON map field (`HashMap` / `BTreeMap`).
#[derive(Debug, Default)]
pub enum MapVal<T> {
    #[default]
    Absent,
    Null,
    Entries(Vec<(String, T)>),
    WrongType,
}

impl<T> MapVal<T> {
    #[inline]
    pub fn is_absent(&self) -> bool {
        matches!(self, Self::Absent)
    }

    #[inline]
    pub fn is_absent_or_null(&self) -> bool {
        matches!(self, Self::Absent | Self::Null)
    }
}

/// `DeserializeSeed` streaming a JSON object map directly into
/// `Vec<(String, S::Value)>` without building a `serde_json::Value` DOM,
/// preserving `serde_json::Map` last-wins duplicate-key semantics and key
/// ordering.
#[derive(Clone, Copy)]
pub struct MapSlot<S>(pub S);

impl<'de, S> DeserializeSeed<'de> for MapSlot<S>
where
    S: DeserializeSeed<'de> + Copy,
{
    type Value = MapVal<S::Value>;

    fn deserialize<D: Deserializer<'de>>(self, deserializer: D) -> Result<Self::Value, D::Error> {
        struct V<S>(S);
        impl<'de, S> Visitor<'de> for V<S>
        where
            S: DeserializeSeed<'de> + Copy,
        {
            type Value = MapVal<S::Value>;

            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("a JSON value")
            }

            fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<Self::Value, A::Error> {
                let mut entries: Vec<(String, S::Value)> =
                    Vec::with_capacity(map.size_hint().unwrap_or(0));
                while let Some(key) = map.next_key::<String>()? {
                    let value = map.next_value_seed(self.0)?;
                    if let Some((_, existing)) = entries.iter_mut().find(|(k, _)| *k == key) {
                        *existing = value;
                    } else {
                        entries.push((key, value));
                    }
                }
                if entries.len() > 1 && map_sorts_keys() {
                    entries.sort_by(|a, b| a.0.cmp(&b.0));
                }
                Ok(MapVal::Entries(entries))
            }

            fn visit_unit<E: de::Error>(self) -> Result<Self::Value, E> {
                Ok(MapVal::Null)
            }

            fn visit_none<E: de::Error>(self) -> Result<Self::Value, E> {
                Ok(MapVal::Null)
            }

            fn visit_bool<E: de::Error>(self, _: bool) -> Result<Self::Value, E> {
                Ok(MapVal::WrongType)
            }

            fn visit_i64<E: de::Error>(self, _: i64) -> Result<Self::Value, E> {
                Ok(MapVal::WrongType)
            }

            fn visit_u64<E: de::Error>(self, _: u64) -> Result<Self::Value, E> {
                Ok(MapVal::WrongType)
            }

            fn visit_f64<E: de::Error>(self, _: f64) -> Result<Self::Value, E> {
                Ok(MapVal::WrongType)
            }

            fn visit_str<E: de::Error>(self, _: &str) -> Result<Self::Value, E> {
                Ok(MapVal::WrongType)
            }

            fn visit_seq<A: SeqAccess<'de>>(self, seq: A) -> Result<Self::Value, A::Error> {
                drain_seq(seq)?;
                Ok(MapVal::WrongType)
            }
        }
        deserializer.deserialize_any(V(self.0))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::pattern::Pattern;

    #[derive(Debug, Clone, Copy, PartialEq, Eq)]
    enum Color {
        Red,
        Blue,
    }

    fn parse_color(s: &str) -> Option<Color> {
        match s {
            "red" => Some(Color::Red),
            "blue" => Some(Color::Blue),
            _ => None,
        }
    }

    fn feed<'de, S: DeserializeSeed<'de>>(json: &'de str, seed: S) -> S::Value {
        let mut de = serde_json::Deserializer::from_str(json);
        let val = seed.deserialize(&mut de).unwrap();
        de.end().unwrap();
        val
    }

    #[test]
    fn string_and_bool_slots_distinguish_null_value_and_wrong_type() {
        assert!(matches!(feed(r#""hi""#, StringSlot), StringVal::Value(s) if s == "hi"));
        assert!(matches!(feed("null", StringSlot), StringVal::Null));
        assert!(matches!(feed("123", StringSlot), StringVal::WrongType));
        assert!(matches!(feed("[1,2]", StringSlot), StringVal::WrongType));
        assert!(matches!(
            feed(r#"{"a":1}"#, StringSlot),
            StringVal::WrongType
        ));

        assert!(matches!(feed("true", BoolSlot), BoolVal::Value(true)));
        assert!(matches!(feed("null", BoolSlot), BoolVal::Null));
        assert!(matches!(feed(r#""true""#, BoolSlot), BoolVal::WrongType));
    }

    #[test]
    fn int_and_float_slots_match_validation_semantics() {
        assert!(matches!(feed("-42", IntSlot), IntVal::Int(-42)));
        assert!(matches!(feed("1.0", IntSlot), IntVal::DecodeFail(v) if v == 1.0));
        assert!(matches!(feed("1.5", IntSlot), IntVal::WrongType));
        assert!(matches!(
            feed("18446744073709551615", IntSlot),
            IntVal::DecodeFail(_)
        ));
        assert!(matches!(feed("null", IntSlot), IntVal::Null));
        assert!(matches!(feed(r#""7""#, IntSlot), IntVal::WrongType));

        assert!(matches!(feed("3.25", FloatSlot), FloatVal::Value(v) if (v - 3.25).abs() < 1e-12));
        assert!(matches!(feed("5", FloatSlot), FloatVal::Value(v) if v == 5.0));
        assert!(matches!(feed("null", FloatSlot), FloatVal::Null));
        assert!(matches!(feed("false", FloatSlot), FloatVal::WrongType));
    }

    #[test]
    fn enum_and_list_slots_stream_without_dom() {
        let slot = EnumSlot::new(parse_color);
        assert!(matches!(feed(r#""red""#, slot), EnumVal::Value(Color::Red)));
        assert!(matches!(feed(r#""green""#, slot), EnumVal::InvalidEnum));
        assert!(matches!(feed("7", slot), EnumVal::WrongType));
        assert!(matches!(feed("null", slot), EnumVal::Null));

        let list = feed(r#"["red", null, "green", 1]"#, ListSlot(slot));
        let ListVal::Items(items) = list else {
            panic!("expected items");
        };
        assert_eq!(items.len(), 4);
        assert!(matches!(items[0], EnumVal::Value(Color::Red)));
        assert!(matches!(items[1], EnumVal::Null));
        assert!(matches!(items[2], EnumVal::InvalidEnum));
        assert!(matches!(items[3], EnumVal::WrongType));
        assert!(matches!(feed(r#"{}"#, ListSlot(slot)), ListVal::WrongType));
    }

    #[test]
    fn str_and_num_rules_match_rules_rs() {
        static LOWER: Pattern = Pattern::new("^[a-z]+$");
        static RULES: &[Rule] = &[
            Rule::MinLength(2, "min 2"),
            Rule::MaxLength(4, "max 4"),
            Rule::Pattern(&LOWER, "lower"),
            Rule::Min(1.0, "min 1"),
            Rule::Max(10.0, "max 10"),
        ];
        let mut errors = ValidationErrors::new();
        check_str_rules(&mut errors, "a", "ABCDE", RULES);
        check_num_rules(&mut errors, "b", 11.0, RULES);
        assert_eq!(errors.errors_at("a").map(<[_]>::len), Some(2));
        assert_eq!(errors.errors_at("b").map(<[_]>::len), Some(1));
    }

    #[test]
    fn map_slot_and_discriminator_scanner_work_zero_dom() {
        let map = feed(r#"{"z": 1, "a": 2, "z": 3, "n": null}"#, MapSlot(IntSlot));
        let MapVal::Entries(entries) = map else {
            panic!("expected map entries");
        };
        assert_eq!(entries.len(), 3);
        let z = entries.iter().find(|(k, _)| k == "z").unwrap();
        assert!(matches!(z.1, IntVal::Int(3)));
        let n = entries.iter().find(|(k, _)| k == "n").unwrap();
        assert!(matches!(n.1, IntVal::Null));
        assert!(matches!(feed("[1,2]", MapSlot(IntSlot)), MapVal::WrongType));
        assert!(matches!(feed("null", MapSlot(IntSlot)), MapVal::Null));

        assert_eq!(
            find_discriminator_str(br#"{"a":[1,2],"kind":"card","b":{"x":1}}"#, "kind")
                .unwrap()
                .as_deref(),
            Some("card")
        );
        assert_eq!(
            find_discriminator_str(br#"{"kind":"a","kind":"b"}"#, "kind")
                .unwrap()
                .as_deref(),
            Some("b")
        );
        assert_eq!(
            find_discriminator_str(br#"{"kind":123}"#, "kind").unwrap(),
            None
        );
        assert!(matches!(
            find_discriminator_str(br#"[1,2]"#, "kind"),
            Err(ParseError::NotAnObject)
        ));
        assert!(matches!(
            find_discriminator_str(br#"{"kind":"card""#, "kind"),
            Err(ParseError::Decode(_))
        ));
    }
}
