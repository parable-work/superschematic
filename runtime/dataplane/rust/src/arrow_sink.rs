//! Streaming Apache Arrow `RecordBatch` sink and columnar filter bridge.
//!
//! Converts a [`TypePlan`] into an `arrow_schema::SchemaRef` matching
//! `sqlgen`'s `ArrowSchemaJSON` contract, then appends decoded JSONL rows
//! directly from the Cranelift JIT kernel into Arrow array builders with zero
//! `serde_json::Value` DOM allocation.

use std::collections::BTreeMap;
use std::sync::Arc;

use arrow_array::builder::{
    ArrayBuilder, BooleanBuilder, Date32Builder, Float32Builder, Float64Builder, Int16Builder,
    Int32Builder, Int64Builder, ListBuilder, StringBuilder, StructBuilder,
    TimestampMicrosecondBuilder,
};
use arrow_array::{
    make_array, Array, ArrayRef, BooleanArray, Date32Array, Float32Array, Float64Array, Int16Array,
    Int32Array, Int64Array, ListArray, RecordBatch, StringArray, StructArray,
    TimestampMicrosecondArray,
};
use arrow_data::transform::MutableArrayData;
use arrow_schema::{DataType, Field, Fields, Schema, SchemaRef, TimeUnit};
use serde::{Deserialize, Serialize};
use superschematic_schema_runtime::{index_path, UnknownFields, ValidationError, ValidationErrors};

use crate::engine::CompiledType;
use crate::filter::FilterRowView;
use crate::plan::{FieldPlan, FieldValueKind, ScalarKind, TypePlan};
use crate::runtime_helpers::{dispatch_plan_key, NestedDispatcherMap, RowSink};
use crate::scalars::{epoch_to_micros, parse_iso8601_micros, parse_iso_date_days, parse_uuid_u128};
use crate::scanner::{
    decode_string_span, parse_f64_bytes, parse_integer_bytes, JsonCursor, JsonKind,
};
use crate::DataplaneError;

/// Builds the Apache Arrow [`SchemaRef`] corresponding to `plan`.
pub fn arrow_schema_for_plan(plan: &TypePlan) -> SchemaRef {
    let fields: Vec<Field> = plan.fields.iter().map(arrow_field_for_plan).collect();
    Arc::new(Schema::new_with_metadata(fields, plan.metadata.clone()))
}

fn arrow_field_for_plan(field: &FieldPlan) -> Field {
    let dt = arrow_data_type_for_kind(&field.kind);
    let mut arrow_field = Field::new(&field.name, dt, !field.required);
    if !field.metadata.is_empty() {
        arrow_field = arrow_field.with_metadata(field.metadata.clone());
    }
    arrow_field
}

fn arrow_data_type_for_kind(kind: &FieldValueKind) -> DataType {
    match kind {
        FieldValueKind::Scalar(sk) => match sk {
            ScalarKind::Int64 => DataType::Int64,
            ScalarKind::Int32 => DataType::Int32,
            ScalarKind::Int16 => DataType::Int16,
            ScalarKind::Float64 => DataType::Float64,
            ScalarKind::Float32 => DataType::Float32,
            ScalarKind::Boolean => DataType::Boolean,
            ScalarKind::DateTime(_) => {
                DataType::Timestamp(TimeUnit::Microsecond, Some(Arc::from("UTC")))
            }
            ScalarKind::Date => DataType::Date32,
            ScalarKind::PlainString
            | ScalarKind::Uuid
            | ScalarKind::Email
            | ScalarKind::Url
            | ScalarKind::IpAddress
            | ScalarKind::Decimal
            | ScalarKind::AnyJson
            | ScalarKind::StructuredObject
            | ScalarKind::StructuredArray
            | ScalarKind::Vector => DataType::Utf8,
        },
        FieldValueKind::Enum { .. } | FieldValueKind::Map(_) | FieldValueKind::RequiredNull => {
            DataType::Utf8
        }
        FieldValueKind::Object(sub) => {
            let children: Fields = sub.fields.iter().map(arrow_field_for_plan).collect();
            DataType::Struct(children)
        }
        FieldValueKind::List(inner) => DataType::List(Arc::new(Field::new(
            "item",
            arrow_data_type_for_kind(inner),
            true,
        ))),
        FieldValueKind::Grid(inner) => {
            let inner_list = DataType::List(Arc::new(Field::new(
                "item",
                arrow_data_type_for_kind(inner),
                true,
            )));
            DataType::List(Arc::new(Field::new("item", inner_list, true)))
        }
    }
}

fn arrow_field_nullable_for_plan(field: &FieldPlan) -> Field {
    let dt = arrow_data_type_nullable_for_kind(&field.kind);
    let mut arrow_field = Field::new(&field.name, dt, true);
    if !field.metadata.is_empty() {
        arrow_field = arrow_field.with_metadata(field.metadata.clone());
    }
    arrow_field
}

fn arrow_data_type_nullable_for_kind(kind: &FieldValueKind) -> DataType {
    match kind {
        FieldValueKind::Object(sub) => {
            let children: Fields = sub
                .fields
                .iter()
                .map(arrow_field_nullable_for_plan)
                .collect();
            DataType::Struct(children)
        }
        FieldValueKind::List(inner) => DataType::List(Arc::new(Field::new(
            "item",
            arrow_data_type_nullable_for_kind(inner),
            true,
        ))),
        FieldValueKind::Grid(inner) => {
            let inner_list = DataType::List(Arc::new(Field::new(
                "item",
                arrow_data_type_nullable_for_kind(inner),
                true,
            )));
            DataType::List(Arc::new(Field::new("item", inner_list, true)))
        }
        other => arrow_data_type_for_kind(other),
    }
}

fn has_unmasked_nulls(parent: Option<&StructArray>, child: &dyn Array) -> bool {
    if child.null_count() == 0 {
        return false;
    }
    let Some(parent) = parent else {
        return true;
    };
    if parent.null_count() == 0 {
        return true;
    }
    (0..child.len()).any(|i| parent.is_valid(i) && child.is_null(i))
}

fn reconcile_array_nullability(
    array: ArrayRef,
    declared: &Field,
    parent_struct: Option<&StructArray>,
) -> Result<(ArrayRef, Field), DataplaneError> {
    let relax_self = !declared.is_nullable() && has_unmasked_nulls(parent_struct, array.as_ref());
    let nullable = declared.is_nullable() || relax_self;

    if let (Some(sa), DataType::Struct(declared_children)) = (
        array.as_any().downcast_ref::<StructArray>(),
        declared.data_type(),
    ) {
        let mut new_fields = Vec::with_capacity(declared_children.len());
        let mut new_arrays = Vec::with_capacity(declared_children.len());
        for (child_arr, child_field) in sa.columns().iter().zip(declared_children.iter()) {
            let (reconciled_arr, reconciled_field) =
                reconcile_array_nullability(Arc::clone(child_arr), child_field, Some(sa))?;
            new_arrays.push(reconciled_arr);
            new_fields.push(Arc::new(reconciled_field));
        }
        let fields = Fields::from(new_fields);
        let rebuilt = StructArray::try_new(fields.clone(), new_arrays, sa.nulls().cloned())
            .map_err(|e| DataplaneError::Arrow(e.to_string()))?;
        let mut out_field = Field::new(declared.name(), DataType::Struct(fields), nullable);
        if !declared.metadata().is_empty() {
            out_field = out_field.with_metadata(declared.metadata().clone());
        }
        return Ok((Arc::new(rebuilt), out_field));
    }

    if let (Some(la), DataType::List(declared_item)) = (
        array.as_any().downcast_ref::<ListArray>(),
        declared.data_type(),
    ) {
        let (reconciled_values, reconciled_item) =
            reconcile_array_nullability(Arc::clone(la.values()), declared_item, None)?;
        let item_arc = Arc::new(reconciled_item);
        let rebuilt = ListArray::try_new(
            Arc::clone(&item_arc),
            la.offsets().clone(),
            reconciled_values,
            la.nulls().cloned(),
        )
        .map_err(|e| DataplaneError::Arrow(e.to_string()))?;
        let mut out_field = Field::new(declared.name(), DataType::List(item_arc), nullable);
        if !declared.metadata().is_empty() {
            out_field = out_field.with_metadata(declared.metadata().clone());
        }
        return Ok((Arc::new(rebuilt), out_field));
    }

    let out_field = if relax_self {
        declared.clone().with_nullable(true)
    } else {
        declared.clone()
    };
    Ok((array, out_field))
}

fn build_record_batch_reconciled(
    declared_schema: &SchemaRef,
    arrays: Vec<ArrayRef>,
    row_count: usize,
) -> Result<RecordBatch, DataplaneError> {
    if arrays.is_empty() {
        let opts = arrow_array::RecordBatchOptions::new().with_row_count(Some(row_count));
        return RecordBatch::try_new_with_options(Arc::clone(declared_schema), arrays, &opts)
            .map_err(|e| DataplaneError::Arrow(e.to_string()));
    }
    let mut reconciled_fields = Vec::with_capacity(arrays.len());
    let mut reconciled_arrays = Vec::with_capacity(arrays.len());
    for (arr, field) in arrays.into_iter().zip(declared_schema.fields().iter()) {
        let (new_arr, new_field) = reconcile_array_nullability(arr, field, None)?;
        reconciled_arrays.push(new_arr);
        reconciled_fields.push(new_field);
    }
    let schema = Arc::new(Schema::new_with_metadata(
        reconciled_fields,
        declared_schema.metadata().clone(),
    ));
    RecordBatch::try_new(schema, reconciled_arrays)
        .map_err(|e| DataplaneError::Arrow(e.to_string()))
}

enum ColumnBuilder {
    Int64(Int64Builder),
    Int32(Int32Builder),
    Int16(Int16Builder),
    Float64(Float64Builder),
    Float32(Float32Builder),
    Boolean(BooleanBuilder),
    Utf8(StringBuilder),
    TimestampMicrosUtc(TimestampMicrosecondBuilder),
    Date32(Date32Builder),
    Struct {
        plan: Arc<TypePlan>,
        builder: StructBuilder,
    },
    List {
        inner_kind: Arc<FieldValueKind>,
        builder: ListBuilder<Box<dyn ArrayBuilder>>,
    },
    Grid {
        inner_kind: Arc<FieldValueKind>,
        builder: ListBuilder<Box<dyn ArrayBuilder>>,
    },
}

