//! Closed, loop-free filter predicate DSL lowered directly into native
//! short-circuiting Cranelift CLIF basic blocks.
//!
//! Semantics match `runtime/engine/rust/rules-handler/src/filter.rs`:
//! - `Ne` and `NotIn` keep rows where the column is null.
//! - Every other comparison (`Eq`, `Gt`, `Gte`, `Lt`, `Lte`, `Between`, `In`)
//!   excludes null rows.
//! - Empty `AllOf` matches every row; empty `AnyOf` matches every row (matching
//!   `declarative-behaviors.md`).

use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};

use crate::plan::{SchemaHash, TypePlan};
use crate::DataplaneError;

/// Ordered comparison operator.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum CmpOp {
    Eq,
    Ne,
    Gt,
    Gte,
    Lt,
    Lte,
}

impl CmpOp {
    pub(crate) const fn keeps_null(self) -> bool {
        matches!(self, Self::Ne)
    }

    const fn tag(self) -> u8 {
        match self {
            Self::Eq => 1,
            Self::Ne => 2,
            Self::Gt => 3,
            Self::Gte => 4,
            Self::Lt => 5,
            Self::Lte => 6,
        }
    }
}

/// String comparison operator.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum StrOp {
    Eq,
    Ne,
    ContainsIgnoreCase,
    EqIgnoreCase,
    NeIgnoreCase,
    Gt,
    Gte,
    Lt,
    Lte,
    /// Postgres-compatible `ILIKE` pattern match (`%` any run, `_` single char,
    /// `\` escapes the next character, Unicode case-folded).
    Ilike,
}

impl StrOp {
    pub(crate) const fn keeps_null(self) -> bool {
        matches!(self, Self::Ne | Self::NeIgnoreCase)
    }

    pub(crate) const fn tag(self) -> u8 {
        match self {
            Self::Eq => 1,
            Self::Ne => 2,
            Self::ContainsIgnoreCase => 3,
            Self::EqIgnoreCase => 4,
            Self::NeIgnoreCase => 5,
            Self::Gt => 6,
            Self::Gte => 7,
            Self::Lt => 8,
            Self::Lte => 9,
            Self::Ilike => 10,
        }
    }

    pub(crate) const fn from_tag(tag: i32) -> Option<Self> {
        match tag {
            1 => Some(Self::Eq),
            2 => Some(Self::Ne),
            3 => Some(Self::ContainsIgnoreCase),
            4 => Some(Self::EqIgnoreCase),
            5 => Some(Self::NeIgnoreCase),
            6 => Some(Self::Gt),
            7 => Some(Self::Gte),
            8 => Some(Self::Lt),
            9 => Some(Self::Lte),
            10 => Some(Self::Ilike),
            _ => None,
        }
    }
}

/// High-level filter expression over column names or indices.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum FilterExpr {
    AllOf(Vec<FilterExpr>),
    AnyOf(Vec<FilterExpr>),
    Not(Box<FilterExpr>),
    IsNull {
        field: String,
        #[serde(rename = "isNull")]
        is_null: bool,
    },
    CmpI64 {
        field: String,
        op: CmpOp,
        value: i64,
    },
    BetweenI64 {
        field: String,
        lo: i64,
        hi: i64,
    },
    InI64 {
        field: String,
        values: Vec<i64>,
        #[serde(default)]
        negate: bool,
    },
    CmpF64 {
        field: String,
        op: CmpOp,
        value: f64,
    },
    BetweenF64 {
        field: String,
        lo: f64,
        hi: f64,
    },
    EqBool {
        field: String,
        value: bool,
        #[serde(default)]
        negate: bool,
    },
    CmpStr {
        field: String,
        op: StrOp,
        value: String,
    },
    InStr {
        field: String,
        values: Vec<String>,
        #[serde(default)]
        negate: bool,
        #[serde(default, rename = "ignoreCase")]
        ignore_case: bool,
    },
    CmpUuid {
        field: String,
        op: CmpOp,
        value: u128,
    },
    InUuid {
        field: String,
        values: Vec<u128>,
        #[serde(default)]
        negate: bool,
    },
    /// Column-to-column `i64` comparison (`Ne` uses `IS DISTINCT FROM` null semantics).
    CmpColI64 {
        lhs: String,
        op: CmpOp,
        rhs: String,
    },
    /// Column-to-column `f64` comparison (`Ne` uses `IS DISTINCT FROM` null semantics).
    CmpColF64 {
        lhs: String,
        op: CmpOp,
        rhs: String,
    },
    /// Column-to-column boolean comparison (`negate = true` uses `IS DISTINCT FROM`).
    CmpColBool {
        lhs: String,
        rhs: String,
        negate: bool,
    },
    /// Column-to-column string comparison (`Ne`/`NeIgnoreCase` use `IS DISTINCT FROM`).
    CmpColStr {
        lhs: String,
        op: StrOp,
        rhs: String,
    },
}

