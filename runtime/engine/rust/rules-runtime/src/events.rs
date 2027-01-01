//! A sequence belongs to a queue message for its lifetime. The queue is
//! still the only copy of the payload, and the audience of the row is
//! checked at read time. Queue triggers include references cleared by SQL
//! and writes through a host transaction.

use std::collections::{BTreeMap, BTreeSet};

use serde_json::Value;
use superschematic_rules::Refusal;
use superschematic_rules_handler::events::{After, EventsQuery};
use superschematic_rules_handler::QueuedEvent;

use crate::db::{placeholder, quote, Db};
use crate::features::Features;
use crate::orm::Asking;
use crate::query;
use crate::record::Record;
use crate::store::{json_value, RuntimeStore};
use crate::values::{internal, key_of, Dialect};

pub(crate) const JOURNAL: &str = "superschematic_event_log";
const WINDOW: usize = 128;

// Feature queues have SQL identifiers, whereas event queues have raw
// table names. Store the latter for both, as Postgres's TG_TABLE_NAME does.
pub(crate) fn unquoted(name: &str) -> String {
    name.strip_prefix('"')
        .and_then(|name| name.strip_suffix('"'))
        .unwrap_or(name)
        .replace("\"\"", "\"")
}

fn sources(record: &Record) -> Result<BTreeMap<String, Option<String>>, Refusal> {
    let mut sources = BTreeMap::new();
    for queue in record
        .layout
        .types
        .values()
        .filter_map(|t| t.events.as_ref())
    {
        sources.insert(queue.table.clone(), Some(queue.at.clone()));
    }
    let features = Features::of(&record.layout)?;
    for name in features.cleared.values() {
        if let Some(queue) = features.queues.get(name) {
            sources.insert(unquoted(&queue.table), None);
        }
    }
    Ok(sources)
}

// The Postgres runner installs these in the migrator's transaction
// (runtime/migrate/go/runtime_events.sql). Re-publishing an old record must
// go through it even if the tables of the service have not changed.
pub(crate) fn needs_runner(db: &mut dyn Db, record: &Record) -> Result<bool, Refusal> {
    Ok(
        db.dialect() == Dialect::Postgres
            && !db.has_table(JOURNAL)?
            && !sources(record)?.is_empty(),
    )
}

const TRIGGERS: &str = "SELECT name FROM sqlite_schema WHERE type='trigger' AND name GLOB 'superschematic_event_insert_*'";

// A new record installs triggers in the publish transaction. An older
// file is upgraded the first time a server follows its record.
pub(crate) fn follow(db: &mut dyn Db, record: &Record) -> Result<(), Refusal> {
    if db.dialect() != Dialect::Sqlite {
        return Ok(());
    }
    let installed = db
        .query(TRIGGERS, &[])?
        .into_iter()
        .filter_map(|row| row["name"].as_str().map(str::to_owned))
        .collect();
    let sql = sqlite_setup(record, &installed)?;
    if sql.is_empty() {
        return Ok(());
    }
    db.batch("SAVEPOINT runtime_events")?;
    if let Err(error) = db.batch(&sql) {
        db.batch("ROLLBACK TO runtime_events; RELEASE runtime_events")?;
        return Err(error);
    }
    db.batch("RELEASE runtime_events")
}

pub(crate) fn publish(conn: &rusqlite::Connection, record: &Record) -> Result<(), Refusal> {
    let installed = conn
        .prepare(TRIGGERS)
        .and_then(|mut query| query.query_map([], |row| row.get(0))?.collect())
        .map_err(crate::conn::sqlite_failed)?;
    conn.execute_batch(&sqlite_setup(record, &installed)?)
        .map_err(crate::conn::sqlite_failed)
}