impl ColumnBuilder {
    fn from_kind(kind: &FieldValueKind, capacity: usize) -> Self {
        match kind {
            FieldValueKind::Scalar(ScalarKind::Int64) => {
                Self::Int64(Int64Builder::with_capacity(capacity))
            }
            FieldValueKind::Scalar(ScalarKind::Int32) => {
                Self::Int32(Int32Builder::with_capacity(capacity))
            }
            FieldValueKind::Scalar(ScalarKind::Int16) => {
                Self::Int16(Int16Builder::with_capacity(capacity))
            }
            FieldValueKind::Scalar(ScalarKind::Float64) => {
                Self::Float64(Float64Builder::with_capacity(capacity))
            }
            FieldValueKind::Scalar(ScalarKind::Float32) => {
                Self::Float32(Float32Builder::with_capacity(capacity))
            }
            FieldValueKind::Scalar(ScalarKind::Boolean) => {
                Self::Boolean(BooleanBuilder::with_capacity(capacity))
            }
            FieldValueKind::Scalar(ScalarKind::DateTime(_)) => Self::TimestampMicrosUtc(
                TimestampMicrosecondBuilder::with_capacity(capacity).with_timezone("UTC"),
            ),
            FieldValueKind::Scalar(ScalarKind::Date) => {
                Self::Date32(Date32Builder::with_capacity(capacity))
            }
            FieldValueKind::Object(sub) => {
                // Build with nullable child fields so dirty/incomplete nested structs
                // never panic inside `StructBuilder::finish`; strict nullability is
                // restored zero-copy in `reconcile_array_nullability` when no unmasked
                // nulls exist.
                let fields: Fields = sub
                    .fields
                    .iter()
                    .map(arrow_field_nullable_for_plan)
                    .collect();
                let child_builders: Vec<Box<dyn ArrayBuilder>> = sub
                    .fields
                    .iter()
                    .map(|f| make_boxed_builder(&f.kind, capacity))
                    .collect();
                Self::Struct {
                    plan: Arc::clone(sub),
                    builder: StructBuilder::new(fields, child_builders),
                }
            }
            FieldValueKind::List(inner) => {
                let values = make_boxed_builder(inner, capacity);
                let item_field = Arc::new(Field::new(
                    "item",
                    arrow_data_type_nullable_for_kind(inner),
                    true,
                ));
                Self::List {
                    inner_kind: Arc::new(clone_kind_shallow(inner)),
                    builder: ListBuilder::new(values).with_field(item_field),
                }
            }
            FieldValueKind::Grid(inner) => {
                let inner_values = make_boxed_builder(inner, capacity);
                let inner_item_field = Arc::new(Field::new(
                    "item",
                    arrow_data_type_nullable_for_kind(inner),
                    true,
                ));
                let inner_list: Box<dyn ArrayBuilder> =
                    Box::new(ListBuilder::new(inner_values).with_field(inner_item_field.clone()));
                let outer_item_field =
                    Arc::new(Field::new("item", DataType::List(inner_item_field), true));
                Self::Grid {
                    inner_kind: Arc::new(clone_kind_shallow(inner)),
                    builder: ListBuilder::new(inner_list).with_field(outer_item_field),
                }
            }
            FieldValueKind::Scalar(
                ScalarKind::AnyJson
                | ScalarKind::StructuredObject
                | ScalarKind::StructuredArray
                | ScalarKind::Vector,
            ) => Self::Utf8(StringBuilder::with_capacity(capacity, capacity * 96)),
            _ => Self::Utf8(StringBuilder::with_capacity(capacity, capacity * 32)),
        }
    }

    fn append_null(&mut self) {
        match self {
            Self::Int64(b) => b.append_null(),
            Self::Int32(b) => b.append_null(),
            Self::Int16(b) => b.append_null(),
            Self::Float64(b) => b.append_null(),
            Self::Float32(b) => b.append_null(),
            Self::Boolean(b) => b.append_null(),
            Self::Utf8(b) => b.append_null(),
            Self::TimestampMicrosUtc(b) => b.append_null(),
            Self::Date32(b) => b.append_null(),
            Self::Struct { plan, builder } => {
                for (i, child) in plan.fields.iter().enumerate() {
                    append_null_boxed(builder.field_builders_mut()[i].as_mut(), &child.kind);
                }
                builder.append_null();
            }
            Self::List { builder, .. } | Self::Grid { builder, .. } => builder.append_null(),
        }
    }

    fn finish(self) -> ArrayRef {
        match self {
            Self::Int64(mut b) => Arc::new(b.finish()),
            Self::Int32(mut b) => Arc::new(b.finish()),
            Self::Int16(mut b) => Arc::new(b.finish()),
            Self::Float64(mut b) => Arc::new(b.finish()),
            Self::Float32(mut b) => Arc::new(b.finish()),
            Self::Boolean(mut b) => Arc::new(b.finish()),
            Self::Utf8(mut b) => Arc::new(b.finish()),
            Self::TimestampMicrosUtc(mut b) => Arc::new(b.finish()),
            Self::Date32(mut b) => Arc::new(b.finish()),
            Self::Struct { mut builder, .. } => Arc::new(builder.finish()),
            Self::List { mut builder, .. } | Self::Grid { mut builder, .. } => {
                Arc::new(builder.finish())
            }
        }
    }
}

fn clone_kind_shallow(kind: &FieldValueKind) -> FieldValueKind {
    match kind {
        FieldValueKind::Scalar(sk) => FieldValueKind::Scalar(*sk),
        FieldValueKind::Enum { name, values } => FieldValueKind::Enum {
            name: name.clone(),
            values: values.clone(),
        },
        FieldValueKind::Object(sub) => FieldValueKind::Object(Arc::clone(sub)),
        FieldValueKind::List(inner) => FieldValueKind::List(Box::new(clone_kind_shallow(inner))),
        FieldValueKind::Grid(inner) => FieldValueKind::Grid(Box::new(clone_kind_shallow(inner))),
        FieldValueKind::Map(inner) => FieldValueKind::Map(Box::new(clone_kind_shallow(inner))),
        FieldValueKind::RequiredNull => FieldValueKind::RequiredNull,
    }
}

fn make_boxed_builder(kind: &FieldValueKind, capacity: usize) -> Box<dyn ArrayBuilder> {
    match kind {
        FieldValueKind::Scalar(ScalarKind::Int64) => {
            Box::new(Int64Builder::with_capacity(capacity))
        }
        FieldValueKind::Scalar(ScalarKind::Int32) => {
            Box::new(Int32Builder::with_capacity(capacity))
        }
        FieldValueKind::Scalar(ScalarKind::Int16) => {
            Box::new(Int16Builder::with_capacity(capacity))
        }
        FieldValueKind::Scalar(ScalarKind::Float64) => {
            Box::new(Float64Builder::with_capacity(capacity))
        }
        FieldValueKind::Scalar(ScalarKind::Float32) => {
            Box::new(Float32Builder::with_capacity(capacity))
        }
        FieldValueKind::Scalar(ScalarKind::Boolean) => {
            Box::new(BooleanBuilder::with_capacity(capacity))
        }
        FieldValueKind::Scalar(ScalarKind::DateTime(_)) => {
            Box::new(TimestampMicrosecondBuilder::with_capacity(capacity).with_timezone("UTC"))
        }
        FieldValueKind::Scalar(ScalarKind::Date) => {
            Box::new(Date32Builder::with_capacity(capacity))
        }
        FieldValueKind::Object(sub) => {
            let fields: Fields = sub
                .fields
                .iter()
                .map(arrow_field_nullable_for_plan)
                .collect();
            let children: Vec<Box<dyn ArrayBuilder>> = sub
                .fields
                .iter()
                .map(|f| make_boxed_builder(&f.kind, capacity))
                .collect();
            Box::new(StructBuilder::new(fields, children))
        }
        FieldValueKind::List(inner) => {
            let values = make_boxed_builder(inner, capacity);
            let item_field = Arc::new(Field::new(
                "item",
                arrow_data_type_nullable_for_kind(inner),
                true,
            ));
            Box::new(ListBuilder::new(values).with_field(item_field))
        }
        FieldValueKind::Grid(inner) => {
            let inner_values = make_boxed_builder(inner, capacity);
            let inner_item_field = Arc::new(Field::new(
                "item",
                arrow_data_type_nullable_for_kind(inner),
                true,
            ));
            let inner_list: Box<dyn ArrayBuilder> =
                Box::new(ListBuilder::new(inner_values).with_field(inner_item_field.clone()));
            let outer_item_field =
                Arc::new(Field::new("item", DataType::List(inner_item_field), true));
            Box::new(ListBuilder::new(inner_list).with_field(outer_item_field))
        }
        _ => Box::new(StringBuilder::with_capacity(capacity, capacity * 16)),
    }
}

