//! References between the rows of a runtime database, and the rows that
//! point back (#1325): what a build's `references()` serves of a
//! `@references` table (D154), by the same statements
//! (`superschematic_http_runtime::orm::rowfeatures`), over the sub-tables,
//! the triggers and the queue a plan writes.
//!
//! A reference is a read of both its rows. One to a row the caller may not
//! read, by its type or by its audience, is left out, and so is a backlink
//! from one: only the owner of a row not everyone reads is told how many,
//! as in a build. Adding and removing one writes the row that holds it, so
//! the caller holds that row's last level, and reads the row it points at.

use serde_json::Value;
use superschematic_http_runtime::orm::rowfeatures::{Backlinks, Reference, ReferencesIn, RowRef};
use superschematic_rules::Refusal;
use superschematic_rules_handler::audience::{self, Need};
use superschematic_rules_handler::QueuedEvent;

use crate::db::Db;
use crate::orm::{Asking, Rows, RowsFor};
use crate::query::{as_key, readable};
use crate::store::{millis, RuntimeStore};
use crate::values::key_of;

/// The use a cleared reference's event is of, and its kind.
const REFERENCES: &str = "references";
const CLEARED: &str = "cleared";

/// The fields of a cleared queue's message (`ir.RowReferencesClearedFields`).
const HOLDER_TABLE: &str = "holderTable";
const HOLDER_KEY: &str = "holderKey";
const TARGET_TABLE: &str = "targetTable";
const TARGET_KEY: &str = "targetKey";
const ROLE: &str = "role";

/// An event of a cleared reference, with when its message was written.
pub(crate) struct Cleared {
    pub written: i64,
    pub readable: bool,
    pub event: QueuedEvent,
}

impl<C: Db> RuntimeStore<C> {
    /// Holds a caller to a row as a request needs it: not found for one it
    /// may not read, and forbidden for one it reads and may not write.
    pub(crate) fn hold_row(
        &mut self,
        row: &RowRef,
        asking: &Asking<'_>,
        need: &Need,
    ) -> Result<(), Refusal> {
        let types = self.types();
        let served = types.get(&row.table)?;
        let held = self.row_of(served, &row.key)?.ok_or_else(|| {
            Refusal::not_found(format!("{} {} does not exist", row.table, row.key))
        })?;
        audience::hold(&served.model, &held, asking.reader.as_ref(), need)
    }

    /// The references a row holds, each to a row the caller reads.
    pub(crate) fn references_of(
        &mut self,
        row: &RowRef,
        asking: &Asking<'_>,
    ) -> Result<Vec<Reference>, Refusal> {
        self.hold_row(row, asking, &Need::Read)?;
        let types = self.types();
        let known = asking.references(&types);
        let rows = Rows::over(&mut self.db);
        let host = RowsFor::new(&rows, &types, asking);
        rows.done(async {
            let references = ReferencesIn::new(host, known.as_ref())?;
            references.of(row).await
        })
    }

    /// Makes a row point at another, once per role.
    pub(crate) fn add_reference(
        &mut self,
        from: &RowRef,
        to: &RowRef,
        role: &str,
        asking: &Asking<'_>,
    ) -> Result<Reference, Refusal> {
        self.hold_row(from, asking, &Need::Write)?;
        let types = self.types();
        let known = asking.references(&types);
        let rows = Rows::over(&mut self.db);
        let host = RowsFor::new(&rows, &types, asking);
        rows.done(async {
            let references = ReferencesIn::new(host, known.as_ref())?;
            references.add(from, to, role).await
        })
    }

    /// Stops a row pointing at another, with one role or with any: how many
    /// references went. A row the caller does not read is one none points
    /// at.
    pub(crate) fn remove_reference(
        &mut self,
        from: &RowRef,
        to: &RowRef,
        role: Option<&str>,
        asking: &Asking<'_>,
    ) -> Result<u64, Refusal> {
        self.hold_row(from, asking, &Need::Write)?;
        let types = self.types();
        let known = asking.references(&types);
        let rows = Rows::over(&mut self.db);
        let host = RowsFor::new(&rows, &types, asking);
        rows.done(async {
            let references = ReferencesIn::new(host, known.as_ref())?;
            if !references.sees(to).await? {
                return Ok(0);
            }
            references.remove(from, to, role).await
        })
    }