fn sqlite_setup(record: &Record, installed: &BTreeSet<String>) -> Result<String, Refusal> {
    let mut sql = String::new();
    let mut old = Vec::new();
    for (name, at) in sources(record)? {
        let insert = format!("superschematic_event_insert_{name}");
        if installed.contains(&insert) {
            continue;
        }
        let table = quote(&name);
        let source = name.replace('\'', "''");
        let delete = quote(&format!("superschematic_event_delete_{name}"));
        let insert = quote(&insert);
        if sql.is_empty() {
            sql.push_str(
                "CREATE TABLE IF NOT EXISTS superschematic_event_log (
                seq INTEGER PRIMARY KEY AUTOINCREMENT, source TEXT NOT NULL, message TEXT NOT NULL,
                UNIQUE(message, source));",
            );
        }
        sql.push_str(&format!(
            "
            CREATE TRIGGER IF NOT EXISTS {insert} AFTER INSERT ON {table} BEGIN
                INSERT INTO superschematic_event_log (source, message) VALUES ('{source}', NEW.id);
            END;
            CREATE TRIGGER IF NOT EXISTS {delete} AFTER DELETE ON {table} BEGIN
                DELETE FROM superschematic_event_log WHERE source = '{source}' AND message = OLD.id;
            END;"
        ));
        let emitted = at.map_or_else(|| "NULL".into(), |column| quote(&column));
        old.push(format!("SELECT '{source}' AS source, id AS message, {emitted} AS emitted, created_at AS written FROM {table}"));
    }
    if !old.is_empty() {
        // Preserve the previous (emitted, written) order once. A clear is
        // placed after the last event written by its database timestamp.
        sql.push_str(&format!("
            WITH ranked AS (
                SELECT *, CASE WHEN emitted IS NOT NULL THEN row_number() OVER
                    (ORDER BY emitted NULLS LAST, written, source, message) END AS pos FROM ({}) q
            ), placed AS (
                SELECT *, COALESCE(pos, max(pos) OVER (ORDER BY written), 0) AS slot FROM ranked
            )
            INSERT OR IGNORE INTO superschematic_event_log (source, message)
            SELECT source, message FROM placed ORDER BY slot, pos NULLS LAST, written, source, message;", old.join(" UNION ALL ")));
    }
    Ok(sql)
}

#[derive(Default)]
pub(crate) struct Page {
    pub events: Vec<QueuedEvent>,
    pub next: i64,
    pub more: bool,
}

// Fetch only queues represented in this slice of the index. Keep the
// message key in its native type so both databases can use the queue PK.
pub(crate) struct Window {
    sources: BTreeSet<String>,
    low: i64,
    high: i64,
}

impl Window {
    pub fn join(&self, name: &str, dialect: Dialect, params: &mut Vec<Value>) -> Option<String> {
        if !self.sources.contains(name) {
            return None;
        }
        params.extend([
            Value::from(name),
            Value::from(self.low),
            Value::from(self.high),
        ]);
        let n = params.len();
        Some(format!(
            "JOIN {JOURNAL} AS j ON q.id = j.message AND j.source = {} AND j.seq BETWEEN {} AND {}",
            placeholder(dialect, n - 2),
            placeholder(dialect, n - 1),
            placeholder(dialect, n)
        ))
    }
}

impl<C: Db> RuntimeStore<C> {
    /// Seek by sequence in either direction. One extra readable event
    /// determines 'more'. Neither the cursor nor 'more' counts a row the
    /// audience hid. A readable event skipped by the query's filters
    /// still advances 'next'.
    pub(crate) fn read_events(
        &mut self,
        after: After,
        asking: Option<&Asking<'_>>,
        query: Option<&EventsQuery>,
        limit: usize,
    ) -> Result<Page, Refusal> {
        let types = self.types();
        let backwards = after == After::Head;
        let mut page = Page::default();
        if let After::Cursor(cursor) = after {
            page.next = cursor;
        }
        if types.features.cleared.is_empty()
            && !types.types.values().any(|t| t.table.events.is_some())
        {
            return Ok(page);
        }
        let (mut low, mut high) = (page.next, i64::MAX);
        let dialect = self.dialect();
        let mut size = if backwards {
            1
        } else {
            limit.saturating_add(1).min(WINDOW)
        };
        let order = if backwards { "DESC" } else { "ASC" };
        while low < high {
            // Cap a catch-up read at the head of its first snapshot.
            let seek = format!(
                "SELECT seq, source, (SELECT max(seq) FROM {JOURNAL}) AS head FROM {JOURNAL}
                 WHERE seq > {} AND seq <= {} ORDER BY seq {order} LIMIT {size}",
                placeholder(dialect, 1),
                placeholder(dialect, 2),
            );
            let rows = self.db.query(&seek, &[low.into(), high.into()])?;
            if rows.is_empty() {
                break;
            }
            let mut window = Window {
                sources: BTreeSet::new(),
                low: i64::MAX,
                high: 0,
            };
            for row in &rows {
                let seq = row["seq"]
                    .as_i64()
                    .ok_or_else(|| internal("missing event cursor"))?;
                window.low = window.low.min(seq);
                window.high = window.high.max(seq);
                window
                    .sources
                    .insert(row["source"].as_str().unwrap_or_default().to_owned());
            }
            let mut events = self.event_rows(&window, asking)?;
            events.sort_by_key(|event| event.seq);
            if backwards {
                if let Some(event) = events.last() {
                    page.next = event.seq;
                    break;
                }
                high = window.low - 1;
            } else {
                for event in events {
                    if page.events.len() == limit {
                        page.more = true;
                        return Ok(page);
                    }
                    page.next = event.seq;
                    if query.is_none_or(|q| q.keeps(&event))
                        && asking.is_none_or(|a| (a.may_read)(&event.type_name))
                    {
                        page.events.push(event);
                    }
                }
                low = window.high;
                high = high.min(rows[0]["head"].as_i64().unwrap_or(high));
            }
            if rows.len() < size {
                break;
            }
            size = WINDOW;
        }
        Ok(page)
    }

    fn event_rows(
        &mut self,
        window: &Window,
        asking: Option<&Asking<'_>>,
    ) -> Result<Vec<QueuedEvent>, Refusal> {
        let reader = asking.and_then(|asking| asking.reader.as_ref());
        let types = self.types();
        let dialect = self.dialect();
        let mut found = Vec::new();
        for (type_name, served) in &types.types {
            let Some(queue) = &served.table.events else {
                continue;
            };
            if !window.sources.contains(&queue.table) {
                continue;
            }
            let row_key = format!("q.{}", quote(&queue.row_key));
            let (readable, mut params) = match reader {
                Some(reader) => query::readable(served, dialect, &row_key, reader)?,
                None => None,
            }
            .unwrap_or_else(|| ("(1 = 1)".to_owned(), Vec::new()));
            let Some(join) = window.join(&queue.table, dialect, &mut params) else {
                continue;
            };
            let select = format!(
                "SELECT j.seq, {row_key} AS row_key, q.{} AS use_id, q.{} AS kind, q.{} AS at, q.{} AS payload
                 FROM {} AS q {join} WHERE {readable}",
                quote(&queue.use_id),
                quote(&queue.kind),
                quote(&queue.at),
                quote(&queue.payload),
                quote(&queue.table),
            );
            let rows = self.db.query(&select, &params)?;
            for row in rows {
                let text = |name: &str| {
                    row.get(name)
                        .and_then(Value::as_str)
                        .unwrap_or_default()
                        .to_owned()
                };
                found.push(QueuedEvent {
                    seq: row["seq"]
                        .as_i64()
                        .ok_or_else(|| internal("missing event cursor"))?,
                    type_name: type_name.clone(),
                    id: key_of(&served.model.key.kind, &row["row_key"], &queue.table)?,
                    use_id: text("use_id"),
                    kind: text("kind"),
                    at: row["at"].as_i64().unwrap_or_default(),
                    payload: json_value(dialect, row.get("payload")),
                });
            }
        }
        self.cleared(window, asking, &mut found)?;
        Ok(found)
    }
}
