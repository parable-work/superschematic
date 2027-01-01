//! Opt-in Cranelift JIT acceleration for dynamic schema validation and list
//! filter evaluation (`--features jit`, native hosts only).
//!
//! Compiles published [`Model`] own-field plans and [`Cond`] filter predicates
//! into native `x86_64` / `aarch64` machine code via
//! `superschematic-dataplane-jit`, cached by model and filter shape and
//! pre-warmed on publish. Every fast path preserves 0-diff parity with the
//! pure-Rust interpreter ([`crate::validate`] and [`crate::filter`]), falling
//! back seamlessly on relation joins (`Cond::Through`) or unsupported kinds.

use std::collections::{BTreeMap, HashMap};
use std::hash::{Hash, Hasher};
use std::sync::{Arc, RwLock};

use serde_json::{Map, Value};
use superschematic_dataplane_jit::{
    CmpOp, CompiledFilter, CompiledType, DataplaneEngine, DataplaneError, FieldPlan,
    FieldValueKind, FilterExpr, FilterRowView, ScalarKind, StrOp, TemporalFormat, TypePlan,
    UnknownFields, ValidationErrors, ValueConstraints,
};
use superschematic_rules::ValidationIssue;

use crate::document::{Field, Kind, Model};
use crate::filter::{Cond, Place};
use crate::store::StoredRow;
use crate::validate::{self, Mode, Patched};
use crate::values::{instant_of, uuid_of};

/// One column bound into a [`CompiledFilterKernel`].
#[derive(Clone, Debug, PartialEq)]
struct FilterColumn {
    name: String,
    place: Place,
    kind: Kind,
}

/// Cranelift-compiled validation kernel for a single published [`Model`].
pub struct CompiledModel {
    compiled: Arc<CompiledType>,
}

impl CompiledModel {
    /// Returns the underlying Cranelift [`CompiledType`].
    pub fn compiled_type(&self) -> &Arc<CompiledType> {
        &self.compiled
    }

    /// Validates raw JSON bytes directly through the Cranelift zero-DOM kernel
    /// without constructing a `serde_json::Value` tree.
    pub fn validate_json_bytes(&self, json: &[u8]) -> Result<ValidationErrors, DataplaneError> {
        self.compiled
            .validate_json_bytes(json, UnknownFields::Refuse)
    }

    /// Validates raw JSON create payload bytes directly through the Cranelift
    /// zero-DOM kernel and translates any errors into standard
    /// [`ValidationIssue`] values matching `own_fields(..., Mode::Create)`
    /// error codes (`key`, `owned`, `unknown_field`, `required`, etc.).
    pub fn validate_json_bytes_to_issues(
        &self,
        model: &Model,
        json: &[u8],
    ) -> Result<Vec<ValidationIssue>, DataplaneError> {
        let errs = self.validate_json_bytes(json)?;
        let mut issues = Vec::new();
        for (field, list) in errs.flatten() {
            for err in list {
                if err.validator == "unknown" || err.validator == "unknownField" {
                    push_unexpected_key_issue(model, &field, &mut issues);
                } else {
                    let path = if field.is_empty() {
                        "/".to_owned()
                    } else if field.starts_with('/') {
                        field.clone()
                    } else {
                        format!("/{field}")
                    };
                    issues.push(ValidationIssue::new(path, err.validator, err.message));
                }
            }
        }
        Ok(issues)
    }

    /// Runs `own_fields` validation using the Cranelift-compiled native field
    /// dispatcher (`dispatch_field`) for O(1) key classification while keeping
    /// 0-diff parity with [`validate::own_fields`].
    pub fn own_fields(
        &self,
        model: &Model,
        data: &Map<String, Value>,
        mode: Mode,
    ) -> (Map<String, Value>, Vec<ValidationIssue>) {
        let mut issues = Vec::new();
        let mut out = Map::new();
        let mut values_by_idx: Vec<Option<&Value>> = vec![None; model.fields.len()];

        for (name, val) in data {
            if let Some(idx) = self.compiled.dispatch_field(name.as_bytes()) {
                if idx < values_by_idx.len() {
                    values_by_idx[idx] = Some(val);
                    continue;
                }
            }
            if name != &model.key.name {
                if let Some(given) = validate::given_at_create(model, name, val, mode) {
                    match given {
                        Ok(Some(stored)) => {
                            out.insert(name.clone(), stored);
                        }
                        Ok(None) => {}
                        Err(found) => issues.extend(found),
                    }
                    continue;
                }
            }
            push_unexpected_key_issue(model, name, &mut issues);
        }

        for (idx, field) in model.fields.iter().enumerate() {
            let path = format!("/{}", field.name);
            // As validate::own_fields: a value the store keeps is no
            // write's to give.
            let given = values_by_idx[idx].filter(|_| !field.kept);
            match given {
                None | Some(Value::Null) => {
                    let cleared = given.is_some();
                    apply_missing_or_null(field, &path, mode, cleared, &mut out, &mut issues);
                }
                Some(given) => match validate::value(field, given, &path) {
                    Ok(stored) => {
                        out.insert(field.name.clone(), stored);
                    }
                    Err(found) => issues.extend(found),
                },
            }
        }
        (out, issues)
    }