    /// The rows that point at a row, each one the caller reads.
    pub(crate) fn backlinks(
        &mut self,
        row: &RowRef,
        limit: Option<u32>,
        asking: &Asking<'_>,
    ) -> Result<Backlinks, Refusal> {
        self.hold_row(row, asking, &Need::Read)?;
        let types = self.types();
        let known = asking.references(&types);
        let rows = Rows::over(&mut self.db);
        let host = RowsFor::new(&rows, &types, asking);
        rows.done(async {
            let references = ReferencesIn::new(host, known.as_ref())?;
            references.referenced_by(row, limit).await
        })
    }

    /// The references a target's delete cleared, each an event of the row
    /// that held it. One names the row deleted, so a caller is given it
    /// where the policy lets it read that row's type; a type with an
    /// audience kept its rows' names to some, and no row is left to say to
    /// whom, so its are the system's alone.
    pub(crate) fn cleared(&mut self, asking: Option<&Asking<'_>>) -> Result<Vec<Cleared>, Refusal> {
        let types = self.types();
        let dialect = self.dialect();
        let mut found = Vec::new();
        for (type_name, queue) in &types.features.cleared {
            let (Some(served), Some(queue)) =
                (types.types.get(type_name), types.features.queues.get(queue))
            else {
                continue;
            };
            let kind = &served.model.key.kind;
            let holder_key = as_key(dialect, kind, &format!("q.{}", queue.column(HOLDER_KEY)?));
            let reader = asking.and_then(|asking| asking.reader.as_ref());
            let (admitted, mut params) = match reader {
                Some(reader) => readable(served, dialect, &holder_key, reader)?,
                None => None,
            }
            .unwrap_or_else(|| ("(1 = 1)".to_owned(), Vec::new()));
            params.push(Value::from(type_name.as_str()));
            let rows = self.db.query(
                &format!(
                    "SELECT q.{} AS holder_key, q.{} AS target_table, q.{} AS target_key, q.{} AS role, q.created_at AS created_at, CASE WHEN {admitted} THEN 1 ELSE 0 END AS readable FROM {} AS q WHERE q.{} = {} ORDER BY q.created_at, q.id",
                    queue.column(HOLDER_KEY)?,
                    queue.column(TARGET_TABLE)?,
                    queue.column(TARGET_KEY)?,
                    queue.column(ROLE)?,
                    queue.table,
                    queue.column(HOLDER_TABLE)?,
                    crate::db::placeholder(dialect, params.len()),
                ),
                &params,
            )?;
            for row in rows {
                let text = |name: &str| row.get(name).and_then(Value::as_str).unwrap_or_default();
                let target = text("target_table");
                let wire = |table: &str, key: &str| match types.types.get(table) {
                    Some(served) => key_of(&served.model.key.kind, &Value::from(key), table),
                    None => Ok(key.to_owned()),
                };
                let written = millis(row.get("created_at"));
                let named = asking.is_none_or(|asking| {
                    (asking.may_read)(target)
                        && (asking.reader.is_none()
                            || types
                                .models
                                .get(target)
                                .is_some_and(|model| model.audience.is_none()))
                });
                found.push(Cleared {
                    written,
                    readable: named && row.get("readable").and_then(Value::as_i64) == Some(1),
                    event: QueuedEvent {
                        seq: 0,
                        type_name: type_name.clone(),
                        id: wire(type_name, text("holder_key"))?,
                        use_id: REFERENCES.to_owned(),
                        kind: CLEARED.to_owned(),
                        at: written,
                        payload: serde_json::json!({
                            "to": {"table": target, "key": wire(target, text("target_key"))?},
                            "role": text("role"),
                        }),
                    },
                });
            }
        }
        found.sort_by_key(|cleared| cleared.written);
        Ok(found)
    }
}
