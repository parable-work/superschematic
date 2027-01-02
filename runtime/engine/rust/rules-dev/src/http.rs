//! The routes over HTTP served by the host in one process (D58's paths,
//! D117): [`Dev::http`] routes a request with the handler's transport-free
//! router (`superschematic_rules_handler::http`), runs it as the caller the
//! host's authentication established, and writes its answer. What a
//! transport must hold open, an event stream and the MCP endpoint, it hands
//! back for the transport to serve ([`Served`]), with what it needs:
//! [`Dev::events_since`] for a stream's frames, and [`Dev::tools`] and
//! [`Dev::call_tool`] for MCP's tools.

use serde_json::{Map, Value};
use superschematic_rules::{Caller, Code, Refusal};
use superschematic_rules_handler::events::EventsQuery;
use superschematic_rules_handler::http::{
    caller_with_acting_for, refusal_problem, respond, route, unauthorized, HttpRequest, Routed,
};
use superschematic_rules_handler::{
    serve_publishing, tools, Context, Handler, QueuedEvent, Request, Store,
};

use crate::Dev;

pub use superschematic_rules_handler::http::Served;

impl<S: Store> Dev<S> {
    /// Serves one request in [`superschematic_rules_handler::access::DEFAULT_NAMESPACE`]
    /// as the caller with the host's id for it, then, unless the host drains
    /// when asked, runs the queues.
    pub fn request_as(
        &mut self,
        caller: &Caller,
        request: &Request,
        request_id: &str,
    ) -> Result<Value, Refusal> {
        self.request_as_in(
            superschematic_rules_handler::access::DEFAULT_NAMESPACE,
            caller,
            request,
            request_id,
        )
    }

    /// Serves one request in `namespace` as the caller with the host's id for
    /// it, then, unless the host drains when asked, runs the queues.
    pub fn request_as_in(
        &mut self,
        namespace: &str,
        caller: &Caller,
        request: &Request,
        request_id: &str,
    ) -> Result<Value, Refusal> {
        let context = Context::new(
            caller.clone(),
            (self.clock)(),
            request_id.to_owned(),
            uuid::Uuid::new_v4().as_u128(),
        )
        .with_namespace(namespace);
        let handler = crate::handler_of!(self);
        let published = serve_publishing(&handler, &mut self.store, request, &context)?;
        #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
        if matches!(request, Request::Publish { .. }) && published.response.is_ok() {
            self.warm_jit();
        }
        // The unit committed: its signals reach the streams open on them,
        // and its writes wake the event streams.
        self.committed(published.wrote, &published.signals);
        if let (Request::Publish { type_name, .. }, true, Ok(_)) =
            (request, self.formulas.is_some(), &published.response)
        {
            // The publish stands whatever the policy lets the runner read:
            // a row it may not is left stale.
            match self.recalculate(context.namespace(), type_name) {
                Err(refusal) if refusal.code == Code::Internal => return Err(refusal),
                _ => {}
            }
        }
        if self.drain == crate::Drain::AfterEachRequest {
            self.run_due_in(context.namespace())?;
        }
        published.response
    }

    /// Serves one HTTP request: `caller` is who the host's authentication
    /// established (`None` answers 401), and `request_id` the host's id for
    /// the request, which its response carries.
    pub fn http(
        &mut self,
        caller: Option<&Caller>,
        request: &HttpRequest,
        request_id: &str,
    ) -> Served {
        let routed = route(request, request_id);
        if let Routed::Answer(response) = routed {
            return Served::Response(response);
        }
        let Some(caller) = caller else {
            return Served::Response(unauthorized(request_id));
        };
        let caller = match caller_with_acting_for(caller, request, request_id) {
            Ok(caller) => caller,
            Err(response) => return Served::Response(response),
        };
        match routed {
            Routed::Handle {
                namespace,
                request,
                answer,
            } => {
                let outcome = self.request_as_in(&namespace, &caller, &request, request_id);
                Served::Response(respond(&answer, outcome, request_id))
            }
            Routed::Events(query) => {
                let handler =
                    Handler::new(&self.core, &self.declarations).with_policy(&self.policy);
                if let Err(refusal) = handler.admit_events(&caller, &query) {
                    return Served::Response(refusal_problem(&refusal, request_id));
                }
                if query.stream {
                    return Served::Stream { query, caller };
                }
                let page = self.events_page(&caller, &query);
                Served::Response(respond(
                    &superschematic_rules_handler::http::Answer::Data,
                    page,
                    request_id,
                ))
            }
            Routed::Mcp { namespace } => Served::Mcp { namespace, caller },
            Routed::Answer(response) => Served::Response(response),
        }
    }