    /// Runs merge-patch validation using the Cranelift-compiled field
    /// dispatcher, preserving 0-diff parity with [`validate::patched`].
    pub fn patched(
        &self,
        model: &Model,
        before: &Map<String, Value>,
        patch: &Map<String, Value>,
    ) -> Result<Patched, Vec<ValidationIssue>> {
        let (patch, mut issues) = self.own_fields(model, patch, Mode::Patch);
        let fields = superschematic_rules::merge_patch(before, &patch);
        for issue in validate::stored_fields(model, &fields) {
            if !issues.iter().any(|known| known.path == issue.path) {
                issues.push(issue);
            }
        }
        if issues.is_empty() {
            Ok(Patched { patch, fields })
        } else {
            Err(issues)
        }
    }
}

fn push_unexpected_key_issue(model: &Model, name: &str, issues: &mut Vec<ValidationIssue>) {
    if name == model.key.name {
        issues.push(ValidationIssue::new(
            format!("/{name}"),
            "key",
            format!(
                "{name} is {}'s key, which a write does not change",
                model.name
            ),
        ));
    } else if let Some(owned) = model.owned_field(name) {
        let behavior = model
            .use_of(&owned.use_id)
            .map_or("", |used| used.spec.behavior.as_str());
        issues.push(ValidationIssue::new(
            format!("/{name}"),
            "owned",
            format!("{name} is {behavior}'s: only its operations change it"),
        ));
    } else {
        issues.push(ValidationIssue::new(
            format!("/{name}"),
            "unknown_field",
            format!("{} declares no field {name}", model.name),
        ));
    }
}

fn apply_missing_or_null(
    field: &Field,
    path: &str,
    mode: Mode,
    cleared: bool,
    out: &mut Map<String, Value>,
    issues: &mut Vec<ValidationIssue>,
) {
    match mode {
        Mode::Create => {
            if let Some(default) = &field.default {
                match validate::value(field, default, path) {
                    Ok(stored) => {
                        out.insert(field.name.clone(), stored);
                    }
                    Err(found) => issues.extend(found),
                }
            } else if field.required {
                issues.push(ValidationIssue::new(
                    path,
                    "required",
                    format!("{} is required", field.name),
                ));
            }
        }
        Mode::Patch if cleared => {
            if field.required {
                issues.push(ValidationIssue::new(
                    path,
                    "required",
                    format!("{} is required, so a patch cannot clear it", field.name),
                ));
            } else {
                out.insert(field.name.clone(), Value::Null);
            }
        }
        Mode::Patch => {}
    }
}

/// Cranelift-compiled native predicate kernel for a [`Cond`] slice.
pub struct CompiledFilterKernel {
    compiled: Arc<CompiledFilter>,
    columns: Vec<FilterColumn>,
}

impl CompiledFilterKernel {
    /// Evaluates the compiled filter against one [`StoredRow`].
    #[inline]
    pub fn keeps(&self, row: &StoredRow) -> bool {
        let view = StoredRowView {
            row,
            columns: &self.columns,
        };
        self.compiled.eval_row(&view)
    }

    /// Evaluates the compiled filter across a slice of rows, returning the kept
    /// references in input order.
    pub fn filter_rows<'r>(&self, rows: &'r [StoredRow]) -> Vec<&'r StoredRow> {
        let mut kept = Vec::new();
        for row in rows {
            if self.keeps(row) {
                kept.push(row);
            }
        }
        kept
    }

    /// Symbol name of the compiled Cranelift function.
    pub fn symbol(&self) -> &str {
        self.compiled.symbol()
    }
}

struct StoredRowView<'a> {
    row: &'a StoredRow,
    columns: &'a [FilterColumn],
}

impl StoredRowView<'_> {
    #[inline]
    fn value(&self, col: usize) -> Option<&Value> {
        let spec = self.columns.get(col)?;
        match &spec.place {
            Place::Own(name) => self.row.data.get(name),
            Place::Owned(use_id, name) => self
                .row
                .owned
                .get(use_id)
                .and_then(|fields| fields.get(name)),
            Place::Key => None,
        }
        .filter(|v| !v.is_null())
    }
}

