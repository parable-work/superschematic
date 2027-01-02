//! Runtime mode's routes over HTTP (D58's paths, D117): [`Runtime::http`]
//! serves runtime-specific `POST /namespaces/{namespace}/plan` and
//! `POST /namespaces/{namespace}/publish` alongside `rules-handler`'s
//! transport-free router, enforces the host's access policy, and hands back
//! open event streams and MCP requests ([`Served`]) with [`Runtime::events_since`],
//! [`Runtime::tools`] (combining handler tools and runtime `plan`/`publish`),
//! and [`Runtime::call_tool`].

use std::collections::BTreeSet;
use std::sync::Arc;

use serde_json::{json, Map, Value};
use superschematic_http_runtime::orm::rowfeatures::steps::UploadRead;
use superschematic_rules::formulas::FormulaRunner;
use superschematic_rules::{Caller, Core, Refusal};
use superschematic_rules_handler::access::{
    is_valid_namespace, Action as AccessAction, Question, ACT_FOR_PERMISSION,
};
use superschematic_rules_handler::events::{event_json, After, EventsQuery, MAX_PAGE};
use superschematic_rules_handler::http::{
    caller_with_acting_for, decode_segment, problem, refusal_problem, respond, route, unauthorized,
    Answer, HttpRequest, HttpResponse, Routed, JSON,
};
use superschematic_rules_handler::{
    serve_publishing, tools, Context, Declarations, Handler, MemoryStore, Policy, Published,
    QueuedEvent, Reading, Request, Store,
};

use crate::attachments::{wait, Asked, BucketCall};
use crate::orm::Asking;
use crate::requests::{problem_of, FeatureRequest, Step};
use crate::{plan_of, publish_of, record, Publish, Runtime, MAX_SAMPLE};

/// What an HTTP request comes to, short of what it asks the bucket.
pub(crate) enum Serving {
    Done(Box<Served>),
    Bucket(Box<BucketCall>),
}

/// What the bucket answered a request: an upload's bytes, with which it is
/// served again, or its response.
pub(crate) fn asked(
    answer: Result<Asked, Refusal>,
    request_id: &str,
) -> Result<UploadRead, HttpResponse> {
    match answer {
        Ok(Asked::Read(read)) => Ok(read),
        Ok(Asked::Answer(answer)) => Err(respond(&Answer::Data, Ok(answer), request_id)),
        Err(refusal) => Err(problem_of(&refusal, request_id)),
    }
}

pub use superschematic_rules_handler::http::Served;

/// Which runtime-only HTTP endpoint a request targets, if any.
enum RuntimeRoute {
    Plan,
    Publish,
}

fn runtime_route(
    request: &HttpRequest,
    request_id: &str,
) -> Result<Option<(String, RuntimeRoute)>, HttpResponse> {
    if !request.method.eq_ignore_ascii_case("POST") {
        return Ok(None);
    }
    let raw: Vec<&str> = request.path.split('/').skip(1).collect();
    let mut segments = Vec::with_capacity(raw.len());
    for segment in &raw {
        segments.push(decode_segment(segment).ok_or_else(|| {
            problem(
                400,
                "The request path is not valid percent-encoding",
                "bad_request",
                None,
                request_id,
            )
        })?);
    }
    let segments: Vec<&str> = segments.iter().map(String::as_str).collect();
    let validate = |namespace: &str| -> Result<String, HttpResponse> {
        if !is_valid_namespace(namespace) {
            return Err(problem(
                400,
                &format!(
                    "Invalid namespace {namespace:?}: must be 1..=128 ASCII letters, digits, '-', '_', or '.' without '..'"
                ),
                "bad_request",
                None,
                request_id,
            ));
        }
        Ok(namespace.to_owned())
    };
    match segments.as_slice() {
        ["namespaces", namespace, "plan"] => Ok(Some((validate(namespace)?, RuntimeRoute::Plan))),
        ["namespaces", namespace, "publish"] => {
            Ok(Some((validate(namespace)?, RuntimeRoute::Publish)))
        }
        _ => Ok(None),
    }
}

