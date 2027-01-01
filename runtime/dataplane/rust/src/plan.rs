//! Normalized, content-hashed compilation plans lowered from either a
//! superschematic IR [`SchemaDocument`] or a `sqlgen` [`ArrowProjectionDocument`].

use std::collections::BTreeMap;
use std::sync::Arc;

use regex::Regex;
use serde_json::Value;
use sha2::{Digest, Sha256};

use crate::schema::{
    ArrowProjectionDocument, ArrowProjectionField, EnumDef, FieldDef, ScalarDef, SchemaDocument,
    TypeDef,
};
use crate::DataplaneError;

/// Default metadata prefix matching `superschematic.toml` (`metadata_key_prefix`).
pub const DEFAULT_METADATA_KEY_PREFIX: &str = "superschematic.";

/// SHA-256 content digest identifying a compiled [`TypePlan`].
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct SchemaHash(pub [u8; 32]);

impl SchemaHash {
    /// Lowercase hexadecimal representation of the digest.
    pub fn to_hex(&self) -> String {
        let mut out = String::with_capacity(64);
        for byte in self.0 {
            use std::fmt::Write as _;
            let _ = write!(&mut out, "{byte:02x}");
        }
        out
    }
}

/// Wire encoding for `Temporal.DateTime` columns (`@temporalFormat`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum TemporalFormat {
    #[default]
    Iso8601,
    UnixSeconds,
    UnixMillis,
    UnixMicros,
    UnixNanos,
}

impl TemporalFormat {
    fn parse(raw: Option<&str>) -> Result<Self, DataplaneError> {
        match raw.unwrap_or("") {
            "" => Ok(Self::Iso8601),
            "unix" => Ok(Self::UnixSeconds),
            "unix_millis" => Ok(Self::UnixMillis),
            "unix_micros" => Ok(Self::UnixMicros),
            "unix_nanos" => Ok(Self::UnixNanos),
            other => Err(DataplaneError::InvalidSchema(format!(
                "unsupported temporalFormat: {other}"
            ))),
        }
    }

    fn tag(self) -> &'static str {
        match self {
            Self::Iso8601 => "iso8601",
            Self::UnixSeconds => "unix",
            Self::UnixMillis => "unix_millis",
            Self::UnixMicros => "unix_micros",
            Self::UnixNanos => "unix_nanos",
        }
    }
}

/// Fast-path semantic scalar classifier used by both the Cranelift codegen and
/// the zero-alloc scalar runtime helpers.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ScalarKind {
    PlainString,
    Uuid,
    Email,
    Url,
    IpAddress,
    DateTime(TemporalFormat),
    Date,
    Decimal,
    AnyJson,
    StructuredObject,
    StructuredArray,
    Vector,
    Int64,
    Int32,
    Int16,
    Float64,
    Float32,
    Boolean,
}

impl ScalarKind {
    fn tag(self) -> &'static str {
        match self {
            Self::PlainString => "string",
            Self::Uuid => "uuid",
            Self::Email => "email",
            Self::Url => "url",
            Self::IpAddress => "ip",
            Self::DateTime(fmt) => fmt.tag(),
            Self::Date => "date",
            Self::Decimal => "decimal",
            Self::AnyJson => "any_json",
            Self::StructuredObject => "json_object",
            Self::StructuredArray => "json_array",
            Self::Vector => "vector",
            Self::Int64 => "i64",
            Self::Int32 => "i32",
            Self::Int16 => "i16",
            Self::Float64 => "f64",
            Self::Float32 => "f32",
            Self::Boolean => "bool",
        }
    }
}

/// Compiled scalar & `@validate` constraints attached to a field or element.
#[derive(Debug, Default)]
pub struct ValueConstraints {
    pub scalar_canonical: Option<String>,
    pub min_i64: Option<i64>,
    pub max_i64: Option<i64>,
    pub min_f64: Option<f64>,
    pub max_f64: Option<f64>,
    pub min_length: Option<usize>,
    pub max_length: Option<usize>,
    pub scalar_min_length: Option<usize>,
    pub scalar_max_length: Option<usize>,
    pub scalar_pattern: Option<(String, Option<Regex>)>,
    pub field_pattern: Option<(String, Option<Regex>)>,
    pub reserved_words: Vec<String>,
    pub reserved_case_insensitive: bool,
    pub reserved_match_partial: bool,
    pub precision: Option<usize>,
    pub scale: Option<usize>,
    pub dimensions: Option<usize>,
    pub list_min: Option<usize>,
    pub list_max: Option<usize>,
    /// The members of its enum that the value may be, by their wire values;
    /// empty for any.
    pub allowed: Vec<String>,
    pub empty_is_missing: bool,
}

