//! Search across the tables of a runtime database (#1325): the ranked
//! search a build's `search_tables` serves, over the index, the triggers
//! and the queue a plan writes for a `@searchable` table, by the same
//! statements (`superschematic_http_runtime::orm::search_tables`). The
//! background keeps the index: it takes the queue's messages, and indexes
//! the rows of a table that has just become searchable, or is searched by
//! other fields now.
//!
//! A hit is a read of its row (D156). The policy answers for the row's
//! type, and the statement itself reads the row: it is there, it is live,
//! and its audience, as the row holds it and not as the index copied it,
//! lets the caller in. So the ranking, the places, the total and the pages
//! count no other row. A caller an audience holds is given no row whose
//! text waits to be indexed again either, since the index still holds text
//! the row held before it was the caller's to read.

use std::collections::BTreeSet;
use std::sync::Arc;

use serde_json::Value;
use superschematic_http_runtime::orm::search_tables::ranking::{
    bound, page_of, rank_fts, rank_index, scope_forms, write_index_row, FtsInput, RankInput,
    RankedIndex,
};
use superschematic_http_runtime::orm::search_tables::{
    fts_query, postgres_query, search_plan, SearchIndexing, SearchRequest, SearchResult,
    SearchableDefinition,
};
use superschematic_http_runtime::orm::Bound;
use superschematic_rules::Refusal;
use superschematic_rules_handler::audience::Reader;

use crate::background::{Pass, Stop};
use crate::db::{quote, Db};
use crate::features::{Features, Queue};
use crate::orm::{self, refusal_of, sql_of, Asking};
use crate::query::{admits, live, Statement};
use crate::queues::Message;
use crate::record::Types;
use crate::store::RuntimeStore;
use crate::values::{internal, Dialect};
use crate::RECORD_TABLE;

/// How many rows of a table one round indexes that hold no index row.
const UNINDEXED_BATCH: usize = 20;

/// When an index row counts as not written: the time a publish that
/// changes what a table is searched by gives its rows, so that each is
/// written again and is found by its old text until then.
const NEVER: &str = "1970-01-01T00:00:00.000Z";

/// The type and the key a message of an indexing queue names.
const SOURCE_TABLE: &str = "sourceTable";
const SOURCE_KEY: &str = "sourceKey";

/// The states of a message that says a row's index row may be behind it.
const WAITING: &str = "('ready', 'claimed', 'dead')";