/// The JSON body of a `plan` or a `publish`.
fn runtime_body(request: &HttpRequest, request_id: &str) -> Result<Value, HttpResponse> {
    let bytes = match &request.body {
        Some(bytes) if !bytes.is_empty() => bytes,
        _ => {
            return Err(problem(
                400,
                "Request body is required",
                "bad_request",
                None,
                request_id,
            ))
        }
    };
    let given = request
        .header("content-type")
        .and_then(|value| value.split(';').next())
        .map(|value| value.trim().to_lowercase())
        .unwrap_or_default();
    if given != JSON {
        return Err(problem(
            415,
            &format!(
                "The body of {} {} is {JSON}, not {}",
                request.method,
                request.path,
                if given.is_empty() { "untyped" } else { &given }
            ),
            "unsupported_media_type",
            None,
            request_id,
        ));
    }
    serde_json::from_slice(bytes).map_err(|_| {
        problem(
            400,
            "Request body is not valid JSON",
            "bad_request",
            None,
            request_id,
        )
    })
}

/// The target schema names a publish's access policy check asks about: every
/// type defined across `publish.documents`, or the service name when the
/// documents define none.
fn publish_targets(publish: &Publish) -> Vec<String> {
    let mut names = BTreeSet::new();
    for document in &publish.documents {
        if let Some(types) = document.get("types").and_then(Value::as_object) {
            for name in types.keys() {
                if !name.is_empty() {
                    names.insert(name.clone());
                }
            }
        }
    }
    if !names.is_empty() {
        return names.into_iter().collect();
    }
    if let Ok(service) = record::service_of(&publish.documents, publish.service.as_deref()) {
        return vec![service];
    }
    vec![publish.service.clone().unwrap_or_default()]
}

/// Refuses a define and the handler's publish of one type.
pub(crate) fn refuse_publish(request: &Request) -> Result<(), Refusal> {
    if let Request::Define { .. } | Request::Publish { .. } = request {
        return Err(Refusal::invalid_argument(
            "runtime mode defines and publishes no type on its own: a publish takes the database's schema documents whole and migrates its tables (D117)",
        ));
    }
    Ok(())
}

/// What a runtime serves one of the handler's requests with, held apart
/// from its stores, since the request borrows one.
pub(crate) struct Serves {
    core: Arc<Core>,
    declarations: Arc<Declarations>,
    policy: Policy,
    formulas: Option<Arc<dyn FormulaRunner>>,
    runner: Caller,
    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    jit: Option<Arc<superschematic_rules_handler::JitCache>>,
}

impl Serves {
    /// Serves a request over a store, in a transaction of the store's.
    pub fn serve<S: Store>(
        &self,
        store: &mut S,
        request: &Request,
        context: &Context,
    ) -> Result<Published, Refusal> {
        let handler = Handler::new(&self.core, &self.declarations)
            .with_policy(&self.policy)
            .with_reading(Reading::Queries);
        #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
        let handler = match &self.jit {
            Some(jit) => handler.with_jit_cache(jit.clone()),
            None => handler,
        };
        let handler = match &self.formulas {
            Some(formulas) => handler.with_formulas(&**formulas, &self.runner),
            None => handler,
        };
        serve_publishing(&handler, store, request, context)
    }
}

impl Runtime {
    pub(crate) fn serves(&self) -> Serves {
        Serves {
            core: self.core.clone(),
            declarations: self.declarations.clone(),
            policy: self.policy.clone(),
            formulas: self.formulas.clone(),
            runner: self.runner.clone(),
            #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
            jit: self.jit.clone(),
        }
    }

    /// Checks the access policy for a caller's `plan` or `publish` request in
    /// `namespace`.
    fn admit_publish(
        &self,
        namespace: &str,
        caller: &Caller,
        publish: &Publish,
    ) -> Result<(), Refusal> {
        let handler = Handler::new(&self.core, &self.declarations).with_policy(&self.policy);
        handler.admit_caller(caller)?;
        let ns = self.effective_namespace(namespace);
        for target in publish_targets(publish) {
            let question = superschematic_rules_handler::access::Question {
                caller,
                action: AccessAction::Publish,
                namespace: ns.to_owned(),
                schema: &target,
                operation: None,
                behavior: None,
            };
            self.policy.require(&question, self.core.matcher())?;
        }
        Ok(())
    }