/// Physical value shape for a single field or element.
#[derive(Debug)]
pub enum FieldValueKind {
    Scalar(ScalarKind),
    Enum { name: String, values: Vec<String> },
    Object(Arc<TypePlan>),
    List(Box<FieldValueKind>),
    Grid(Box<FieldValueKind>),
    Map(Box<FieldValueKind>),
    RequiredNull,
}

impl FieldValueKind {
    /// Whether this field can use Cranelift's inline integer fast path
    /// (zero-DOM integer parse + inline register range check + direct sink emit).
    pub fn inline_i64_bounds(
        &self,
        constraints: &ValueConstraints,
    ) -> Option<(Option<i64>, Option<i64>)> {
        match self {
            Self::Scalar(ScalarKind::Int64 | ScalarKind::Int32 | ScalarKind::Int16) => {
                // Combine scalar minimum/maximum and field validateMin/validateMax
                // when the field bounds are exact integers.
                let mut lo = constraints.min_i64;
                let mut hi = constraints.max_i64;
                if let Some(fmin) = constraints.min_f64 {
                    if fmin.fract() == 0.0 && fmin >= i64::MIN as f64 && fmin <= i64::MAX as f64 {
                        #[allow(clippy::cast_possible_truncation)]
                        let v = fmin as i64;
                        lo = Some(lo.map_or(v, |prev| prev.max(v)));
                    } else {
                        return None;
                    }
                }
                if let Some(fmax) = constraints.max_f64 {
                    if fmax.fract() == 0.0 && fmax >= i64::MIN as f64 && fmax <= i64::MAX as f64 {
                        #[allow(clippy::cast_possible_truncation)]
                        let v = fmax as i64;
                        hi = Some(hi.map_or(v, |prev| prev.min(v)));
                    } else {
                        return None;
                    }
                }
                Some((lo, hi))
            }
            _ => None,
        }
    }

    /// Whether this field can use Cranelift's inline `f64` fast path.
    pub fn inline_f64_bounds(
        &self,
        constraints: &ValueConstraints,
    ) -> Option<(Option<f64>, Option<f64>)> {
        match self {
            Self::Scalar(ScalarKind::Float64 | ScalarKind::Float32) => {
                let mut lo = constraints.min_f64;
                let mut hi = constraints.max_f64;
                if let Some(imin) = constraints.min_i64 {
                    #[allow(clippy::cast_precision_loss)]
                    let v = imin as f64;
                    lo = Some(lo.map_or(v, |prev| prev.max(v)));
                }
                if let Some(imax) = constraints.max_i64 {
                    #[allow(clippy::cast_precision_loss)]
                    let v = imax as f64;
                    hi = Some(hi.map_or(v, |prev| prev.min(v)));
                }
                Some((lo, hi))
            }
            _ => None,
        }
    }

    /// Whether this field is a scalar boolean that uses Cranelift's inline bool path.
    pub fn is_inline_bool(&self) -> bool {
        matches!(self, Self::Scalar(ScalarKind::Boolean))
    }
}

/// One compiled field descriptor inside a [`TypePlan`].
#[derive(Debug)]
pub struct FieldPlan {
    pub index: usize,
    pub name: String,
    pub required: bool,
    pub internal_metadata: bool,
    pub default_json: Option<String>,
    pub kind: FieldValueKind,
    pub constraints: ValueConstraints,
    pub metadata: BTreeMap<String, String>,
}

/// Normalized, self-contained compilation plan for one schema type or projection.
#[derive(Debug)]
pub struct TypePlan {
    pub name: String,
    pub strict_json: bool,
    pub allow_unknown_fields: bool,
    pub fields: Vec<FieldPlan>,
    /// Bitmask of required fields, packed 64 fields per `u64` word.
    pub required_mask: Vec<u64>,
    pub metadata: BTreeMap<String, String>,
    pub hash: SchemaHash,
}