/// Bound filter AST with column names resolved to dense indices (`0..N-1`) and
/// string literals interned in a side table for zero-alloc C-ABI calls.
#[derive(Debug, Clone)]
pub struct BoundFilterPlan {
    pub root: BoundFilterNode,
    pub string_literals: Vec<String>,
    pub hash: SchemaHash,
}

/// Index-resolved filter node lowered directly to CLIF.
#[derive(Debug, Clone)]
pub enum BoundFilterNode {
    ConstBool(bool),
    AllOf(Vec<BoundFilterNode>),
    AnyOf(Vec<BoundFilterNode>),
    Not(Box<BoundFilterNode>),
    IsNull {
        col: usize,
        is_null: bool,
    },
    CmpI64 {
        col: usize,
        op: CmpOp,
        value: i64,
    },
    BetweenI64 {
        col: usize,
        lo: i64,
        hi: i64,
    },
    InI64 {
        col: usize,
        values: Vec<i64>,
        negate: bool,
    },
    CmpF64 {
        col: usize,
        op: CmpOp,
        value: f64,
    },
    BetweenF64 {
        col: usize,
        lo: f64,
        hi: f64,
    },
    EqBool {
        col: usize,
        value: bool,
        negate: bool,
    },
    CmpStr {
        col: usize,
        op: StrOp,
        literal_idx: usize,
    },
    InStr {
        col: usize,
        literal_start: usize,
        literal_len: usize,
        negate: bool,
        ignore_case: bool,
    },
    CmpUuid {
        col: usize,
        op: CmpOp,
        value: u128,
    },
    InUuid {
        col: usize,
        values: Vec<u128>,
        negate: bool,
    },
    CmpColI64 {
        lhs: usize,
        op: CmpOp,
        rhs: usize,
    },
    CmpColF64 {
        lhs: usize,
        op: CmpOp,
        rhs: usize,
    },
    CmpColBool {
        lhs: usize,
        rhs: usize,
        negate: bool,
    },
    CmpColStr {
        lhs: usize,
        op: StrOp,
        rhs: usize,
    },
}

impl BoundFilterPlan {
    /// Resolves every field reference in `expr` against `plan` and computes a
    /// deterministic content hash for JIT module caching.
    pub fn bind(plan: &TypePlan, expr: &FilterExpr) -> Result<Self, DataplaneError> {
        let mut string_literals = Vec::new();
        let root = bind_node(plan, expr, &mut string_literals)?;
        let mut hasher = Sha256::new();
        hasher.update(b"superschematic-dataplane-filter-v2\0");
        hasher.update(plan.hash.0);
        hash_node(&mut hasher, &root, &string_literals);
        let digest = hasher.finalize();
        let mut bytes = [0_u8; 32];
        bytes.copy_from_slice(&digest);
        Ok(Self {
            root,
            string_literals,
            hash: SchemaHash(bytes),
        })
    }
}