    /// Plans a publish in the primary namespace as `caller`, checking the
    /// access policy first.
    pub fn plan_as(&mut self, caller: &Caller, publish: &Publish) -> Result<Value, Refusal> {
        let primary = self.primary_namespace.clone();
        self.plan_as_in(&primary, caller, publish)
    }

    /// Plans a publish in `namespace` as `caller`, checking the access policy
    /// first.
    pub fn plan_as_in(
        &mut self,
        namespace: &str,
        caller: &Caller,
        publish: &Publish,
    ) -> Result<Value, Refusal> {
        self.plan_sampled_in(namespace, caller, publish, None)
    }

    /// Plans a publish in `namespace` as `caller`, checking the access policy
    /// first. With `sample`, a number of rows from 1 to [`MAX_SAMPLE`], each
    /// `stale` entry of a type whose draft formulas give a source also holds
    /// what they compute of its first rows in key order (`samples`), those
    /// the caller may read, or why it holds none (`samplesSkipped`), and
    /// nothing is written (#1320).
    pub fn plan_sampled_in(
        &mut self,
        namespace: &str,
        caller: &Caller,
        publish: &Publish,
        sample: Option<usize>,
    ) -> Result<Value, Refusal> {
        if let Some(rows) = sample.filter(|rows| !(1..=MAX_SAMPLE).contains(rows)) {
            return Err(Refusal::invalid_argument(format!(
                "not a plan: sample is {rows}; want a whole number of rows, 1 to {MAX_SAMPLE}"
            )));
        }
        self.admit_publish(namespace, caller, publish)?;
        self.plan_with(namespace, publish, sample.map(|rows| (caller, rows)))
    }

    /// Applies a publish in the primary namespace as `caller`, checking the
    /// access policy first.
    pub fn publish_as(&mut self, caller: &Caller, publish: &Publish) -> Result<Value, Refusal> {
        let primary = self.primary_namespace.clone();
        self.publish_as_in(&primary, caller, publish)
    }

    /// Applies a publish in `namespace` as `caller`, checking the access
    /// policy first.
    pub fn publish_as_in(
        &mut self,
        namespace: &str,
        caller: &Caller,
        publish: &Publish,
    ) -> Result<Value, Refusal> {
        self.admit_publish(namespace, caller, publish)?;
        self.publish_in(namespace, publish)
    }

    /// Serves one request in the primary namespace as the caller with the
    /// host's id for it, then, unless the host drains when asked, runs the
    /// queues.
    pub fn request_as(
        &mut self,
        caller: &Caller,
        request: &Request,
        request_id: &str,
    ) -> Result<Value, Refusal> {
        let primary = self.primary_namespace.clone();
        self.request_as_in(&primary, caller, request, request_id)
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
        refuse_publish(request)?;
        let ns = self.effective_namespace(namespace).to_owned();
        let context = Context::new(
            caller.clone(),
            (self.clock)(),
            request_id.to_owned(),
            uuid::Uuid::new_v4().as_u128(),
        )
        .with_namespace(ns.clone());
        let serves = self.serves();
        let published = match self.store_for_mut(&ns, false)? {
            Some(store) => serves.serve(store, request, &context)?,
            None => {
                let handler = Handler::new(&serves.core, &serves.declarations)
                    .with_policy(&serves.policy)
                    .with_reading(Reading::Rows);
                let mut empty = MemoryStore::new();
                serve_publishing(&handler, &mut empty, request, &context)?
            }
        };
        self.announce(published.wrote, &published.signals);
        self.drain_after_response(&ns, crate::DrainFrom::CurrentRequest);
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
        let mut read = None;
        loop {
            match self.http_step(caller, request, request_id, read.as_ref()) {
                Serving::Done(served) => return *served,
                Serving::Bucket(call) => match asked(wait(call.run()), request_id) {
                    Ok(bytes) => read = Some(bytes),
                    Err(response) => return Served::Response(response),
                },
            }
        }
    }