impl<C: Db> RuntimeStore<C> {
    /// Searches the searchable tables for one who asks: those the policy
    /// lets them read.
    pub(crate) fn search(
        &mut self,
        request: &SearchRequest,
        asking: &Asking<'_>,
    ) -> Result<SearchResult, Refusal> {
        let reader = asking.reader.as_ref();
        let types = self.types();
        let searchables = &types.features.searchables;
        let (limit, offset) = page_of(request).map_err(|error| refusal_of(&error))?;
        for table in request.tables.iter().flatten() {
            if !searchables.contains_key(table) {
                return Err(Refusal::invalid_argument(format!(
                    "{table} is no searchable type"
                )));
            }
        }
        let sources: Vec<(&str, &SearchableDefinition)> = searchables
            .iter()
            .map(|(name, source)| (name.as_str(), source))
            .filter(|(name, _)| {
                request
                    .tables
                    .as_ref()
                    .is_none_or(|tables| tables.iter().any(|table| table == name))
                    && (asking.may_read)(name)
            })
            .collect();
        let plan = search_plan(&request.q);
        let Some((_, first)) = sources.first().filter(|_| !plan.all.is_empty()) else {
            return Ok(SearchResult::default());
        };

        let dialect = self.dialect();
        let mut statement = Statement::new(dialect);
        let regconfig = format!(
            "'{}'::regconfig",
            first.config.as_deref().unwrap_or("simple")
        );
        let query = match dialect {
            Dialect::Postgres => {
                postgres_query(&plan, &regconfig, &mut |value| statement.text(value))
            }
            Dialect::Sqlite => match fts_query(&plan) {
                Some(phrases) => phrases,
                None => return Ok(SearchResult::default()),
            },
        };
        let mut conditions = Vec::new();
        if dialect == Dialect::Postgres {
            conditions.push(format!("{} @@ q.q", first.document));
        }
        let branches = sources
            .iter()
            .map(|(name, source)| hits_of(&mut statement, &types, name, source, reader))
            .collect::<Result<Vec<_>, _>>()?;
        conditions.push(format!("({})", branches.join(" OR ")));
        if let Some(scope) = &request.scope {
            let forms: Vec<String> = scope_forms(scope)
                .iter()
                .filter_map(Value::as_str)
                .map(|form| statement.text(form))
                .collect();
            conditions.push(if forms.is_empty() {
                "1 = 0".to_owned()
            } else {
                format!("si.scope IN ({})", forms.join(", "))
            });
        }
        let args: Vec<Bound> = statement.params.into_iter().map(bound).collect();
        let ranked = orm::run(&mut self.db, async |rows| match dialect {
            Dialect::Postgres => {
                let at = RankedIndex {
                    index: &first.index,
                    document: &first.document,
                    regconfig: &regconfig,
                    databases: false,
                };
                let input = RankInput {
                    conditions,
                    args,
                    query: &query,
                    by_vector: false,
                    q: &request.q,
                    vector: None,
                    embeddings: None,
                    limit,
                    offset,
                };
                rank_index(rows, &at, input, "search").await
            }
            Dialect::Sqlite => {
                rank_fts(
                    rows,
                    FtsInput {
                        source: first,
                        phrases: &query,
                        conditions,
                        args,
                        limit,
                        offset,
                    },
                )
                .await
            }
        })?;
        Ok(ranked.into_result(offset, |table| {
            searchables.get(table).is_some_and(|source| source.uuid)
        }))
    }
}

impl RuntimeStore {
    /// Indexes the rows the messages of the indexing queues name, one
    /// claim's of each queue.
    pub(crate) fn searches_step(&mut self, _pass: &mut Pass<'_>) -> Result<bool, Refusal> {
        self.refresh()?;
        let types = self.types();
        let mut worked = false;
        for name in types.features.search_queues() {
            if let Some(queue) = types.features.queues.get(name) {
                worked |= self.take(queue, |store, message| store.index_message(queue, message))?;
            }
        }
        Ok(worked)
    }

    fn index_message(&mut self, queue: &Queue, message: &Message) -> Result<(), Stop> {
        let source = SearchIndexing {
            source_table: message.text(SOURCE_TABLE)?.to_owned(),
            source_key: message.text(SOURCE_KEY)?.to_owned(),
        };
        self.unit(|store| {
            store.index_row(&source)?;
            if queue.complete(&mut store.db, message)? {
                Ok(())
            } else {
                Err(Stop::Taken)
            }
        })
    }

    /// Writes the index row of one row, or deletes it with its row, in the
    /// caller's transaction, and clears what an earlier try left dead. A
    /// table that is not searchable any more has no index row to write.
    fn index_row(&mut self, source: &SearchIndexing) -> Result<(), Refusal> {
        let types = self.types();
        let Some(searchable) = types.features.searchables.get(&source.source_table) else {
            return Ok(());
        };
        let sql = sql_of(self.dialect());
        orm::run(&mut self.db, async |rows| {
            write_index_row(rows, sql, searchable, source, false).await
        })?;
        let Some(queue) = types.features.search_queue(&source.source_table) else {
            return Ok(());
        };
        let mut statement = Statement::new(self.dialect());
        let named = message_of(
            &mut statement,
            queue,
            "",
            &source.source_table,
            |statement| statement.text(source.source_key.as_str()),
        )?;
        self.db.execute(
            &format!(
                "DELETE FROM {} WHERE {named} AND state = 'dead'",
                queue.table
            ),
            &statement.params,
        )?;
        Ok(())
    }