impl FilterRowView for StoredRowView<'_> {
    #[inline]
    fn is_null(&self, col: usize) -> bool {
        let Some(spec) = self.columns.get(col) else {
            return true;
        };
        match &spec.place {
            Place::Key => false,
            _ => self.value(col).is_none(),
        }
    }

    #[inline]
    fn get_i64(&self, col: usize) -> Option<i64> {
        let spec = self.columns.get(col)?;
        let val = self.value(col)?;
        match spec.kind {
            Kind::DateTime => instant_of(val),
            Kind::Integer => val.as_i64().or_else(|| {
                val.as_f64()
                    .filter(|n| {
                        n.is_finite() && n.fract() == 0.0 && n.abs() < 9.007_199_254_740_992e15
                    })
                    .map(|n| n as i64)
            }),
            _ => None,
        }
    }

    #[inline]
    fn get_f64(&self, col: usize) -> Option<f64> {
        let val = self.value(col)?;
        val.as_f64().filter(|n| n.is_finite())
    }

    #[inline]
    fn get_bool(&self, col: usize) -> Option<bool> {
        self.value(col)?.as_bool()
    }

    #[inline]
    fn get_str(&self, col: usize) -> Option<&str> {
        let spec = self.columns.get(col)?;
        match &spec.place {
            Place::Key => Some(self.row.id.as_str()),
            _ => self.value(col)?.as_str(),
        }
    }

    #[inline]
    fn get_uuid(&self, col: usize) -> Option<u128> {
        self.get_str(col).and_then(uuid_of)
    }
}

/// Thread-safe Cranelift JIT cache shared across requests on a [`crate::Handler`]
/// or runtime host.
pub struct JitCache {
    engine: DataplaneEngine,
    models: RwLock<HashMap<u64, Arc<CompiledModel>>>,
}

impl Default for JitCache {
    fn default() -> Self {
        Self::new()
    }
}

impl JitCache {
    /// Creates an empty Cranelift JIT cache using the host native ISA.
    pub fn new() -> Self {
        Self {
            engine: DataplaneEngine::new(),
            models: RwLock::new(HashMap::new()),
        }
    }

    /// Number of distinct compiled model kernels currently cached.
    pub fn compiled_models(&self) -> usize {
        self.models.read().map_or(0, |g| g.len())
    }

    /// Number of distinct filter shapes cached by the dataplane engine.
    pub fn compiled_filters(&self) -> usize {
        self.engine.cached_filters()
    }

    /// Compiles (or returns from cache) the Cranelift kernel for `model`.
    pub fn compile_model(&self, model: &Model) -> Result<Arc<CompiledModel>, DataplaneError> {
        let key = model_fingerprint(model);
        if let Ok(guard) = self.models.read() {
            if let Some(existing) = guard.get(&key) {
                return Ok(Arc::clone(existing));
            }
        }
        let plan = model_to_type_plan(model);
        let compiled = self.engine.compile_type_plan(plan)?;
        let entry = Arc::new(CompiledModel { compiled });
        if let Ok(mut guard) = self.models.write() {
            guard.insert(key, Arc::clone(&entry));
        }
        Ok(entry)
    }

    /// Runs JIT-accelerated `own_fields`, falling back transparently to
    /// [`validate::own_fields`] if compilation fails.
    pub fn own_fields(
        &self,
        model: &Model,
        data: &Map<String, Value>,
        mode: Mode,
    ) -> (Map<String, Value>, Vec<ValidationIssue>) {
        match self.compile_model(model) {
            Ok(compiled) => compiled.own_fields(model, data, mode),
            Err(_) => validate::own_fields(model, data, mode),
        }
    }

    /// Runs JIT-accelerated `patched`, falling back transparently to
    /// [`validate::patched`] if compilation fails.
    pub fn patched(
        &self,
        model: &Model,
        before: &Map<String, Value>,
        patch: &Map<String, Value>,
    ) -> Result<Patched, Vec<ValidationIssue>> {
        match self.compile_model(model) {
            Ok(compiled) => compiled.patched(model, before, patch),
            Err(_) => validate::patched(model, before, patch),
        }
    }

    /// Lowers and compiles `conds` into a native Cranelift filter kernel,
    /// returning `None` when the filter uses features handled by the
    /// interpreter fallback (`Cond::Through`, `Kind::Json`, or `Kind::Object`).
    pub fn compile_filter(
        &self,
        model: &Model,
        conds: &[Cond],
    ) -> Option<Arc<CompiledFilterKernel>> {
        if conds.is_empty() {
            return None;
        }
        let mut columns = Vec::new();
        let expr = lower_cond_list(conds, &mut columns)?;
        // The native code uses dense column indices. This request retains the
        // mapping to stored fields and the bound values, never the cache.
        let plan = filter_columns_to_plan(&model.name, &columns);
        let compiled = self.engine.compile_filter(&plan, &expr).ok()?;
        Some(Arc::new(CompiledFilterKernel { compiled, columns }))
    }
}

/// Lowers a runtime [`Model`]'s own fields into a `superschematic-dataplane-jit`
/// [`TypePlan`].
pub fn model_to_type_plan(model: &Model) -> TypePlan {
    let mut fields = Vec::with_capacity(model.fields.len());
    for (index, field) in model.fields.iter().enumerate() {
        fields.push(field_to_plan(field, index));
    }
    TypePlan::finalize(model.name.clone(), true, false, fields, BTreeMap::new())
}