fn append_null_boxed(builder: &mut dyn ArrayBuilder, kind: &FieldValueKind) {
    match kind {
        FieldValueKind::Scalar(ScalarKind::Int64) => {
            builder
                .as_any_mut()
                .downcast_mut::<Int64Builder>()
                .unwrap()
                .append_null();
        }
        FieldValueKind::Scalar(ScalarKind::Int32) => {
            builder
                .as_any_mut()
                .downcast_mut::<Int32Builder>()
                .unwrap()
                .append_null();
        }
        FieldValueKind::Scalar(ScalarKind::Int16) => {
            builder
                .as_any_mut()
                .downcast_mut::<Int16Builder>()
                .unwrap()
                .append_null();
        }
        FieldValueKind::Scalar(ScalarKind::Float64) => {
            builder
                .as_any_mut()
                .downcast_mut::<Float64Builder>()
                .unwrap()
                .append_null();
        }
        FieldValueKind::Scalar(ScalarKind::Float32) => {
            builder
                .as_any_mut()
                .downcast_mut::<Float32Builder>()
                .unwrap()
                .append_null();
        }
        FieldValueKind::Scalar(ScalarKind::Boolean) => {
            builder
                .as_any_mut()
                .downcast_mut::<BooleanBuilder>()
                .unwrap()
                .append_null();
        }
        FieldValueKind::Scalar(ScalarKind::DateTime(_)) => {
            builder
                .as_any_mut()
                .downcast_mut::<TimestampMicrosecondBuilder>()
                .unwrap()
                .append_null();
        }
        FieldValueKind::Scalar(ScalarKind::Date) => {
            builder
                .as_any_mut()
                .downcast_mut::<Date32Builder>()
                .unwrap()
                .append_null();
        }
        FieldValueKind::Object(sub) => {
            let sb = builder
                .as_any_mut()
                .downcast_mut::<StructBuilder>()
                .unwrap();
            for (i, child) in sub.fields.iter().enumerate() {
                append_null_boxed(sb.field_builders_mut()[i].as_mut(), &child.kind);
            }
            sb.append_null();
        }
        FieldValueKind::List(_) | FieldValueKind::Grid(_) => {
            builder
                .as_any_mut()
                .downcast_mut::<ListBuilder<Box<dyn ArrayBuilder>>>()
                .unwrap()
                .append_null();
        }
        _ => {
            builder
                .as_any_mut()
                .downcast_mut::<StringBuilder>()
                .unwrap()
                .append_null();
        }
    }
}

/// Zero-DOM streaming JSON -> Arrow builder for nested values (`Struct`, `List`, `Grid`, primitives).
fn append_json_into_boxed(
    builder: &mut dyn ArrayBuilder,
    kind: &FieldValueKind,
    cur: &mut JsonCursor<'_>,
    scratch: &mut Vec<u8>,
    dispatchers: Option<&NestedDispatcherMap>,
) -> Result<(), String> {
    if cur.peek_kind() == JsonKind::Null {
        cur.read_null().map_err(|e| e.to_string())?;
        append_null_boxed(builder, kind);
        return Ok(());
    }
    match kind {
        FieldValueKind::Scalar(ScalarKind::Int64) => {
            let b = builder.as_any_mut().downcast_mut::<Int64Builder>().unwrap();
            if cur.peek_kind() == JsonKind::Number {
                let raw = cur.read_number_raw().map_err(|e| e.to_string())?;
                match parse_integer_bytes(raw) {
                    Some(v) => b.append_value(v),
                    None => b.append_null(),
                }
            } else {
                cur.skip_value().map_err(|e| e.to_string())?;
                b.append_null();
            }
        }
        FieldValueKind::Scalar(ScalarKind::Int32) => {
            let b = builder.as_any_mut().downcast_mut::<Int32Builder>().unwrap();
            if cur.peek_kind() == JsonKind::Number {
                let raw = cur.read_number_raw().map_err(|e| e.to_string())?;
                match parse_integer_bytes(raw).and_then(|v| i32::try_from(v).ok()) {
                    Some(v) => b.append_value(v),
                    None => b.append_null(),
                }
            } else {
                cur.skip_value().map_err(|e| e.to_string())?;
                b.append_null();
            }
        }
        FieldValueKind::Scalar(ScalarKind::Int16) => {
            let b = builder.as_any_mut().downcast_mut::<Int16Builder>().unwrap();
            if cur.peek_kind() == JsonKind::Number {
                let raw = cur.read_number_raw().map_err(|e| e.to_string())?;
                match parse_integer_bytes(raw).and_then(|v| i16::try_from(v).ok()) {
                    Some(v) => b.append_value(v),
                    None => b.append_null(),
                }
            } else {
                cur.skip_value().map_err(|e| e.to_string())?;
                b.append_null();
            }
        }
        FieldValueKind::Scalar(ScalarKind::Float64) => {
            let b = builder
                .as_any_mut()
                .downcast_mut::<Float64Builder>()
                .unwrap();
            if cur.peek_kind() == JsonKind::Number {
                let raw = cur.read_number_raw().map_err(|e| e.to_string())?;
                match parse_f64_bytes(raw) {
                    Some(v) => b.append_value(v),
                    None => b.append_null(),
                }
            } else {
                cur.skip_value().map_err(|e| e.to_string())?;
                b.append_null();
            }
        }
        FieldValueKind::Scalar(ScalarKind::Float32) => {
            let b = builder
                .as_any_mut()
                .downcast_mut::<Float32Builder>()
                .unwrap();
            if cur.peek_kind() == JsonKind::Number {
                let raw = cur.read_number_raw().map_err(|e| e.to_string())?;
                match parse_f64_bytes(raw) {
                    #[allow(clippy::cast_possible_truncation)]
                    Some(v) => b.append_value(v as f32),
                    None => b.append_null(),
                }
            } else {
                cur.skip_value().map_err(|e| e.to_string())?;
                b.append_null();
            }
        }
        FieldValueKind::Scalar(ScalarKind::Boolean) => {
            let b = builder
                .as_any_mut()
                .downcast_mut::<BooleanBuilder>()
                .unwrap();
            if cur.peek_kind() == JsonKind::Bool {
                let v = cur.read_bool().map_err(|e| e.to_string())?;
                b.append_value(v);
            } else {
                cur.skip_value().map_err(|e| e.to_string())?;
                b.append_null();
            }
        }
        FieldValueKind::Scalar(ScalarKind::DateTime(fmt)) => {
            let b = builder
                .as_any_mut()
                .downcast_mut::<TimestampMicrosecondBuilder>()
                .unwrap();
            match cur.peek_kind() {
                JsonKind::String => {
                    let span = cur.read_string_span().map_err(|e| e.to_string())?;
                    let text = decode_string_span(span, scratch).map_err(|e| e.to_string())?;
                    match parse_iso8601_micros(text) {
                        Some(m) => b.append_value(m),
                        None => b.append_null(),
                    }
                }
                JsonKind::Number => {
                    let raw = cur.read_number_raw().map_err(|e| e.to_string())?;
                    match parse_integer_bytes(raw).and_then(|n| epoch_to_micros(n, *fmt)) {
                        Some(m) => b.append_value(m),
                        None => b.append_null(),
                    }
                }
                _ => {
                    cur.skip_value().map_err(|e| e.to_string())?;
                    b.append_null();
                }
            }
        }
        FieldValueKind::Scalar(ScalarKind::Date) => {
            let b = builder
                .as_any_mut()
                .downcast_mut::<Date32Builder>()
                .unwrap();
            if cur.peek_kind() == JsonKind::String {
                let span = cur.read_string_span().map_err(|e| e.to_string())?;
                let text = decode_string_span(span, scratch).map_err(|e| e.to_string())?;
                match parse_iso_date_days(text) {
                    Some(d) => b.append_value(d),
                    None => b.append_null(),
                }
            } else {
                cur.skip_value().map_err(|e| e.to_string())?;
                b.append_null();
            }
        }
        FieldValueKind::Scalar(
            ScalarKind::AnyJson
            | ScalarKind::StructuredObject
            | ScalarKind::StructuredArray
            | ScalarKind::Vector,
        )
        | FieldValueKind::Map(_) => {
            let b = builder
                .as_any_mut()
                .downcast_mut::<StringBuilder>()
                .unwrap();
            let raw = cur.skip_value().map_err(|e| e.to_string())?;
            let text = std::str::from_utf8(raw).map_err(|e| e.to_string())?;
            b.append_value(text);
        }
        FieldValueKind::Object(sub) => {
            let sb = builder
                .as_any_mut()
                .downcast_mut::<StructBuilder>()
                .unwrap();
            append_struct_from_cursor(sb, sub, cur, dispatchers)?;
        }
        FieldValueKind::List(inner) => {
            let lb = builder
                .as_any_mut()
                .downcast_mut::<ListBuilder<Box<dyn ArrayBuilder>>>()
                .unwrap();
            append_list_from_cursor(lb, inner, cur, dispatchers)?;
        }
        FieldValueKind::Grid(inner) => {
            let lb = builder
                .as_any_mut()
                .downcast_mut::<ListBuilder<Box<dyn ArrayBuilder>>>()
                .unwrap();
            append_grid_from_cursor(lb, inner, cur, dispatchers)?;
        }
        _ => {
            let b = builder
                .as_any_mut()
                .downcast_mut::<StringBuilder>()
                .unwrap();
            if cur.peek_kind() == JsonKind::String {
                let span = cur.read_string_span().map_err(|e| e.to_string())?;
                let text = decode_string_span(span, scratch).map_err(|e| e.to_string())?;
                b.append_value(text);
            } else {
                cur.skip_value().map_err(|e| e.to_string())?;
                b.append_null();
            }
        }
    }
    Ok(())
}

fn append_struct_from_cursor(
    sb: &mut StructBuilder,
    plan: &TypePlan,
    cur: &mut JsonCursor<'_>,
    dispatchers: Option<&NestedDispatcherMap>,
) -> Result<(), String> {
    if cur.peek_kind() != JsonKind::Object {
        cur.skip_value().map_err(|e| e.to_string())?;
        for (i, child) in plan.fields.iter().enumerate() {
            append_null_boxed(sb.field_builders_mut()[i].as_mut(), &child.kind);
        }
        sb.append_null();
        return Ok(());
    }
    cur.expect_byte(b'{').map_err(|e| e.to_string())?;
    // Record the last-seen raw byte span per field so duplicate JSON keys
    // follow exact last-wins semantics without desynchronizing child builder
    // lengths inside Arrow's StructBuilder.
    let mut spans: Vec<Option<(usize, usize)>> = vec![None; plan.fields.len()];
    let mut key_buf = Vec::new();
    let mut first = true;
    while let Some(key_span) = cur.next_object_key(first).map_err(|e| e.to_string())? {
        first = false;
        let key = decode_string_span(key_span, &mut key_buf).map_err(|e| e.to_string())?;
        let val_start = cur.pos();
        cur.skip_value().map_err(|e| e.to_string())?;
        let val_end = cur.pos();
        if let Some(idx) = dispatch_plan_key(plan, key, dispatchers) {
            spans[idx] = Some((val_start, val_end));
        }
    }
    let input = cur.input();
    let mut val_buf = Vec::new();
    for (idx, span) in spans.into_iter().enumerate() {
        let child_kind = &plan.fields[idx].kind;
        match span {
            Some((start, end)) => {
                let mut child_cur = JsonCursor::new(&input[start..end]);
                append_json_into_boxed(
                    sb.field_builders_mut()[idx].as_mut(),
                    child_kind,
                    &mut child_cur,
                    &mut val_buf,
                    dispatchers,
                )?;
            }
            None => {
                append_null_boxed(sb.field_builders_mut()[idx].as_mut(), child_kind);
            }
        }
    }
    sb.append(true);
    Ok(())
}