impl TypePlan {
    /// Builds a [`TypePlan`] for `type_name` inside a canonical IR [`SchemaDocument`].
    /// A type with a `@check`, or with a field of such a type, is refused.
    pub fn from_ir_schema(doc: &SchemaDocument, type_name: &str) -> Result<Self, DataplaneError> {
        let mut stack = Vec::new();
        Self::build_from_ir(doc, type_name, &mut stack)
    }

    fn build_from_ir(
        doc: &SchemaDocument,
        type_name: &str,
        stack: &mut Vec<String>,
    ) -> Result<Self, DataplaneError> {
        let td = doc.types.get(type_name).ok_or_else(|| {
            DataplaneError::InvalidSchema(format!("type {type_name:?} not found in schema"))
        })?;
        if stack.iter().any(|s| s == type_name) {
            return Err(DataplaneError::InvalidSchema(format!(
                "recursive type cycle through {type_name:?} is not supported in flat plans"
            )));
        }
        stack.push(type_name.to_owned());
        let plan = Self::lower_type_def(doc, td, stack)?;
        stack.pop();
        Ok(plan)
    }

    fn lower_type_def(
        doc: &SchemaDocument,
        td: &TypeDef,
        stack: &mut Vec<String>,
    ) -> Result<Self, DataplaneError> {
        // A plan judges each field alone. A value that breaks a rule over
        // several would pass without a word.
        if let Some(check) = td.checks.first() {
            return Err(DataplaneError::InvalidSchema(format!(
                "type {:?} declares @check {}, which reads several fields, and a compiled plan judges each field alone",
                td.name, check.name
            )));
        }
        let mut fields = Vec::with_capacity(td.fields.len());
        for (index, field) in td.fields.iter().enumerate() {
            fields.push(lower_ir_field(doc, field, index, stack)?);
        }
        Ok(Self::finalize(
            td.name.clone(),
            td.strict_json,
            td.allow_unknown_fields,
            fields,
            BTreeMap::new(),
        ))
    }

    /// Builds a [`TypePlan`] directly from `sqlgen`'s `<pool>.<name>.arrow.json`
    /// projection schema document.
    pub fn from_arrow_projection(
        doc: &ArrowProjectionDocument,
        metadata_prefix: &str,
    ) -> Result<Self, DataplaneError> {
        let type_name = doc
            .metadata
            .get(&format!("{metadata_prefix}projection.type"))
            .or_else(|| {
                doc.metadata
                    .get(&format!("{metadata_prefix}projection.name"))
            })
            .cloned()
            .unwrap_or_else(|| "Projection".to_owned());

        let mut fields = Vec::with_capacity(doc.fields.len());
        for (index, field) in doc.fields.iter().enumerate() {
            fields.push(lower_arrow_field(field, index, metadata_prefix)?);
        }
        Ok(Self::finalize(
            type_name,
            false,
            true,
            fields,
            doc.metadata.clone(),
        ))
    }

    /// Finalizes bitmasks and content hash for a [`TypePlan`].
    pub fn finalize(
        name: String,
        strict_json: bool,
        allow_unknown_fields: bool,
        fields: Vec<FieldPlan>,
        metadata: BTreeMap<String, String>,
    ) -> Self {
        let word_count = fields.len().div_ceil(64).max(1);
        let mut required_mask = vec![0_u64; word_count];
        for f in &fields {
            if f.required && !f.internal_metadata {
                required_mask[f.index / 64] |= 1_u64 << (f.index % 64);
            }
        }
        let hash = compute_plan_hash(&name, strict_json, allow_unknown_fields, &fields, &metadata);
        Self {
            name,
            strict_json,
            allow_unknown_fields,
            fields,
            required_mask,
            metadata,
            hash,
        }
    }

    /// Looks up a field index by name (slow fallback; hot path uses Cranelift `dispatch_field`).
    pub fn field_index(&self, name: &str) -> Option<usize> {
        self.fields.iter().position(|f| f.name == name)
    }
}

