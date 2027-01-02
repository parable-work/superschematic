//! The routes over HTTP as an axum router (the `server` feature, D117): the
//! handler's transport-free router ([`crate::Dev::http`]) behind one
//! fallback route, each call of the store on tokio's blocking pool, the
//! event stream as a body that pulls the event queue, and the MCP endpoint
//! through the HTTP runtime's stateless transport
//! (`superschematic_http_runtime::mcp`), over the caller's tools.
//!
//! The host keeps authentication: [`Options::authenticate`] reads the
//! caller from a request's headers, and a request it reads none from is
//! 401. [`dev_callers`] is development's own: a subject and permissions
//! from two headers, or a default caller, for a server only its developer
//! reaches.
//!
//! A stream reads the queue from its cursor each time it is pulled: what it
//! holds after the cursor, the `ready` event once it has caught up, then a
//! read each time a unit the host serves commits, which wakes it through
//! the hub ([`crate::hub::Watch`]), or each [`Options::poll`], which finds
//! another process's writes over the same Postgres schema, and a heartbeat
//! comment each [`Options::heartbeat`] while nothing comes. A refusal of a read (the
//! policy changed) ends it. A stream opened with `signals=1` subscribes to
//! the host's signals as it opens, before its first read, and once it has
//! caught up sends what it holds of them at each pull, each `event: signal`
//! with no `id:` (D77's primitive 2).
//!
//! A tool whose invocation policy asks (D93; the handler marks it
//! `"confirm": true`) runs only once the person confirms the call, as on a
//! generated server: the transport answers `confirmation_required` with a
//! token, or an eliciting 2026-07-28 client `input_required`, and runs the
//! call when it comes back with a confirmation that redeems.
//! [`Options::confirmations`] mints and redeems them, scoped to the
//! namespace: by default under a key drawn at start and with its claims
//! kept in process, so a token is good for ten minutes, once, on the
//! process that minted it, and none survives a restart.

use std::sync::{Arc, Mutex, PoisonError};

use async_trait::async_trait;
use axum::Router;
use serde_json::{Map, Value};
use superschematic_rules::{Caller, Refusal};
use superschematic_rules_handler::events::EventsQuery;
use superschematic_rules_handler::http::HttpRequest;
use superschematic_rules_handler::hub::SharedHub;
use superschematic_rules_handler::{QueuedEvent, Store};
use superschematic_rules_runtime::server::transport;

use crate::{Dev, Served};

pub use transport::{
    dev_callers, random_confirmations, Authenticate, BODY_LIMIT, PERMISSIONS_HEADER, SUBJECT_HEADER,
};

/// Options for development mode's router.
pub type Options = transport::Options<true>;

/// The host shared by every request: one store, one writer at a time.
pub type Shared<S> = Arc<Mutex<Dev<S>>>;

/// Serves the handler's routes with the development store.
pub fn router<S: Store + Send + 'static>(dev: Shared<S>, options: Options) -> Router {
    transport::router(Development(dev), options)
}

struct Development<S>(Shared<S>);

impl<S: Store + Send + 'static> Development<S> {
    /// Hold the store's one writer for one call, on the blocking pool.
    async fn blocking<T: Send + 'static>(
        &self,
        call: impl FnOnce(&mut Dev<S>) -> T + Send + 'static,
    ) -> T {
        let dev = Arc::clone(&self.0);
        transport::blocking(move || {
            let mut guard = dev.lock().unwrap_or_else(PoisonError::into_inner);
            call(&mut guard)
        })
        .await
    }
}

#[async_trait]
impl<S: Store + Send + 'static> transport::Host for Development<S> {
    const MODE: &'static str = "development";

    async fn http(
        &self,
        caller: Option<Caller>,
        request: HttpRequest,
        request_id: String,
    ) -> Served {
        self.blocking(move |dev| dev.http(caller.as_ref(), &request, &request_id))
            .await
    }

    async fn hub(&self) -> SharedHub {
        self.blocking(|dev| Arc::clone(dev.hub())).await
    }

    async fn events_head(&self, namespace: String, _caller: Caller) -> Result<i64, Refusal> {
        self.blocking(move |dev| dev.events_head_in(&namespace))
            .await
    }

    async fn events_since(
        &self,
        caller: Caller,
        query: EventsQuery,
        cursor: i64,
    ) -> Result<(Vec<QueuedEvent>, i64), Refusal> {
        self.blocking(move |dev| dev.events_since(&caller, &query, cursor))
            .await
    }

    async fn tools(&self, namespace: String, caller: Caller) -> Result<Vec<Value>, Refusal> {
        self.blocking(move |dev| dev.tools_in(&namespace, &caller))
            .await
    }

    async fn tool(
        &self,
        namespace: String,
        caller: Caller,
        name: String,
    ) -> Result<Option<Value>, Refusal> {
        self.blocking(move |dev| dev.tool_in(&namespace, &caller, &name))
            .await
    }

    async fn call_tool(
        &self,
        namespace: String,
        caller: Caller,
        name: String,
        arguments: Map<String, Value>,
    ) -> Result<Option<Result<Value, Refusal>>, Refusal> {
        self.blocking(move |dev| dev.call_tool_in(&namespace, &caller, &name, &arguments))
            .await
    }
}