    /// Indexes the live rows that hold no index row, a batch of each table
    /// a round: those of a table that was searchable only after they were
    /// written. A server looks for them once it has read a record, and a
    /// row written since is the queue's.
    pub(crate) fn unindexed_step(&mut self, _pass: &mut Pass<'_>) -> Result<bool, Refusal> {
        self.refresh()?;
        let types = self.types();
        let mut worked = false;
        for (name, source) in &types.features.searchables {
            if self.indexed.0 != types.published {
                self.indexed = (types.published.clone(), BTreeSet::new());
            }
            if self.indexed.1.contains(name) {
                continue;
            }
            let Some(queue) = types.features.search_queue(name) else {
                continue;
            };
            let keys = self.unindexed(name, source, queue)?;
            if keys.len() < UNINDEXED_BATCH {
                self.indexed.1.insert(name.clone());
            }
            for key in keys {
                worked = true;
                let row = SearchIndexing {
                    source_table: name.clone(),
                    source_key: key,
                };
                if self.unit(|store| store.index_row(&row)).is_err() {
                    // The queue tries it again, as it does any row.
                    self.unit(|store| {
                        queue.enqueue(
                            &mut store.db,
                            &[(SOURCE_TABLE, name), (SOURCE_KEY, &row.source_key)],
                        )
                    })?;
                }
            }
        }
        Ok(worked)
    }

    fn unindexed(
        &mut self,
        name: &str,
        source: &SearchableDefinition,
        queue: &Queue,
    ) -> Result<Vec<String>, Refusal> {
        let sql = sql_of(self.dialect());
        let mut statement = Statement::new(self.dialect());
        let key = sql.text(&format!("t.{}", source.key));
        let table = statement.text(name);
        let mut conditions = vec![format!(
            "NOT EXISTS (SELECT 1 FROM {} AS si WHERE si.source_table = {table} AND si.source_key = {key} AND si.indexed_at > '{NEVER}')",
            source.index
        )];
        if let Some(deleted_at) = &source.deleted_at {
            conditions.push(format!("t.{deleted_at} IS NULL"));
        }
        let waiting = message_of(&mut statement, queue, "q.", name, |_| key.clone())?;
        conditions.push(format!(
            "NOT EXISTS (SELECT 1 FROM {} AS q WHERE {waiting} AND q.state IN {WAITING})",
            queue.table
        ));
        let rows = self.db.cells(
            &format!(
                "SELECT {key} FROM {} AS t WHERE {} LIMIT {UNINDEXED_BATCH}",
                source.table,
                conditions.join(" AND ")
            ),
            &statement.params,
        )?;
        rows.into_iter()
            .map(|mut row| match row.pop() {
                Some(Value::String(key)) => Ok(key),
                _ => Err(internal(format!("a row of {name} read with no key"))),
            })
            .collect()
    }

    /// Makes the index hold what a publish says a search reads: the rows of
    /// a table searched by other fields are written again, and those of a
    /// table that is not searchable, or was not, go.
    pub(crate) fn index_again(&mut self, before: &Features) -> Result<(), Refusal> {
        let types = self.types();
        let after = &types.features.searchables;
        let mut kept = Vec::new();
        let mut changed = Vec::new();
        for (name, source) in after {
            match before.searchables.get(name) {
                Some(was) if was == source => kept.push(name.as_str()),
                Some(_) => {
                    kept.push(name.as_str());
                    changed.push(name.as_str());
                }
                None => {}
            }
        }
        let Some(source) = after.values().next() else {
            return Ok(());
        };
        if kept.len() == after.len() && kept.len() == before.searchables.len() && changed.is_empty()
        {
            return Ok(());
        }
        self.unit(|store| {
            let mut statement = Statement::new(store.dialect());
            let names: Vec<String> = kept.iter().map(|name| statement.text(*name)).collect();
            let kept = if names.is_empty() {
                String::new()
            } else {
                format!(" WHERE source_table NOT IN ({})", names.join(", "))
            };
            store.db.execute(
                &format!("DELETE FROM {}{kept}", source.index),
                &statement.params,
            )?;
            store.unindex(source, &changed)
        })?;
        self.look_again();
        Ok(())
    }

