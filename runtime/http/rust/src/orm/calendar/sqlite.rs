//! The calendar on a SQLite file (D152, D186, #615), as the Postgres
//! calendar reads, feeds and serves it: a field source's rows through its
//! table's SQLite repository as the caller, so a row's audience (a JSON
//! array its triggers keep, D182) and the caller's grants hold, and an
//! occurrences source's occurrences by one statement in SQLite's words.
//! The feed's token is a grant of the file's `@accessGrants` table
//! (`access::sqlite`), refused at the next fetch once it is revoked or has
//! expired.
//!
//! Each function runs on the connection the repositories were opened over,
//! in the caller's transaction, and answers at once, as the SQLite
//! repositories do: a feed's issue, rotation and revocation write, so their
//! caller opens the transaction with `TransactionBehavior::Immediate`
//! (`Database::write`). [`calendar_routes`] runs each request on the file
//! off the caller's thread: a read on a reading connection, a feed's
//! issue, rotation and revocation on the writing one.

use std::future::Future;
use std::pin::pin;
use std::task::{Context, Poll, Waker};
use std::time::SystemTime;

use rusqlite::Connection;
use serde_json::{Map, Value};

use super::shared::{self, CalendarHost};
use super::{
    calendar_tool_read, Calendar, CalendarFeedOf, CalendarOptions, CalendarRead, IssueCalendarFeed,
    IssuedCalendarFeed,
};
use crate::access::{IssueGrant, IssuedGrant};
use crate::auth::Principal;
use crate::orm::sqlite::{Repositories, Tables};
use crate::orm::{Bound, Definition, Error, FindOptions, Session, Values};

/// The SQLite repositories as the calendar's host.
pub(super) struct SqliteHost<'a> {
    pub(super) repositories: Repositories<'a>,
}

impl<'a> SqliteHost<'a> {
    /// The host over `repositories`' connection, definition and session.
    fn of(repositories: &Repositories<'a>) -> Result<Self, Error> {
        Ok(Self {
            repositories: Repositories::new(repositories.connection(), repositories.definition())?
                .with_session(repositories.session().clone()),
        })
    }
}

impl CalendarHost for SqliteHost<'_> {
    fn definition(&self) -> &Definition {
        self.repositories.definition()
    }
    fn session(&self) -> &Session<'_> {
        self.repositories.session()
    }
    async fn query(&self, sql: &str, args: &[Bound]) -> Result<Vec<Vec<Value>>, Error> {
        shared::query(self.repositories.sql_host(), self.definition(), sql, args).await
    }

    fn reopen(&self, edit: impl FnOnce(&mut Session<'_>)) -> Result<Self, Error> {
        let mut session = self.repositories.session().clone();
        edit(&mut session);
        Ok(Self {
            repositories: Repositories::new(
                self.repositories.connection(),
                self.repositories.definition(),
            )?
            .with_session(session),
        })
    }

    async fn find_many(
        &self,
        table: &str,
        filter: &Values,
        options: &FindOptions,
    ) -> Result<Vec<Values>, Error> {
        Ok(self
            .repositories
            .table(table)?
            .find_many(Some(filter), options)?
            .rows)
    }

    async fn find_one(&self, table: &str, filter: &Values) -> Result<Option<Values>, Error> {
        self.repositories
            .table(table)?
            .find_one(Some(filter), &FindOptions::default())
    }

    async fn issue_grant(&self, input: &IssueGrant) -> Result<IssuedGrant, Error> {
        crate::access::sqlite::issue_grant(&self.repositories, input)
    }

    async fn revoke_grant(&self, id: &str, at: SystemTime) -> Result<(), Error> {
        crate::access::sqlite::revoke_grant_as(&self.system()?.repositories, id, at)
    }

    async fn grant_ended(
        &self,
        grant: &Values,
        now: SystemTime,
    ) -> Result<Option<&'static str>, Error> {
        crate::access::sqlite::grant_ended_as(&self.system()?.repositories, grant, now)
    }
}