    /// The last cursor the event queue holds in [`superschematic_rules_handler::access::DEFAULT_NAMESPACE`]; 0 for none.
    pub fn events_head(&mut self) -> Result<i64, Refusal> {
        self.events_head_in(superschematic_rules_handler::access::DEFAULT_NAMESPACE)
    }

    /// The last cursor the event queue holds in `namespace`; 0 for none.
    pub fn events_head_in(&mut self, namespace: &str) -> Result<i64, Refusal> {
        self.store.set_namespace(namespace);
        Ok(self.store.events(0)?.last().map_or(0, |event| event.seq))
    }

    /// A page of the event queue as the caller may read it.
    pub fn events_page(&mut self, caller: &Caller, query: &EventsQuery) -> Result<Value, Refusal> {
        let head = self.events_head_in(query.namespace())?;
        let start = query.start(head);
        self.store.set_namespace(query.namespace());
        let events = self.store.events(start)?;
        let handler = Handler::new(&self.core, &self.declarations).with_policy(&self.policy);
        handler.events_page(caller, query, &events, head)
    }

    /// The events a stream sends after a cursor, as the caller may read
    /// them, and the cursor it reads on from: what a transport sends each
    /// time it pulls. The read is asked of the policy again each time.
    pub fn events_since(
        &mut self,
        caller: &Caller,
        query: &EventsQuery,
        cursor: i64,
    ) -> Result<(Vec<QueuedEvent>, i64), Refusal> {
        self.store.set_namespace(query.namespace());
        let events = self.store.events(cursor)?;
        let handler = Handler::new(&self.core, &self.declarations).with_policy(&self.policy);
        handler.admit_events(caller, query)?;
        let (kept, next, _) = handler.events_after(caller, query, &events, usize::MAX);
        Ok((kept.into_iter().cloned().collect(), next.max(cursor)))
    }

    /// The tools the caller may call in [`superschematic_rules_handler::access::DEFAULT_NAMESPACE`],
    /// each `{tool, call}`: the tool as MCP lists it, and the call [`Dev::call_tool`] makes of it.
    pub fn tools(&mut self, caller: &Caller) -> Result<Vec<Value>, Refusal> {
        self.tools_in(
            superschematic_rules_handler::access::DEFAULT_NAMESPACE,
            caller,
        )
    }

    /// The tools the caller may call in `namespace`, each `{tool, call}`.
    pub fn tools_in(&mut self, namespace: &str, caller: &Caller) -> Result<Vec<Value>, Refusal> {
        let request_id = uuid::Uuid::new_v4().to_string();
        match self.request_as_in(namespace, caller, &Request::Tools, &request_id)? {
            Value::Array(tools) => Ok(tools),
            _ => Ok(Vec::new()),
        }
    }

    /// Resolve just one entry in a read transaction. A lookup never
    /// publishes signals or drains background queues.
    pub(crate) fn tool_in(
        &mut self,
        namespace: &str,
        caller: &Caller,
        name: &str,
    ) -> Result<Option<Value>, Refusal> {
        let context = Context::new(caller.clone(), (self.clock)(), "", 0).with_namespace(namespace);
        let handler = crate::handler_of!(self);
        self.store.set_namespace(context.namespace());
        self.store.begin()?;
        match handler.tool_named(&mut self.store, &context, name, |_| true) {
            Ok(entry) => {
                self.store.commit()?;
                Ok(entry)
            }
            Err(error) => {
                self.store.rollback()?;
                Err(error)
            }
        }
    }

    /// Calls a tool by its handle with its arguments in
    /// [`superschematic_rules_handler::access::DEFAULT_NAMESPACE`], as the caller:
    /// `None` for a tool the caller is not offered.
    pub fn call_tool(
        &mut self,
        caller: &Caller,
        name: &str,
        arguments: &Map<String, Value>,
    ) -> Result<Option<Result<Value, Refusal>>, Refusal> {
        self.call_tool_in(
            superschematic_rules_handler::access::DEFAULT_NAMESPACE,
            caller,
            name,
            arguments,
        )
    }

    /// Calls a tool by its handle with its arguments in `namespace`, as the caller:
    /// `None` for a tool the caller is not offered.
    pub fn call_tool_in(
        &mut self,
        namespace: &str,
        caller: &Caller,
        name: &str,
        arguments: &Map<String, Value>,
    ) -> Result<Option<Result<Value, Refusal>>, Refusal> {
        let Some(tool) = self.tool_in(namespace, caller, name)? else {
            return Ok(None);
        };
        let call = &tool["call"];
        let request = match tools::request_of(call, arguments) {
            Ok(request) => request,
            Err(refusal) => return Ok(Some(Err(refusal))),
        };
        let request_id = uuid::Uuid::new_v4().to_string();
        Ok(Some(self.request_as_in(
            namespace,
            caller,
            &request,
            &request_id,
        )))
    }
}