fn lower_ir_field(
    doc: &SchemaDocument,
    field: &FieldDef,
    index: usize,
    stack: &mut Vec<String>,
) -> Result<FieldPlan, DataplaneError> {
    if field.required_null {
        return Ok(FieldPlan {
            index,
            name: field.name.clone(),
            required: true,
            internal_metadata: field.internal_metadata,
            default_json: None,
            kind: FieldValueKind::RequiredNull,
            constraints: ValueConstraints::default(),
            metadata: BTreeMap::new(),
        });
    }

    let temporal_fmt = TemporalFormat::parse(field.temporal_format.as_deref())?;
    let mut constraints = ValueConstraints {
        min_f64: field.validate_min,
        max_f64: field.validate_max,
        min_length: field.validate_min_length,
        max_length: field.validate_max_length,
        list_min: field.validate_list_min,
        list_max: field.validate_list_max,
        precision: field
            .validate_precision
            .map(|p| p.saturating_sub(field.validate_scale.unwrap_or(0))),
        scale: field
            .validate_scale
            .or_else(|| field.validate_precision.map(|_| 0)),
        dimensions: field.validate_dimensions,
        allowed: field.validate_in.clone().unwrap_or_default(),
        ..ValueConstraints::default()
    };
    if let Some(pat) = field.validate_pattern.as_deref().filter(|p| !p.is_empty()) {
        constraints.field_pattern = Some((pat.to_owned(), compile_pattern(pat)?));
    }

    let mut metadata = BTreeMap::new();
    let base_kind = lower_base_type(
        doc,
        &field.type_ref.name,
        temporal_fmt,
        &mut constraints,
        &mut metadata,
        stack,
    )?;

    let kind = wrap_collection_kind(
        base_kind,
        field.type_ref.is_array,
        field.type_ref.is_array_of_arrays,
        field.type_ref.is_map,
    );

    Ok(FieldPlan {
        index,
        name: field.name.clone(),
        required: field.required,
        internal_metadata: field.internal_metadata,
        default_json: field.default.clone(),
        kind,
        constraints,
        metadata,
    })
}

fn wrap_collection_kind(
    base: FieldValueKind,
    is_array: bool,
    is_array_of_arrays: bool,
    is_map: bool,
) -> FieldValueKind {
    if is_map {
        let inner = if is_array {
            FieldValueKind::List(Box::new(base))
        } else {
            base
        };
        FieldValueKind::Map(Box::new(inner))
    } else if is_array_of_arrays {
        FieldValueKind::Grid(Box::new(base))
    } else if is_array {
        FieldValueKind::List(Box::new(base))
    } else {
        base
    }
}

fn lower_base_type(
    doc: &SchemaDocument,
    type_name: &str,
    temporal_fmt: TemporalFormat,
    constraints: &mut ValueConstraints,
    metadata: &mut BTreeMap<String, String>,
    stack: &mut Vec<String>,
) -> Result<FieldValueKind, DataplaneError> {
    match type_name {
        "string" => return Ok(FieldValueKind::Scalar(ScalarKind::PlainString)),
        "boolean" | "bool" => return Ok(FieldValueKind::Scalar(ScalarKind::Boolean)),
        "integer" | "int" | "int64" => return Ok(FieldValueKind::Scalar(ScalarKind::Int64)),
        "int32" => return Ok(FieldValueKind::Scalar(ScalarKind::Int32)),
        "int16" => return Ok(FieldValueKind::Scalar(ScalarKind::Int16)),
        "number" | "float" | "float64" => return Ok(FieldValueKind::Scalar(ScalarKind::Float64)),
        "float32" => return Ok(FieldValueKind::Scalar(ScalarKind::Float32)),
        _ => {}
    }

    if let Some(scalar) = doc.scalars.get(type_name) {
        return lower_scalar_def(scalar, temporal_fmt, constraints, metadata);
    }

    if let Some(en) = doc.enums.get(type_name) {
        return Ok(lower_enum_def(en, metadata));
    }

    if doc.types.contains_key(type_name) {
        let nested = TypePlan::build_from_ir(doc, type_name, stack)?;
        return Ok(FieldValueKind::Object(Arc::new(nested)));
    }

    // Fallback: classify well-known canonical scalar names even when the IR
    // snippet did not embed the full `scalars` catalog.
    if let Some(kind) = classify_canonical_scalar(type_name, temporal_fmt, None, None) {
        constraints.scalar_canonical = Some(type_name.to_owned());
        return Ok(FieldValueKind::Scalar(kind));
    }

    Err(DataplaneError::InvalidSchema(format!(
        "unresolved field type reference: {type_name:?}"
    )))
}

