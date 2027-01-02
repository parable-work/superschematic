//! Opt-in Cranelift JIT compiler for declarative behavior guards and reaction
//! conditions (`--features jit`, native hosts only — excluded on `wasm32`).
//!
//! Each parsed use lazily lowers its guards and reactions to closed,
//! loop-free [`FilterExpr`]s. A [`superschematic_rules::BoundCommand`] keeps
//! the top-level uses across its read and lock rounds. A new binding parses
//! the config again, so a changed config or member type gets a fresh plan.
//! The dataplane engine shares native code by content across bindings.
//!
//! Static `config` operands, including `in`/`notIn` lists, fold into constants, while
//! runtime operands (`param`, `field`, `now`, `caller`) bind to dense virtual
//! columns evaluated directly from CPU registers with 0-diff parity against
//! [`Env::holds`]. Any condition containing an unlowerable dynamic construct
//! (such as JSON object/array equality or runtime-param `in` lists) falls back
//! transparently to [`Env::holds`].

use std::collections::BTreeMap;
use std::fmt;
use std::sync::{Arc, OnceLock};

use serde_json::Value;
use superschematic_dataplane_jit::{
    CmpOp, CompiledFilter, DataplaneEngine, FieldPlan, FieldValueKind, FilterExpr, FilterRowView,
    ScalarKind, StrOp, TypePlan, ValueConstraints,
};

use crate::declarative::{
    config_member, number_of, subject_type, Condition, Env, Guard, Member, Op, Operand, Reaction,
    Test,
};
use crate::subjects::names_subject;

static ENGINE: OnceLock<DataplaneEngine> = OnceLock::new();

fn shared_engine() -> &'static DataplaneEngine {
    ENGINE.get_or_init(DataplaneEngine::new)
}

/// Lazily-populated Cranelift JIT cache attached to a [`crate::DeclarativeConfig`].
#[derive(Default)]
pub(crate) struct CompiledRulesCache {
    guards: OnceLock<Vec<Option<CompiledCondition>>>,
    reactions: OnceLock<Vec<Option<CompiledCondition>>>,
}

impl fmt::Debug for CompiledRulesCache {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("CompiledRulesCache")
            .field("guards_compiled", &self.guards.get().map(Vec::len))
            .field("reactions_compiled", &self.reactions.get().map(Vec::len))
            .finish()
    }
}

impl CompiledRulesCache {
    pub(crate) fn new() -> Self {
        Self::default()
    }

    /// Evaluates `guards[idx].require`, using the cached Cranelift kernel when
    /// available and falling back to [`Env::holds`] otherwise.
    pub(crate) fn eval_guard(
        &self,
        idx: usize,
        guards: &[Guard],
        config_raw: &Value,
        members: &BTreeMap<String, Member>,
        env: &Env<'_>,
        subject: &dyn Fn(&str) -> (Option<Value>, String),
    ) -> bool {
        let compiled = self.guards.get_or_init(|| {
            guards
                .iter()
                .map(|g| compile_condition(&g.require, config_raw, members))
                .collect()
        });
        match compiled.get(idx).and_then(Option::as_ref) {
            Some(kernel) => kernel.eval(env, subject),
            None => env.holds(&guards[idx].require, subject),
        }
    }

