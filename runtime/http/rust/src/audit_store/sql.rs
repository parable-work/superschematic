//! The borrowed audit APIs name the table at call time, without a
//! long-lived store object. Retain only the SQL for a small working set of
//! table definitions. No scope IDs, row data or connections live here.

use std::collections::VecDeque;
use std::sync::{Arc, Mutex};

use crate::sql_text::{postgres_placeholders, quote_identifier as quote};

pub(super) struct Statements {
    table: String,
    scope: Option<String>,
    pub postgres: bool,
    pub head: String,
    pub insert: String,
    pub entries: String,
    pub receipt: String,
}

impl Statements {
    pub fn for_table(table: &str, scope: Option<&str>, postgres: bool) -> Arc<Self> {
        const TABLES: usize = 32;
        const MAX_NAME: usize = 255;
        static CACHE: Mutex<VecDeque<Arc<Statements>>> = Mutex::new(VecDeque::new());
        if table.len() > MAX_NAME || scope.is_some_and(|name| name.len() > MAX_NAME) {
            return Arc::new(Self::new(table, scope, postgres));
        }
        let mut cache = CACHE
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if let Some(sql) = cache.iter().find(|sql| {
            sql.postgres == postgres && sql.table == table && sql.scope.as_deref() == scope
        }) {
            return Arc::clone(sql);
        }
        let sql = Arc::new(Self::new(table, scope, postgres));
        if cache.len() == TABLES {
            cache.pop_back();
        }
        cache.push_front(Arc::clone(&sql));
        sql
    }

    pub fn scoped(&self) -> bool {
        self.scope.is_some()
    }

    fn new(table: &str, scope: Option<&str>, postgres: bool) -> Self {
        let bind = |sql: String| {
            if postgres {
                postgres_placeholders(&sql)
            } else {
                sql
            }
        };
        let name = quote(table);
        // Parameters for UUID, jsonb and timestamptz travel as text on
        // Postgres. SQLite stores each in the same text form.
        let (uuid, json, timestamp, as_text, created_at) = if postgres {
            (
                "?::uuid",
                "?::jsonb",
                "?::timestamptz",
                "::text",
                r#"to_char("created_at" AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')"#,
            )
        } else {
            ("?", "?", "?", "", r#""created_at""#)
        };
        let (col, value, projected, filter) = if let Some(scope) = scope {
            let column = quote(scope);
            let projected = format!("{column}{as_text}");
            let filter = format!(" WHERE {projected} = ?");
            (
                format!("{column}, "),
                format!("{uuid}, "),
                projected,
                filter,
            )
        } else {
            (
                String::new(),
                String::new(),
                "'global'".to_owned(),
                String::new(),
            )
        };
        Self {
            table: table.to_owned(),
            scope: scope.map(str::to_owned),
            postgres,
            head: bind(format!(
                r#"SELECT "seq", "entry_hash" FROM {name}{filter} ORDER BY "seq" DESC LIMIT 1"#,
            )),
            insert: bind(format!(
                r#"INSERT INTO {name} ("id", {col}"payload", "seq", "prev_hash", "entry_hash", "created_at") VALUES ({uuid}, {value}{json}, ?, ?, ?, {timestamp})"#,
            )),
            entries: bind(format!(
                r#"SELECT {projected}, "seq", "prev_hash", "entry_hash", {created_at}, "payload"{as_text} FROM {name}{filter} ORDER BY "seq" ASC"#,
            )),
            receipt: bind(format!(
                r#"INSERT INTO {name} ("id", "scope_id", "target_type", "target_id", "operation", "outcome", "rule_snapshot", "evidence_snapshot", "actor_id", "acting_for_id", "receipt_digest", "signature", "key_id", "created_at") VALUES ({uuid}, ?, ?, ?, ?, ?, {json}, {json}, ?, ?, ?, ?, ?, {timestamp})"#,
            )),
        }
    }
}