fn append_list_from_cursor(
    lb: &mut ListBuilder<Box<dyn ArrayBuilder>>,
    inner: &FieldValueKind,
    cur: &mut JsonCursor<'_>,
    dispatchers: Option<&NestedDispatcherMap>,
) -> Result<(), String> {
    if cur.peek_kind() != JsonKind::Array {
        cur.skip_value().map_err(|e| e.to_string())?;
        lb.append_null();
        return Ok(());
    }
    cur.expect_byte(b'[').map_err(|e| e.to_string())?;
    let mut val_buf = Vec::new();
    let mut first = true;
    while cur.next_array_item(first).map_err(|e| e.to_string())? {
        first = false;
        append_json_into_boxed(lb.values().as_mut(), inner, cur, &mut val_buf, dispatchers)?;
    }
    lb.append(true);
    Ok(())
}

fn append_grid_from_cursor(
    outer: &mut ListBuilder<Box<dyn ArrayBuilder>>,
    inner: &FieldValueKind,
    cur: &mut JsonCursor<'_>,
    dispatchers: Option<&NestedDispatcherMap>,
) -> Result<(), String> {
    if cur.peek_kind() != JsonKind::Array {
        cur.skip_value().map_err(|e| e.to_string())?;
        outer.append_null();
        return Ok(());
    }
    cur.expect_byte(b'[').map_err(|e| e.to_string())?;
    let mut first_row = true;
    while cur.next_array_item(first_row).map_err(|e| e.to_string())? {
        first_row = false;
        let inner_lb = outer
            .values()
            .as_any_mut()
            .downcast_mut::<ListBuilder<Box<dyn ArrayBuilder>>>()
            .unwrap();
        if cur.peek_kind() == JsonKind::Null {
            cur.read_null().map_err(|e| e.to_string())?;
            inner_lb.append_null();
        } else {
            append_list_from_cursor(inner_lb, inner, cur, dispatchers)?;
        }
    }
    outer.append(true);
    Ok(())
}

/// Streaming Apache Arrow [`RecordBatch`] sink driven by a Cranelift row kernel.
pub struct ArrowBatchSink {
    schema: SchemaRef,
    columns: Vec<ColumnBuilder>,
    row_written: Vec<bool>,
    row_count: usize,
    nested_dispatchers: Option<NestedDispatcherMap>,
}

impl ArrowBatchSink {
    pub fn new(plan: &TypePlan, capacity: usize) -> Self {
        let schema = arrow_schema_for_plan(plan);
        let columns = plan
            .fields
            .iter()
            .map(|f| ColumnBuilder::from_kind(&f.kind, capacity))
            .collect();
        let row_written = vec![false; plan.fields.len()];
        Self {
            schema,
            columns,
            row_written,
            row_count: 0,
            nested_dispatchers: None,
        }
    }

    pub fn with_nested_dispatchers(mut self, dispatchers: NestedDispatcherMap) -> Self {
        self.nested_dispatchers = Some(dispatchers);
        self
    }

    pub fn schema(&self) -> SchemaRef {
        Arc::clone(&self.schema)
    }

    pub fn row_count(&self) -> usize {
        self.row_count
    }

    pub fn finish(self) -> Result<RecordBatch, DataplaneError> {
        let arrays: Vec<ArrayRef> = self
            .columns
            .into_iter()
            .map(ColumnBuilder::finish)
            .collect();
        build_record_batch_reconciled(&self.schema, arrays, self.row_count)
    }
}

impl RowSink for ArrowBatchSink {
    fn begin_row(&mut self) -> Result<(), String> {
        self.row_written.fill(false);
        Ok(())
    }

    fn emit_i64(&mut self, field_idx: usize, value: i64) -> Result<(), String> {
        if self.row_written[field_idx] {
            return Ok(());
        }
        self.row_written[field_idx] = true;
        match &mut self.columns[field_idx] {
            ColumnBuilder::Int64(b) => b.append_value(value),
            ColumnBuilder::Int32(b) => match i32::try_from(value) {
                Ok(v) => b.append_value(v),
                Err(_) => b.append_null(),
            },
            ColumnBuilder::Int16(b) => match i16::try_from(value) {
                Ok(v) => b.append_value(v),
                Err(_) => b.append_null(),
            },
            #[allow(clippy::cast_precision_loss)]
            ColumnBuilder::Float64(b) => b.append_value(value as f64),
            #[allow(clippy::cast_precision_loss)]
            ColumnBuilder::Float32(b) => b.append_value(value as f32),
            col => col.append_null(),
        }
        Ok(())
    }

    fn emit_f64(&mut self, field_idx: usize, value: f64) -> Result<(), String> {
        if self.row_written[field_idx] {
            return Ok(());
        }
        self.row_written[field_idx] = true;
        match &mut self.columns[field_idx] {
            ColumnBuilder::Float64(b) => b.append_value(value),
            #[allow(clippy::cast_possible_truncation)]
            ColumnBuilder::Float32(b) => b.append_value(value as f32),
            col => col.append_null(),
        }
        Ok(())
    }

    fn emit_bool(&mut self, field_idx: usize, value: bool) -> Result<(), String> {
        if self.row_written[field_idx] {
            return Ok(());
        }
        self.row_written[field_idx] = true;
        match &mut self.columns[field_idx] {
            ColumnBuilder::Boolean(b) => b.append_value(value),
            col => col.append_null(),
        }
        Ok(())
    }

    fn emit_str(&mut self, field_idx: usize, value: &str) -> Result<(), String> {
        if self.row_written[field_idx] {
            return Ok(());
        }
        self.row_written[field_idx] = true;
        match &mut self.columns[field_idx] {
            ColumnBuilder::Utf8(b) => b.append_value(value),
            col => col.append_null(),
        }
        Ok(())
    }

    fn emit_timestamp_micros(&mut self, field_idx: usize, micros: i64) -> Result<(), String> {
        if self.row_written[field_idx] {
            return Ok(());
        }
        self.row_written[field_idx] = true;
        match &mut self.columns[field_idx] {
            ColumnBuilder::TimestampMicrosUtc(b) => b.append_value(micros),
            col => col.append_null(),
        }
        Ok(())
    }

    fn emit_date_days(&mut self, field_idx: usize, days: i32) -> Result<(), String> {
        if self.row_written[field_idx] {
            return Ok(());
        }
        self.row_written[field_idx] = true;
        match &mut self.columns[field_idx] {
            ColumnBuilder::Date32(b) => b.append_value(days),
            col => col.append_null(),
        }
        Ok(())
    }

    fn emit_raw_json(&mut self, field_idx: usize, raw: &[u8]) -> Result<(), String> {
        if self.row_written[field_idx] {
            return Ok(());
        }
        self.row_written[field_idx] = true;
        match &mut self.columns[field_idx] {
            ColumnBuilder::Utf8(b) => {
                let text = std::str::from_utf8(raw).map_err(|e| e.to_string())?;
                b.append_value(text);
            }
            ColumnBuilder::Struct { plan, builder } => {
                let mut cur = JsonCursor::new(raw);
                append_struct_from_cursor(
                    builder,
                    plan,
                    &mut cur,
                    self.nested_dispatchers.as_ref(),
                )?;
            }
            ColumnBuilder::List {
                inner_kind,
                builder,
            } => {
                let mut cur = JsonCursor::new(raw);
                append_list_from_cursor(
                    builder,
                    inner_kind,
                    &mut cur,
                    self.nested_dispatchers.as_ref(),
                )?;
            }
            ColumnBuilder::Grid {
                inner_kind,
                builder,
            } => {
                let mut cur = JsonCursor::new(raw);
                append_grid_from_cursor(
                    builder,
                    inner_kind,
                    &mut cur,
                    self.nested_dispatchers.as_ref(),
                )?;
            }
            col => col.append_null(),
        }
        Ok(())
    }

    fn emit_null(&mut self, field_idx: usize) -> Result<(), String> {
        if self.row_written[field_idx] {
            return Ok(());
        }
        self.row_written[field_idx] = true;
        self.columns[field_idx].append_null();
        Ok(())
    }

    fn finish_row(&mut self, _seen_mask: &[u64]) -> Result<(), String> {
        for (idx, written) in self.row_written.iter().enumerate() {
            if !written {
                self.columns[idx].append_null();
            }
        }
        self.row_count += 1;
        Ok(())
    }
}

// ---- Arrow RecordBatch view for Cranelift-compiled filter kernels ----