fn lower_enum_def(en: &EnumDef, metadata: &mut BTreeMap<String, String>) -> FieldValueKind {
    let values: Vec<String> = en
        .values
        .iter()
        .map(|v| v.wire_value().to_owned())
        .collect();
    metadata.insert(
        format!("{DEFAULT_METADATA_KEY_PREFIX}enum.name"),
        en.name.clone(),
    );
    metadata.insert(
        format!("{DEFAULT_METADATA_KEY_PREFIX}enum.values"),
        values.join(","),
    );
    FieldValueKind::Enum {
        name: en.name.clone(),
        values,
    }
}

fn lower_scalar_def(
    scalar: &ScalarDef,
    temporal_fmt: TemporalFormat,
    constraints: &mut ValueConstraints,
    metadata: &mut BTreeMap<String, String>,
) -> Result<FieldValueKind, DataplaneError> {
    constraints.scalar_canonical = Some(scalar.name.clone());
    constraints.min_i64 = scalar.minimum;
    constraints.max_i64 = scalar.maximum;
    constraints.scalar_min_length = scalar.min_length.filter(|&v| v > 0);
    constraints.scalar_max_length = scalar.max_length.filter(|&v| v > 0);
    constraints
        .reserved_words
        .clone_from(&scalar.reserved_words);
    constraints.reserved_case_insensitive = scalar.reserved_words_case_insensitive;
    constraints.reserved_match_partial = scalar.reserved_words_match_partial;
    if let Some(pat) = scalar.pattern.as_deref().filter(|p| !p.is_empty()) {
        constraints.scalar_pattern = Some((pat.to_owned(), compile_pattern(pat)?));
    }

    metadata.insert(
        format!("{DEFAULT_METADATA_KEY_PREFIX}scalar.canonical_name"),
        scalar.name.clone(),
    );
    if !scalar.primitive.is_empty() {
        metadata.insert(
            format!("{DEFAULT_METADATA_KEY_PREFIX}scalar.primitive"),
            scalar.primitive.clone(),
        );
    }
    if let Some(sql) = scalar.type_mappings.get("sql") {
        metadata.insert(
            format!("{DEFAULT_METADATA_KEY_PREFIX}scalar.sql_type"),
            sql.clone(),
        );
    }

    let kind = if scalar.is_any_json() {
        ScalarKind::AnyJson
    } else if let Some(structured) = scalar.structured_json_type() {
        if scalar.name == "Embedding.Vector" {
            ScalarKind::Vector
        } else if structured == "array" {
            ScalarKind::StructuredArray
        } else {
            ScalarKind::StructuredObject
        }
    } else if let Some(classified) = classify_canonical_scalar(
        &scalar.name,
        temporal_fmt,
        scalar.type_mappings.get("json_schema").map(String::as_str),
        scalar.type_mappings.get("sql").map(String::as_str),
    ) {
        classified
    } else {
        match scalar.language_primitive.as_str() {
            "boolean" => ScalarKind::Boolean,
            "number" => {
                if scalar.type_mappings.get("json_schema").map(String::as_str) == Some("integer")
                    || scalar.primitive.eq_ignore_ascii_case("int")
                {
                    ScalarKind::Int64
                } else {
                    ScalarKind::Float64
                }
            }
            _ => ScalarKind::PlainString,
        }
    };

    // Match rustgen: required string scalars with minLength/pattern or custom
    // validation treat empty strings as missing only when configured; preserve
    // exact parity rules.
    if matches!(
        kind,
        ScalarKind::PlainString
            | ScalarKind::Uuid
            | ScalarKind::Email
            | ScalarKind::Url
            | ScalarKind::IpAddress
            | ScalarKind::DateTime(_)
            | ScalarKind::Date
            | ScalarKind::Decimal
    ) && (scalar.min_length.unwrap_or(0) > 0 || scalar.has_custom_validate)
    {
        constraints.empty_is_missing = true;
    }

    Ok(FieldValueKind::Scalar(kind))
}