/// The answer of work whose statements run on a SQLite connection, which
/// never waits.
pub(super) fn now<T, E: From<Error>>(work: impl Future<Output = Result<T, E>>) -> Result<T, E> {
    match pin!(work)
        .as_mut()
        .poll(&mut Context::from_waker(Waker::noop()))
    {
        Poll::Ready(out) => out,
        Poll::Pending => Err(Error::Database(
            "the SQLite calendar waited, which it never does".to_owned(),
        )
        .into()),
    }
}

/// Reads the calendar as `principal` (D152), as the Postgres
/// `read_calendar` does: every source's entries whose start lies in
/// `[from, to)`, each source's rows through its table's repository kept to
/// what `principal` sees, an occurrence only when its row is read, in
/// start order, ties by source and key. `repositories` lend their
/// connection, keys and clock; whom they keep to is replaced by the
/// principal.
pub fn read_calendar(
    repositories: &Repositories<'_>,
    principal: Option<&Principal>,
    read: &CalendarRead,
    options: &CalendarOptions,
) -> Result<Calendar, Error> {
    let host = SqliteHost::of(repositories)?.reading_as(principal)?;
    now(shared::read_in(&host, principal, read, options))
}

/// Issues a calendar feed (D152): a grant of the file's `@accessGrants`
/// table that reads the feed alone, as its holder, and the token its URL
/// holds, which only the holder is given. It writes through
/// `repositories` as they are, in their connection's transaction.
pub fn issue_calendar_feed(
    repositories: &Repositories<'_>,
    input: &IssueCalendarFeed,
) -> Result<IssuedCalendarFeed, Error> {
    now(shared::issue_in(&SqliteHost::of(repositories)?, input))
}

/// Revokes a feed at `at`: its URL is refused at the next fetch. Only its
/// holder's own feed; false for none.
pub fn revoke_calendar_feed(
    connection: &Connection,
    definition: &Definition,
    holder: &str,
    id: &str,
    at: SystemTime,
) -> Result<bool, Error> {
    let host = SqliteHost {
        repositories: Repositories::new(connection, definition)?.as_system(),
    };
    now(shared::revoke_in(&host, holder, id, at))
}

/// Rotates a feed: revokes it and issues another of the same scope, role
/// and expiry, through `repositories`. Only its holder's own; none for
/// none.
pub fn rotate_calendar_feed(
    repositories: &Repositories<'_>,
    holder: &str,
    id: &str,
) -> Result<Option<IssuedCalendarFeed>, Error> {
    now(shared::rotate_in(
        &SqliteHost::of(repositories)?,
        holder,
        id,
    ))
}

/// The principal and scope a feed's token reads as (D152), or the reason
/// it is refused: no such feed, or one that was revoked or has expired.
pub fn calendar_feed_of(
    connection: &Connection,
    definition: &Definition,
    token: &str,
    at: SystemTime,
) -> Result<Result<CalendarFeedOf, String>, Error> {
    let host = SqliteHost {
        repositories: Repositories::new(connection, definition)?.as_system(),
    };
    now(shared::feed_of_in(&host, token, at))
}

/// Runs a call of the calendar's MCP tool as `principal`: its result, or
/// its refusal, an [`Error::Invalid`] for arguments it cannot read.
pub fn call_calendar_tool(
    repositories: &Repositories<'_>,
    principal: Option<&Principal>,
    args: &Map<String, Value>,
    options: &CalendarOptions,
) -> Result<Calendar, Error> {
    let read = calendar_tool_read(args)?;
    read_calendar(repositories, principal, &read, options)
}

/// Calendar reads and feeds on these tables.
#[cfg(feature = "server")]
pub type CalendarRoutes = super::dispatch::CalendarRoutes<Tables>;

/// Serve the caller's calendar, token feeds and feed management.
#[cfg(feature = "server")]
pub fn calendar_routes(routes: CalendarRoutes) -> axum::Router {
    super::dispatch::router(routes)
}

/// Calendar reads through the generated MCP endpoint.
pub type CalendarTool = super::dispatch::CalendarTool<Tables>;