enum TypedColumn<'a> {
    Int64(&'a Int64Array),
    Int32(&'a Int32Array),
    Int16(&'a Int16Array),
    Float64(&'a Float64Array),
    Float32(&'a Float32Array),
    Boolean(&'a BooleanArray),
    Utf8(&'a StringArray),
    TimestampMicros(&'a TimestampMicrosecondArray),
    Date32(&'a Date32Array),
    Other(&'a dyn Array),
}

/// Zero-copy columnar row view backed by pre-downcast Arrow arrays.
pub struct ArrowBatchView<'a> {
    columns: Vec<TypedColumn<'a>>,
    row_idx: usize,
}

impl<'a> ArrowBatchView<'a> {
    pub fn new(batch: &'a RecordBatch) -> Self {
        let columns = batch
            .columns()
            .iter()
            .map(|col| match col.data_type() {
                DataType::Int64 => {
                    TypedColumn::Int64(col.as_any().downcast_ref::<Int64Array>().unwrap())
                }
                DataType::Int32 => {
                    TypedColumn::Int32(col.as_any().downcast_ref::<Int32Array>().unwrap())
                }
                DataType::Int16 => {
                    TypedColumn::Int16(col.as_any().downcast_ref::<Int16Array>().unwrap())
                }
                DataType::Float64 => {
                    TypedColumn::Float64(col.as_any().downcast_ref::<Float64Array>().unwrap())
                }
                DataType::Float32 => {
                    TypedColumn::Float32(col.as_any().downcast_ref::<Float32Array>().unwrap())
                }
                DataType::Boolean => {
                    TypedColumn::Boolean(col.as_any().downcast_ref::<BooleanArray>().unwrap())
                }
                DataType::Utf8 => {
                    TypedColumn::Utf8(col.as_any().downcast_ref::<StringArray>().unwrap())
                }
                DataType::Timestamp(TimeUnit::Microsecond, _) => TypedColumn::TimestampMicros(
                    col.as_any()
                        .downcast_ref::<TimestampMicrosecondArray>()
                        .unwrap(),
                ),
                DataType::Date32 => {
                    TypedColumn::Date32(col.as_any().downcast_ref::<Date32Array>().unwrap())
                }
                _ => TypedColumn::Other(col.as_ref()),
            })
            .collect();
        Self {
            columns,
            row_idx: 0,
        }
    }

    #[inline]
    pub fn set_row(&mut self, row_idx: usize) {
        self.row_idx = row_idx;
    }
}

impl FilterRowView for ArrowBatchView<'_> {
    #[inline]
    fn is_null(&self, col: usize) -> bool {
        let row = self.row_idx;
        match &self.columns[col] {
            TypedColumn::Int64(a) => a.is_null(row),
            TypedColumn::Int32(a) => a.is_null(row),
            TypedColumn::Int16(a) => a.is_null(row),
            TypedColumn::Float64(a) => a.is_null(row),
            TypedColumn::Float32(a) => a.is_null(row),
            TypedColumn::Boolean(a) => a.is_null(row),
            TypedColumn::Utf8(a) => a.is_null(row),
            TypedColumn::TimestampMicros(a) => a.is_null(row),
            TypedColumn::Date32(a) => a.is_null(row),
            TypedColumn::Other(a) => a.is_null(row),
        }
    }

    #[inline]
    fn get_i64(&self, col: usize) -> Option<i64> {
        let row = self.row_idx;
        match &self.columns[col] {
            TypedColumn::Int64(a) if a.is_valid(row) => Some(a.value(row)),
            TypedColumn::Int32(a) if a.is_valid(row) => Some(i64::from(a.value(row))),
            TypedColumn::Int16(a) if a.is_valid(row) => Some(i64::from(a.value(row))),
            TypedColumn::TimestampMicros(a) if a.is_valid(row) => Some(a.value(row)),
            TypedColumn::Date32(a) if a.is_valid(row) => Some(i64::from(a.value(row))),
            _ => None,
        }
    }

    #[inline]
    fn get_f64(&self, col: usize) -> Option<f64> {
        let row = self.row_idx;
        match &self.columns[col] {
            TypedColumn::Float64(a) if a.is_valid(row) => Some(a.value(row)),
            TypedColumn::Float32(a) if a.is_valid(row) => Some(f64::from(a.value(row))),
            #[allow(clippy::cast_precision_loss)]
            TypedColumn::Int64(a) if a.is_valid(row) => Some(a.value(row) as f64),
            TypedColumn::Int32(a) if a.is_valid(row) => Some(f64::from(a.value(row))),
            TypedColumn::Int16(a) if a.is_valid(row) => Some(f64::from(a.value(row))),
            _ => None,
        }
    }

    #[inline]
    fn get_bool(&self, col: usize) -> Option<bool> {
        let row = self.row_idx;
        match &self.columns[col] {
            TypedColumn::Boolean(a) if a.is_valid(row) => Some(a.value(row)),
            _ => None,
        }
    }

    #[inline]
    fn get_str(&self, col: usize) -> Option<&str> {
        let row = self.row_idx;
        match &self.columns[col] {
            TypedColumn::Utf8(a) if a.is_valid(row) => Some(a.value(row)),
            _ => None,
        }
    }

    #[inline]
    fn get_uuid(&self, col: usize) -> Option<u128> {
        self.get_str(col).and_then(parse_uuid_u128)
    }
}

/// Compacts `batch` keeping only rows where `mask` is `true`, supporting every
/// Arrow data type emitted by the dataplane sink (primitives, Utf8, timestamps,
/// dates, nested structs, lists, and 2D grids) with zero extra crate deps.
pub fn filter_record_batch_by_mask(
    batch: &RecordBatch,
    mask: &BooleanArray,
) -> Result<RecordBatch, DataplaneError> {
    if batch.num_rows() != mask.len() {
        return Err(DataplaneError::Arrow(format!(
            "filter mask length {} does not match batch row count {}",
            mask.len(),
            batch.num_rows()
        )));
    }
    let total = batch.num_rows();
    let mut kept = 0_usize;
    for i in 0..total {
        if mask.is_valid(i) && mask.value(i) {
            kept += 1;
        }
    }
    if kept == total {
        return Ok(batch.clone());
    }
    if kept == 0 {
        return Ok(batch.slice(0, 0));
    }
    if batch.num_columns() == 0 {
        let opts = arrow_array::RecordBatchOptions::new().with_row_count(Some(kept));
        return RecordBatch::try_new_with_options(batch.schema(), Vec::new(), &opts)
            .map_err(|e| DataplaneError::Arrow(e.to_string()));
    }

    // Collect contiguous true runs once so every column extends in bulk spans.
    let mut runs: Vec<(usize, usize)> = Vec::new();
    let mut idx = 0_usize;
    while idx < total {
        if mask.is_valid(idx) && mask.value(idx) {
            let start = idx;
            idx += 1;
            while idx < total && mask.is_valid(idx) && mask.value(idx) {
                idx += 1;
            }
            runs.push((start, idx));
        } else {
            idx += 1;
        }
    }

    let mut filtered_cols: Vec<ArrayRef> = Vec::with_capacity(batch.num_columns());
    for col in batch.columns() {
        let data = col.to_data();
        let mut mutable = MutableArrayData::new(vec![&data], false, kept);
        for &(start, end) in &runs {
            mutable
                .try_extend(0, start, end)
                .map_err(|e| DataplaneError::Arrow(e.to_string()))?;
        }
        filtered_cols.push(make_array(mutable.freeze()));
    }
    RecordBatch::try_new(batch.schema(), filtered_cols)
        .map_err(|e| DataplaneError::Arrow(e.to_string()))
}

/// Exports `batch` zero-copy into the Apache Arrow C Data Interface structs
/// (`FFI_ArrowArray`, `FFI_ArrowSchema`), suitable for PyArrow
/// (`RecordBatch._import_from_c`) or Arrow Go (`cdata.ImportCArrowRecordBatch`).
#[cfg(feature = "ffi")]
pub fn record_batch_to_arrow_c(
    batch: &RecordBatch,
) -> Result<
    (
        arrow_array::ffi::FFI_ArrowArray,
        arrow_array::ffi::FFI_ArrowSchema,
    ),
    DataplaneError,
> {
    let struct_array = if batch.num_columns() == 0 {
        StructArray::new_empty_fields(batch.num_rows(), None)
    } else {
        StructArray::from(batch.clone())
    };
    arrow_array::ffi::to_ffi(&struct_array.into_data())
        .map_err(|e| DataplaneError::Arrow(format!("export Arrow C Data Interface: {e}")))
}

// ---- Compiled child-table explosion (parent + child Arrow RecordBatches) ----

fn default_scalar_value_column() -> String {
    "value".to_owned()
}

fn default_drop_from_parent() -> bool {
    true
}

fn default_index_column() -> Option<String> {
    Some("_index".to_owned())
}

/// Specification for exploding an array field on a parent schema into a
/// normalized child Apache Arrow table (for example `orders.items` ->
/// `orders__items` or `audit_logs.targets` -> `audit_logs__target`).
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ChildTableSpec {
    /// Array field name on the parent schema to explode (`List<Struct>` or `List<Scalar>`).
    pub field_name: String,
    /// Output child table name in [`ExplodedBatchSet::children`].
    pub table_name: String,
    /// Parent field whose value is stamped as the foreign key on every child row.
    pub parent_key_field: String,
    /// Foreign-key column name in the child Arrow schema (e.g. `"_parent_id"`).
    #[serde(default)]
    pub parent_key_column: String,
    /// Optional 0-based `Int32` element ordinal column in the child Arrow schema.
    #[serde(default = "default_index_column")]
    pub index_column: Option<String>,
    /// Column name used for `List<Scalar>` / `List<Enum>` child tables (default `"value"`).
    #[serde(default = "default_scalar_value_column")]
    pub scalar_value_column: String,
    /// When `true`, omit `field_name` from the parent `RecordBatch` (the field is
    /// still parsed and validated during streaming).
    #[serde(default = "default_drop_from_parent")]
    pub drop_from_parent: bool,
}

impl ChildTableSpec {
    /// Creates a child-table spec with conventional defaults:
    /// `parent_key_column = format!("_parent_{parent_key_field}")`,
    /// `index_column = Some("_index")`, `scalar_value_column = "value"`,
    /// and `drop_from_parent = true`.
    pub fn new(
        field_name: impl Into<String>,
        table_name: impl Into<String>,
        parent_key_field: impl Into<String>,
    ) -> Self {
        let pk = parent_key_field.into();
        let parent_key_column = format!("_parent_{pk}");
        Self {
            field_name: field_name.into(),
            table_name: table_name.into(),
            parent_key_field: pk,
            parent_key_column,
            index_column: Some("_index".to_owned()),
            scalar_value_column: "value".to_owned(),
            drop_from_parent: true,
        }
    }

    pub fn with_parent_key_column(mut self, col: impl Into<String>) -> Self {
        self.parent_key_column = col.into();
        self
    }

    pub fn with_index_column(mut self, col: Option<String>) -> Self {
        self.index_column = col;
        self
    }

    pub fn with_scalar_value_column(mut self, col: impl Into<String>) -> Self {
        self.scalar_value_column = col.into();
        self
    }

    pub fn with_drop_from_parent(mut self, drop_from_parent: bool) -> Self {
        self.drop_from_parent = drop_from_parent;
        self
    }
}

/// Output of a single-pass exploded JSONL decode: the parent table's Arrow
/// [`RecordBatch`] plus one [`RecordBatch`] per configured child table.
#[derive(Debug)]
pub struct ExplodedBatchSet {
    pub parent: RecordBatch,
    pub children: BTreeMap<String, RecordBatch>,
}

#[derive(Clone, Debug)]
enum ParentKeyValue {
    Null,
    I64(i64),
    F64(f64),
    Bool(bool),
    Str(String),
    TimestampMicros(i64),
    DateDays(i32),
}

enum CompiledChildKind {
    Object { compiled: Arc<CompiledType> },
    Scalar { kind: FieldValueKind },
}

struct CompiledChildTable {
    spec: ChildTableSpec,
    parent_field_idx: usize,
    parent_key_idx: usize,
    parent_key_kind: FieldValueKind,
    child_kind: CompiledChildKind,
}

/// Pre-compiled Cranelift pipeline that streams JSONL rows into a parent
/// [`RecordBatch`] and zero or more exploded child [`RecordBatch`]es in one pass
/// with zero `serde_json::Value` DOM allocation.
pub struct CompiledExplodedPipeline {
    parent: Arc<CompiledType>,
    parent_schema: SchemaRef,
    parent_col_map: Vec<Option<usize>>,
    parent_kept_kinds: Vec<FieldValueKind>,
    children: Vec<CompiledChildTable>,
}

impl CompiledExplodedPipeline {
    pub(crate) fn build(
        engine: &crate::engine::DataplaneEngine,
        parent: Arc<CompiledType>,
        specs: &[ChildTableSpec],
    ) -> Result<Self, DataplaneError> {
        let parent_plan = parent.plan();
        let mut seen_tables = std::collections::HashSet::new();
        let mut dropped_fields = vec![false; parent_plan.fields.len()];
        let mut children = Vec::with_capacity(specs.len());

        for spec in specs {
            if !seen_tables.insert(spec.table_name.clone()) {
                return Err(DataplaneError::InvalidSchema(format!(
                    "duplicate child table name {:?}",
                    spec.table_name
                )));
            }
            let parent_field_idx = parent_plan.field_index(&spec.field_name).ok_or_else(|| {
                DataplaneError::InvalidSchema(format!(
                    "child table {:?} references unknown parent field {:?}",
                    spec.table_name, spec.field_name
                ))
            })?;
            let parent_key_idx =
                parent_plan
                    .field_index(&spec.parent_key_field)
                    .ok_or_else(|| {
                        DataplaneError::InvalidSchema(format!(
                            "child table {:?} references unknown parent key field {:?}",
                            spec.table_name, spec.parent_key_field
                        ))
                    })?;
            let parent_key_kind = clone_kind_shallow(&parent_plan.fields[parent_key_idx].kind);
            if matches!(
                parent_key_kind,
                FieldValueKind::Object(_)
                    | FieldValueKind::List(_)
                    | FieldValueKind::Grid(_)
                    | FieldValueKind::Map(_)
                    | FieldValueKind::RequiredNull
            ) {
                return Err(DataplaneError::InvalidSchema(format!(
                    "child table {:?} parent key field {:?} must be a scalar or enum",
                    spec.table_name, spec.parent_key_field
                )));
            }

            let child_kind = match &parent_plan.fields[parent_field_idx].kind {
                FieldValueKind::List(inner) => match inner.as_ref() {
                    FieldValueKind::Object(sub_plan) => {
                        let owned_plan = TypePlan::finalize(
                            spec.table_name.clone(),
                            sub_plan.strict_json,
                            sub_plan.allow_unknown_fields,
                            sub_plan.fields.iter().map(clone_field_plan).collect(),
                            sub_plan.metadata.clone(),
                        );
                        let compiled = engine.compile_type_plan(owned_plan)?;
                        CompiledChildKind::Object { compiled }
                    }
                    other => CompiledChildKind::Scalar {
                        kind: clone_kind_shallow(other),
                    },
                },
                _ => {
                    return Err(DataplaneError::InvalidSchema(format!(
                        "child table {:?} field {:?} must be a list",
                        spec.table_name, spec.field_name
                    )));
                }
            };

            if spec.drop_from_parent {
                dropped_fields[parent_field_idx] = true;
            }
            let mut normalized_spec = spec.clone();
            if normalized_spec.parent_key_column.is_empty() {
                normalized_spec.parent_key_column =
                    format!("_parent_{}", normalized_spec.parent_key_field);
            }
            children.push(CompiledChildTable {
                spec: normalized_spec,
                parent_field_idx,
                parent_key_idx,
                parent_key_kind,
                child_kind,
            });
        }

        let mut parent_fields = Vec::new();
        let mut parent_col_map = Vec::with_capacity(parent_plan.fields.len());
        let mut parent_kept_kinds = Vec::new();
        for (idx, field) in parent_plan.fields.iter().enumerate() {
            if dropped_fields[idx] {
                parent_col_map.push(None);
            } else {
                parent_col_map.push(Some(parent_fields.len()));
                parent_fields.push(arrow_field_for_plan(field));
                parent_kept_kinds.push(clone_kind_shallow(&field.kind));
            }
        }
        let parent_schema = Arc::new(Schema::new_with_metadata(
            parent_fields,
            parent_plan.metadata.clone(),
        ));

        Ok(Self {
            parent,
            parent_schema,
            parent_col_map,
            parent_kept_kinds,
            children,
        })
    }

    pub fn parent(&self) -> &Arc<CompiledType> {
        &self.parent
    }

    pub fn parent_schema(&self) -> SchemaRef {
        Arc::clone(&self.parent_schema)
    }

    /// Streams JSONL through the compiled parent and child Cranelift kernels in
    /// a single pass, returning the parent and all exploded child [`RecordBatch`]es.
    pub fn decode_jsonl(&self, jsonl: &[u8]) -> Result<ExplodedBatchSet, DataplaneError> {
        let (batches, _) = self.decode_jsonl_inner(jsonl, UnknownFields::Allow, false)?;
        Ok(batches)
    }

    /// Streams JSONL with full zero-DOM validation, returning both the exploded
    /// [`ExplodedBatchSet`] and `(row_index, ValidationErrors)` for invalid rows.
    pub fn decode_jsonl_validated(
        &self,
        jsonl: &[u8],
        unknown_fields: UnknownFields,
    ) -> Result<(ExplodedBatchSet, Vec<(usize, ValidationErrors)>), DataplaneError> {
        self.decode_jsonl_inner(jsonl, unknown_fields, true)
    }

    fn decode_jsonl_inner(
        &self,
        jsonl: &[u8],
        unknown_fields: UnknownFields,
        validate: bool,
    ) -> Result<(ExplodedBatchSet, Vec<(usize, ValidationErrors)>), DataplaneError> {
        let estimated_rows = (jsonl.len() / 256).max(64);
        let mut defer_mask = 0_u64;
        if validate {
            for child in &self.children {
                if matches!(child.child_kind, CompiledChildKind::Object { .. })
                    && child.parent_field_idx < 64
                {
                    defer_mask |= 1_u64 << child.parent_field_idx;
                }
            }
        }
        let mut sink =
            ExplodingRowSink::new(self, estimated_rows, validate, unknown_fields, defer_mask);
        let mut row_errors = Vec::new();
        let mut errors = ValidationErrors::new();
        let mut row_idx = 0_usize;
        let mut ctx = crate::runtime_helpers::DecodeContext::new(
            self.parent.plan(),
            &mut sink,
            unknown_fields,
            &mut errors,
            validate,
        )
        .with_nested_dispatchers(self.parent.nested_dispatchers());
        ctx.defer_list_validation_mask = defer_mask;

        for line in jsonl.split(|&b| b == b'\n') {
            let trimmed = trim_ws(line);
            if trimmed.is_empty() {
                continue;
            }
            self.parent.run_row_with_ctx(trimmed, &mut ctx)?;
            if validate && !ctx.errors.is_empty() {
                row_errors.push((row_idx, std::mem::take(ctx.errors)));
            }
            row_idx += 1;
        }
        drop(ctx);

        let batches = sink.finish()?;
        Ok((batches, row_errors))
    }
}

struct ChildBatchState<'a> {
    def: &'a CompiledChildTable,
    parent_key_builder: ColumnBuilder,
    index_builder: Option<Int32Builder>,
    body: ChildBodyBuilder,
    row_count: usize,
    pending_raw: Vec<u8>,
    has_pending: bool,
}

enum ChildBodyBuilder {
    Object(ArrowBatchSink),
    Scalar {
        value_builder: Box<dyn ArrayBuilder>,
        kind: FieldValueKind,
    },
}

impl<'a> ChildBatchState<'a> {
    fn new(def: &'a CompiledChildTable, capacity: usize) -> Self {
        let child_cap = capacity.saturating_mul(2);
        let parent_key_builder = ColumnBuilder::from_kind(&def.parent_key_kind, child_cap);
        let index_builder = def
            .spec
            .index_column
            .as_ref()
            .map(|_| Int32Builder::with_capacity(child_cap));
        let body = match &def.child_kind {
            CompiledChildKind::Object { compiled } => ChildBodyBuilder::Object(
                ArrowBatchSink::new(compiled.plan(), child_cap)
                    .with_nested_dispatchers(compiled.nested_dispatchers().clone()),
            ),
            CompiledChildKind::Scalar { kind } => ChildBodyBuilder::Scalar {
                value_builder: make_boxed_builder(kind, child_cap),
                kind: clone_kind_shallow(kind),
            },
        };
        Self {
            def,
            parent_key_builder,
            index_builder,
            body,
            row_count: 0,
            pending_raw: Vec::with_capacity(256),
            has_pending: false,
        }
    }

    fn append_parent_key(builder: &mut ColumnBuilder, key: &ParentKeyValue) {
        match key {
            ParentKeyValue::Null => builder.append_null(),
            ParentKeyValue::I64(v) => match builder {
                ColumnBuilder::Int64(b) => b.append_value(*v),
                ColumnBuilder::Int32(b) => match i32::try_from(*v) {
                    Ok(n) => b.append_value(n),
                    Err(_) => b.append_null(),
                },
                ColumnBuilder::Int16(b) => match i16::try_from(*v) {
                    Ok(n) => b.append_value(n),
                    Err(_) => b.append_null(),
                },
                #[allow(clippy::cast_precision_loss)]
                ColumnBuilder::Float64(b) => b.append_value(*v as f64),
                #[allow(clippy::cast_precision_loss)]
                ColumnBuilder::Float32(b) => b.append_value(*v as f32),
                ColumnBuilder::Utf8(b) => b.append_value(v.to_string()),
                col => col.append_null(),
            },
            ParentKeyValue::F64(v) => match builder {
                ColumnBuilder::Float64(b) => b.append_value(*v),
                #[allow(clippy::cast_possible_truncation)]
                ColumnBuilder::Float32(b) => b.append_value(*v as f32),
                col => col.append_null(),
            },
            ParentKeyValue::Bool(v) => match builder {
                ColumnBuilder::Boolean(b) => b.append_value(*v),
                col => col.append_null(),
            },
            ParentKeyValue::Str(s) => match builder {
                ColumnBuilder::Utf8(b) => b.append_value(s),
                col => col.append_null(),
            },
            ParentKeyValue::TimestampMicros(m) => match builder {
                ColumnBuilder::TimestampMicrosUtc(b) => b.append_value(*m),
                col => col.append_null(),
            },
            ParentKeyValue::DateDays(d) => match builder {
                ColumnBuilder::Date32(b) => b.append_value(*d),
                col => col.append_null(),
            },
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn flush_pending(
        &mut self,
        parent_key: &ParentKeyValue,
        scratch: &mut Vec<u8>,
        validate_elements: bool,
        unknown_fields: UnknownFields,
        strict_parent: bool,
        parent_constraints: &crate::plan::ValueConstraints,
        parent_errors: &mut ValidationErrors,
    ) -> Result<(), String> {
        if !self.has_pending {
            return Ok(());
        }
        self.has_pending = false;
        let mut cur = JsonCursor::new(&self.pending_raw);
        if cur.peek_kind() != JsonKind::Array {
            return Ok(());
        }
        cur.expect_byte(b'[').map_err(|e| e.to_string())?;
        let mut first = true;
        let mut ordinal = 0_i32;
        match (&self.def.child_kind, &mut self.body) {
            (CompiledChildKind::Object { compiled }, ChildBodyBuilder::Object(child_sink)) => {
                let mut child_errors = ValidationErrors::new();
                let mut child_ctx = crate::runtime_helpers::DecodeContext::new(
                    compiled.plan(),
                    child_sink,
                    if validate_elements {
                        unknown_fields
                    } else {
                        UnknownFields::Allow
                    },
                    &mut child_errors,
                    validate_elements,
                )
                .with_nested_dispatchers(compiled.nested_dispatchers());
                while cur.next_array_item(first).map_err(|e| e.to_string())? {
                    first = false;
                    let elem_kind = cur.peek_kind();
                    let elem_raw = cur.skip_value().map_err(|e| e.to_string())?;
                    Self::append_parent_key(&mut self.parent_key_builder, parent_key);
                    if let Some(ref mut idx_b) = self.index_builder {
                        idx_b.append_value(ordinal);
                    }
                    if elem_kind == JsonKind::Object {
                        compiled
                            .run_row_with_ctx(elem_raw, &mut child_ctx)
                            .map_err(|e| e.to_string())?;
                        if validate_elements && !child_ctx.errors.is_empty() {
                            let nested = std::mem::take(child_ctx.errors);
                            let item_path = index_path(&self.def.spec.field_name, ordinal as usize);
                            if strict_parent {
                                parent_errors.add(item_path, "object", nested.to_string());
                            } else {
                                parent_errors.nest(item_path, nested);
                            }
                        }
                    } else {
                        if validate_elements {
                            let item_path = index_path(&self.def.spec.field_name, ordinal as usize);
                            if elem_kind == JsonKind::Null {
                                parent_errors.push(item_path, ValidationError::required());
                            } else {
                                parent_errors.add(item_path, "type", "expected an object");
                            }
                        }
                        child_ctx.sink.begin_row()?;
                        child_ctx.sink.finish_row(&[])?;
                    }
                    self.row_count += 1;
                    ordinal = ordinal.saturating_add(1);
                }
                if validate_elements {
                    crate::runtime_helpers::check_list_bounds(
                        parent_errors,
                        &self.def.spec.field_name,
                        ordinal as usize,
                        parent_constraints,
                    );
                }
            }
            (
                CompiledChildKind::Scalar { .. },
                ChildBodyBuilder::Scalar {
                    value_builder,
                    kind,
                },
            ) => {
                while cur.next_array_item(first).map_err(|e| e.to_string())? {
                    first = false;
                    Self::append_parent_key(&mut self.parent_key_builder, parent_key);
                    if let Some(ref mut idx_b) = self.index_builder {
                        idx_b.append_value(ordinal);
                    }
                    append_json_into_boxed(value_builder.as_mut(), kind, &mut cur, scratch, None)?;
                    self.row_count += 1;
                    ordinal = ordinal.saturating_add(1);
                }
            }
            _ => unreachable!(),
        }
        Ok(())
    }

    fn finish(self) -> Result<RecordBatch, DataplaneError> {
        let mut fields = Vec::new();
        let mut arrays = Vec::new();

        fields.push(Field::new(
            &self.def.spec.parent_key_column,
            arrow_data_type_for_kind(&self.def.parent_key_kind),
            true,
        ));
        arrays.push(self.parent_key_builder.finish());

        if let (Some(name), Some(mut idx_b)) =
            (self.def.spec.index_column.as_ref(), self.index_builder)
        {
            fields.push(Field::new(name, DataType::Int32, false));
            arrays.push(Arc::new(idx_b.finish()));
        }

        match self.body {
            ChildBodyBuilder::Object(sink) => {
                let child_batch = sink.finish()?;
                let child_schema = child_batch.schema();
                for (i, f) in child_schema.fields().iter().enumerate() {
                    fields.push(f.as_ref().clone());
                    arrays.push(Arc::clone(child_batch.column(i)));
                }
                let schema = Arc::new(Schema::new_with_metadata(
                    fields,
                    child_schema.metadata().clone(),
                ));
                RecordBatch::try_new(schema, arrays)
                    .map_err(|e| DataplaneError::Arrow(e.to_string()))
            }
            ChildBodyBuilder::Scalar {
                mut value_builder,
                kind,
            } => {
                fields.push(Field::new(
                    &self.def.spec.scalar_value_column,
                    arrow_data_type_for_kind(&kind),
                    true,
                ));
                arrays.push(value_builder.finish());
                let schema = Arc::new(Schema::new(fields));
                build_record_batch_reconciled(&schema, arrays, self.row_count)
            }
        }
    }
}

struct ExplodingRowSink<'a> {
    pipeline: &'a CompiledExplodedPipeline,
    parent_columns: Vec<ColumnBuilder>,
    parent_written: Vec<bool>,
    parent_row_count: usize,
    parent_keys: Vec<ParentKeyValue>,
    parent_key_present: Vec<bool>,
    parent_key_slots: Vec<Option<usize>>,
    child_states: Vec<ChildBatchState<'a>>,
    child_by_parent_field: Vec<Option<usize>>,
    scratch: Vec<u8>,
    validate: bool,
    unknown_fields: UnknownFields,
    defer_mask: u64,
}

impl<'a> ExplodingRowSink<'a> {
    fn new(
        pipeline: &'a CompiledExplodedPipeline,
        capacity: usize,
        validate: bool,
        unknown_fields: UnknownFields,
        defer_mask: u64,
    ) -> Self {
        let parent_field_count = pipeline.parent.plan().fields.len();
        let parent_columns = pipeline
            .parent_kept_kinds
            .iter()
            .map(|k| ColumnBuilder::from_kind(k, capacity))
            .collect();
        let parent_written = vec![false; pipeline.parent_kept_kinds.len()];

        // Deduplicate parent key slots in case multiple child tables share a key.
        let mut parent_key_slots = vec![None; parent_field_count];
        let mut unique_keys = 0_usize;
        for child in &pipeline.children {
            if parent_key_slots[child.parent_key_idx].is_none() {
                parent_key_slots[child.parent_key_idx] = Some(unique_keys);
                unique_keys += 1;
            }
        }
        let parent_keys = vec![ParentKeyValue::Null; unique_keys];
        let parent_key_present = vec![false; unique_keys];

        let mut child_by_parent_field = vec![None; parent_field_count];
        let mut child_states = Vec::with_capacity(pipeline.children.len());
        for (i, child) in pipeline.children.iter().enumerate() {
            child_by_parent_field[child.parent_field_idx] = Some(i);
            child_states.push(ChildBatchState::new(child, capacity));
        }

        Self {
            pipeline,
            parent_columns,
            parent_written,
            parent_row_count: 0,
            parent_keys,
            parent_key_present,
            parent_key_slots,
            child_states,
            child_by_parent_field,
            scratch: Vec::with_capacity(256),
            validate,
            unknown_fields,
            defer_mask,
        }
    }

    fn finish(self) -> Result<ExplodedBatchSet, DataplaneError> {
        let arrays: Vec<ArrayRef> = self
            .parent_columns
            .into_iter()
            .map(ColumnBuilder::finish)
            .collect();
        let parent = build_record_batch_reconciled(
            &self.pipeline.parent_schema,
            arrays,
            self.parent_row_count,
        )?;

        let mut children = BTreeMap::new();
        for state in self.child_states {
            let name = state.def.spec.table_name.clone();
            let batch = state.finish()?;
            children.insert(name, batch);
        }
        Ok(ExplodedBatchSet { parent, children })
    }
}

impl RowSink for ExplodingRowSink<'_> {
    fn begin_row(&mut self) -> Result<(), String> {
        self.parent_written.fill(false);
        self.parent_key_present.fill(false);
        for child in &mut self.child_states {
            child.has_pending = false;
        }
        Ok(())
    }

    fn emit_i64(&mut self, field_idx: usize, value: i64) -> Result<(), String> {
        if let Some(slot) = self.parent_key_slots[field_idx] {
            self.parent_keys[slot] = ParentKeyValue::I64(value);
            self.parent_key_present[slot] = true;
        }
        if let Some(col_idx) = self.pipeline.parent_col_map[field_idx] {
            if !self.parent_written[col_idx] {
                self.parent_written[col_idx] = true;
                match &mut self.parent_columns[col_idx] {
                    ColumnBuilder::Int64(b) => b.append_value(value),
                    ColumnBuilder::Int32(b) => match i32::try_from(value) {
                        Ok(v) => b.append_value(v),
                        Err(_) => b.append_null(),
                    },
                    ColumnBuilder::Int16(b) => match i16::try_from(value) {
                        Ok(v) => b.append_value(v),
                        Err(_) => b.append_null(),
                    },
                    #[allow(clippy::cast_precision_loss)]
                    ColumnBuilder::Float64(b) => b.append_value(value as f64),
                    #[allow(clippy::cast_precision_loss)]
                    ColumnBuilder::Float32(b) => b.append_value(value as f32),
                    col => col.append_null(),
                }
            }
        }
        Ok(())
    }

    fn emit_f64(&mut self, field_idx: usize, value: f64) -> Result<(), String> {
        if let Some(slot) = self.parent_key_slots[field_idx] {
            self.parent_keys[slot] = ParentKeyValue::F64(value);
            self.parent_key_present[slot] = true;
        }
        if let Some(col_idx) = self.pipeline.parent_col_map[field_idx] {
            if !self.parent_written[col_idx] {
                self.parent_written[col_idx] = true;
                match &mut self.parent_columns[col_idx] {
                    ColumnBuilder::Float64(b) => b.append_value(value),
                    #[allow(clippy::cast_possible_truncation)]
                    ColumnBuilder::Float32(b) => b.append_value(value as f32),
                    col => col.append_null(),
                }
            }
        }
        Ok(())
    }

    fn emit_bool(&mut self, field_idx: usize, value: bool) -> Result<(), String> {
        if let Some(slot) = self.parent_key_slots[field_idx] {
            self.parent_keys[slot] = ParentKeyValue::Bool(value);
            self.parent_key_present[slot] = true;
        }
        if let Some(col_idx) = self.pipeline.parent_col_map[field_idx] {
            if !self.parent_written[col_idx] {
                self.parent_written[col_idx] = true;
                match &mut self.parent_columns[col_idx] {
                    ColumnBuilder::Boolean(b) => b.append_value(value),
                    col => col.append_null(),
                }
            }
        }
        Ok(())
    }

    fn emit_str(&mut self, field_idx: usize, value: &str) -> Result<(), String> {
        if let Some(slot) = self.parent_key_slots[field_idx] {
            match &mut self.parent_keys[slot] {
                ParentKeyValue::Str(buf) => {
                    buf.clear();
                    buf.push_str(value);
                }
                other => *other = ParentKeyValue::Str(value.to_owned()),
            }
            self.parent_key_present[slot] = true;
        }
        if let Some(col_idx) = self.pipeline.parent_col_map[field_idx] {
            if !self.parent_written[col_idx] {
                self.parent_written[col_idx] = true;
                match &mut self.parent_columns[col_idx] {
                    ColumnBuilder::Utf8(b) => b.append_value(value),
                    col => col.append_null(),
                }
            }
        }
        Ok(())
    }

    fn emit_timestamp_micros(&mut self, field_idx: usize, micros: i64) -> Result<(), String> {
        if let Some(slot) = self.parent_key_slots[field_idx] {
            self.parent_keys[slot] = ParentKeyValue::TimestampMicros(micros);
            self.parent_key_present[slot] = true;
        }
        if let Some(col_idx) = self.pipeline.parent_col_map[field_idx] {
            if !self.parent_written[col_idx] {
                self.parent_written[col_idx] = true;
                match &mut self.parent_columns[col_idx] {
                    ColumnBuilder::TimestampMicrosUtc(b) => b.append_value(micros),
                    col => col.append_null(),
                }
            }
        }
        Ok(())
    }

    fn emit_date_days(&mut self, field_idx: usize, days: i32) -> Result<(), String> {
        if let Some(slot) = self.parent_key_slots[field_idx] {
            self.parent_keys[slot] = ParentKeyValue::DateDays(days);
            self.parent_key_present[slot] = true;
        }
        if let Some(col_idx) = self.pipeline.parent_col_map[field_idx] {
            if !self.parent_written[col_idx] {
                self.parent_written[col_idx] = true;
                match &mut self.parent_columns[col_idx] {
                    ColumnBuilder::Date32(b) => b.append_value(days),
                    col => col.append_null(),
                }
            }
        }
        Ok(())
    }

    fn emit_raw_json(&mut self, field_idx: usize, raw: &[u8]) -> Result<(), String> {
        if let Some(child_idx) = self.child_by_parent_field[field_idx] {
            let state = &mut self.child_states[child_idx];
            state.pending_raw.clear();
            state.pending_raw.extend_from_slice(raw);
            state.has_pending = true;
        }
        if let Some(col_idx) = self.pipeline.parent_col_map[field_idx] {
            if !self.parent_written[col_idx] {
                self.parent_written[col_idx] = true;
                let dispatchers = Some(self.pipeline.parent.nested_dispatchers());
                match &mut self.parent_columns[col_idx] {
                    ColumnBuilder::Utf8(b) => {
                        let text = std::str::from_utf8(raw).map_err(|e| e.to_string())?;
                        b.append_value(text);
                    }
                    ColumnBuilder::Struct { plan, builder } => {
                        let mut cur = JsonCursor::new(raw);
                        append_struct_from_cursor(builder, plan, &mut cur, dispatchers)?;
                    }
                    ColumnBuilder::List {
                        inner_kind,
                        builder,
                    } => {
                        let mut cur = JsonCursor::new(raw);
                        append_list_from_cursor(builder, inner_kind, &mut cur, dispatchers)?;
                    }
                    ColumnBuilder::Grid {
                        inner_kind,
                        builder,
                    } => {
                        let mut cur = JsonCursor::new(raw);
                        append_grid_from_cursor(builder, inner_kind, &mut cur, dispatchers)?;
                    }
                    col => col.append_null(),
                }
            }
        }
        Ok(())
    }

    fn emit_null(&mut self, field_idx: usize) -> Result<(), String> {
        if let Some(slot) = self.parent_key_slots[field_idx] {
            self.parent_key_present[slot] = false;
        }
        if let Some(child_idx) = self.child_by_parent_field[field_idx] {
            self.child_states[child_idx].has_pending = false;
        }
        if let Some(col_idx) = self.pipeline.parent_col_map[field_idx] {
            if !self.parent_written[col_idx] {
                self.parent_written[col_idx] = true;
                self.parent_columns[col_idx].append_null();
            }
        }
        Ok(())
    }

    fn finish_row(&mut self, seen_mask: &[u64]) -> Result<(), String> {
        let mut ignored = ValidationErrors::new();
        self.finish_row_with_errors(seen_mask, &mut ignored)
    }

    fn finish_row_with_errors(
        &mut self,
        _seen_mask: &[u64],
        errors: &mut ValidationErrors,
    ) -> Result<(), String> {
        for (idx, written) in self.parent_written.iter().enumerate() {
            if !written {
                self.parent_columns[idx].append_null();
            }
        }
        self.parent_row_count += 1;

        let parent_plan = self.pipeline.parent.plan();
        for child in &mut self.child_states {
            let key_slot = self.parent_key_slots[child.def.parent_key_idx].unwrap();
            let parent_key = if self.parent_key_present[key_slot] {
                &self.parent_keys[key_slot]
            } else {
                &ParentKeyValue::Null
            };
            let field_idx = child.def.parent_field_idx;
            let validate_elems =
                self.validate && field_idx < 64 && (self.defer_mask & (1_u64 << field_idx)) != 0;
            let parent_constraints = &parent_plan.fields[field_idx].constraints;
            child.flush_pending(
                parent_key,
                &mut self.scratch,
                validate_elems,
                self.unknown_fields,
                parent_plan.strict_json,
                parent_constraints,
                errors,
            )?;
        }
        Ok(())
    }
}

fn clone_field_plan(f: &FieldPlan) -> FieldPlan {
    FieldPlan {
        index: f.index,
        name: f.name.clone(),
        required: f.required,
        internal_metadata: f.internal_metadata,
        default_json: f.default_json.clone(),
        kind: clone_kind_shallow(&f.kind),
        constraints: crate::plan::ValueConstraints {
            scalar_canonical: f.constraints.scalar_canonical.clone(),
            min_i64: f.constraints.min_i64,
            max_i64: f.constraints.max_i64,
            min_f64: f.constraints.min_f64,
            max_f64: f.constraints.max_f64,
            min_length: f.constraints.min_length,
            max_length: f.constraints.max_length,
            scalar_min_length: f.constraints.scalar_min_length,
            scalar_max_length: f.constraints.scalar_max_length,
            scalar_pattern: f.constraints.scalar_pattern.clone(),
            field_pattern: f.constraints.field_pattern.clone(),
            reserved_words: f.constraints.reserved_words.clone(),
            reserved_case_insensitive: f.constraints.reserved_case_insensitive,
            reserved_match_partial: f.constraints.reserved_match_partial,
            precision: f.constraints.precision,
            scale: f.constraints.scale,
            dimensions: f.constraints.dimensions,
            list_min: f.constraints.list_min,
            list_max: f.constraints.list_max,
            allowed: f.constraints.allowed.clone(),
            empty_is_missing: f.constraints.empty_is_missing,
        },
        metadata: f.metadata.clone(),
    }
}

#[inline]
fn trim_ws(mut bytes: &[u8]) -> &[u8] {
    while let Some(&first) = bytes.first() {
        if first.is_ascii_whitespace() {
            bytes = &bytes[1..];
        } else {
            break;
        }
    }
    while let Some(&last) = bytes.last() {
        if last.is_ascii_whitespace() {
            bytes = &bytes[..bytes.len() - 1];
        } else {
            break;
        }
    }
    bytes
}
