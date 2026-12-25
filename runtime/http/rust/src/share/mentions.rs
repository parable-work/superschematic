//! The people a row's documents mention (#1348). A trigger of the database
//! keeps them in the table's sub-table and says whom a write added, whoever
//! wrote it. What is left is asked here: who of them may read the row now.
//!
//! Whoever may not is told nothing by the notifier
//! ([`crate::orm::notify::Notifier::mentioned`]), and the writer, who can do
//! something about it, is told whom that is: in the answer of the edit that
//! mentioned them ([`Mentioning`]), and in the list of the row's mentions.
//! Each is asked as they would read the row themselves: with their teams,
//! their membership and as the guest they may be.

use serde::{Deserialize, Serialize};
use serde_json::Value;

use super::people::{reader_of, Unopened};
use super::MentionsDefinition;
use crate::auth::Principal;
use crate::orm::store::{Db, DbFuture, IntoDb, PgClient, SqlValue};
use crate::orm::{AccessCaller, AudienceLevel, AudienceNeed, Definition, Error};
use crate::tenancy::TenantContext;
use crate::uuid62::{parse_uuid, uuid_to_base62};

/// The member the answer of an edit names them under.
const MENTIONS_UNREAD: &str = "mentionsUnread";

/// A message of a `@mentions` queue: the row, the people a write added to
/// those its documents mention, and who wrote it.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct MentionsMessage {
    /// The row's table, by its type's name.
    pub row_table: String,
    /// The row's key.
    pub row_key: String,
    /// The people the write added, by their ids.
    pub people: Vec<String>,
    /// Who wrote it, by their id; none for a write of the system's.
    #[serde(default)]
    pub writer: Option<String>,
}

fn quote(name: &str) -> String {
    format!("\"{}\"", name.replace('"', "\"\""))
}

/// The mentions table of `table`'s rows.
fn definition_of<'d>(
    definition: &'d Definition,
    table: &str,
) -> Result<&'d MentionsDefinition, Error> {
    definition
        .share
        .as_ref()
        .and_then(|share| share.mentions.get(table))
        .ok_or_else(|| {
            Error::Definition(format!(
                "the ORM says nothing of {table}'s mentions (#1348)"
            ))
        })
}

/// The read of the people the documents of the row `key` of `table` mention
/// now, the first mentioned first; none where no row can have the key, or
/// where the rows are a tenant's and the read is in none.
fn mentioned_sql(
    sqlite: bool,
    definition: &Definition,
    tenant: Option<&TenantContext>,
    table: &str,
    key: &str,
) -> Result<Option<(String, Vec<SqlValue>)>, Error> {
    let mentions = definition_of(definition, table)?;
    let row_uuid = definition.table(table)?.key_column().uuid;
    let bound = |n: usize, uuid: bool| match (sqlite, uuid) {
        (true, _) => format!("?{n}"),
        (false, true) => format!("${n}::text::uuid"),
        (false, false) => format!("${n}::text"),
    };
    let as_text = |column: &str| format!("CAST({} AS TEXT)", quote(column));
    let columns = &mentions.columns;
    let row = if row_uuid || sqlite {
        quote(&columns.row)
    } else {
        as_text(&columns.row)
    };
    let mut sql = format!(
        "SELECT {} FROM {} WHERE {row} = {} AND {} IS NULL",
        as_text(&columns.person),
        quote(&mentions.table),
        bound(1, row_uuid),
        quote(&columns.removed_at),
    );
    let key = match parse_uuid(key).filter(|_| row_uuid) {
        Some(uuid) => uuid.hyphenated().to_string(),
        None if row_uuid => return Ok(None),
        None => key.to_owned(),
    };
    let mut values = vec![SqlValue::Text(Some(key))];
    if let Some(column) = &columns.tenant {
        let Some(tenant) = tenant else {
            return Ok(None);
        };
        sql.push_str(&format!(" AND {} = {}", quote(column), bound(2, true)));
        values.push(SqlValue::Text(Some(tenant.tenant_id().to_owned())));
    }
    sql.push_str(&format!(
        " ORDER BY {}, {}",
        quote(&columns.mentioned_at),
        quote(&columns.person)
    ));
    Ok(Some((sql, values)))
}

/// The people the documents of the row `key` of `table` mention now, by
/// their ids, the first mentioned first.
pub(crate) async fn mentioned<C: PgClient>(
    db: Db<'_, C>,
    definition: &Definition,
    tenant: Option<&TenantContext>,
    table: &str,
    key: &str,
) -> Result<Vec<String>, Error> {
    match mentioned_sql(db.is_sqlite(), definition, tenant, table, key)? {
        Some((sql, values)) => db.texts(&sql, &values).await,
        None => Ok(Vec::new()),
    }
}

/// What a read of the row said of whether its reader may read it.
fn reached(read: Result<(), Error>) -> Result<bool, Error> {
    match read {
        Ok(()) => Ok(true),
        Err(Error::NotFound(_) | Error::AccessRefused { .. }) => Ok(false),
        Err(err) => Err(err),
    }
}