fn field_to_plan(field: &Field, index: usize) -> FieldPlan {
    let base_kind = kind_to_value_kind(&field.kind, &field.name);
    let kind = if field.list {
        FieldValueKind::List(Box::new(base_kind))
    } else {
        base_kind
    };
    let mut constraints = ValueConstraints {
        min_length: field.min_length.and_then(|v| usize::try_from(v).ok()),
        max_length: field.max_length.and_then(|v| usize::try_from(v).ok()),
        min_f64: field.min,
        max_f64: field.max,
        list_min: field.list_min.and_then(|v| usize::try_from(v).ok()),
        list_max: field.list_max.and_then(|v| usize::try_from(v).ok()),
        allowed: field.allowed.clone().unwrap_or_default(),
        ..ValueConstraints::default()
    };
    if matches!(field.kind, Kind::Integer) {
        constraints.min_i64 = field
            .min
            .filter(|v| v.fract() == 0.0 && *v >= i64::MIN as f64 && *v <= i64::MAX as f64)
            .map(|v| v as i64);
        constraints.max_i64 = field
            .max
            .filter(|v| v.fract() == 0.0 && *v >= i64::MIN as f64 && *v <= i64::MAX as f64)
            .map(|v| v as i64);
    }
    FieldPlan {
        index,
        name: field.name.clone(),
        required: field.required && field.default.is_none(),
        internal_metadata: false,
        default_json: field
            .default
            .as_ref()
            .and_then(|v| serde_json::to_string(v).ok()),
        kind,
        constraints,
        metadata: BTreeMap::new(),
    }
}

fn kind_to_value_kind(kind: &Kind, field_name: &str) -> FieldValueKind {
    match kind {
        Kind::Text => FieldValueKind::Scalar(ScalarKind::PlainString),
        Kind::Number => FieldValueKind::Scalar(ScalarKind::Float64),
        Kind::Integer => FieldValueKind::Scalar(ScalarKind::Int64),
        Kind::Bool => FieldValueKind::Scalar(ScalarKind::Boolean),
        Kind::Uuid => FieldValueKind::Scalar(ScalarKind::Uuid),
        Kind::DateTime => FieldValueKind::Scalar(ScalarKind::DateTime(TemporalFormat::Iso8601)),
        Kind::Date => FieldValueKind::Scalar(ScalarKind::Date),
        Kind::Json => FieldValueKind::Scalar(ScalarKind::AnyJson),
        Kind::Enum(values) => FieldValueKind::Enum {
            name: field_name.to_owned(),
            values: values.clone(),
        },
        Kind::Object(_) => FieldValueKind::Scalar(ScalarKind::StructuredObject),
    }
}

fn intern_column(columns: &mut Vec<FilterColumn>, place: &Place, kind: &Kind) -> String {
    if let Some(existing) = columns
        .iter()
        .find(|col| col.place == *place && col.kind == *kind)
    {
        return existing.name.clone();
    }
    let name = format!("c{}", columns.len());
    columns.push(FilterColumn {
        name: name.clone(),
        place: place.clone(),
        kind: kind.clone(),
    });
    name
}

fn filter_columns_to_plan(model_name: &str, columns: &[FilterColumn]) -> TypePlan {
    let fields = columns
        .iter()
        .enumerate()
        .map(|(index, col)| FieldPlan {
            index,
            name: col.name.clone(),
            required: false,
            internal_metadata: false,
            default_json: None,
            kind: kind_to_value_kind(&col.kind, &col.name),
            constraints: ValueConstraints::default(),
            metadata: BTreeMap::new(),
        })
        .collect();
    TypePlan::finalize(
        format!("{model_name}__filter"),
        false,
        true,
        fields,
        BTreeMap::new(),
    )
}

fn lower_cond_list(conds: &[Cond], columns: &mut Vec<FilterColumn>) -> Option<FilterExpr> {
    let mut lowered = Vec::with_capacity(conds.len());
    for cond in conds {
        lowered.push(lower_cond(cond, columns)?);
    }
    Some(if lowered.len() == 1 {
        lowered
            .pop()
            .unwrap_or_else(|| FilterExpr::AllOf(Vec::new()))
    } else {
        FilterExpr::AllOf(lowered)
    })
}

fn lower_cond(cond: &Cond, columns: &mut Vec<FilterColumn>) -> Option<FilterExpr> {
    match cond {
        Cond::Compare {
            place,
            kind,
            op,
            value,
        } => lower_compare(place, kind, op, value, columns),
        Cond::Among {
            place,
            kind,
            values,
            negate,
        } => lower_among(place, kind, values, *negate, columns),
        Cond::Null { place, null } => {
            let field = intern_column(columns, place, &Kind::Json);
            Some(FilterExpr::IsNull {
                field,
                is_null: *null,
            })
        }
        Cond::Through { .. } => None,
        Cond::AnyOf(branches) => {
            if branches.is_empty() {
                return None;
            }
            let mut lowered = Vec::with_capacity(branches.len());
            for branch in branches {
                lowered.push(lower_cond_list(branch, columns)?);
            }
            Some(FilterExpr::AnyOf(lowered))
        }
    }
}

