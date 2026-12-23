//! The features of a table that are no behavior's (#1325), as the layout
//! document a publish records them (`rustgen.RuntimeFeatures`): the
//! definitions the generated ORM and workers of a build read, written by
//! the same functions, so that both serve one table alike.

use std::collections::{BTreeMap, BTreeSet};

use serde::Deserialize;
use superschematic_http_runtime::orm::rowfeatures::{
    AttachmentsDefinition, RowReferencesDefinition,
};
use superschematic_http_runtime::orm::search_tables::SearchableDefinition;
use superschematic_rules::{Code, Refusal};
use superschematic_rules_adapter::Layout;

/// What a record's layout says of its tables' features; empty for a schema
/// with none, and for a record written before the layout held them.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub(crate) struct Features {
    /// The queues the background pass takes messages from, by class name.
    pub queues: BTreeMap<String, Queue>,
    /// The tables whose audience a queue passes down, by type name.
    pub audiences: BTreeMap<String, AudienceQueue>,
    /// The searchable tables, by type name.
    pub searchables: BTreeMap<String, SearchableDefinition>,
    /// The references of the rows, and what a reference may point at.
    pub references: Option<RowReferencesDefinition>,
    /// The tables whose cleared references a queue tells of, by type name,
    /// each with its queue.
    pub cleared: BTreeMap<String, String>,
    /// The files of the rows.
    pub attachments: Option<AttachmentsDefinition>,
    /// The queues whose messages name an object no file may name any more.
    pub released: Vec<String>,
}

/// A queue's descriptor (`rustgen.QueueDescriptor`), its statements those
/// of the database's dialect.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct Queue {
    pub name: String,
    /// The queue's table, quoted.
    pub table: String,
    pub retries: i64,
    pub backoff_seconds: i64,
    pub max_backoff_seconds: i64,
    pub lease_seconds: i64,
    pub retain_seconds: i64,
    pub fields: Vec<QueueField>,
    pub statements: QueueStatements,
}

#[derive(Clone, Debug, Deserialize)]
pub(crate) struct QueueField {
    pub name: String,
    /// The field's column, quoted.
    pub column: String,
}

/// The statements a worker runs (`sqlutil.QueueStatements`).
#[derive(Clone, Debug, Deserialize)]
pub(crate) struct QueueStatements {
    pub insert: String,
    #[serde(default)]
    pub conflict: String,
    pub expire: String,
    pub claim: String,
    pub complete: String,
    pub fail: String,
    pub extend: String,
    pub prune: String,
}

/// A table whose `@audience` names a queue: the queue, and the statement
/// that resolves a batch of the rows below a parent.
#[derive(Clone, Debug, Deserialize)]
pub(crate) struct AudienceQueue {
    pub queue: String,
    pub resolve: String,
}

impl Features {
    /// The features a layout holds.
    pub fn of(layout: &Layout) -> Result<Self, Refusal> {
        let Some(features) = &layout.features else {
            return Ok(Features::default());
        };
        serde_json::from_value(features.clone()).map_err(|error| Refusal {
            class: "RuntimeLayoutError".to_owned(),
            ..Refusal::new(
                Code::InvalidSchema,
                format!("the layout's features do not read: {error}"),
            )
        })
    }

    /// The queues that pass an audience down, each once.
    pub fn audience_queues(&self) -> BTreeSet<&str> {
        self.audiences
            .values()
            .map(|audience| audience.queue.as_str())
            .collect()
    }

    /// The queues whose messages are rows to index again, each once.
    pub fn search_queues(&self) -> BTreeSet<&str> {
        self.searchables
            .values()
            .filter_map(|searchable| searchable.queue.as_deref())
            .collect()
    }

    /// The queue of a searchable table.
    pub fn search_queue(&self, type_name: &str) -> Option<&Queue> {
        let queue = self.searchables.get(type_name)?.queue.as_deref()?;
        self.queues.get(queue)
    }
}