fn classify_canonical_scalar(
    name: &str,
    temporal_fmt: TemporalFormat,
    json_schema: Option<&str>,
    sql_type: Option<&str>,
) -> Option<ScalarKind> {
    match name {
        "Identity.UUID" => Some(ScalarKind::Uuid),
        "Contact.Email" => Some(ScalarKind::Email),
        "Network.Url" | "Network.URL" | "Web.URL" => Some(ScalarKind::Url),
        "Network.IpAddress" | "Network.IPAddress" => Some(ScalarKind::IpAddress),
        "Temporal.DateTime" | "Temporal.Timestamp" => Some(ScalarKind::DateTime(temporal_fmt)),
        "Temporal.Date" => Some(ScalarKind::Date),
        "Generic.Decimal" => Some(ScalarKind::Decimal),
        "Generic.JSON" => Some(ScalarKind::AnyJson),
        "Generic.StringMap" | "Geo.Location" => Some(ScalarKind::StructuredObject),
        "Embedding.Vector" => Some(ScalarKind::Vector),
        "Generic.Int64" | "Finance.SignedMoney" | "Finance.Money" => Some(ScalarKind::Int64),
        "Generic.Int32" => Some(ScalarKind::Int32),
        "Generic.Int16" => Some(ScalarKind::Int16),
        "Generic.Float64" | "Generic.Probability" => Some(ScalarKind::Float64),
        "Generic.Float32" => Some(ScalarKind::Float32),
        "Generic.Boolean" => Some(ScalarKind::Boolean),
        _ => match (json_schema, sql_type) {
            (Some("integer"), Some("SMALLINT")) => Some(ScalarKind::Int16),
            (Some("integer"), Some("INTEGER" | "INT")) => Some(ScalarKind::Int32),
            (Some("integer"), _) => Some(ScalarKind::Int64),
            (Some("number"), Some("REAL" | "FLOAT4")) => Some(ScalarKind::Float32),
            (Some("number"), _) => Some(ScalarKind::Float64),
            (Some("boolean"), _) => Some(ScalarKind::Boolean),
            (Some("any"), _) => Some(ScalarKind::AnyJson),
            _ => None,
        },
    }
}

fn lower_arrow_field(
    field: &ArrowProjectionField,
    index: usize,
    prefix: &str,
) -> Result<FieldPlan, DataplaneError> {
    let mut constraints = ValueConstraints::default();
    let scalar_name = field
        .metadata
        .get(&format!("{prefix}scalar.canonical_name"))
        .cloned();
    if let Some(ref canonical) = scalar_name {
        constraints.scalar_canonical = Some(canonical.clone());
    }
    if let Some(min_s) = field.metadata.get(&format!("{prefix}scalar.min_length")) {
        constraints.scalar_min_length = min_s.parse::<usize>().ok().filter(|&v| v > 0);
    }
    if let Some(max_s) = field.metadata.get(&format!("{prefix}scalar.max_length")) {
        constraints.scalar_max_length = max_s.parse::<usize>().ok().filter(|&v| v > 0);
    }
    if let Some(pat) = field
        .metadata
        .get(&format!("{prefix}scalar.pattern"))
        .filter(|p| !p.is_empty())
    {
        constraints.scalar_pattern = Some((pat.clone(), compile_pattern(pat)?));
    }

    let kind = if let (Some(enum_name), Some(enum_vals)) = (
        field.metadata.get(&format!("{prefix}enum.name")),
        field.metadata.get(&format!("{prefix}enum.values")),
    ) {
        let base = FieldValueKind::Enum {
            name: enum_name.clone(),
            values: enum_vals
                .split(',')
                .filter(|s| !s.is_empty())
                .map(str::to_owned)
                .collect(),
        };
        if field.data_type.get("List").is_some() {
            FieldValueKind::List(Box::new(base))
        } else {
            base
        }
    } else {
        lower_arrow_data_type(&field.data_type, scalar_name.as_deref(), prefix)?
    };

    Ok(FieldPlan {
        index,
        name: field.name.clone(),
        required: !field.nullable,
        internal_metadata: false,
        default_json: None,
        kind,
        constraints,
        metadata: field.metadata.clone(),
    })
}