fn parse_cmp_op(op: &str) -> Option<CmpOp> {
    match op {
        "eq" => Some(CmpOp::Eq),
        "ne" => Some(CmpOp::Ne),
        "gt" => Some(CmpOp::Gt),
        "gte" => Some(CmpOp::Gte),
        "lt" => Some(CmpOp::Lt),
        "lte" => Some(CmpOp::Lte),
        _ => None,
    }
}

fn lower_compare(
    place: &Place,
    kind: &Kind,
    op: &str,
    value: &Value,
    columns: &mut Vec<FilterColumn>,
) -> Option<FilterExpr> {
    match kind {
        Kind::Integer => {
            let cmp = parse_cmp_op(op)?;
            if let Some(i) = value.as_i64() {
                let field = intern_column(columns, place, kind);
                return Some(FilterExpr::CmpI64 {
                    field,
                    op: cmp,
                    value: i,
                });
            }
            let f = value.as_f64().filter(|v| v.is_finite())?;
            let field = intern_column(columns, place, &Kind::Number);
            Some(FilterExpr::CmpF64 {
                field,
                op: cmp,
                value: f,
            })
        }
        Kind::Number => {
            let cmp = parse_cmp_op(op)?;
            let f = value.as_f64().filter(|v| v.is_finite())?;
            let field = intern_column(columns, place, kind);
            Some(FilterExpr::CmpF64 {
                field,
                op: cmp,
                value: f,
            })
        }
        Kind::DateTime => {
            let cmp = parse_cmp_op(op)?;
            let ms = instant_of(value)?;
            let field = intern_column(columns, place, kind);
            Some(FilterExpr::CmpI64 {
                field,
                op: cmp,
                value: ms,
            })
        }
        Kind::Bool => {
            let b = value.as_bool()?;
            let negate = match op {
                "eq" => false,
                "ne" => true,
                _ => return None,
            };
            let field = intern_column(columns, place, kind);
            Some(FilterExpr::EqBool {
                field,
                value: b,
                negate,
            })
        }
        Kind::Text | Kind::Enum(_) | Kind::Date => {
            let text = value.as_str()?;
            let (str_op, needle) = match op {
                "eq" => (StrOp::Eq, text.to_owned()),
                "ne" => (StrOp::Ne, text.to_owned()),
                "gt" => (StrOp::Gt, text.to_owned()),
                "gte" => (StrOp::Gte, text.to_owned()),
                "lt" => (StrOp::Lt, text.to_owned()),
                "lte" => (StrOp::Lte, text.to_owned()),
                "ilike" if matches!(kind, Kind::Text) => {
                    if !text.contains('%') && !text.contains('_') && !text.contains('\\') {
                        (StrOp::ContainsIgnoreCase, text.to_owned())
                    } else {
                        // `filter.rs` wraps `ilike` patterns as `%{pattern}%`.
                        (StrOp::Ilike, format!("%{text}%"))
                    }
                }
                _ => return None,
            };
            let field = intern_column(columns, place, kind);
            Some(FilterExpr::CmpStr {
                field,
                op: str_op,
                value: needle,
            })
        }
        Kind::Uuid => {
            let cmp = parse_cmp_op(op)?;
            let target = value.as_str().and_then(uuid_of)?;
            let field = intern_column(columns, place, kind);
            Some(FilterExpr::CmpUuid {
                field,
                op: cmp,
                value: target,
            })
        }
        Kind::Json | Kind::Object(_) => None,
    }
}

fn lower_among(
    place: &Place,
    kind: &Kind,
    values: &[Value],
    negate: bool,
    columns: &mut Vec<FilterColumn>,
) -> Option<FilterExpr> {
    if values.is_empty() {
        return None;
    }
    match kind {
        Kind::Integer => {
            let nums: Option<Vec<i64>> = values.iter().map(Value::as_i64).collect();
            let field = intern_column(columns, place, kind);
            Some(FilterExpr::InI64 {
                field,
                values: nums?,
                negate,
            })
        }
        Kind::DateTime => {
            let instants: Option<Vec<i64>> = values.iter().map(instant_of).collect();
            let field = intern_column(columns, place, kind);
            Some(FilterExpr::InI64 {
                field,
                values: instants?,
                negate,
            })
        }
        Kind::Number => {
            let nums: Option<Vec<f64>> = values
                .iter()
                .map(|v| v.as_f64().filter(|n| n.is_finite()))
                .collect();
            let field = intern_column(columns, place, kind);
            let op = if negate { CmpOp::Ne } else { CmpOp::Eq };
            let items: Vec<FilterExpr> = nums?
                .into_iter()
                .map(|v| FilterExpr::CmpF64 {
                    field: field.clone(),
                    op,
                    value: v,
                })
                .collect();
            Some(if negate {
                FilterExpr::AllOf(items)
            } else {
                FilterExpr::AnyOf(items)
            })
        }
        Kind::Bool => {
            let bools: Option<Vec<bool>> = values.iter().map(Value::as_bool).collect();
            let field = intern_column(columns, place, kind);
            let items: Vec<FilterExpr> = bools?
                .into_iter()
                .map(|b| FilterExpr::EqBool {
                    field: field.clone(),
                    value: b,
                    negate,
                })
                .collect();
            Some(if negate {
                FilterExpr::AllOf(items)
            } else {
                FilterExpr::AnyOf(items)
            })
        }
        Kind::Text | Kind::Enum(_) | Kind::Date => {
            let strs: Option<Vec<String>> = values
                .iter()
                .map(|v| v.as_str().map(str::to_owned))
                .collect();
            let field = intern_column(columns, place, kind);
            Some(FilterExpr::InStr {
                field,
                values: strs?,
                negate,
                ignore_case: false,
            })
        }
        Kind::Uuid => {
            let uuids: Option<Vec<u128>> = values
                .iter()
                .map(|v| v.as_str().and_then(uuid_of))
                .collect();
            let field = intern_column(columns, place, kind);
            Some(FilterExpr::InUuid {
                field,
                values: uuids?,
                negate,
            })
        }
        Kind::Json | Kind::Object(_) => None,
    }
}

