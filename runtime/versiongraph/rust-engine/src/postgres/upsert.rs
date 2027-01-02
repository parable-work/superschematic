//! Consecutive upserts with the same column and timestamp requirements
//! can share an INSERT. Keep the database defaults for omitted columns and
//! never update one conflict target twice in a single statement.

use std::collections::HashSet;

use serde_json::{Map, Value};

use super::{
    canonical, input_value, literal, quote, Error, Kind, PgTx, RowWrite, SqlValue, CREATED_AT,
    CREATED_BY, UPDATED_AT, UPDATED_BY,
};

struct Input {
    columns: Vec<String>,
    data: Value,
    at: Option<String>,
}

impl Kind {
    fn input(&self, write: RowWrite) -> Result<Input, Error> {
        let Value::Object(mut members) = write.row else {
            return Err(Error::Invalid(format!(
                "postgres: a {} row is a JSON object",
                self.name
            )));
        };
        members.remove(&self.id);
        members.remove(&self.version);
        if members.get(&self.key).is_some_and(Value::is_null) {
            members.remove(&self.key);
        }
        members.insert(self.tombstone.clone(), Value::Bool(write.tombstone));
        members.insert(self.ref_column.clone(), Value::String(write.ref_id));
        members.insert(self.root.clone(), Value::String(write.root));
        for column in [CREATED_BY, UPDATED_BY] {
            if self.columns.contains_key(column) {
                members.insert(column.to_owned(), Value::String(write.actor.clone()));
            }
        }
        let mut input = Map::new();
        let mut columns: Vec<String> = Vec::with_capacity(members.len() + 2);
        for (column, value) in &members {
            let Some(class) = self.columns.get(column) else {
                return Err(Error::Invalid(format!(
                    "postgres: the {} row has column {column:?}, which its descriptor does not declare",
                    self.name
                )));
            };
            let value = input_value(class, value).map_err(|e| {
                Error::Invalid(format!("postgres: {} column {column}: {e}", self.name))
            })?;
            input.insert(column.clone(), value);
            columns.push(column.clone());
        }
        for column in [CREATED_AT, UPDATED_AT] {
            if self.columns.contains_key(column) && !input.contains_key(column) {
                columns.push(column.to_owned());
            }
        }
        columns.sort();
        let at = write.at.filter(|at| {
            !at.is_empty()
                && (self.columns.contains_key(CREATED_AT) || self.columns.contains_key(UPDATED_AT))
        });
        Ok(Input {
            columns,
            data: Value::Object(input),
            at,
        })
    }

    // Compare the normalized values Postgres receives. A missing key takes
    // its database default and cannot be matched back to an input ordinal.
    fn target(&self, data: &Value) -> Option<(String, String)> {
        Some((
            data.get(&self.ref_column)?.as_str()?.to_owned(),
            data.get(&self.key)?.as_str()?.to_owned(),
        ))
    }

    fn upsert_sql(&self, columns: &[String], timed: bool, many: bool) -> String {
        let (input, record) = if many {
            ("src.item", "(src.converted)")
        } else {
            ("$1::jsonb", "r")
        };
        let (mut names, mut values, mut updates) = (Vec::new(), Vec::new(), Vec::new());
        for column in columns {
            let q = quote(column);
            let class = self.columns[column].as_str();
            names.push(q.clone());
            if column == CREATED_AT || column == UPDATED_AT {
                values.push(if timed { "$2::timestamptz" } else { "now()" }.to_owned());
            } else if class == canonical::JSON || class.ends_with("[][]") {
                // A JSONB column takes the member itself, so a JSON null is
                // the value null, which a required column holds, rather than
                // SQL NULL, which jsonb_populate_record reads it as.
                values.push(format!("({input} -> {})", literal(column)));
            } else {
                values.push(format!("{record}.{q}"));
            }
            let kept = [
                self.key.as_str(),
                self.ref_column.as_str(),
                self.root.as_str(),
                CREATED_AT,
                CREATED_BY,
            ];
            if !kept.contains(&column.as_str()) {
                // The conflict key, the root and the creation audit stay as
                // the row was first written.
                updates.push(format!("{q} = EXCLUDED.{q}"));
            }
        }
        let table = quote(&self.table);
        let from = if many {
            "input AS src ORDER BY src.ord".to_owned()
        } else {
            format!("jsonb_populate_record(NULL::{table}, $1::jsonb) AS r")
        };
        let key = quote(&self.key);
        let reference = quote(&self.ref_column);
        let insert = format!(
            "INSERT INTO {table} AS t ({}) SELECT {} FROM {from} \
             ON CONFLICT ({key}, {reference}) DO UPDATE SET {}",
            names.join(", "),
            values.join(", "),
            updates.join(", ")
        );
        if !many {
            return format!("{insert} RETURNING to_jsonb(t)::text");
        }
        // Feed row triggers in input order. RETURNING itself promises no
        // order, so use the typed conflict key to recover the ordinal.
        format!(
            "WITH input AS (\
                SELECT b.item, b.ord, r AS converted \
                FROM jsonb_array_elements($1::jsonb) WITH ORDINALITY AS b(item, ord) \
                CROSS JOIN LATERAL jsonb_populate_record(NULL::{table}, b.item) AS r\
             ), written AS ({insert} RETURNING t.*) \
             SELECT to_jsonb(w)::text FROM written AS w JOIN input AS src \
             ON w.{key} = (src.converted).{key} AND w.{reference} = (src.converted).{reference} \
             ORDER BY src.ord"
        )
    }
}

impl PgTx<'_> {
    pub(super) async fn write_rows(
        &mut self,
        kind: &str,
        writes: Vec<RowWrite>,
    ) -> Result<Vec<Value>, Error> {
        if writes.is_empty() {
            return Ok(Vec::new());
        }
        let k = self.a.kind(kind)?;
        let what = format!("write {} row", k.name);
        let mut stored = Vec::with_capacity(writes.len());
        let mut inputs = writes.into_iter().map(|write| k.input(write)).peekable();
        while let Some(first) = inputs.next() {
            let Input { columns, data, at } = first?;
            let mut targets = HashSet::new();
            let mut batch = vec![data];
            if let Some(target) = k.target(&batch[0]) {
                targets.insert(target);
                // Limit the number of JSON rows buffered by one statement.
                // A conversion error stays pending until earlier writes run.
                while batch.len() < 256 {
                    let Some(Ok(next)) = inputs.peek() else { break };
                    if next.columns != columns || next.at != at {
                        break;
                    }
                    let Some(target) = k.target(&next.data) else {
                        break;
                    };
                    if !targets.insert(target) {
                        break;
                    }
                    batch.push(inputs.next().expect("peeked input")?.data);
                }
            }
            let count = batch.len();
            let sql = k.upsert_sql(&columns, at.is_some(), count > 1);
            let input = if count == 1 {
                batch.remove(0)
            } else {
                Value::Array(batch)
            };
            let text = serde_json::to_string(&input)
                .map_err(|e| Error::Invalid(format!("postgres: encode a {} row: {e}", k.name)))?;
            let mut args = vec![SqlValue::Text(text)];
            if let Some(at) = at {
                args.push(at.into());
            }
            let rows = self.kind_rows(&what, kind, &sql, &args).await?;
            if rows.len() != count {
                return Err(Error::Invalid(format!(
                    "postgres: {what}: {} rows written",
                    rows.len()
                )));
            }
            stored.extend(rows);
        }
        Ok(stored)
    }
}