fn bind_node(
    plan: &TypePlan,
    expr: &FilterExpr,
    strings: &mut Vec<String>,
) -> Result<BoundFilterNode, DataplaneError> {
    let col_of = |name: &str| -> Result<usize, DataplaneError> {
        plan.field_index(name).ok_or_else(|| {
            DataplaneError::InvalidFilter(format!(
                "filter references unknown field {name:?} on type {:?}",
                plan.name
            ))
        })
    };
    Ok(match expr {
        FilterExpr::AllOf(items) => {
            if items.is_empty() {
                BoundFilterNode::ConstBool(true)
            } else {
                let mut bound = Vec::with_capacity(items.len());
                for item in items {
                    bound.push(bind_node(plan, item, strings)?);
                }
                BoundFilterNode::AllOf(bound)
            }
        }
        FilterExpr::AnyOf(items) => {
            if items.is_empty() {
                BoundFilterNode::ConstBool(true)
            } else {
                let mut bound = Vec::with_capacity(items.len());
                for item in items {
                    bound.push(bind_node(plan, item, strings)?);
                }
                BoundFilterNode::AnyOf(bound)
            }
        }
        FilterExpr::Not(inner) => BoundFilterNode::Not(Box::new(bind_node(plan, inner, strings)?)),
        FilterExpr::IsNull { field, is_null } => BoundFilterNode::IsNull {
            col: col_of(field)?,
            is_null: *is_null,
        },
        FilterExpr::CmpI64 { field, op, value } => BoundFilterNode::CmpI64 {
            col: col_of(field)?,
            op: *op,
            value: *value,
        },
        FilterExpr::BetweenI64 { field, lo, hi } => BoundFilterNode::BetweenI64 {
            col: col_of(field)?,
            lo: *lo,
            hi: *hi,
        },
        FilterExpr::InI64 {
            field,
            values,
            negate,
        } => {
            if values.is_empty() {
                BoundFilterNode::ConstBool(true)
            } else {
                BoundFilterNode::InI64 {
                    col: col_of(field)?,
                    values: values.clone(),
                    negate: *negate,
                }
            }
        }
        FilterExpr::CmpF64 { field, op, value } => BoundFilterNode::CmpF64 {
            col: col_of(field)?,
            op: *op,
            value: *value,
        },
        FilterExpr::BetweenF64 { field, lo, hi } => BoundFilterNode::BetweenF64 {
            col: col_of(field)?,
            lo: *lo,
            hi: *hi,
        },
        FilterExpr::EqBool {
            field,
            value,
            negate,
        } => BoundFilterNode::EqBool {
            col: col_of(field)?,
            value: *value,
            negate: *negate,
        },
        FilterExpr::CmpStr { field, op, value } => {
            let literal_idx = strings.len();
            strings.push(value.clone());
            BoundFilterNode::CmpStr {
                col: col_of(field)?,
                op: *op,
                literal_idx,
            }
        }
        FilterExpr::InStr {
            field,
            values,
            negate,
            ignore_case,
        } => {
            if values.is_empty() {
                BoundFilterNode::ConstBool(true)
            } else {
                let literal_start = strings.len();
                strings.extend(values.iter().cloned());
                BoundFilterNode::InStr {
                    col: col_of(field)?,
                    literal_start,
                    literal_len: values.len(),
                    negate: *negate,
                    ignore_case: *ignore_case,
                }
            }
        }
        FilterExpr::CmpUuid { field, op, value } => BoundFilterNode::CmpUuid {
            col: col_of(field)?,
            op: *op,
            value: *value,
        },
        FilterExpr::InUuid {
            field,
            values,
            negate,
        } => {
            if values.is_empty() {
                BoundFilterNode::ConstBool(true)
            } else {
                BoundFilterNode::InUuid {
                    col: col_of(field)?,
                    values: values.clone(),
                    negate: *negate,
                }
            }
        }
        FilterExpr::CmpColI64 { lhs, op, rhs } => BoundFilterNode::CmpColI64 {
            lhs: col_of(lhs)?,
            op: *op,
            rhs: col_of(rhs)?,
        },
        FilterExpr::CmpColF64 { lhs, op, rhs } => BoundFilterNode::CmpColF64 {
            lhs: col_of(lhs)?,
            op: *op,
            rhs: col_of(rhs)?,
        },
        FilterExpr::CmpColBool { lhs, rhs, negate } => BoundFilterNode::CmpColBool {
            lhs: col_of(lhs)?,
            rhs: col_of(rhs)?,
            negate: *negate,
        },
        FilterExpr::CmpColStr { lhs, op, rhs } => BoundFilterNode::CmpColStr {
            lhs: col_of(lhs)?,
            op: *op,
            rhs: col_of(rhs)?,
        },
    })
}