fn model_fingerprint(model: &Model) -> u64 {
    let mut h = std::collections::hash_map::DefaultHasher::new();
    model.name.hash(&mut h);
    model.key.name.hash(&mut h);
    model.fields.len().hash(&mut h);
    for f in &model.fields {
        f.name.hash(&mut h);
        f.type_name.hash(&mut h);
        f.list.hash(&mut h);
        f.required.hash(&mut h);
        f.default.is_some().hash(&mut h);
        f.min_length.hash(&mut h);
        f.max_length.hash(&mut h);
        f.min.map(f64::to_bits).hash(&mut h);
        f.max.map(f64::to_bits).hash(&mut h);
        f.list_min.hash(&mut h);
        f.list_max.hash(&mut h);
        f.allowed.hash(&mut h);
        if let Kind::Enum(values) = &f.kind {
            values.hash(&mut h);
        }
    }
    h.finish()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::declarations::Declarations;
    use crate::document::read;
    use crate::filter;
    use crate::store::StoredRow;
    use serde_json::json;

    fn sample_model() -> Model {
        read(
            &json!({
                "name": "Order",
                "behaviors": [{"name": "Workflow", "field": "status", "config": {"states": ["draft", "paid", "shipped"]}}],
                "fields": [
                    {"name": "title", "typeRef": {"name": "string"}, "required": true, "validateMaxLength": 20},
                    {"name": "amount", "typeRef": {"name": "Generic.Int64"}, "validateMin": 0},
                    {"name": "score", "typeRef": {"name": "number"}},
                    {"name": "vip", "typeRef": {"name": "boolean"}},
                    {"name": "createdAt", "typeRef": {"name": "Temporal.DateTime"}},
                    {"name": "shipDate", "typeRef": {"name": "Temporal.Date"}},
                    {"name": "ownerId", "typeRef": {"name": "Identity.UUID"}},
                    {"name": "tier", "typeRef": {"name": "string"}, "default": "standard"}
                ]
            }),
            &Declarations::ported(),
        )
        .expect("model reads")
    }

    #[test]
    fn compiled_model_own_fields_has_zero_diff_parity() {
        let model = sample_model();
        let cache = JitCache::new();
        let payloads = [
            json!({"title": "Tea", "amount": 5, "score": 4.5, "vip": true, "createdAt": "2026-02-01T00:00:00Z"}),
            json!({"title": "Too long title exceeding twenty chars", "amount": -2, "status": "paid", "extra": 1, "id": "k"}),
            json!({"title": null, "amount": null, "tier": null}),
        ];
        for payload in payloads {
            let map = payload.as_object().expect("object");
            for mode in [Mode::Create, Mode::Patch] {
                let want = validate::own_fields(&model, map, mode);
                let got = cache.own_fields(&model, map, mode);
                assert_eq!(got, want, "parity mismatch for {mode:?} {payload}");
            }
        }
        assert_eq!(cache.compiled_models(), 1, "model compiled once and cached");

        let compiled = cache.compile_model(&model).expect("compiles");
        let errs = compiled
            .validate_json_bytes(br#"{"title":"Tea","amount":12}"#)
            .expect("zero-DOM validate");
        assert!(errs.is_empty(), "{errs:?}");
        let bad = compiled
            .validate_json_bytes(br#"{"amount":-5}"#)
            .expect("zero-DOM validate invalid");
        assert!(!bad.is_empty());

        let issues_ok = compiled
            .validate_json_bytes_to_issues(&model, br#"{"title":"Tea","amount":12}"#)
            .expect("zero-DOM issues valid");
        assert!(issues_ok.is_empty(), "{issues_ok:?}");

        let issues_bad = compiled
            .validate_json_bytes_to_issues(
                &model,
                br#"{"amount":-5,"status":"paid","id":"k","extra":1}"#,
            )
            .expect("zero-DOM issues invalid");
        let codes: Vec<(&str, &str)> = issues_bad
            .iter()
            .map(|i| (i.path.as_str(), i.rule.as_str()))
            .collect();
        assert!(codes.contains(&("/id", "key")), "{codes:?}");
        assert!(codes.contains(&("/status", "owned")), "{codes:?}");
        assert!(codes.contains(&("/extra", "unknown_field")), "{codes:?}");
        assert!(codes.contains(&("/title", "required")), "{codes:?}");
    }

    #[test]
    fn relation_path_filters_fall_back_gracefully_with_parity() {
        let declarations = Declarations::ported();
        let team = read(
            &json!({
                "name": "Team",
                "fields": [
                    {"name": "key", "typeRef": {"name": "string"}, "required": true}
                ]
            }),
            &declarations,
        )
        .expect("team reads");
        let issue = read(
            &json!({
                "name": "Issue",
                "fields": [
                    {"name": "title", "typeRef": {"name": "string"}, "required": true},
                    {"name": "priority", "typeRef": {"name": "Generic.Int64"}},
                    {"name": "team", "typeRef": {"name": "Team"}, "relation": {"type": "Team"}}
                ]
            }),
            &declarations,
        )
        .expect("issue reads");
        let models = BTreeMap::from([
            (team.name.clone(), team.clone()),
            (issue.name.clone(), issue.clone()),
        ]);
        let cache = JitCache::new();

        // Direct relation path filter (`Cond::Through`) and `anyOf` mixing local
        // predicates with a relation path both fall back to `None` cleanly.
        let through_conds =
            filter::compile(&issue, &models, &json!({"team": {"key": {"eq": "ENG"}}})).unwrap();
        assert!(cache.compile_filter(&issue, &through_conds).is_none());

        let mixed_conds = filter::compile(
            &issue,
            &models,
            &json!({"anyOf": [{"priority": {"gte": 3}}, {"team": {"key": {"ne": "OPS"}}}]}),
        )
        .unwrap();
        assert!(cache.compile_filter(&issue, &mixed_conds).is_none());

        // Local-only filters on the same model still compile via Cranelift JIT.
        let local_conds =
            filter::compile(&issue, &models, &json!({"priority": {"gte": 2}})).unwrap();
        let kernel = cache
            .compile_filter(&issue, &local_conds)
            .expect("local filter compiles");

        let teams = vec![StoredRow {
            id: "t1".into(),
            data: json!({"key": "ENG"}).as_object().cloned().unwrap(),
            owned: BTreeMap::new(),
            version: 1,
        }];
        let issues = vec![
            StoredRow {
                id: "i1".into(),
                data: json!({"title": "Bug", "priority": 3, "teamId": "t1"})
                    .as_object()
                    .cloned()
                    .unwrap(),
                owned: BTreeMap::new(),
                version: 1,
            },
            StoredRow {
                id: "i2".into(),
                data: json!({"title": "Chore", "priority": 1, "teamId": "t1"})
                    .as_object()
                    .cloned()
                    .unwrap(),
                owned: BTreeMap::new(),
                version: 1,
            },
        ];
        let reach = BTreeMap::from([("Team".to_owned(), teams.as_slice())]);
        let through_kept: Vec<&str> = issues
            .iter()
            .filter(|r| filter::keeps(&through_conds, r, &reach))
            .map(|r| r.id.as_str())
            .collect();
        assert_eq!(through_kept, vec!["i1", "i2"]);
        let local_kept: Vec<&str> = kernel
            .filter_rows(&issues)
            .into_iter()
            .map(|r| r.id.as_str())
            .collect();
        assert_eq!(local_kept, vec!["i1"]);
    }

    #[test]
    fn compiled_filter_has_zero_diff_parity_with_interpreter() {
        let model = sample_model();
        let models = BTreeMap::from([(model.name.clone(), model.clone())]);
        let cache = JitCache::new();
        let u1_hyph = "0190f0e2-7b1c-7d4e-8f00-000000000001";
        let u1_b62 = crate::values::base62(uuid_of(u1_hyph).unwrap());
        let u2_hyph = "0190f0e2-7b1c-7d4e-8f00-000000000002";
        let rows = vec![
            StoredRow {
                id: "o1".into(),
                data: json!({
                    "title": "Green Tea 100%",
                    "amount": 100,
                    "score": 9.5,
                    "vip": true,
                    "createdAt": "2026-01-10T00:00:00.000Z",
                    "shipDate": "2026-01-15",
                    "ownerId": u1_b62
                })
                .as_object()
                .cloned()
                .unwrap(),
                owned: BTreeMap::from([(
                    "status".into(),
                    json!({"status": "paid"}).as_object().cloned().unwrap(),
                )]),
                version: 1,
            },
            StoredRow {
                id: "o2".into(),
                data: json!({
                    "title": "Black Coffee",
                    "amount": 25,
                    "score": 3.0,
                    "vip": false,
                    "createdAt": "2026-03-15T12:00:00.000Z",
                    "shipDate": "2026-06-01",
                    "ownerId": u2_hyph.to_uppercase()
                })
                .as_object()
                .cloned()
                .unwrap(),
                owned: BTreeMap::from([(
                    "status".into(),
                    json!({"status": "draft"}).as_object().cloned().unwrap(),
                )]),
                version: 1,
            },
            StoredRow {
                id: "o3".into(),
                data: json!({"title": "ÉCOLE Oolong", "shipDate": "2026-12-20"})
                    .as_object()
                    .cloned()
                    .unwrap(),
                owned: BTreeMap::new(),
                version: 1,
            },
        ];

        let filters = [
            json!({"amount": {"gte": 50}}),
            json!({"amount": {"ne": 25}}),
            json!({"amount": {"between": [20, 100]}}),
            json!({"amount": {"in": [25, 100]}}),
            json!({"amount": {"notIn": [25]}}),
            json!({"score": {"gt": 5.0}}),
            json!({"vip": {"eq": true}}),
            json!({"vip": {"ne": false}}),
            json!({"amount": {"isNull": true}}),
            json!({"amount": {"isNull": false}}),
            json!({"title": {"ilike": "tea"}}),
            json!({"title": {"ilike": "g_een%100\\%"}}),
            json!({"title": {"ilike": "école%"}}),
            json!({"title": {"in": ["Black Coffee", "ÉCOLE Oolong"]}}),
            json!({"title": {"notIn": ["Black Coffee"]}}),
            json!({"status": {"eq": "paid"}}),
            json!({"status": {"in": ["paid", "shipped"]}}),
            json!({"status": {"notIn": ["draft"]}}),
            json!({"createdAt": {"gte": "2026-02-01T00:00:00Z"}}),
            json!({"shipDate": {"between": ["2026-02-01", "2026-12-01"]}}),
            json!({"shipDate": {"gt": "2026-06-01"}}),
            json!({"shipDate": {"lte": "2026-06-01"}}),
            json!({"shipDate": {"in": ["2026-01-15", "2026-12-20"]}}),
            json!({"ownerId": {"eq": u1_hyph}}),
            json!({"ownerId": {"ne": u1_hyph}}),
            json!({"ownerId": {"isNull": true}}),
            json!({"ownerId": {"in": [u1_hyph, u2_hyph]}}),
            json!({"ownerId": {"notIn": [u1_hyph]}}),
            json!({"anyOf": [{"amount": {"gte": 100}}, {"vip": {"eq": false}}]}),
            json!({"allOf": [{"amount": {"gt": 10}}, {"title": {"ne": "Black Coffee"}}]}),
        ];

        let empty_reach = BTreeMap::new();
        for f in &filters {
            let conds = filter::compile(&model, &models, f).expect("compile filter");
            let kernel = cache
                .compile_filter(&model, &conds)
                .unwrap_or_else(|| panic!("expected Cranelift JIT kernel for {f}"));
            let want: Vec<&str> = rows
                .iter()
                .filter(|r| filter::keeps(&conds, r, &empty_reach))
                .map(|r| r.id.as_str())
                .collect();
            let got: Vec<&str> = kernel
                .filter_rows(&rows)
                .into_iter()
                .map(|r| r.id.as_str())
                .collect();
            assert_eq!(got, want, "filter parity mismatch for {f}");
        }
        // Three isNull predicates share one shape. Both wildcard ilike
        // patterns share another. The title/status in and notIn pairs
        // also share code, each reading its own column through slot c0.
        assert_eq!(cache.compiled_filters(), filters.len() - 5);
    }

    #[test]
    fn list_filters_share_code_but_keep_their_own_values_and_columns() {
        let model = sample_model();
        let models = BTreeMap::from([(model.name.clone(), model.clone())]);
        let cache = JitCache::new();
        let bind = |value| {
            let conds = filter::compile(&model, &models, &value).unwrap();
            cache.compile_filter(&model, &conds).unwrap()
        };
        let row = StoredRow {
            id: "o1".into(),
            data: json!({"amount": 1}).as_object().cloned().unwrap(),
            owned: BTreeMap::new(),
            version: 1,
        };
        let first = bind(json!({"amount": {"eq": 1}}));
        for amount in 2..200 {
            let other = bind(json!({"amount": {"eq": amount}}));
            assert!(!other.keeps(&row));
            assert!(first.keeps(&row));
        }
        assert_eq!(cache.compiled_filters(), 1);

        let amount = bind(json!({"amount": {"isNull": true}}));
        let title = bind(json!({"title": {"isNull": true}}));
        assert!(!amount.keeps(&row));
        assert!(title.keeps(&row));
        assert_eq!(cache.compiled_filters(), 2);
    }
}