    /// [`Runtime::http`] up to what it asks the bucket, which the caller of
    /// this asks: `read` is what the bucket held of the upload the request
    /// completes, once it was asked.
    pub(crate) fn http_step(
        &mut self,
        caller: Option<&Caller>,
        request: &HttpRequest,
        request_id: &str,
        read: Option<&UploadRead>,
    ) -> Serving {
        let done = |response| Serving::Done(Box::new(Served::Response(response)));
        let (namespace, feature) = match FeatureRequest::route(request, request_id) {
            Err(response) => return done(response),
            Ok(Some(routed)) => routed,
            Ok(None) => return Serving::Done(Box::new(self.handled(caller, request, request_id))),
        };
        let Some(given) = caller else {
            return done(unauthorized(request_id));
        };
        let caller = match caller_with_acting_for(given, request, request_id) {
            Ok(caller) => caller,
            Err(response) => return done(response),
        };
        let step = self
            .hold_acting(&namespace, given, &caller)
            .and_then(|()| self.feature_step(&namespace, &caller, &feature, read));
        match step {
            Ok(Step::Bucket(call)) => Serving::Bucket(call),
            Ok(Step::Answer(answer)) => done(respond(&Answer::Data, Ok(answer), request_id)),
            Err(refusal) => done(problem_of(&refusal, request_id)),
        }
    }