fn hash_node(hasher: &mut Sha256, node: &BoundFilterNode, strings: &[String]) {
    match node {
        BoundFilterNode::ConstBool(b) => {
            hasher.update([0, u8::from(*b)]);
        }
        BoundFilterNode::AllOf(items) => {
            hasher.update([1]);
            hasher.update((items.len() as u64).to_le_bytes());
            for item in items {
                hash_node(hasher, item, strings);
            }
        }
        BoundFilterNode::AnyOf(items) => {
            hasher.update([2]);
            hasher.update((items.len() as u64).to_le_bytes());
            for item in items {
                hash_node(hasher, item, strings);
            }
        }
        BoundFilterNode::Not(inner) => {
            hasher.update([3]);
            hash_node(hasher, inner, strings);
        }
        BoundFilterNode::IsNull { col, is_null } => {
            hasher.update([4, u8::from(*is_null)]);
            hasher.update((*col as u64).to_le_bytes());
        }
        BoundFilterNode::CmpI64 { col, op, value } => {
            hasher.update([5, op.tag()]);
            hasher.update((*col as u64).to_le_bytes());
            hasher.update(value.to_le_bytes());
        }
        BoundFilterNode::BetweenI64 { col, lo, hi } => {
            hasher.update([6]);
            hasher.update((*col as u64).to_le_bytes());
            hasher.update(lo.to_le_bytes());
            hasher.update(hi.to_le_bytes());
        }
        BoundFilterNode::InI64 {
            col,
            values,
            negate,
        } => {
            hasher.update([7, u8::from(*negate)]);
            hasher.update((*col as u64).to_le_bytes());
            hasher.update((values.len() as u64).to_le_bytes());
            for v in values {
                hasher.update(v.to_le_bytes());
            }
        }
        BoundFilterNode::CmpF64 { col, op, value } => {
            hasher.update([8, op.tag()]);
            hasher.update((*col as u64).to_le_bytes());
            hasher.update(value.to_bits().to_le_bytes());
        }
        BoundFilterNode::BetweenF64 { col, lo, hi } => {
            hasher.update([9]);
            hasher.update((*col as u64).to_le_bytes());
            hasher.update(lo.to_bits().to_le_bytes());
            hasher.update(hi.to_bits().to_le_bytes());
        }
        BoundFilterNode::EqBool { col, value, negate } => {
            hasher.update([10, u8::from(*value), u8::from(*negate)]);
            hasher.update((*col as u64).to_le_bytes());
        }
        BoundFilterNode::CmpStr {
            col,
            op,
            literal_idx,
        } => {
            hasher.update([11, op.tag()]);
            hasher.update((*col as u64).to_le_bytes());
            let s = &strings[*literal_idx];
            hasher.update((s.len() as u64).to_le_bytes());
            hasher.update(s.as_bytes());
        }
        BoundFilterNode::InStr {
            col,
            literal_start,
            literal_len,
            negate,
            ignore_case,
        } => {
            hasher.update([12, u8::from(*negate), u8::from(*ignore_case)]);
            hasher.update((*col as u64).to_le_bytes());
            hasher.update((*literal_len as u64).to_le_bytes());
            for s in &strings[*literal_start..(*literal_start + *literal_len)] {
                hasher.update((s.len() as u64).to_le_bytes());
                hasher.update(s.as_bytes());
            }
        }
        BoundFilterNode::CmpUuid { col, op, value } => {
            hasher.update([13, op.tag()]);
            hasher.update((*col as u64).to_le_bytes());
            hasher.update(value.to_le_bytes());
        }
        BoundFilterNode::InUuid {
            col,
            values,
            negate,
        } => {
            hasher.update([14, u8::from(*negate)]);
            hasher.update((*col as u64).to_le_bytes());
            hasher.update((values.len() as u64).to_le_bytes());
            for v in values {
                hasher.update(v.to_le_bytes());
            }
        }
        BoundFilterNode::CmpColI64 { lhs, op, rhs } => {
            hasher.update([15, op.tag()]);
            hasher.update((*lhs as u64).to_le_bytes());
            hasher.update((*rhs as u64).to_le_bytes());
        }
        BoundFilterNode::CmpColF64 { lhs, op, rhs } => {
            hasher.update([16, op.tag()]);
            hasher.update((*lhs as u64).to_le_bytes());
            hasher.update((*rhs as u64).to_le_bytes());
        }
        BoundFilterNode::CmpColBool { lhs, rhs, negate } => {
            hasher.update([17, u8::from(*negate)]);
            hasher.update((*lhs as u64).to_le_bytes());
            hasher.update((*rhs as u64).to_le_bytes());
        }
        BoundFilterNode::CmpColStr { lhs, op, rhs } => {
            hasher.update([18, op.tag()]);
            hasher.update((*lhs as u64).to_le_bytes());
            hasher.update((*rhs as u64).to_le_bytes());
        }
    }
}

/// Host row accessor trait exposed to Cranelift-compiled filter kernels.
pub trait FilterRowView {
    fn is_null(&self, col: usize) -> bool;
    fn get_i64(&self, col: usize) -> Option<i64>;
    fn get_f64(&self, col: usize) -> Option<f64>;
    fn get_bool(&self, col: usize) -> Option<bool>;
    fn get_str(&self, col: usize) -> Option<&str>;
    /// Optional 128-bit UUID accessor used by `CmpUuid` / `InUuid`.
    fn get_uuid(&self, _col: usize) -> Option<u128> {
        None
    }
}
