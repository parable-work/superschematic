//! Binding and decoding shared by the engine stores.

use std::error::Error as StdError;

use bytes::BytesMut;
use tokio_postgres::types::{to_sql_checked, Format, FromSql, IsNull, Kind, ToSql, Type};

/// A parameter sent as text, which Postgres reads into whatever type it
/// meets, or NULL. The synchronous `postgres` crate binds it too: its
/// `ToSql` is tokio-postgres's.
#[derive(Debug)]
pub struct Text(pub Option<String>);

impl ToSql for Text {
    fn to_sql(
        &self,
        _ty: &Type,
        out: &mut BytesMut,
    ) -> Result<IsNull, Box<dyn StdError + Sync + Send>> {
        match &self.0 {
            Some(text) => {
                out.extend_from_slice(text.as_bytes());
                Ok(IsNull::No)
            }
            None => Ok(IsNull::Yes),
        }
    }

    fn accepts(_ty: &Type) -> bool {
        true
    }

    fn encode_format(&self, _ty: &Type) -> Format {
        Format::Text
    }

    to_sql_checked!();
}

/// A parameter borrowed by the client. Development mode can borrow its
/// strings and bind its BIGINTs in binary without building a text copy.
pub trait Parameter {
    fn as_param(&self) -> &(dyn ToSql + Sync);
}

impl Parameter for Text {
    fn as_param(&self) -> &(dyn ToSql + Sync) {
        self
    }
}

/// Parameters for an already prepared statement.
pub fn bound<P: Parameter>(values: &[P]) -> Vec<&(dyn ToSql + Sync)> {
    values.iter().map(Parameter::as_param).collect()
}

/// Send Parse and Bind together without declaring the parameters to be
/// TEXT columns. OID zero in the extended query protocol asks Postgres to
/// infer each type from its use, just like prepare without explicit types.
/// This is safe specifically for `Text`, which never uses a binary encoder.
pub fn inferred(values: &[Text]) -> Vec<(&(dyn ToSql + Sync), Type)> {
    static INFER: std::sync::LazyLock<Type> = std::sync::LazyLock::new(|| {
        Type::new("unspecified".into(), 0, Kind::Simple, String::new())
    });
    values
        .iter()
        .map(|p| (p.as_param(), INFER.clone()))
        .collect()
}

/// A binary column. JSON and text point into the row until the caller
/// converts them to its own representation. Timestamps are milliseconds
/// since the Unix epoch, including for times before 1970.
#[derive(Debug, PartialEq)]
pub enum Cell<'a> {
    Null,
    Int(i64),
    Float(f32),
    Double(f64),
    Bool(bool),
    Text(&'a str),
    Json(&'a str),
    Uuid(u128),
    Timestamp(i64),
}

impl<'a> FromSql<'a> for Cell<'a> {
    fn from_sql(ty: &Type, raw: &'a [u8]) -> Result<Self, Box<dyn StdError + Sync + Send>> {
        Ok(match *ty {
            Type::BOOL => Cell::Bool(bool::from_sql(ty, raw)?),
            Type::INT2 => Cell::Int(i16::from_sql(ty, raw)?.into()),
            Type::INT4 => Cell::Int(i32::from_sql(ty, raw)?.into()),
            Type::INT8 => Cell::Int(i64::from_sql(ty, raw)?),
            Type::FLOAT4 => Cell::Float(f32::from_sql(ty, raw)?),
            Type::FLOAT8 => Cell::Double(f64::from_sql(ty, raw)?),
            Type::UUID => Cell::Uuid(u128::from_be_bytes(raw.try_into()?)),
            Type::TIMESTAMPTZ | Type::TIMESTAMP => {
                // Postgres counts microseconds from 2000-01-01.
                let micros = i64::from_be_bytes(raw.try_into()?);
                Cell::Timestamp(micros.div_euclid(1_000) + 946_684_800_000)
            }
            Type::JSON => Cell::Json(std::str::from_utf8(raw)?),
            Type::JSONB => {
                let Some((1, json)) = raw.split_first() else {
                    return Err("a jsonb value of a version the adapter does not read".into());
                };
                Cell::Json(std::str::from_utf8(json)?)
            }
            Type::VOID => Cell::Null,
            _ => Cell::Text(std::str::from_utf8(raw)?),
        })
    }

    fn from_sql_null(_: &Type) -> Result<Self, Box<dyn StdError + Sync + Send>> {
        Ok(Cell::Null)
    }

    fn accepts(ty: &Type) -> bool {
        matches!(
            *ty,
            Type::BOOL
                | Type::INT2
                | Type::INT4
                | Type::INT8
                | Type::FLOAT4
                | Type::FLOAT8
                | Type::UUID
                | Type::TIMESTAMPTZ
                | Type::TIMESTAMP
                | Type::JSON
                | Type::JSONB
                | Type::VOID
                | Type::TEXT
                | Type::VARCHAR
                | Type::BPCHAR
                | Type::NAME
                | Type::UNKNOWN
        ) || ty.name() == "citext"
    }
}