/// What a person needs of a row to read it.
const READS: AudienceNeed = AudienceNeed::Level(AudienceLevel::Read);

fn caller_of(reader: &Principal) -> AccessCaller {
    AccessCaller::of(Some(reader))
}

/// Whether `person` may read the row `key` of `table` now, as what they are
/// now: with their teams, and as a guest where they are one. Somebody who is
/// disabled, or is no member of the tenant, reads nothing.
pub(crate) async fn person_reads<C: PgClient>(
    db: Db<'_, C>,
    definition: &Definition,
    tenant: Option<&TenantContext>,
    person: &str,
    table: &str,
    key: &Value,
) -> Result<bool, Error> {
    let Some(reader) = reader_of(db, definition, tenant, person).await? else {
        return Ok(false);
    };
    let mut repositories = db
        .repositories(definition)?
        .with_access(caller_of(&reader))
        .with_keys(&Unopened);
    if let Some(tenant) = tenant {
        repositories = repositories.with_tenant(tenant.clone());
    }
    reached(repositories.table(table)?.require_reach(key, READS).await)
}

/// An operation that writes the documents of a row whose table tells the
/// people they mention (#1348), in the operation's transaction: whom they
/// mentioned before it, and then, in its answer, whom it added who may not
/// read the row. Nobody else is told of them, and the writer may share the
/// row with them.
pub struct Mentioning<'a> {
    definition: &'a Definition,
    tenant: Option<&'a TenantContext>,
    table: &'a str,
    key: &'a str,
    before: Vec<String>,
}

impl<'a> Mentioning<'a> {
    /// The people the row `key` of `table` mentions before the operation,
    /// read on `client`, its transaction.
    pub fn before<'c: 'a>(
        client: impl IntoDb<'c>,
        definition: &'a Definition,
        tenant: Option<&'a TenantContext>,
        table: &'a str,
        key: &'a str,
    ) -> DbFuture<'a, Result<Self, Error>> {
        let db = client.into_db();
        Box::pin(async move {
            Ok(Self {
                before: mentioned(db, definition, tenant, table, key).await?,
                definition,
                tenant,
                table,
                key,
            })
        })
    }

    /// Those of `now` the operation added.
    fn added(&self, now: Vec<String>) -> Vec<String> {
        let mut added = now;
        added.retain(|person| !self.before.contains(person));
        added
    }

    /// Puts whom the operation added and may not read the row into its
    /// `answer`, as `mentionsUnread`: an empty list when each of them reads
    /// it, and nothing when it added nobody.
    pub fn tell<'s, 'c: 's>(
        &'s self,
        client: impl IntoDb<'c>,
        answer: &'s mut Value,
    ) -> DbFuture<'s, Result<(), Error>> {
        let db = client.into_db();
        Box::pin(async move {
            let (definition, tenant) = (self.definition, self.tenant);
            let now = mentioned(db, definition, tenant, self.table, self.key).await?;
            let added = self.added(now);
            let row = Value::String(self.key.to_owned());
            let mut unread = Vec::new();
            for person in &added {
                if !person_reads(db, definition, tenant, person, self.table, &row).await? {
                    unread.push(person);
                }
            }
            say(answer, &added, &unread);
            Ok(())
        })
    }
}

/// Puts `unread` into `answer` when the operation `added` somebody.
fn say(answer: &mut Value, added: &[String], unread: &[&String]) {
    let Some(answer) = answer.as_object_mut().filter(|_| !added.is_empty()) else {
        return;
    };
    let unread = unread.iter().map(|id| match parse_uuid(id) {
        Some(uuid) => Value::String(uuid_to_base62(uuid)),
        None => Value::String((*id).clone()),
    });
    answer.insert(MENTIONS_UNREAD.to_owned(), unread.collect());
}

/// The answer of an operation that writes such documents: what its behavior
/// declares, and `mentionsUnread` beside it, which no behavior declares,
/// since a behavior knows nothing of who may read a row.
#[derive(Clone, Debug, PartialEq)]
pub struct MentionsTold<T> {
    /// What the behavior answered.
    pub answer: T,
    /// The people the operation added who may not read the row, by their
    /// ids; none when it added nobody.
    pub mentions_unread: Option<Vec<String>>,
}

impl<T: Serialize> Serialize for MentionsTold<T> {
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        #[derive(Serialize)]
        struct Told<'a, T> {
            #[serde(flatten)]
            answer: &'a T,
            #[serde(rename = "mentionsUnread", skip_serializing_if = "Option::is_none")]
            mentions_unread: &'a Option<Vec<String>>,
        }
        Told {
            answer: &self.answer,
            mentions_unread: &self.mentions_unread,
        }
        .serialize(serializer)
    }
}