fn lower_arrow_data_type(
    dt: &Value,
    scalar_name: Option<&str>,
    prefix: &str,
) -> Result<FieldValueKind, DataplaneError> {
    if let Some(s) = dt.as_str() {
        let kind = match s {
            "Int64" => ScalarKind::Int64,
            "Int32" => ScalarKind::Int32,
            "Int16" => ScalarKind::Int16,
            "Float64" => ScalarKind::Float64,
            "Float32" => ScalarKind::Float32,
            "Boolean" => ScalarKind::Boolean,
            "Date32" => ScalarKind::Date,
            "Utf8" | "LargeUtf8" | "Binary" => scalar_name
                .and_then(|n| classify_canonical_scalar(n, TemporalFormat::Iso8601, None, None))
                .unwrap_or(ScalarKind::PlainString),
            other => {
                return Err(DataplaneError::InvalidSchema(format!(
                    "unsupported Arrow data_type: {other}"
                )));
            }
        };
        return Ok(FieldValueKind::Scalar(kind));
    }

    if let Some(obj) = dt.as_object() {
        if obj.contains_key("Timestamp") {
            return Ok(FieldValueKind::Scalar(ScalarKind::DateTime(
                TemporalFormat::Iso8601,
            )));
        }
        if obj.contains_key("Time64") {
            return Ok(FieldValueKind::Scalar(ScalarKind::PlainString));
        }
        if let Some(item) = obj.get("List") {
            let item_dt = item.get("data_type").ok_or_else(|| {
                DataplaneError::InvalidSchema("Arrow List field missing data_type".to_owned())
            })?;
            let inner = lower_arrow_data_type(item_dt, scalar_name, prefix)?;
            return Ok(FieldValueKind::List(Box::new(inner)));
        }
        if let Some(children) = obj.get("Struct").and_then(Value::as_array) {
            let mut sub_fields = Vec::with_capacity(children.len());
            for (idx, child) in children.iter().enumerate() {
                let parsed: ArrowProjectionField =
                    serde_json::from_value(child.clone()).map_err(|err| {
                        DataplaneError::InvalidSchema(format!("invalid Struct child field: {err}"))
                    })?;
                sub_fields.push(lower_arrow_field(&parsed, idx, prefix)?);
            }
            let nested = TypePlan::finalize(
                "Struct".to_owned(),
                false,
                true,
                sub_fields,
                BTreeMap::new(),
            );
            return Ok(FieldValueKind::Object(Arc::new(nested)));
        }
    }

    Err(DataplaneError::InvalidSchema(format!(
        "unsupported Arrow data_type JSON: {dt}"
    )))
}

fn compile_pattern(source: &str) -> Result<Option<Regex>, DataplaneError> {
    let translated = superschematic_schema_runtime::translate_pattern(source);
    // Match `superschematic_schema_runtime::Pattern`: a pattern that does not
    // compile matches nothing rather than aborting schema load.
    Ok(Regex::new(&translated).ok())
}

fn compute_plan_hash(
    name: &str,
    strict_json: bool,
    allow_unknown_fields: bool,
    fields: &[FieldPlan],
    metadata: &BTreeMap<String, String>,
) -> SchemaHash {
    let mut hasher = Sha256::new();
    hasher.update(b"superschematic-dataplane-plan-v2\0");
    hasher.update(name.as_bytes());
    hasher.update([u8::from(strict_json), u8::from(allow_unknown_fields)]);
    hash_fields(&mut hasher, fields);
    hash_metadata(&mut hasher, metadata);
    let digest = hasher.finalize();
    let mut bytes = [0_u8; 32];
    bytes.copy_from_slice(&digest);
    SchemaHash(bytes)
}

// Arrow exposes both schema and field metadata. BTreeMap provides a stable
// order and length prefixes keep arbitrary keys and values unambiguous.
fn hash_metadata(hasher: &mut Sha256, metadata: &BTreeMap<String, String>) {
    hasher.update((metadata.len() as u64).to_le_bytes());
    for (key, value) in metadata {
        for part in [key, value] {
            hasher.update((part.len() as u64).to_le_bytes());
            hasher.update(part.as_bytes());
        }
    }
}