    /// Serves a request that is no feature's.
    fn handled(
        &mut self,
        caller: Option<&Caller>,
        request: &HttpRequest,
        request_id: &str,
    ) -> Served {
        match runtime_route(request, request_id) {
            Err(response) => return Served::Response(response),
            Ok(Some((namespace, endpoint))) => {
                let Some(given) = caller else {
                    return Served::Response(unauthorized(request_id));
                };
                let caller = match caller_with_acting_for(given, request, request_id) {
                    Ok(caller) => caller,
                    Err(response) => return Served::Response(response),
                };
                let body = match runtime_body(request, request_id) {
                    Ok(body) => body,
                    Err(response) => return Served::Response(response),
                };
                let outcome = match endpoint {
                    // A sample reads rows, as whom the run acts for may.
                    RuntimeRoute::Plan => plan_of(&body).and_then(|(publish, sample)| {
                        if sample.is_some() {
                            self.hold_acting(&namespace, given, &caller)?;
                        }
                        self.plan_sampled_in(&namespace, &caller, &publish, sample)
                    }),
                    RuntimeRoute::Publish => publish_of(&body)
                        .and_then(|publish| self.publish_as_in(&namespace, &caller, &publish)),
                };
                return Served::Response(respond(&Answer::Data, outcome, request_id));
            }
            Ok(None) => {}
        }
        let routed = route(request, request_id);
        if let Routed::Answer(response) = routed {
            return Served::Response(response);
        }
        let Some(given) = caller else {
            return Served::Response(unauthorized(request_id));
        };
        let caller = match caller_with_acting_for(given, request, request_id) {
            Ok(caller) => caller,
            Err(response) => return Served::Response(response),
        };
        let namespace = match &routed {
            Routed::Handle { namespace, .. } | Routed::Mcp { namespace } => namespace.clone(),
            Routed::Events(query) => query.namespace().to_owned(),
            Routed::Answer(_) => String::new(),
        };
        if let Err(refusal) = self.hold_acting(&namespace, given, &caller) {
            return Served::Response(refusal_problem(&refusal, request_id));
        }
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
                Served::Response(respond(&Answer::Data, page, request_id))
            }
            Routed::Mcp { namespace } => Served::Mcp { namespace, caller },
            Routed::Answer(response) => Served::Response(response),
        }
    }

    // hold_acting holds an agent run that names whom it acts for in its
    // `Acting-For` header (D77) to `actFor`, where a type of the namespace
    // declares an audience: the run reads what that subject may (D156), so
    // it names one its host did not only with leave to.
    fn hold_acting(
        &mut self,
        namespace: &str,
        given: &Caller,
        acting: &Caller,
    ) -> Result<(), Refusal> {
        if acting.kind.as_deref() != Some("agent")
            || acting.acting_for == given.acting_for
            || acting.holds(self.core.matcher(), ACT_FOR_PERMISSION)
        {
            return Ok(());
        }
        let Some(store) = self.store_for_mut(namespace, false)? else {
            return Ok(());
        };
        store.refresh()?;
        if !store.holds_audiences() {
            return Ok(());
        }
        Err(Refusal::forbidden(format!(
            "{} may not name whom it acts for: an agent run needs {ACT_FOR_PERMISSION} to, where a type declares an audience",
            acting.subject
        )))
    }

    /// The last cursor the event queue holds in the primary namespace; 0 for none.
    pub fn events_head(&mut self) -> Result<i64, Refusal> {
        let primary = self.primary_namespace.clone();
        self.events_head_in(&primary)
    }

    /// The last cursor the event queue holds in `namespace`; 0 for none.
    pub fn events_head_in(&mut self, namespace: &str) -> Result<i64, Refusal> {
        let Some(store) = self.store_for_mut(namespace, false)? else {
            return Ok(0);
        };
        store.refresh()?;
        Ok(store.read_events(After::Head, None, None, 1)?.next)
    }

    /// The last cursor a caller may read in `namespace` (D156), where its
    /// stream after `head` starts; 0 for none.
    pub fn events_head_as(&mut self, namespace: &str, caller: &Caller) -> Result<i64, Refusal> {
        Ok(self
            .event_read(namespace, caller, After::Head, None, 1)?
            .next)
    }

    fn event_read(
        &mut self,
        namespace: &str,
        caller: &Caller,
        after: After,
        query: Option<&EventsQuery>,
        limit: usize,
    ) -> Result<crate::events::Page, Refusal> {
        if let Some(query) = query {
            Handler::new(&self.core, &self.declarations)
                .with_policy(&self.policy)
                .admit_events(caller, query)?;
        }
        let ns = self.effective_namespace(namespace).to_owned();
        let (core, policy) = (self.core.clone(), self.policy.clone());
        let Some(store) = self.store_for_mut(&ns, false)? else {
            let next = match after {
                After::Head => 0,
                After::Cursor(cursor) => cursor,
            };
            return Ok(crate::events::Page {
                next,
                ..Default::default()
            });
        };
        let may_read = |name: &str| {
            policy.allows(
                &Question::new(caller, AccessAction::Read, name).in_namespace(ns.clone()),
                core.matcher(),
            )
        };
        let asking = Asking::new(caller, &may_read);
        store.overtaking(|store| {
            store.refresh()?;
            let events = store.read_events(after, Some(&asking), query, limit)?;
            Ok(store.beside_holds()?.then_some(events))
        })
    }

    /// A page of the event queue as the caller may read it.
    pub fn events_page(&mut self, caller: &Caller, query: &EventsQuery) -> Result<Value, Refusal> {
        let ns = query.namespace();
        let page = self.event_read(ns, caller, query.after, Some(query), query.limit)?;
        let events: Vec<_> = page
            .events
            .iter()
            .map(|event| event_json(event, ns))
            .collect();
        Ok(json!({"events":events,"next":page.next,"more":page.more}))
    }

    /// Up to [`MAX_PAGE`] events a stream sends after a cursor, as the
    /// caller may read them, and the cursor it reads on from. Keep
    /// reading at the returned cursor until the stream catches up.
    pub fn events_since(
        &mut self,
        caller: &Caller,
        query: &EventsQuery,
        cursor: i64,
    ) -> Result<(Vec<QueuedEvent>, i64), Refusal> {
        let page = self.event_read(
            query.namespace(),
            caller,
            After::Cursor(cursor),
            Some(query),
            MAX_PAGE,
        )?;
        Ok((page.events, page.next))
    }

    /// The tools the caller may call in the primary namespace, each `{tool, call}`:
    /// the handler's live-type tools (without development mode's single-type
    /// `define_schema` and `publish_schema`) plus runtime mode's `plan` and
    /// `publish` tools.
    pub fn tools(&mut self, caller: &Caller) -> Result<Vec<Value>, Refusal> {
        let primary = self.primary_namespace.clone();
        self.tools_in(&primary, caller)
    }

    fn listed_tool(entry: &Value) -> bool {
        !matches!(entry["call"]["kind"].as_str(), Some("define" | "publish"))
    }

    /// The tools the caller may call in `namespace`, each `{tool, call}`.
    pub fn tools_in(&mut self, namespace: &str, caller: &Caller) -> Result<Vec<Value>, Refusal> {
        let request_id = uuid::Uuid::new_v4().to_string();
        let mut offered =
            match self.request_as_in(namespace, caller, &Request::Tools, &request_id)? {
                Value::Array(tools) => tools.into_iter().filter(Self::listed_tool).collect(),
                _ => Vec::new(),
            };
        offered.extend(self.host_tools(namespace, caller, None));
        Ok(offered)
    }

    // These use the very snapshot the handler saw. Looking up a handle
    // doesn't require an extra request, transaction or background pass.
    fn host_tools(&self, namespace: &str, caller: &Caller, handle: Option<&str>) -> Vec<Value> {
        let mut offered = self.feature_tools(namespace, caller, handle);
        if matches!(handle, None | Some("plan" | "publish"))
            && self.may_publish_any_in(namespace, caller)
        {
            // plan and publish run as called: the invocation policy's
            // default, under its key, as every tool carries it (D93).
            let meta = superschematic_rules_handler::tools::invocation_meta(
                self.declarations.invocation_policy(),
                "",
            );
            for mut tool in crate::tools() {
                let kind = tool["name"].as_str().unwrap_or_default().to_owned();
                tool["_meta"] = meta.clone();
                offered.push(json!({
                    "tool": tool,
                    "call": { "kind": kind },
                }));
            }
        }
        offered
    }

    pub(crate) fn tool_in(
        &mut self,
        namespace: &str,
        caller: &Caller,
        name: &str,
    ) -> Result<Option<Value>, Refusal> {
        let ns = self.effective_namespace(namespace).to_owned();
        let context = Context::new(caller.clone(), (self.clock)(), "", 0).with_namespace(&ns);
        let (core, declarations, policy) = (
            self.core.clone(),
            self.declarations.clone(),
            self.policy.clone(),
        );
        let handler = Handler::new(&core, &declarations).with_policy(&policy);
        let entry = match self.store_for_mut(&ns, false)? {
            Some(store) => {
                store.set_namespace(&ns);
                store.refresh()?;
                handler.with_reading(Reading::Queries).tool_named(
                    store,
                    &context,
                    name,
                    Self::listed_tool,
                )?
            }
            None => {
                handler.tool_named(&mut MemoryStore::new(), &context, name, Self::listed_tool)?
            }
        };
        if entry.is_some() {
            return Ok(entry);
        }
        let offered = self.host_tools(&ns, caller, Some(name));
        Ok(tools::offered(&offered, name).cloned())
    }

    fn may_publish_any_in(&self, namespace: &str, caller: &Caller) -> bool {
        let matcher = self.core.matcher();
        let ns = self.effective_namespace(namespace);
        let mut targets = self
            .store_for_ref(ns)
            .map(crate::RuntimeStore::live_types)
            .unwrap_or_default();
        if targets.is_empty() {
            targets.push(String::new());
        }
        targets.iter().any(|schema| {
            self.policy.allows(
                &superschematic_rules_handler::access::Question {
                    caller,
                    action: AccessAction::Publish,
                    namespace: ns.to_owned(),
                    schema,
                    operation: None,
                    behavior: None,
                },
                matcher,
            )
        })
    }

    /// Calls a tool by its handle with its arguments in the primary namespace,
    /// as the caller: `None` for a tool the caller is not offered.
    pub fn call_tool(
        &mut self,
        caller: &Caller,
        name: &str,
        arguments: &Map<String, Value>,
    ) -> Result<Option<Result<Value, Refusal>>, Refusal> {
        let primary = self.primary_namespace.clone();
        self.call_tool_in(&primary, caller, name, arguments)
    }

    /// Calls a tool by its handle with its arguments in `namespace`, as the
    /// caller: `None` for a tool the caller is not offered.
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
        match call["kind"].as_str() {
            Some("plan") => {
                let (publish, sample) = match plan_of(&Value::Object(arguments.clone())) {
                    Ok(planned) => planned,
                    Err(refusal) => return Ok(Some(Err(refusal))),
                };
                return Ok(Some(
                    self.plan_sampled_in(namespace, caller, &publish, sample),
                ));
            }
            Some("publish") => {
                let publish = match publish_of(&Value::Object(arguments.clone())) {
                    Ok(publish) => publish,
                    Err(refusal) => return Ok(Some(Err(refusal))),
                };
                return Ok(Some(self.publish_as_in(namespace, caller, &publish)));
            }
            _ => {}
        }
        match FeatureRequest::called(call, arguments) {
            Ok(Some(feature)) => {
                return Ok(Some(self.feature_in(namespace, caller, &feature)));
            }
            Ok(None) => {}
            Err(refusal) => return Ok(Some(Err(refusal))),
        }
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