impl<'de, T: serde::de::DeserializeOwned> Deserialize<'de> for MentionsTold<T> {
    /// Takes the member out before the rest is read, so a number of the
    /// answer reads the same whatever serde_json's features make of one.
    fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        use serde::de::Error as _;
        let mut answer = Value::deserialize(deserializer)?;
        let unread = answer
            .as_object_mut()
            .and_then(|answer| answer.remove(MENTIONS_UNREAD));
        Ok(Self {
            mentions_unread: unread
                .map(serde_json::from_value)
                .transpose()
                .map_err(D::Error::custom)?
                .flatten(),
            answer: serde_json::from_value(answer).map_err(D::Error::custom)?,
        })
    }
}

/// The same in a caller's own rusqlite transaction, the unit a SQLite
/// server's operation runs in (D116).
#[cfg(feature = "sqlite")]
mod sqlite {
    use super::*;
    use crate::orm::run::finish;
    use crate::orm::sqlite::rusqlite::{params_from_iter, Connection};
    use crate::orm::sqlite::{failure, Repositories};
    use crate::orm::{FindOptions, Values};
    use crate::share::people::{reader_with, standing_of, team_question, SystemRows};

    /// A SQLite connection's rows as the system, in a tenant or in none.
    struct System<'c> {
        connection: &'c Connection,
        definition: &'c Definition,
        tenant: Option<&'c TenantContext>,
    }

    impl SystemRows for System<'_> {
        fn definition(&self) -> &Definition {
            self.definition
        }

        fn tenant(&self) -> Option<&TenantContext> {
            self.tenant
        }

        async fn find_system(&self, table: &str, filter: &Values) -> Result<Option<Values>, Error> {
            let found = Repositories::new(self.connection, self.definition)?
                .system_in(self.tenant)
                .with_keys(&Unopened)
                .table(table)?
                .find_one(Some(filter), &FindOptions::default());
            match found {
                Err(Error::NoTenant(_)) => Ok(None),
                found => found,
            }
        }
    }

    fn mentioned(
        connection: &Connection,
        definition: &Definition,
        tenant: Option<&TenantContext>,
        table: &str,
        key: &str,
    ) -> Result<Vec<String>, Error> {
        let Some((sql, values)) = mentioned_sql(true, definition, tenant, table, key)? else {
            return Ok(Vec::new());
        };
        let failed = |err| failure("read the people a row mentions", &err);
        let values = values.into_iter().filter_map(|value| match value {
            SqlValue::Text(text) => text,
            SqlValue::Int(_) => None,
        });
        let mut statement = connection.prepare_cached(&sql).map_err(failed)?;
        let rows = statement
            .query_map(params_from_iter(values), |row| row.get(0))
            .map_err(failed)?;
        rows.collect::<Result<_, _>>().map_err(failed)
    }

    fn person_reads(
        connection: &Connection,
        definition: &Definition,
        tenant: Option<&TenantContext>,
        person: &str,
        table: &str,
        key: &Value,
    ) -> Result<bool, Error> {
        let system = System {
            connection,
            definition,
            tenant,
        };
        let standing = finish(standing_of(&system, person))?;
        let Some(mut reader) = reader_with(standing, person) else {
            return Ok(false);
        };
        if let Some((tenant, ids)) = team_question(definition, tenant, &reader) {
            let teams = crate::access::teams::sqlite::teams_of_tenant(
                connection, definition, tenant, &ids,
            )?;
            if !teams.is_empty() {
                reader.teams = Some(teams);
            }
        }
        let mut repositories = Repositories::new(connection, definition)?
            .with_access(caller_of(&reader))
            .with_keys(&Unopened);
        if let Some(tenant) = tenant {
            repositories = repositories.with_tenant(tenant.clone());
        }
        reached(repositories.table(table)?.require_reach(key, READS))
    }

    impl<'a> Mentioning<'a> {
        /// [`Mentioning::before`] in the caller's own transaction on a
        /// SQLite file.
        pub fn before_sqlite(
            connection: &Connection,
            definition: &'a Definition,
            tenant: Option<&'a TenantContext>,
            table: &'a str,
            key: &'a str,
        ) -> Result<Self, Error> {
            Ok(Self {
                before: mentioned(connection, definition, tenant, table, key)?,
                definition,
                tenant,
                table,
                key,
            })
        }

        /// [`Mentioning::tell`] in the caller's own transaction on a SQLite
        /// file.
        pub fn tell_sqlite(
            &self,
            connection: &Connection,
            answer: &mut Value,
        ) -> Result<(), Error> {
            let (definition, tenant) = (self.definition, self.tenant);
            let added = self.added(mentioned(
                connection, definition, tenant, self.table, self.key,
            )?);
            let row = Value::String(self.key.to_owned());
            let mut unread = Vec::new();
            for person in &added {
                if !person_reads(connection, definition, tenant, person, self.table, &row)? {
                    unread.push(person);
                }
            }
            say(answer, &added, &unread);
            Ok(())
        }
    }
}