fn hash_fields(hasher: &mut Sha256, fields: &[FieldPlan]) {
    hasher.update((fields.len() as u64).to_le_bytes());
    for f in fields {
        hasher.update(f.name.as_bytes());
        hasher.update([0, u8::from(f.required), u8::from(f.internal_metadata)]);
        if let Some(ref def) = f.default_json {
            hasher.update([1]);
            hasher.update(def.as_bytes());
        } else {
            hasher.update([0]);
        }
        hash_kind(hasher, &f.kind);
        hash_constraints(hasher, &f.constraints);
        hash_metadata(hasher, &f.metadata);
    }
}

fn hash_kind(hasher: &mut Sha256, kind: &FieldValueKind) {
    match kind {
        FieldValueKind::Scalar(sk) => {
            hasher.update([1]);
            hasher.update(sk.tag().as_bytes());
        }
        FieldValueKind::Enum { name, values } => {
            hasher.update([2]);
            hasher.update(name.as_bytes());
            for v in values {
                hasher.update([0]);
                hasher.update(v.as_bytes());
            }
        }
        FieldValueKind::Object(sub) => {
            hasher.update([3]);
            hasher.update(sub.hash.0);
        }
        FieldValueKind::List(inner) => {
            hasher.update([4]);
            hash_kind(hasher, inner);
        }
        FieldValueKind::Grid(inner) => {
            hasher.update([5]);
            hash_kind(hasher, inner);
        }
        FieldValueKind::Map(inner) => {
            hasher.update([6]);
            hash_kind(hasher, inner);
        }
        FieldValueKind::RequiredNull => {
            hasher.update([7]);
        }
    }
}

fn hash_constraints(hasher: &mut Sha256, c: &ValueConstraints) {
    if let Some(ref name) = c.scalar_canonical {
        hasher.update(name.as_bytes());
    }
    hasher.update([0]);
    if let Some(v) = c.min_i64 {
        hasher.update([1]);
        hasher.update(v.to_le_bytes());
    }
    if let Some(v) = c.max_i64 {
        hasher.update([2]);
        hasher.update(v.to_le_bytes());
    }
    if let Some(v) = c.min_f64 {
        hasher.update([3]);
        hasher.update(v.to_bits().to_le_bytes());
    }
    if let Some(v) = c.max_f64 {
        hasher.update([4]);
        hasher.update(v.to_bits().to_le_bytes());
    }
    if let Some(v) = c.min_length {
        hasher.update([5]);
        hasher.update((v as u64).to_le_bytes());
    }
    if let Some(v) = c.max_length {
        hasher.update([6]);
        hasher.update((v as u64).to_le_bytes());
    }
    if let Some(v) = c.scalar_min_length {
        hasher.update([7]);
        hasher.update((v as u64).to_le_bytes());
    }
    if let Some(v) = c.scalar_max_length {
        hasher.update([8]);
        hasher.update((v as u64).to_le_bytes());
    }
    if let Some((ref p, _)) = c.scalar_pattern {
        hasher.update([9]);
        hasher.update(p.as_bytes());
    }
    if let Some((ref p, _)) = c.field_pattern {
        hasher.update([10]);
        hasher.update(p.as_bytes());
    }
    for w in &c.reserved_words {
        hasher.update([11]);
        hasher.update(w.as_bytes());
    }
    hasher.update([
        u8::from(c.reserved_case_insensitive),
        u8::from(c.reserved_match_partial),
        u8::from(c.empty_is_missing),
    ]);
    if let Some(v) = c.precision {
        hasher.update([12]);
        hasher.update((v as u64).to_le_bytes());
    }
    if let Some(v) = c.scale {
        hasher.update([13]);
        hasher.update((v as u64).to_le_bytes());
    }
    if let Some(v) = c.dimensions {
        hasher.update([14]);
        hasher.update((v as u64).to_le_bytes());
    }
    if let Some(v) = c.list_min {
        hasher.update([15]);
        hasher.update((v as u64).to_le_bytes());
    }
    if let Some(v) = c.list_max {
        hasher.update([16]);
        hasher.update((v as u64).to_le_bytes());
    }
    for member in &c.allowed {
        hasher.update([17]);
        hasher.update((member.len() as u64).to_le_bytes());
        hasher.update(member.as_bytes());
    }
}
