//! Closed, loop-free filter predicate DSL lowered directly into native
//! short-circuiting Cranelift CLIF basic blocks.
//!
//! Semantics match `runtime/engine/rust/rules-handler/src/filter.rs`:
//! - `Ne` and `NotIn` keep rows where the column is null.
//! - Every other comparison (`Eq`, `Gt`, `Gte`, `Lt`, `Lte`, `Between`, `In`)
//!   excludes null rows.
//! - Empty `AllOf` matches every row; empty `AnyOf` matches every row (matching
//!   `declarative-behaviors.md`).

use sha2::{Digest, Sha256};

use crate::plan::{SchemaHash, TypePlan};
use crate::DataplaneError;

/// Ordered comparison operator.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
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
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum StrOp {
    Eq,
    Ne,
    ContainsIgnoreCase,
}

impl StrOp {
    const fn tag(self) -> u8 {
        match self {
            Self::Eq => 1,
            Self::Ne => 2,
            Self::ContainsIgnoreCase => 3,
        }
    }
}

/// High-level filter expression over column names or indices.
#[derive(Debug, Clone, PartialEq)]
pub enum FilterExpr {
    AllOf(Vec<FilterExpr>),
    AnyOf(Vec<FilterExpr>),
    Not(Box<FilterExpr>),
    IsNull {
        field: String,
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
        negate: bool,
    },
    CmpStr {
        field: String,
        op: StrOp,
        value: String,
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
}

impl BoundFilterPlan {
    /// Resolves every field reference in `expr` against `plan` and computes a
    /// deterministic content hash for JIT module caching.
    pub fn bind(plan: &TypePlan, expr: &FilterExpr) -> Result<Self, DataplaneError> {
        let mut string_literals = Vec::new();
        let root = bind_node(plan, expr, &mut string_literals)?;
        let mut hasher = Sha256::new();
        hasher.update(b"superschematic-dataplane-filter-v1\0");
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
            hasher.update(strings[*literal_idx].as_bytes());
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
}