    /// Evaluates `reactions[idx].when`, using the cached Cranelift kernel when
    /// available and falling back to [`Env::holds`] otherwise.
    pub(crate) fn eval_reaction(
        &self,
        idx: usize,
        reactions: &[Reaction],
        config_raw: &Value,
        members: &BTreeMap<String, Member>,
        env: &Env<'_>,
        subject: &dyn Fn(&str) -> (Option<Value>, String),
    ) -> bool {
        let compiled = self.reactions.get_or_init(|| {
            reactions
                .iter()
                .map(|r| compile_condition(&r.when, config_raw, members))
                .collect()
        });
        match compiled.get(idx).and_then(Option::as_ref) {
            Some(kernel) => kernel.eval(env, subject),
            None => env.holds(&reactions[idx].when, subject),
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
enum ValueSource {
    SubjectField(String),
    RowField(String),
    Param(String),
    Now,
}

#[derive(Clone, Debug, PartialEq, Eq)]
enum ColumnBinding {
    Value {
        source_idx: usize,
        mode: SlotMode,
    },
    CallerMatches {
        source_idx: usize,
        type_name: String,
    },
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum SlotMode {
    Any,
    ExactInt,
    ExactFloat,
    OrderNumber,
    Bool,
    Str,
}

impl SlotMode {
    fn field_kind(self) -> FieldValueKind {
        match self {
            Self::Any => FieldValueKind::Scalar(ScalarKind::AnyJson),
            Self::ExactInt => FieldValueKind::Scalar(ScalarKind::Int64),
            Self::ExactFloat | Self::OrderNumber => FieldValueKind::Scalar(ScalarKind::Float64),
            Self::Bool => FieldValueKind::Scalar(ScalarKind::Boolean),
            Self::Str => FieldValueKind::Scalar(ScalarKind::PlainString),
        }
    }
}

/// Cranelift-compiled native predicate for one declarative [`Condition`].
pub(crate) struct CompiledCondition {
    compiled: Arc<CompiledFilter>,
    sources: Vec<ValueSource>,
    columns: Vec<ColumnBinding>,
}

impl CompiledCondition {
    /// Evaluates the compiled condition against `env` and `subject`.
    pub(crate) fn eval(
        &self,
        env: &Env<'_>,
        subject: &dyn Fn(&str) -> (Option<Value>, String),
    ) -> bool {
        let mut fetched: Vec<Option<Value>> = Vec::with_capacity(self.sources.len());
        for src in &self.sources {
            let val = match src {
                ValueSource::SubjectField(name) => subject(name).0.filter(|v| !v.is_null()),
                ValueSource::RowField(name) => env.row_value(name).filter(|v| !v.is_null()),
                ValueSource::Param(name) => env.param_value(name).filter(|v| !v.is_null()),
                ValueSource::Now => env.now_value().map(Value::from),
            };
            fetched.push(val);
        }
        let view = DeclarativeRowView {
            values: &fetched,
            caller: env.caller_subject(),
            columns: &self.columns,
        };
        self.compiled.eval_row(&view)
    }

    #[cfg(test)]
    pub(crate) fn symbol(&self) -> &str {
        self.compiled.symbol()
    }
}

struct DeclarativeRowView<'a> {
    values: &'a [Option<Value>],
    caller: &'a str,
    columns: &'a [ColumnBinding],
}

impl FilterRowView for DeclarativeRowView<'_> {
    #[inline]
    fn is_null(&self, col: usize) -> bool {
        match self.columns.get(col) {
            Some(ColumnBinding::Value { source_idx, .. }) => self.values[*source_idx].is_none(),
            Some(ColumnBinding::CallerMatches { .. }) => false,
            None => true,
        }
    }

    #[inline]
    fn get_i64(&self, col: usize) -> Option<i64> {
        let ColumnBinding::Value { source_idx, mode } = self.columns.get(col)? else {
            return None;
        };
        let val = self.values[*source_idx].as_ref()?;
        match mode {
            SlotMode::ExactInt => exact_i64(val),
            _ => None,
        }
    }

    #[inline]
    fn get_f64(&self, col: usize) -> Option<f64> {
        let ColumnBinding::Value { source_idx, mode } = self.columns.get(col)? else {
            return None;
        };
        let val = self.values[*source_idx].as_ref()?;
        match mode {
            SlotMode::ExactFloat => exact_f64(val),
            SlotMode::OrderNumber => number_of(val).filter(|f| f.is_finite()),
            _ => None,
        }
    }

    #[inline]
    fn get_bool(&self, col: usize) -> Option<bool> {
        match self.columns.get(col)? {
            ColumnBinding::Value {
                source_idx,
                mode: SlotMode::Bool,
            } => self.values[*source_idx].as_ref()?.as_bool(),
            ColumnBinding::CallerMatches {
                source_idx,
                type_name,
            } => Some(names_subject(
                subject_type(type_name),
                self.values[*source_idx].as_ref(),
                self.caller,
            )),
            _ => None,
        }
    }

    #[inline]
    fn get_str(&self, col: usize) -> Option<&str> {
        let ColumnBinding::Value {
            source_idx,
            mode: SlotMode::Str,
        } = self.columns.get(col)?
        else {
            return None;
        };
        self.values[*source_idx].as_ref()?.as_str()
    }
}

#[derive(Default)]
struct Lowerer {
    sources: Vec<ValueSource>,
    columns: Vec<ColumnBinding>,
}

impl Lowerer {
    fn intern_source(&mut self, src: ValueSource) -> usize {
        if let Some(pos) = self.sources.iter().position(|s| *s == src) {
            return pos;
        }
        let idx = self.sources.len();
        self.sources.push(src);
        idx
    }

    fn intern_value_col(&mut self, src: ValueSource, mode: SlotMode) -> String {
        let source_idx = self.intern_source(src);
        let binding = ColumnBinding::Value { source_idx, mode };
        self.intern_binding(binding)
    }

    fn intern_caller_col(&mut self, field: &str, type_name: &str) -> String {
        let source_idx = self.intern_source(ValueSource::SubjectField(field.to_owned()));
        let binding = ColumnBinding::CallerMatches {
            source_idx,
            type_name: type_name.to_owned(),
        };
        self.intern_binding(binding)
    }

    fn intern_binding(&mut self, binding: ColumnBinding) -> String {
        if let Some(pos) = self.columns.iter().position(|b| *b == binding) {
            return format!("c{pos}");
        }
        let idx = self.columns.len();
        self.columns.push(binding);
        format!("c{idx}")
    }

    fn build_type_plan(&self) -> TypePlan {
        let fields: Vec<FieldPlan> = self
            .columns
            .iter()
            .enumerate()
            .map(|(index, binding)| {
                let kind = match binding {
                    ColumnBinding::Value { mode, .. } => mode.field_kind(),
                    ColumnBinding::CallerMatches { .. } => {
                        FieldValueKind::Scalar(ScalarKind::Boolean)
                    }
                };
                FieldPlan {
                    index,
                    name: format!("c{index}"),
                    required: false,
                    internal_metadata: false,
                    default_json: None,
                    kind,
                    constraints: ValueConstraints::default(),
                    metadata: BTreeMap::new(),
                }
            })
            .collect();
        TypePlan::finalize(
            "declarative_condition".to_owned(),
            false,
            true,
            fields,
            BTreeMap::new(),
        )
    }
}

// Count successful lowerings on the test thread, including when the
// dataplane already holds the machine code for the same plan.
#[cfg(test)]
thread_local! {
    static LOWERINGS: std::cell::Cell<usize> = const { std::cell::Cell::new(0) };
}

/// Lowers and Cranelift-compiles a declarative [`Condition`] against a resolved
/// config and member type map. Returns `None` if the condition uses a construct
/// handled by the interpreter fallback.
pub(crate) fn compile_condition(
    condition: &Condition,
    config_raw: &Value,
    members: &BTreeMap<String, Member>,
) -> Option<CompiledCondition> {
    let type_of = |name: &str| -> String {
        members
            .get(name)
            .map_or_else(|| "string".to_owned(), |m| m.type_name().to_owned())
    };
    compile_condition_with_types(condition, config_raw, &type_of)
}

pub(crate) fn compile_condition_with_types(
    condition: &Condition,
    config_raw: &Value,
    type_of: &dyn Fn(&str) -> String,
) -> Option<CompiledCondition> {
    let mut lowerer = Lowerer::default();
    let expr = lower_condition(condition, config_raw, type_of, &mut lowerer)?;
    let plan = lowerer.build_type_plan();
    let compiled = shared_engine().compile_filter(&plan, &expr).ok()?;
    #[cfg(test)]
    LOWERINGS.set(LOWERINGS.get() + 1);
    Some(CompiledCondition {
        compiled,
        sources: lowerer.sources,
        columns: lowerer.columns,
    })
}

fn const_true() -> FilterExpr {
    FilterExpr::AllOf(Vec::new())
}

fn const_false() -> FilterExpr {
    FilterExpr::Not(Box::new(const_true()))
}

enum ResolvedOperand {
    Null,
    Literal(Value),
    Caller,
    Dynamic(ValueSource),
}

fn resolve_operand(operand: &Operand, config_raw: &Value) -> ResolvedOperand {
    match operand {
        Operand::Literal(v) if v.is_null() => ResolvedOperand::Null,
        Operand::Literal(v) => ResolvedOperand::Literal(v.clone()),
        Operand::Config(member) => match config_member(config_raw, member) {
            Some(v) if !v.is_null() => ResolvedOperand::Literal(v.clone()),
            _ => ResolvedOperand::Null,
        },
        Operand::Caller => ResolvedOperand::Caller,
        Operand::Now => ResolvedOperand::Dynamic(ValueSource::Now),
        Operand::Param(name) => ResolvedOperand::Dynamic(ValueSource::Param(name.clone())),
        Operand::Field(name) => ResolvedOperand::Dynamic(ValueSource::RowField(name.clone())),
        Operand::NewKey => ResolvedOperand::Null,
    }
}

fn lower_condition(
    condition: &Condition,
    config_raw: &Value,
    type_of: &dyn Fn(&str) -> String,
    lowerer: &mut Lowerer,
) -> Option<FilterExpr> {
    let mut parts = Vec::new();
    for (field, tests) in &condition.tests {
        let type_name = type_of(field);
        for test in tests {
            parts.push(lower_test(
                field, &type_name, test, config_raw, type_of, lowerer,
            )?);
        }
    }
    for sub in &condition.all_of {
        parts.push(lower_condition(sub, config_raw, type_of, lowerer)?);
    }
    if !condition.any_of.is_empty() {
        let mut branches = Vec::with_capacity(condition.any_of.len());
        for sub in &condition.any_of {
            branches.push(lower_condition(sub, config_raw, type_of, lowerer)?);
        }
        parts.push(FilterExpr::AnyOf(branches));
    }
    Some(match parts.len() {
        0 => const_true(),
        1 => parts.pop().unwrap_or_else(const_true),
        _ => FilterExpr::AllOf(parts),
    })
}

fn lower_test(
    field: &str,
    type_name: &str,
    test: &Test,
    config_raw: &Value,
    type_of: &dyn Fn(&str) -> String,
    lowerer: &mut Lowerer,
) -> Option<FilterExpr> {
    match test {
        Test::IsNull(is_null) => {
            let col = lowerer
                .intern_value_col(ValueSource::SubjectField(field.to_owned()), SlotMode::Any);
            Some(FilterExpr::IsNull {
                field: col,
                is_null: *is_null,
            })
        }
        Test::Compare(op, operand) => {
            lower_compare(field, type_name, *op, operand, config_raw, type_of, lowerer)
        }
        Test::Between(low, high) => {
            // Fast path when both bounds resolve to finite numbers.
            if let (ResolvedOperand::Literal(lo_v), ResolvedOperand::Literal(hi_v)) = (
                resolve_operand(low, config_raw),
                resolve_operand(high, config_raw),
            ) {
                if let (Some(lo), Some(hi)) = (
                    lo_v.as_f64().filter(|n| n.is_finite()),
                    hi_v.as_f64().filter(|n| n.is_finite()),
                ) {
                    let col = lowerer.intern_value_col(
                        ValueSource::SubjectField(field.to_owned()),
                        SlotMode::OrderNumber,
                    );
                    return Some(FilterExpr::BetweenF64 { field: col, lo, hi });
                }
            }
            let ge = lower_compare(field, type_name, Op::Gte, low, config_raw, type_of, lowerer)?;
            let le = lower_compare(
                field,
                type_name,
                Op::Lte,
                high,
                config_raw,
                type_of,
                lowerer,
            )?;
            Some(FilterExpr::AllOf(vec![ge, le]))
        }
        Test::In(list, keep) => {
            lower_in_list(field, type_name, list, *keep, config_raw, type_of, lowerer)
        }
        Test::InGiven(operand, keep) => {
            // Compile-time fold `config` list operands; fall back for runtime-param lists.
            if let Operand::Config(member) = operand {
                let items = match config_member(config_raw, member) {
                    Some(Value::Array(list)) => list,
                    _ => return Some(const_true()),
                };
                if items.is_empty() {
                    return Some(const_true());
                }
                let literal_ops: Vec<Operand> =
                    items.iter().cloned().map(Operand::Literal).collect();
                return lower_in_list(
                    field,
                    type_name,
                    &literal_ops,
                    *keep,
                    config_raw,
                    type_of,
                    lowerer,
                );
            }
            None
        }
        Test::Ilike(operand) => match resolve_operand(operand, config_raw) {
            ResolvedOperand::Literal(Value::String(part)) => {
                let col = lowerer
                    .intern_value_col(ValueSource::SubjectField(field.to_owned()), SlotMode::Str);
                Some(FilterExpr::CmpStr {
                    field: col,
                    op: StrOp::ContainsIgnoreCase,
                    value: part,
                })
            }
            ResolvedOperand::Null | ResolvedOperand::Literal(_) => Some(const_false()),
            ResolvedOperand::Caller => None,
            ResolvedOperand::Dynamic(rhs_src) => {
                let lhs = lowerer
                    .intern_value_col(ValueSource::SubjectField(field.to_owned()), SlotMode::Str);
                let rhs = lowerer.intern_value_col(rhs_src, SlotMode::Str);
                Some(FilterExpr::CmpColStr {
                    lhs,
                    op: StrOp::ContainsIgnoreCase,
                    rhs,
                })
            }
        },
    }
}

fn lower_in_list(
    field: &str,
    type_name: &str,
    list: &[Operand],
    keep: bool,
    config_raw: &Value,
    type_of: &dyn Fn(&str) -> String,
    lowerer: &mut Lowerer,
) -> Option<FilterExpr> {
    if list.is_empty() {
        return Some(const_true());
    }
    let resolved: Vec<ResolvedOperand> = list
        .iter()
        .map(|op| resolve_operand(op, config_raw))
        .collect();

    // Fast path: all string literals -> compact `InStr`.
    if resolved
        .iter()
        .all(|r| matches!(r, ResolvedOperand::Literal(Value::String(_))))
    {
        let values: Vec<String> = resolved
            .into_iter()
            .filter_map(|r| match r {
                ResolvedOperand::Literal(Value::String(s)) => Some(s),
                _ => None,
            })
            .collect();
        let col =
            lowerer.intern_value_col(ValueSource::SubjectField(field.to_owned()), SlotMode::Str);
        return Some(FilterExpr::InStr {
            field: col,
            values,
            negate: !keep,
            ignore_case: false,
        });
    }

    // Fast path: all exact `i64` literals -> compact `InI64`.
    let maybe_ints: Option<Vec<i64>> = resolved
        .iter()
        .map(|r| match r {
            ResolvedOperand::Literal(v) => exact_i64(v),
            _ => None,
        })
        .collect();
    if let Some(values) = maybe_ints {
        let col = lowerer.intern_value_col(
            ValueSource::SubjectField(field.to_owned()),
            SlotMode::ExactInt,
        );
        return Some(FilterExpr::InI64 {
            field: col,
            values,
            negate: !keep,
        });
    }

    // General path (handles mixed Caller + literals/config, floats, bools, etc.).
    let mut clauses = Vec::with_capacity(list.len());
    for operand in list {
        clauses.push(lower_compare(
            field,
            type_name,
            Op::Eq,
            operand,
            config_raw,
            type_of,
            lowerer,
        )?);
    }
    let any = FilterExpr::AnyOf(clauses);
    Some(if keep {
        any
    } else {
        FilterExpr::Not(Box::new(any))
    })
}

fn lower_compare(
    field: &str,
    type_name: &str,
    op: Op,
    operand: &Operand,
    config_raw: &Value,
    type_of: &dyn Fn(&str) -> String,
    lowerer: &mut Lowerer,
) -> Option<FilterExpr> {
    let resolved = resolve_operand(operand, config_raw);
    match resolved {
        ResolvedOperand::Caller => match op {
            Op::Eq | Op::Ne => {
                let col = lowerer.intern_caller_col(field, type_name);
                Some(FilterExpr::EqBool {
                    field: col,
                    value: op == Op::Eq,
                    negate: false,
                })
            }
            _ => None,
        },
        ResolvedOperand::Null => match op {
            Op::Ne => {
                // `IS DISTINCT FROM null` <=> `field IS NOT NULL`.
                let col = lowerer
                    .intern_value_col(ValueSource::SubjectField(field.to_owned()), SlotMode::Any);
                Some(FilterExpr::IsNull {
                    field: col,
                    is_null: false,
                })
            }
            _ => Some(const_false()),
        },
        ResolvedOperand::Literal(lit) => lower_compare_literal(field, op, &lit, lowerer),
        ResolvedOperand::Dynamic(rhs_src) => {
            lower_compare_dynamic(field, type_name, op, rhs_src, type_of, lowerer)
        }
    }
}

fn lower_compare_literal(
    field: &str,
    op: Op,
    lit: &Value,
    lowerer: &mut Lowerer,
) -> Option<FilterExpr> {
    let cmp_op = to_cmp_op(op);
    match lit {
        Value::Number(n) => {
            if matches!(op, Op::Eq | Op::Ne) {
                if let Some(i) = exact_i64(lit) {
                    let col = lowerer.intern_value_col(
                        ValueSource::SubjectField(field.to_owned()),
                        SlotMode::ExactInt,
                    );
                    return Some(FilterExpr::CmpI64 {
                        field: col,
                        op: cmp_op,
                        value: i,
                    });
                }
                let f = n.as_f64().filter(|v| v.is_finite() && v.fract() != 0.0)?;
                let col = lowerer.intern_value_col(
                    ValueSource::SubjectField(field.to_owned()),
                    SlotMode::ExactFloat,
                );
                return Some(FilterExpr::CmpF64 {
                    field: col,
                    op: cmp_op,
                    value: f,
                });
            }
            let f = n.as_f64().filter(|v| v.is_finite())?;
            let col = lowerer.intern_value_col(
                ValueSource::SubjectField(field.to_owned()),
                SlotMode::OrderNumber,
            );
            Some(FilterExpr::CmpF64 {
                field: col,
                op: cmp_op,
                value: f,
            })
        }
        Value::String(s) => {
            if !matches!(op, Op::Eq | Op::Ne) && number_of(lit).is_some() {
                // Decimal string literals order numerically against numbers and
                // lexicographically against non-numeric strings: let the
                // interpreter handle this rare hybrid case.
                return None;
            }
            let str_op = match op {
                Op::Eq => StrOp::Eq,
                Op::Ne => StrOp::Ne,
                Op::Gt => StrOp::Gt,
                Op::Gte => StrOp::Gte,
                Op::Lt => StrOp::Lt,
                Op::Lte => StrOp::Lte,
            };
            let col = lowerer
                .intern_value_col(ValueSource::SubjectField(field.to_owned()), SlotMode::Str);
            Some(FilterExpr::CmpStr {
                field: col,
                op: str_op,
                value: s.clone(),
            })
        }
        Value::Bool(b) => match op {
            Op::Eq | Op::Ne => {
                let col = lowerer
                    .intern_value_col(ValueSource::SubjectField(field.to_owned()), SlotMode::Bool);
                Some(FilterExpr::EqBool {
                    field: col,
                    value: *b,
                    negate: op == Op::Ne,
                })
            }
            _ => Some(const_false()),
        },
        _ => None,
    }
}

fn lower_compare_dynamic(
    field: &str,
    type_name: &str,
    op: Op,
    rhs_src: ValueSource,
    type_of: &dyn Fn(&str) -> String,
    lowerer: &mut Lowerer,
) -> Option<FilterExpr> {
    let cmp_op = to_cmp_op(op);
    let lhs_src = ValueSource::SubjectField(field.to_owned());

    // Ordered comparisons (`gt`, `gte`, `lt`, `lte`):
    if !matches!(op, Op::Eq | Op::Ne) {
        if rhs_src == ValueSource::Now || is_numeric_ir_type(type_name) {
            let lhs = lowerer.intern_value_col(lhs_src, SlotMode::OrderNumber);
            let rhs = lowerer.intern_value_col(rhs_src, SlotMode::OrderNumber);
            return Some(FilterExpr::CmpColF64 {
                lhs,
                op: cmp_op,
                rhs,
            });
        }
        return None;
    }

    // Equality / inequality (`eq`, `ne` with `IS DISTINCT FROM` null semantics):
    if rhs_src == ValueSource::Now {
        let lhs_int = lowerer.intern_value_col(lhs_src.clone(), SlotMode::ExactInt);
        let rhs_int = lowerer.intern_value_col(rhs_src.clone(), SlotMode::ExactInt);
        let core = FilterExpr::CmpColI64 {
            lhs: lhs_int,
            op: cmp_op,
            rhs: rhs_int,
        };
        if op == Op::Eq {
            return Some(core);
        }
        return Some(wrap_distinct_ne(lhs_src, rhs_src, core, lowerer));
    }

    if let ValueSource::RowField(ref other_field) = rhs_src {
        let other_type = type_of(other_field);
        if is_exact_int_ir_type(type_name) && is_exact_int_ir_type(&other_type) {
            let lhs_int = lowerer.intern_value_col(lhs_src.clone(), SlotMode::ExactInt);
            let rhs_int = lowerer.intern_value_col(rhs_src.clone(), SlotMode::ExactInt);
            let core = FilterExpr::CmpColI64 {
                lhs: lhs_int,
                op: cmp_op,
                rhs: rhs_int,
            };
            return Some(if op == Op::Eq {
                core
            } else {
                wrap_distinct_ne(lhs_src, rhs_src, core, lowerer)
            });
        }
        if is_bool_ir_type(type_name) && is_bool_ir_type(&other_type) {
            let lhs_b = lowerer.intern_value_col(lhs_src.clone(), SlotMode::Bool);
            let rhs_b = lowerer.intern_value_col(rhs_src.clone(), SlotMode::Bool);
            let core = FilterExpr::CmpColBool {
                lhs: lhs_b,
                rhs: rhs_b,
                negate: op == Op::Ne,
            };
            return Some(if op == Op::Eq {
                core
            } else {
                wrap_distinct_ne(lhs_src, rhs_src, core, lowerer)
            });
        }
        if is_string_ir_type(type_name) && is_string_ir_type(&other_type) {
            let lhs_s = lowerer.intern_value_col(lhs_src.clone(), SlotMode::Str);
            let rhs_s = lowerer.intern_value_col(rhs_src.clone(), SlotMode::Str);
            let core = FilterExpr::CmpColStr {
                lhs: lhs_s,
                op: if op == Op::Eq { StrOp::Eq } else { StrOp::Ne },
                rhs: rhs_s,
            };
            return Some(if op == Op::Eq {
                core
            } else {
                wrap_distinct_ne(lhs_src, rhs_src, core, lowerer)
            });
        }
    }

    None
}

/// Ensures `IS DISTINCT FROM` parity even when `lhs` holds a non-matching JSON
/// type while `rhs` is absent/null:
/// `(rhs IS NULL AND lhs IS NOT NULL) OR (rhs IS NOT NULL AND core_ne)`.
fn wrap_distinct_ne(
    lhs_src: ValueSource,
    rhs_src: ValueSource,
    core_ne: FilterExpr,
    lowerer: &mut Lowerer,
) -> FilterExpr {
    let lhs_any = lowerer.intern_value_col(lhs_src, SlotMode::Any);
    let rhs_any = lowerer.intern_value_col(rhs_src, SlotMode::Any);
    FilterExpr::AnyOf(vec![
        FilterExpr::AllOf(vec![
            FilterExpr::IsNull {
                field: rhs_any.clone(),
                is_null: true,
            },
            FilterExpr::IsNull {
                field: lhs_any,
                is_null: false,
            },
        ]),
        FilterExpr::AllOf(vec![
            FilterExpr::IsNull {
                field: rhs_any,
                is_null: false,
            },
            core_ne,
        ]),
    ])
}

fn to_cmp_op(op: Op) -> CmpOp {
    match op {
        Op::Eq => CmpOp::Eq,
        Op::Ne => CmpOp::Ne,
        Op::Gt => CmpOp::Gt,
        Op::Gte => CmpOp::Gte,
        Op::Lt => CmpOp::Lt,
        Op::Lte => CmpOp::Lte,
    }
}

fn exact_i64(val: &Value) -> Option<i64> {
    let Value::Number(n) = val else {
        return None;
    };
    if let Some(i) = n.as_i64() {
        return Some(i);
    }
    let f = n.as_f64()?;
    if f.is_finite() && f.fract() == 0.0 && f.abs() < 9_007_199_254_740_992.0 {
        Some(f as i64)
    } else {
        None
    }
}

fn exact_f64(val: &Value) -> Option<f64> {
    let Value::Number(n) = val else {
        return None;
    };
    n.as_f64().filter(|f| f.is_finite())
}

fn is_exact_int_ir_type(type_name: &str) -> bool {
    matches!(
        type_name,
        "integer"
            | "int"
            | "int64"
            | "int32"
            | "int16"
            | "Generic.Int64"
            | "Generic.Int32"
            | "Generic.Int16"
    )
}

fn is_numeric_ir_type(type_name: &str) -> bool {
    is_exact_int_ir_type(type_name)
        || matches!(
            type_name,
            "number"
                | "float"
                | "float64"
                | "float32"
                | "Generic.Float64"
                | "Generic.Float32"
                | "Temporal.DateTime"
        )
}

fn is_bool_ir_type(type_name: &str) -> bool {
    matches!(type_name, "boolean" | "bool")
}

fn is_string_ir_type(type_name: &str) -> bool {
    matches!(
        type_name,
        "string" | "Temporal.Date" | "Identity.UUID" | "Identity.UserID"
    )
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::declarative::Declarative;
    use serde_json::json;
    use superschematic_rules::{
        Action, Answer, Answers, Caller, Command, Core, FieldSpec, Outcome, ReadRequest, Row,
        RowChange, RowImage, Step, TypeSpec, UseSpec, WriteKind,
    };

    fn check_parity(
        condition_json: Value,
        config: &Value,
        row: &Value,
        params: Option<&Value>,
        caller: &str,
        now: i64,
    ) {
        let condition = Condition::parse(&condition_json, "when").expect("valid condition");
        let type_of = |name: &str| match name {
            "owner" => "Identity.UUID".to_owned(),
            "count" | "limit" | "deadline" => "Generic.Int64".to_owned(),
            "active" | "flag" => "boolean".to_owned(),
            _ => "string".to_owned(),
        };
        let compiled = compile_condition_with_types(&condition, config, &type_of)
            .unwrap_or_else(|| panic!("expected Cranelift JIT compilation for {condition_json}"));
        assert!(compiled.symbol().starts_with("ss_eval_filter_"));

        let read = |name: &str| row.get(name).filter(|v| !v.is_null()).cloned();
        let env = Env::new(config, params, Some(caller), Some(now), &read);
        let subject = |name: &str| (read(name), type_of(name));
        let want = env.holds(&condition, &subject);
        let got = compiled.eval(&env, &subject);
        assert_eq!(
            got, want,
            "JIT vs interpreter mismatch for condition={condition_json} row={row} caller={caller}"
        );
    }

    #[test]
    fn compiled_conditions_have_zero_diff_parity_with_interpreter() {
        let config = json!({"least": 2, "maxCount": 10, "names": ["ann", "bo"]});
        let params = json!({"floor": 3, "needle": "box"});
        let rows = [
            json!({
                "count": 3,
                "limit": 5,
                "deadline": 1_500,
                "label": "Big Box",
                "name": "bo",
                "owner": "0f5c4a3e-2b7d-4c1a-9e8f-6a5b4c3d2e1f",
                "active": true,
                "flag": false,
                "none": null
            }),
            json!({
                "count": 10,
                "limit": 10,
                "deadline": 500,
                "label": "small crate",
                "name": "cy",
                "owner": null,
                "active": false,
                "flag": false,
                "none": "present"
            }),
            json!({
                "count": null,
                "limit": null,
                "label": null,
                "name": null,
                "owner": "0F5C4A3E-2B7D-4C1A-9E8F-6A5B4C3D2E1F",
                "active": null,
                "flag": null
            }),
        ];

        let conditions = [
            json!({"count": {"gte": 3, "lt": 4}}),
            json!({"count": {"gt": 3}}),
            json!({"count": {"eq": 3.0}}),
            json!({"count": {"ne": 3}}),
            json!({"count": {"gte": {"config": "least"}, "lte": {"config": "maxCount"}}}),
            json!({"count": {"between": [1, 3]}}),
            json!({"count": {"between": [{"config": "least"}, {"field": "limit"}]}}),
            json!({"count": {"gte": {"param": "floor"}}}),
            json!({"count": {"eq": {"field": "limit"}}}),
            json!({"count": {"ne": {"field": "limit"}}}),
            json!({"deadline": {"gt": {"now": true}}}),
            json!({"deadline": {"lte": {"now": true}}}),
            json!({"deadline": {"ne": {"now": true}}}),
            json!({"name": {"in": {"config": "names"}}}),
            json!({"name": {"notIn": {"config": "names"}}}),
            json!({"name": {"in": []}}),
            json!({"name": {"notIn": ["bo"]}}),
            json!({"none": {"isNull": true}, "name": {"isNull": false}}),
            json!({"none": {"ne": "x"}}),
            json!({"none": {"eq": "x"}}),
            json!({"label": {"ilike": "big"}}),
            json!({"label": {"ilike": {"param": "needle"}}}),
            json!({"label": {"gt": 3}}),
            json!({"active": {"eq": true}}),
            json!({"active": {"ne": {"field": "flag"}}}),
            json!({"owner": {"eq": {"caller": true}}}),
            json!({"owner": {"ne": {"caller": true}}}),
            json!({"name": {"in": [{"caller": true}, "cy"]}}),
            json!({"name": {"notIn": [{"caller": true}, "cy"]}}),
            json!({"anyOf": [{"count": {"eq": 10}}, {"name": {"eq": "bo"}}]}),
            json!({"anyOf": []}),
            json!({"allOf": [{"count": {"gte": 3}}, {"name": {"ne": "cy"}}]}),
        ];

        for row in &rows {
            for caller in ["0f5c4a3e-2b7d-4c1a-9e8f-6a5b4c3d2e1f", "bo", ""] {
                for cond in &conditions {
                    check_parity(cond.clone(), &config, row, Some(&params), caller, 1_000);
                }
            }
        }
    }

    fn quota_document() -> Value {
        json!({
            "name": "test.Quota",
            "hearsChanges": true,
            "fields": [
                {"name": "used", "type": "Generic.Int64"},
                {"name": "tripped", "type": "boolean"}
            ],
            "configSchema": {
                "type": "object",
                "properties": {"cap": {"type": "integer"}},
                "required": ["cap"]
            },
            "operations": [
                {
                    "name": "consume",
                    "paramsSchema": {
                        "type": "object",
                        "properties": {"n": {"type": "integer"}},
                        "required": ["n"]
                    },
                    "writes": true
                }
            ],
            "vetoes": [{"code": "over_cap"}],
            "rules": {
                "guards": [
                    {
                        "on": ["consume"],
                        "require": {"used": {"lt": {"config": "cap"}}},
                        "veto": "over_cap"
                    }
                ],
                "operations": {
                    "consume": {
                        "effects": [{"adjust": {"used": {"param": "n"}}}]
                    }
                },
                "reactions": [
                    {
                        "when": {"used": {"gte": {"config": "cap"}}},
                        "then": [{"set": {"tripped": true}}]
                    }
                ]
            }
        })
    }

    #[test]
    fn a_bound_command_reuses_lowered_rules_until_the_next_binding() {
        // An upsert reads its sub-table after the predicate has run, forcing
        // a second round through the same guard or reaction.
        let mut doc = quota_document();
        doc["tables"] = json!([{
            "name": "marks", "key": "id", "fields": [{"name": "id", "type": "string"}]
        }]);
        let mark = json!([{"upsert": {"table": "marks", "key": "seen"}}]);
        doc["rules"]["operations"]["consume"]["effects"] = mark.clone();
        doc["rules"]["reactions"][0]["then"] = mark;
        let core = Core::new().with(Declarative::from_document(&doc).expect("valid rules"));
        let image = |used: i64| RowImage {
            own: Default::default(),
            owned: BTreeMap::from([(
                "test.Quota".into(),
                json!({"used": used}).as_object().unwrap().clone(),
            )]),
        };
        let row = Row {
            owned: image(4).owned,
            version: 1,
            ..Default::default()
        };
        let consume = Command::new(
            Caller::default(),
            2,
            Action::Operation {
                key: "a".into(),
                use_id: "test.Quota".into(),
                operation: "consume".into(),
                params: json!({"n": 1}),
            },
        );
        let react = Command::new(
            Caller::default(),
            2,
            Action::Change {
                key: "a".into(),
                change: RowChange {
                    write: WriteKind::Update,
                    at: 1,
                    before: Some(image(1)),
                    after: Some(image(4)),
                    resume: None,
                },
            },
        );

        // The same account and commands at a different cap must use the
        // new config's folded constant, including for the before/after test.
        for (command, cap, writes) in [
            (&consume, 5, Some(1)),
            (&consume, 3, None),
            (&react, 3, Some(1)),
            (&react, 5, Some(0)),
            // Returning to an earlier config is a new binding too.
            (&consume, 5, Some(1)),
        ] {
            let spec =
                TypeSpec::new("Account").with(UseSpec::on_type("test.Quota", json!({"cap": cap})));
            let before = LOWERINGS.get();
            let bound = core.command(&spec, command);
            let mut answers = Answers::new();
            answers.answer(
                ReadRequest::row("Account", "a"),
                Answer::Row(Some(row.clone())),
            );
            if writes == Some(1) {
                let marks = ReadRequest::sub_rows("Account", "a", "test.Quota", "marks");
                assert_eq!(bound.run(&answers), Step::Read(vec![marks.clone()]));
                assert_eq!(LOWERINGS.get() - before, 1);
                answers.answer(marks, Answer::SubRows(Vec::new()));
            }
            match (writes, bound.run(&answers)) {
                (None, Step::Done(Outcome::Refused(refusal))) => {
                    assert_eq!(refusal.code, superschematic_rules::Code::Vetoed);
                }
                (Some(count), Step::Done(Outcome::Changed(changes))) => {
                    assert_eq!(changes.sub_rows.len(), count);
                }
                (_, step) => panic!("unexpected step at cap {cap}: {step:?}"),
            }
            assert_eq!(LOWERINGS.get() - before, 1);
        }
    }

    #[test]
    fn declarative_behavior_guards_and_reactions_run_end_to_end_under_jit() {
        let behavior =
            Declarative::from_document(&quota_document()).expect("valid declarative behavior");
        let core = Core::new().with(behavior);
        let spec = TypeSpec::new("Account")
            .with_field(FieldSpec::new("title", "string"))
            .with(UseSpec::on_type("test.Quota", json!({"cap": 5})));

        let caller = Caller::new("alice", ["*"]);
        let run_with_row = |cmd: &Command, row: Option<&Row>| -> Outcome {
            let mut answers = Answers::default();
            let bound = core.command(&spec, cmd);
            loop {
                match bound.run(&answers) {
                    Step::Done(outcome) => return outcome,
                    Step::Read(reqs) => {
                        for req in reqs {
                            match req {
                                ReadRequest::Row { .. } => {
                                    answers.answer(req, Answer::Row(row.cloned()));
                                }
                                other => panic!("unexpected read request: {other:?}"),
                            }
                        }
                    }
                    Step::Lock(keys) => {
                        for key in keys {
                            answers.hold(key);
                        }
                    }
                }
            }
        };

        let mut row = Row {
            own: json!({"title": "Main"}).as_object().cloned().unwrap(),
            owned: BTreeMap::new(),
            version: 1,
        };
        let create = Command::new(
            caller.clone(),
            1_000,
            Action::Create {
                id: Some("acc-1".into()),
                own: row.own.clone(),
                params: Default::default(),
            },
        );
        assert!(matches!(run_with_row(&create, None), Outcome::Changed(_)));

        // The guard tests the amount used before each consume.
        row.owned.insert(
            "test.Quota".into(),
            json!({"used": 0}).as_object().cloned().unwrap(),
        );
        let op1 = Command::new(
            caller.clone(),
            2_000,
            Action::Operation {
                key: "acc-1".into(),
                use_id: "test.Quota".into(),
                operation: "consume".into(),
                params: json!({"n": 3}),
            },
        );
        let Outcome::Changed(c1) = run_with_row(&op1, Some(&row)) else {
            panic!("first consume should succeed");
        };
        assert_eq!(c1.owned("test.Quota", "used"), Some(&json!(3)));
        row.owned
            .get_mut("test.Quota")
            .unwrap()
            .insert("used".into(), json!(3));
        row.version += 1;

        // Second consume (+3 -> used=6 >= cap=5): guard sees used=3 < 5 -> allowed!
        let before_img = RowImage {
            own: row.own.clone(),
            owned: row.owned.clone(),
        };
        let op2 = Command::new(
            caller.clone(),
            3_000,
            Action::Operation {
                key: "acc-1".into(),
                use_id: "test.Quota".into(),
                operation: "consume".into(),
                params: json!({"n": 3}),
            },
        );
        let Outcome::Changed(c2) = run_with_row(&op2, Some(&row)) else {
            panic!("second consume should succeed");
        };
        assert_eq!(c2.owned("test.Quota", "used"), Some(&json!(6)));
        row.owned
            .get_mut("test.Quota")
            .unwrap()
            .insert("used".into(), json!(6));
        row.version += 1;
        let after_img = RowImage {
            own: row.own.clone(),
            owned: row.owned.clone(),
        };

        // Deliver reaction change: `when` (`used >= cap`) transitions false -> true and sets `tripped = true`.
        let react = Command::new(
            caller.clone(),
            3_500,
            Action::Change {
                key: "acc-1".into(),
                change: RowChange {
                    write: WriteKind::Update,
                    at: 3_000,
                    before: Some(before_img),
                    after: Some(after_img),
                    resume: None,
                },
            },
        );
        let Outcome::Changed(c_react) = run_with_row(&react, Some(&row)) else {
            panic!("reaction should fire");
        };
        assert_eq!(c_react.owned("test.Quota", "tripped"), Some(&json!(true)));

        // Third consume: guard sees used=6 >= cap=5 -> vetoed with `over_cap`!
        let op3 = Command::new(
            caller,
            4_000,
            Action::Operation {
                key: "acc-1".into(),
                use_id: "test.Quota".into(),
                operation: "consume".into(),
                params: json!({"n": 1}),
            },
        );
        let Outcome::Refused(refusal) = run_with_row(&op3, Some(&row)) else {
            panic!("third consume should be vetoed");
        };
        assert_eq!(refusal.code, superschematic_rules::Code::Vetoed);
    }

    #[test]
    fn randomized_declarative_conditions_match_interpreter_parity() {
        struct XorRng(u64);
        impl XorRng {
            fn next(&mut self) -> u64 {
                let mut x = self.0;
                x ^= x >> 12;
                x ^= x << 25;
                x ^= x >> 27;
                self.0 = x;
                x.wrapping_mul(0x2545_F491_4F6C_DD1D)
            }
            fn pick<'a, T>(&mut self, items: &'a [T]) -> &'a T {
                &items[(self.next() as usize) % items.len()]
            }
        }

        fn gen_cond(rng: &mut XorRng, depth: usize) -> Value {
            if depth > 0 && (rng.next() % 5) < 2 {
                let kind = rng.next() % 2;
                let count = 1 + (rng.next() as usize % 3);
                let subs: Vec<Value> = (0..count).map(|_| gen_cond(rng, depth - 1)).collect();
                return if kind == 0 {
                    json!({"allOf": subs})
                } else {
                    json!({"anyOf": subs})
                };
            }
            match rng.next() % 11 {
                0 => {
                    let op = *rng.pick(&["eq", "ne", "gt", "gte", "lt", "lte"]);
                    let rhs = match rng.next() % 4 {
                        0 => json!(*rng.pick(&[0, 2, 3, 5, 10])),
                        1 => json!({"config": *rng.pick(&["least", "maxCount"])}),
                        2 => json!({"param": "floor"}),
                        _ => json!({"field": "limit"}),
                    };
                    json!({"count": {op: rhs}})
                }
                1 => {
                    let lo = if rng.next().is_multiple_of(2) {
                        json!({"config": "least"})
                    } else {
                        json!(1)
                    };
                    let hi = if rng.next().is_multiple_of(2) {
                        json!({"field": "limit"})
                    } else {
                        json!(10)
                    };
                    json!({"count": {"between": [lo, hi]}})
                }
                2 => {
                    let op = *rng.pick(&["eq", "ne", "gt", "gte", "lt", "lte"]);
                    json!({"deadline": {op: {"now": true}}})
                }
                3 => {
                    let op = *rng.pick(&["in", "notIn"]);
                    let rhs = match rng.next() % 3 {
                        0 => json!({"config": "names"}),
                        1 => json!([{"caller": true}, "cy"]),
                        _ => json!(["ann", "bo"]),
                    };
                    json!({"name": {op: rhs}})
                }
                4 => {
                    let op = *rng.pick(&["eq", "ne"]);
                    let rhs = *rng.pick(&["ann", "bo", "cy", ""]);
                    json!({"name": {op: rhs}})
                }
                5 => {
                    let rhs = if rng.next().is_multiple_of(2) {
                        json!({"param": "needle"})
                    } else {
                        json!(*rng.pick(&["big", "crate", "BOX", "z"]))
                    };
                    json!({"label": {"ilike": rhs}})
                }
                6 => {
                    let field = *rng.pick(&["count", "limit", "name", "owner", "active"]);
                    json!({field: {"isNull": rng.next().is_multiple_of(2)}})
                }
                7 => {
                    let op = *rng.pick(&["eq", "ne"]);
                    json!({"active": {op: rng.next().is_multiple_of(2)}})
                }
                8 => {
                    let op = *rng.pick(&["eq", "ne"]);
                    json!({"active": {op: {"field": "flag"}}})
                }
                9 => {
                    let op = *rng.pick(&["eq", "ne"]);
                    json!({"owner": {op: {"caller": true}}})
                }
                _ => {
                    let op = *rng.pick(&["eq", "ne", "gt", "lt"]);
                    json!({"deadline": {op: *rng.pick(&[500, 1000, 1500])}})
                }
            }
        }

        let config = json!({"least": 2, "maxCount": 10, "names": ["ann", "bo"]});
        let params = json!({"floor": 3, "needle": "box"});
        let rows = [
            json!({
                "count": 3, "limit": 5, "deadline": 1500, "label": "Big Box",
                "name": "bo", "owner": "0f5c4a3e-2b7d-4c1a-9e8f-6a5b4c3d2e1f",
                "active": true, "flag": false
            }),
            json!({
                "count": 10, "limit": 10, "deadline": 500, "label": "small crate",
                "name": "cy", "owner": null, "active": false, "flag": false
            }),
            json!({
                "count": null, "limit": 2, "deadline": 1000, "label": null,
                "name": null, "owner": "0F5C4A3E-2B7D-4C1A-9E8F-6A5B4C3D2E1F",
                "active": null, "flag": true
            }),
            json!({
                "count": 0, "limit": null, "deadline": null, "label": "empty",
                "name": "ann", "owner": "00000000-0000-0000-0000-000000000001",
                "active": true, "flag": true
            }),
        ];
        let callers = ["0f5c4a3e-2b7d-4c1a-9e8f-6a5b4c3d2e1f", "bo", "ann", ""];
        let type_of = |name: &str| match name {
            "owner" => "Identity.UUID".to_owned(),
            "count" | "limit" | "deadline" => "Generic.Int64".to_owned(),
            "active" | "flag" => "boolean".to_owned(),
            _ => "string".to_owned(),
        };
        let mut rng = XorRng(0xDEC1_A4A7_10E0_2026);
        let mut compiled_count = 0_usize;
        for _ in 0..200 {
            let cond_json = gen_cond(&mut rng, 2);
            let condition = Condition::parse(&cond_json, "when").expect("valid condition");
            let Some(compiled) = compile_condition_with_types(&condition, &config, &type_of) else {
                continue;
            };
            compiled_count += 1;
            for row in &rows {
                let read = |name: &str| row.get(name).filter(|v| !v.is_null()).cloned();
                let subject = |name: &str| (read(name), type_of(name));
                for caller in callers {
                    let env = Env::new(&config, Some(&params), Some(caller), Some(1_000), &read);
                    let want = env.holds(&condition, &subject);
                    let got = compiled.eval(&env, &subject);
                    assert_eq!(
                        got, want,
                        "JIT vs interpreter mismatch for condition={cond_json} row={row} caller={caller}"
                    );
                }
            }
        }
        assert!(
            compiled_count >= 150,
            "expected most randomized declarative conditions to JIT-compile, got {compiled_count}/200"
        );
    }
}
