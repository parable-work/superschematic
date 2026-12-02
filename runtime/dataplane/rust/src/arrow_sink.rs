//! Streaming Apache Arrow `RecordBatch` sink and columnar filter bridge.
//!
//! Converts a [`TypePlan`] into an `arrow_schema::SchemaRef` matching
//! `sqlgen`'s `ArrowSchemaJSON` contract, then appends decoded JSONL rows
//! directly from the Cranelift JIT kernel into Arrow array builders with zero
//! `serde_json::Value` DOM allocation.

use std::sync::Arc;

use arrow_array::builder::{
    ArrayBuilder, BooleanBuilder, Date32Builder, Float32Builder, Float64Builder, Int16Builder,
    Int32Builder, Int64Builder, ListBuilder, StringBuilder, StructBuilder,
    TimestampMicrosecondBuilder,
};
use arrow_array::{
    Array, ArrayRef, BooleanArray, Date32Array, Float32Array, Float64Array, Int16Array, Int32Array,
    Int64Array, RecordBatch, StringArray, TimestampMicrosecondArray,
};
use arrow_schema::{DataType, Field, Fields, Schema, SchemaRef, TimeUnit};

use crate::filter::FilterRowView;
use crate::plan::{FieldPlan, FieldValueKind, ScalarKind, TypePlan};
use crate::runtime_helpers::RowSink;
use crate::scalars::{epoch_to_micros, parse_iso8601_micros, parse_iso_date_days};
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
                let fields: Fields = sub.fields.iter().map(arrow_field_for_plan).collect();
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
                let item_field =
                    Arc::new(Field::new("item", arrow_data_type_for_kind(inner), true));
                Self::List {
                    inner_kind: Arc::new(clone_kind_shallow(inner)),
                    builder: ListBuilder::new(values).with_field(item_field),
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
            Self::List { builder, .. } => builder.append_null(),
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
            Self::List { mut builder, .. } => Arc::new(builder.finish()),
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
            let fields: Fields = sub.fields.iter().map(arrow_field_for_plan).collect();
            let children: Vec<Box<dyn ArrayBuilder>> = sub
                .fields
                .iter()
                .map(|f| make_boxed_builder(&f.kind, capacity))
                .collect();
            Box::new(StructBuilder::new(fields, children))
        }
        FieldValueKind::List(inner) => {
            let values = make_boxed_builder(inner, capacity);
            let item_field = Arc::new(Field::new("item", arrow_data_type_for_kind(inner), true));
            Box::new(ListBuilder::new(values).with_field(item_field))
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
        FieldValueKind::List(_) => {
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

/// Zero-DOM streaming JSON -> Arrow builder for nested values (`Struct`, `List`, primitives).
fn append_json_into_boxed(
    builder: &mut dyn ArrayBuilder,
    kind: &FieldValueKind,
    cur: &mut JsonCursor<'_>,
    scratch: &mut Vec<u8>,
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
            append_struct_from_cursor(sb, sub, cur)?;
        }
        FieldValueKind::List(inner) => {
            let lb = builder
                .as_any_mut()
                .downcast_mut::<ListBuilder<Box<dyn ArrayBuilder>>>()
                .unwrap();
            append_list_from_cursor(lb, inner, cur)?;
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
    let mut written = vec![false; plan.fields.len()];
    let mut key_buf = Vec::new();
    let mut val_buf = Vec::new();
    let mut first = true;
    while let Some(key_span) = cur.next_object_key(first).map_err(|e| e.to_string())? {
        first = false;
        let key = decode_string_span(key_span, &mut key_buf).map_err(|e| e.to_string())?;
        if let Some(idx) = plan.field_index(key) {
            if !written[idx] {
                written[idx] = true;
                let child_kind = &plan.fields[idx].kind;
                append_json_into_boxed(
                    sb.field_builders_mut()[idx].as_mut(),
                    child_kind,
                    cur,
                    &mut val_buf,
                )?;
            } else {
                cur.skip_value().map_err(|e| e.to_string())?;
            }
        } else {
            cur.skip_value().map_err(|e| e.to_string())?;
        }
    }
    for (idx, was_written) in written.into_iter().enumerate() {
        if !was_written {
            append_null_boxed(
                sb.field_builders_mut()[idx].as_mut(),
                &plan.fields[idx].kind,
            );
        }
    }
    sb.append(true);
    Ok(())
}

fn append_list_from_cursor(
    lb: &mut ListBuilder<Box<dyn ArrayBuilder>>,
    inner: &FieldValueKind,
    cur: &mut JsonCursor<'_>,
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
        append_json_into_boxed(lb.values().as_mut(), inner, cur, &mut val_buf)?;
    }
    lb.append(true);
    Ok(())
}

/// Streaming Apache Arrow [`RecordBatch`] sink driven by a Cranelift row kernel.
pub struct ArrowBatchSink {
    schema: SchemaRef,
    columns: Vec<ColumnBuilder>,
    row_written: Vec<bool>,
    row_count: usize,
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
        }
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
        if arrays.is_empty() {
            let opts = arrow_array::RecordBatchOptions::new().with_row_count(Some(self.row_count));
            RecordBatch::try_new_with_options(self.schema, arrays, &opts)
                .map_err(|e| DataplaneError::Arrow(e.to_string()))
        } else {
            RecordBatch::try_new(self.schema, arrays)
                .map_err(|e| DataplaneError::Arrow(e.to_string()))
        }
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
                append_struct_from_cursor(builder, plan, &mut cur)?;
            }
            ColumnBuilder::List {
                inner_kind,
                builder,
            } => {
                let mut cur = JsonCursor::new(raw);
                append_list_from_cursor(builder, inner_kind, &mut cur)?;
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
}