    /// Has every server look for rows to index: the record counts as
    /// written since, which each follows. A server whose role may not write
    /// the record, one whose publishes a job applies, looks itself.
    fn look_again(&mut self) {
        self.indexed = (String::new(), BTreeSet::new());
        let later = match self.dialect() {
            Dialect::Postgres => "published_at + interval '1 microsecond'",
            Dialect::Sqlite => "strftime('%Y-%m-%dT%H:%M:%fZ', published_at, '+0.001 seconds')",
        };
        let _ = self.unit::<_, Refusal>(|store| {
            store.db.execute(
                &format!("UPDATE {RECORD_TABLE} SET published_at = {later}"),
                &[],
            )
        });
    }

    /// Marks the index rows of some tables to be written again.
    fn unindex(&mut self, source: &SearchableDefinition, names: &[&str]) -> Result<(), Refusal> {
        for name in names {
            let mut statement = Statement::new(self.dialect());
            let table = statement.text(*name);
            self.db.execute(
                &format!(
                    "UPDATE {} SET indexed_at = '{NEVER}' WHERE source_table = {table}",
                    source.index
                ),
                &statement.params,
            )?;
        }
        Ok(())
    }

    /// Has every row of the searchable tables indexed again by the
    /// background.
    pub(crate) fn reindex(&mut self) -> Result<(), Refusal> {
        self.unit(|store| {
            let types = store.types();
            let searchables = &types.features.searchables;
            let names: Vec<&str> = searchables.keys().map(String::as_str).collect();
            match searchables.values().next() {
                Some(source) => store.unindex(source, &names),
                None => Ok(()),
            }
        })?;
        self.look_again();
        Ok(())
    }
}

/// The condition of the index rows `si` of one table a reader is given.
fn hits_of(
    statement: &mut Statement,
    types: &Arc<Types>,
    name: &str,
    source: &SearchableDefinition,
    reader: Option<&Reader>,
) -> Result<String, Refusal> {
    let served = types.get(name)?;
    let table = statement.text(name);
    let alias = statement.alias();
    let key = match source.fts {
        Some(_) => "si.source_key".to_owned(),
        None => format!("si.source_key::{}", source.key_type),
    };
    let mut row = vec![format!(
        "{alias}.{} = {key}",
        quote(&served.table.key.column)
    )];
    row.extend(live(served, &alias));
    let admitted = admits(statement, served, &alias, reader)?;
    let held = admitted.is_some();
    row.extend(admitted);
    let mut conditions = vec![
        format!("si.source_table = {table}"),
        format!(
            "EXISTS (SELECT 1 FROM {} AS {alias} WHERE {})",
            source.table,
            row.join(" AND ")
        ),
    ];
    if held {
        if let Some(queue) = types.features.search_queue(name) {
            let waiting = message_of(statement, queue, "q.", name, |_| "si.source_key".to_owned())?;
            conditions.push(format!(
                "NOT EXISTS (SELECT 1 FROM {} AS q WHERE {waiting} AND q.state IN {WAITING})",
                queue.table
            ));
        }
    }
    Ok(format!("({})", conditions.join(" AND ")))
}

/// The condition of the messages of an indexing queue that name a row.
fn message_of(
    statement: &mut Statement,
    queue: &Queue,
    qualifier: &str,
    table: &str,
    key: impl FnOnce(&mut Statement) -> String,
) -> Result<String, Refusal> {
    let table = statement.text(table);
    let key = key(statement);
    Ok(format!(
        "{qualifier}{} = {table} AND {qualifier}{} = {key}",
        queue.column(SOURCE_TABLE)?,
        queue.column(SOURCE_KEY)?
    ))
}
