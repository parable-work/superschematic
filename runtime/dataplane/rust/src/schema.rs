//! Deserializers for superschematic Schema IR JSON (`ir.Schema`) and
//! `sqlgen`'s Arrow projection JSON (`<pool>.<name>.arrow.json`).

use std::collections::BTreeMap;

use serde::Deserialize;
use serde_json::Value;

/// Canonical superschematic Schema IR document, as written by
/// `superschematic build --emit-ir` and `validation_parity.json`.
#[derive(Debug, Clone, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SchemaDocument {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub kind: String,
    #[serde(default)]
    pub types: BTreeMap<String, TypeDef>,
    #[serde(default)]
    pub scalars: BTreeMap<String, ScalarDef>,
    #[serde(default)]
    pub enums: BTreeMap<String, EnumDef>,
}

/// One named type definition in the Schema IR.
#[derive(Debug, Clone, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TypeDef {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub role: String,
    #[serde(default)]
    pub fields: Vec<FieldDef>,
    #[serde(default, rename = "strictJSON")]
    pub strict_json: bool,
    #[serde(default)]
    pub allow_unknown_fields: bool,
    #[serde(default)]
    pub checks: Vec<CheckDef>,
}

/// A rule over several fields of one value (`@check`), which a plan refuses.
#[derive(Debug, Clone, Default, Deserialize)]
pub struct CheckDef {
    #[serde(default)]
    pub name: String,
}

/// One field declaration inside a [`TypeDef`].
#[derive(Debug, Clone, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct FieldDef {
    pub name: String,
    #[serde(default)]
    pub type_ref: TypeRef,
    #[serde(default)]
    pub required: bool,
    #[serde(default)]
    pub required_null: bool,
    #[serde(default)]
    pub internal_metadata: bool,
    #[serde(default)]
    pub default: Option<String>,
    #[serde(default)]
    pub temporal_format: Option<String>,
    #[serde(default)]
    pub validate_min: Option<f64>,
    #[serde(default)]
    pub validate_max: Option<f64>,
    #[serde(default)]
    pub validate_min_length: Option<usize>,
    #[serde(default)]
    pub validate_max_length: Option<usize>,
    #[serde(default)]
    pub validate_list_min: Option<usize>,
    #[serde(default)]
    pub validate_list_max: Option<usize>,
    #[serde(default)]
    pub validate_pattern: Option<String>,
    #[serde(default)]
    pub validate_precision: Option<usize>,
    #[serde(default)]
    pub validate_scale: Option<usize>,
    #[serde(default)]
    pub validate_dimensions: Option<usize>,
    /// The members of its enum that the field may hold, by their wire values;
    /// `None` for any.
    #[serde(default)]
    pub validate_in: Option<Vec<String>>,
}

/// Field type reference with array / nested-array / map flags.
#[derive(Debug, Clone, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TypeRef {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub is_array: bool,
    #[serde(default)]
    pub is_array_of_arrays: bool,
    #[serde(default)]
    pub is_map: bool,
}

/// Semantic scalar definition from `ir.ScalarDef`.
#[derive(Debug, Clone, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ScalarDef {
    pub name: String,
    #[serde(default)]
    pub language_primitive: String,
    #[serde(default)]
    pub primitive: String,
    #[serde(default)]
    pub type_mappings: BTreeMap<String, String>,
    #[serde(default)]
    pub min_length: Option<usize>,
    #[serde(default)]
    pub max_length: Option<usize>,
    #[serde(default)]
    pub pattern: Option<String>,
    #[serde(default)]
    pub format: Option<String>,
    #[serde(default)]
    pub case_insensitive: bool,
    #[serde(default)]
    pub reserved_words: Vec<String>,
    #[serde(default)]
    pub reserved_words_case_insensitive: bool,
    #[serde(default)]
    pub reserved_words_match_partial: bool,
    #[serde(default)]
    pub minimum: Option<i64>,
    #[serde(default)]
    pub maximum: Option<i64>,
    #[serde(default)]
    pub has_custom_normalize: bool,
    #[serde(default)]
    pub has_custom_validate: bool,
    #[serde(default)]
    pub has_custom_parse: bool,
}

impl ScalarDef {
    /// Whether the scalar's `json_schema` mapping is `"any"` (`Generic.JSON`).
    pub fn is_any_json(&self) -> bool {
        self.type_mappings.get("json_schema").map(String::as_str) == Some("any")
    }

    /// Whether the scalar represents structured JSON (`"object"` or `"array"`),
    /// matching `ir.ScalarDef.StructuredJSONType`.
    pub fn structured_json_type(&self) -> Option<&str> {
        if self.pattern.as_deref().is_some_and(|p| !p.is_empty())
            || self.min_length.unwrap_or(0) > 0
            || self.max_length.unwrap_or(0) > 0
        {
            return None;
        }
        match self.type_mappings.get("json_schema").map(String::as_str) {
            Some("object") => Some("object"),
            Some("array") => Some("array"),
            _ => None,
        }
    }
}

/// Enum definition from `ir.EnumDef`.
#[derive(Debug, Clone, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct EnumDef {
    pub name: String,
    #[serde(default)]
    pub values: Vec<EnumValueDef>,
}

/// One enum variant from `ir.EnumValueDef`.
#[derive(Debug, Clone, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct EnumValueDef {
    pub name: String,
    #[serde(default)]
    pub serialized_as: Option<String>,
}

impl EnumValueDef {
    /// The wire string accepted and serialized for this enum member.
    pub fn wire_value(&self) -> &str {
        match self.serialized_as.as_deref() {
            Some(v) if !v.is_empty() => v,
            _ => &self.name,
        }
    }
}

/// `sqlgen`'s Arrow projection JSON document (`<pool>.<name>.arrow.json`).
#[derive(Debug, Clone, Deserialize)]
pub struct ArrowProjectionDocument {
    pub fields: Vec<ArrowProjectionField>,
    #[serde(default)]
    pub metadata: BTreeMap<String, String>,
}

/// One field entry inside an [`ArrowProjectionDocument`].
#[derive(Debug, Clone, Deserialize)]
pub struct ArrowProjectionField {
    pub name: String,
    pub data_type: Value,
    #[serde(default)]
    pub nullable: bool,
    #[serde(default)]
    pub metadata: BTreeMap<String, String>,
}
