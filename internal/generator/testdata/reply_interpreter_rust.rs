//! A reply interpreter other than keywords (#602, #607, D153, D158) end to end
//! on fixture-agent-runs-db in Rust, run by TestRustReplyInterpreterEndToEnd:
//! a reply on a verified user channel that no keyword reads goes to an agent
//! run acting for its sender, answers through Notifier::reply_tool, and echoes
//! the action with UNDO <reference>. Each case runs on SQLite and, when
//! RUST_E2E_DATABASE_URL is set, on Postgres too, asserting answer parity.

mod backend;

use std::collections::BTreeMap;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use async_trait::async_trait;
use backend::{answer, in_tx, rows_of, scoped, system, Backend};
use runtime::access::IssueGrant;
use runtime::orm::agents::{
    AgentTool, AgentToolContext, AgentToolRun, Agents, OperationClass,
};
use runtime::orm::notify::{Notifier, ReplyAction, ReplyContext, ReplyInput};
use runtime::orm::store::Store;
use runtime::orm::{FindOptions, Values, WriteOptions};
use runtime::providers::{
    providers_from, run_agent_instance, AgentInstanceOptions, ChannelAdapter, ChannelHealth,
    ConfigValue, DeliveryState, OutboundMessage, ProviderDefinition, ProviderInstance,
    ProvidersOptions, RuntimeInterface, SandboxCost, SandboxInstance, SandboxProvider,
    SandboxSpec, SandboxState, SandboxStatus, SendResult,
};
use runtime::queue::QueueDefinition;
use runtime::tenancy::{tenant_layer, TenantResolutionConfig};
use runtime::{BoxError, Principal, PrincipalKind};
use serde_json::{json, Value};

const PHONE_BOSS: &str = "+15550100031";
const PHONE_ANN: &str = "+15550100032";
const PHONE_ENTERED: &str = "+15550100033";
const PHONE_CUSTOMER: &str = "+15550100034";
const CHAT_BOSS: &str = "@boss";

fn values(value: Value) -> Values {
    value.as_object().cloned().unwrap()
}

fn case(name: &str) {
    println!("case: {name}");
}

fn text(row: &Values, member: &str) -> String {
    match row.get(member) {
        Some(Value::String(s)) => s.clone(),
        Some(Value::Null) | None => String::new(),
        Some(other) => other.to_string(),
    }
}

fn number(row: &Values, member: &str) -> i64 {
    match row.get(member) {
        Some(Value::Number(n)) => n.as_i64().unwrap_or(0),
        Some(Value::String(s)) => s.parse().unwrap_or(0),
        _ => 0,
    }
}

fn nanos() -> u128 {
    SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos()
}

#[derive(Clone, Default)]
struct Messages(Arc<Mutex<Vec<(String, String)>>>);

impl Messages {
    fn to(&self, address: &str) -> Vec<String> {
        self.0
            .lock()
            .unwrap()
            .iter()
            .filter(|(to, _)| to == address)
            .map(|(_, body)| body.clone())
            .collect()
    }
}

struct ChannelRelay {
    kind: &'static str,
    sent: Messages,
}

#[async_trait]
impl ChannelAdapter for ChannelRelay {
    fn kind(&self) -> &str {
        self.kind
    }

    async fn send(&self, message: &OutboundMessage) -> Result<SendResult, BoxError> {
        let mut sent = self.sent.0.lock().unwrap();
        sent.push((message.to.clone(), message.body.clone()));
        Ok(SendResult {
            provider_message_id: format!("{}-{}", self.kind, sent.len()),
            state: DeliveryState::Queued,
        })
    }

    async fn health(&self) -> Result<ChannelHealth, BoxError> {
        Ok(ChannelHealth { ok: true, detail: None })
    }
}

struct Instance {
    handle: tokio::task::JoinHandle<bool>,
    started: Instant,
    ended: Option<Instant>,
    cancelled: bool,
}

#[derive(Clone, Default)]
struct Sandbox {
    instances: Arc<Mutex<BTreeMap<String, Instance>>>,
}

impl Sandbox {
    fn all_done(&self) -> bool {
        self.instances
            .lock()
            .unwrap()
            .values()
            .all(|in_| in_.handle.is_finished())
    }
}

#[async_trait]
impl SandboxProvider for Sandbox {
    async fn start(&self, spec: &SandboxSpec) -> Result<SandboxInstance, BoxError> {
        let mut env = spec.env.clone();
        for (name, value) in &spec.secrets {
            env.insert(name.clone(), value.reveal().to_owned());
        }
        let mut options = AgentInstanceOptions::new(env);
        options.poll = Duration::from_millis(50);
        options.approval_wait = Duration::from_millis(1500);
        let handle = tokio::spawn(async move { run_agent_instance(options).await.is_ok() });
        let id = format!("{}-{}", spec.run_id, nanos());
        self.instances.lock().unwrap().insert(
            id.clone(),
            Instance { handle, started: Instant::now(), ended: None, cancelled: false },
        );
        Ok(SandboxInstance { id, started_at: SystemTime::now() })
    }

    async fn cancel(&self, id: &str) -> Result<(), BoxError> {
        let mut instances = self.instances.lock().unwrap();
        let instance = instances.get_mut(id).ok_or("no such instance")?;
        if !instance.handle.is_finished() {
            instance.handle.abort();
            instance.cancelled = true;
            instance.ended = Some(Instant::now());
        }
        Ok(())
    }

    async fn status(&self, id: &str) -> Result<SandboxStatus, BoxError> {
        let mut instances = self.instances.lock().unwrap();
        let instance = instances.get_mut(id).ok_or("no such instance")?;
        let finished = instance.handle.is_finished();
        if finished && instance.ended.is_none() {
            instance.ended = Some(Instant::now());
        }
        let state = match (instance.cancelled, finished) {
            (true, _) => SandboxState::Cancelled,
            (false, false) => SandboxState::Running,
            (false, true) => SandboxState::Succeeded,
        };
        Ok(SandboxStatus { id: id.to_owned(), state, exit_code: None, detail: None })
    }

    async fn cost(&self, id: &str) -> Result<SandboxCost, BoxError> {
        let instances = self.instances.lock().unwrap();
        let instance = instances.get(id).ok_or("no such instance")?;
        let wall = instance.ended.unwrap_or_else(Instant::now).duration_since(instance.started).as_secs_f64();
        Ok(SandboxCost { id: id.to_owned(), wall_seconds: wall, cpu_seconds: 0.0, amount: None })
    }
}

struct CloseTask;

#[async_trait]
impl ReplyAction for CloseTask {
    fn permission(&self) -> Option<&str> {
        Some("tasks.write")
    }

    fn describe(&self) -> Option<&str> {
        Some("Closed")
    }

    async fn run(&self, ctx: &ReplyContext<'_, '_>) -> Result<Value, BoxError> {
        let key = ctx.subject_key().ok_or("no task key")?.to_owned();
        let filter = values(json!({ "id": { "eq": key } }));
        let before = ctx
            .repositories
            .table("Task")?
            .find_one(Some(&filter), &FindOptions::default())
            .await?;
        let prev = before
            .as_ref()
            .and_then(|r| r.get("state").and_then(Value::as_str))
            .unwrap_or("open")
            .to_owned();
        ctx.repositories
            .table("Task")?
            .update_one(&json!(key), &values(json!({ "state": "closed" })), &WriteOptions::default())
            .await?;
        Ok(json!({ "state": prev }))
    }

    fn undoable(&self) -> bool {
        true
    }

    async fn undo(&self, ctx: &ReplyContext<'_, '_>, data: &Value) -> Result<(), BoxError> {
        let key = ctx.subject_key().ok_or("no task key")?.to_owned();
        let state = data.get("state").and_then(Value::as_str).unwrap_or("open");
        ctx.repositories
            .table("Task")?
            .update_one(&json!(key), &values(json!({ "state": state })), &WriteOptions::default())
            .await?;
        Ok(())
    }
}

struct NoteTask;

#[async_trait]
impl AgentToolRun for NoteTask {
    async fn run(&self, ctx: &AgentToolContext<'_, '_>) -> Result<Value, BoxError> {
        let key = ctx.args.get("key").and_then(Value::as_str).unwrap_or_default();
        let details = ctx.args.get("details").and_then(Value::as_str).unwrap_or_default();
        let row = ctx
            .repositories
            .table("Task")?
            .update_one(&json!(key), &values(json!({ "details": details })), &WriteOptions::default())
            .await?;
        Ok(json!({ "id": row["id"], "details": row["details"] }))
    }
}

struct Ids {
    a: String,
    b: String,
    boss: String,
    ann: String,
    entered: String,
    customer: String,
}

struct World {
    backend: Backend,
    store: Store,
    agents: Agents,
    notifier: Notifier,
    sandbox: Sandbox,
    sms: Messages,
    chat: Messages,
    server: tokio::task::JoinHandle<()>,
    boss: Principal,
    ids: Ids,
}

/// The routes, whose calls run in the tenant the cases do, where there is
/// one, as a server's tenant layer has them.
fn routed(router: axum::Router) -> axum::Router {
    let Some(tenant) = backend::tenant() else {
        return router;
    };
    let hosts = std::collections::HashMap::from([("127.0.0.1".to_owned(), tenant.tenant_id().to_owned())]);
    router.layer(tenant_layer(TenantResolutionConfig::host(Arc::new(hosts))))
}

async fn world() -> World {
    let backend = Backend::open("reply_interp_rust", include_str!("../create.sqlite.sql"), include_str!("../create.sql")).await;
    let store = backend.store();

    let sms = Messages::default();
    let chat = Messages::default();
    let sandbox = Sandbox::default();
    let (sms_sent, chat_sent, sandboxed) = (sms.clone(), chat.clone(), sandbox.clone());
    let providers = Arc::new(
        providers_from(ProvidersOptions {
            slots: BTreeMap::from([
                ("SANDBOX".to_owned(), "sandbox".to_owned()),
                ("MODEL".to_owned(), "model".to_owned()),
                ("SMS".to_owned(), "channel".to_owned()),
                ("CHAT".to_owned(), "channel".to_owned()),
            ]),
            config: BTreeMap::from([
                ("SANDBOX".to_owned(), ConfigValue::Text("local-sandbox".to_owned())),
                ("MODEL".to_owned(), ConfigValue::Text("stub-model".to_owned())),
                ("SMS".to_owned(), ConfigValue::Text("sms-relay".to_owned())),
                ("CHAT".to_owned(), ConfigValue::Text("chat-relay".to_owned())),
            ]),
            definitions: vec![
                ProviderDefinition::new("local-sandbox", RuntimeInterface::Sandbox, move |_, _| {
                    Ok(ProviderInstance::Sandbox(Arc::new(sandboxed.clone())))
                }),
                stub_model::definition(),
                ProviderDefinition::new("sms-relay", RuntimeInterface::Channel, move |_, _| {
                    Ok(ProviderInstance::Channel(Arc::new(ChannelRelay { kind: "sms", sent: sms_sent.clone() })))
                }),
                ProviderDefinition::new("chat-relay", RuntimeInterface::Channel, move |_, _| {
                    Ok(ProviderInstance::Channel(Arc::new(ChannelRelay { kind: "chat", sent: chat_sent.clone() })))
                }),
            ],
            manifests: BTreeMap::new(),
        })
        .unwrap(),
    );

    let dispatch = QueueDefinition::parse(types::queues::NOTICE_WORK_QUEUE).unwrap();
    let requests = QueueDefinition::parse(types::queues::AGENT_RUN_REQUEST_QUEUE).unwrap();
    let notifier = Notifier::new(store.clone(), dispatch)
        .unwrap()
        .with_providers(providers.clone())
        .with_reply("schedules.run", "close", Arc::new(CloseTask))
        .with_agents(requests.clone())
        .with_reply_interpreter("reader");

    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let endpoint = format!("http://{}/api/agents", listener.local_addr().unwrap());
    let note_tool = AgentTool::new(
        "Writes a task's details.",
        json!({ "type": "object", "required": ["key", "details"], "properties": { "key": { "type": "string" }, "details": { "type": "string" } } }),
        OperationClass::InternalWrite,
        Arc::new(NoteTask),
    );
    let agents = Agents::new(store.clone(), requests, &endpoint)
        .unwrap()
        .with_providers(providers)
        .with_tool("note_task", note_tool)
        .with_tool("reply", notifier.reply_tool())
        .with_watch_seconds(3600);
    assert!(agents.set_notifier(notifier.clone()));

    let router = agents.routes(None);
    let server = tokio::spawn(async move {
        axum::serve(listener, routed(router)).await.unwrap();
    });

    let mut client = store.client().await.unwrap();
    let tx = client.transaction().await.unwrap();
    let (boss, ann, entered, customer, a, b) = {
        let r = system(tx.db(), &store);
        let create = async |table: &str, row: Value| text(&r.table(table).unwrap().create_one(&values(row)).await.unwrap(), "id");
        let boss = create("Account", json!({ "email": "boss@example.test" })).await;
        let ann = create("Account", json!({ "email": "ann@example.test" })).await;
        let entered = create("Account", json!({ "email": "temp@example.test" })).await;
        let customer = create("Customer", json!({ "name": "A customer" })).await;
        let manager = create("Role", json!({ "name": "manager", "permissions": ["tasks", "agents"] })).await;
        let approver = create("Role", json!({ "name": "approver", "permissions": ["agents.approve"] })).await;
        create("Role", json!({ "name": "reader-agent", "permissions": ["tasks.read", "tasks.write"], "reaches": ["TaskNote:task"] })).await;
        create("Role", json!({ "name": "customer", "permissions": ["tasks.read"], "reaches": [] })).await;
        create("UserRoleGrant", json!({ "userId": boss, "roleId": manager, "grantedAt": "2026-01-01T00:00:00Z" })).await;
        create("UserRoleGrant", json!({ "userId": entered, "roleId": manager, "grantedAt": "2026-01-01T00:00:00Z" })).await;
        create("UserRoleGrant", json!({ "userId": ann, "roleId": approver, "grantedAt": "2026-01-01T00:00:00Z" })).await;
        create("ChannelIdentity", json!({ "kind": "phone", "address": PHONE_BOSS, "principal": boss, "trust": "verified", "verifiedAt": "2026-01-01T00:00:00Z" })).await;
        create("ChannelIdentity", json!({ "kind": "phone", "address": PHONE_ANN, "principal": ann, "trust": "verified", "verifiedAt": "2026-01-01T00:00:00Z" })).await;
        create("ChannelIdentity", json!({ "kind": "phone", "address": PHONE_ENTERED, "principal": entered, "trust": "entered", "verifiedAt": "2026-01-01T00:00:00Z" })).await;
        create("ChannelIdentity", json!({ "kind": "phone", "address": PHONE_CUSTOMER, "principalKind": "party", "principalTable": "Customer", "principal": customer, "trust": "verified", "verifiedAt": "2026-01-01T00:00:00Z" })).await;
        create("ChannelIdentity", json!({ "kind": "handle", "address": CHAT_BOSS, "principal": boss, "trust": "verified", "verifiedAt": "2026-01-01T00:00:00Z" })).await;
        create("NoticePreference", json!({ "principal": null, "eventKind": "*", "urgency": "*", "channels": ["sms"] })).await;
        create("ChannelTrust", json!({ "channelKind": "sms", "level": "standard", "permissions": ["tasks.write"] })).await;
        create("NoticeRoute", json!({
            "name": "A task review reaches its people",
            "eventKind": "schedules.run",
            "subjectTable": "Task",
            "recipients": [
                { "principal": boss },
                { "principal": ann },
                { "principal": entered },
                { "party": { "table": "Customer", "key": customer } }
            ]
        })).await;
        let total = create("AgentBudget", json!({ "name": "every agent", "budgetLimit": 100000 })).await;
        create("AgentControl", json!({ "agent": null, "totalId": total })).await;
        let a = create("Task", json!({ "title": "Pump overhaul", "details": "replace the pump seal", "state": "open", "createdAt": "2026-11-26T12:00:00Z" })).await;
        let b = create("Task", json!({ "title": "Pump spare", "details": "a pump in storage", "state": "open", "createdAt": "2026-11-26T12:00:00Z" })).await;
        (boss, ann, entered, customer, a, b)
    };
    tx.commit().await.unwrap();
    drop(client);

    // Grant customer read access to task a so customer receives task a's notice.
    in_tx(&store, async |repos| {
        repos
            .issue_grant(&IssueGrant {
                holder: customer.clone(),
                holder_kind: PrincipalKind::Party,
                role: "customer".to_owned(),
                target_type: "Task".to_owned(),
                target_id: a.clone(),
                starts_at: None,
                ends_at: None,
                ends_when: None,
            })
            .await
    })
    .await
    .unwrap();

    let boss_principal = Principal::new(boss.clone(), ["tasks", "agents"]);
    agents
        .define(
            &boss_principal,
            values(json!({ "name": "reader", "role": "reader-agent", "tools": ["reply", "note_task"] })),
        )
        .await
        .unwrap();

    World {
        backend,
        store,
        agents,
        notifier,
        sandbox,
        sms,
        chat,
        server,
        boss: boss_principal,
        ids: Ids { a, b, boss, ann, entered, customer },
    }
}

impl World {
    async fn drop(self) {
        let instances: Vec<String> = self.sandbox.instances.lock().unwrap().keys().cloned().collect();
        for instance in instances {
            let _ = self.sandbox.cancel(&instance).await;
        }
        self.server.abort();
        let World { backend, store, agents, notifier, .. } = self;
        drop((store, agents, notifier));
        backend.drop_database().await;
    }

    async fn drain(&self) {
        for _ in 0..50 {
            let mut handled = 0;
            let notices = self.notifier.worker_queue();
            for claim in runtime::worker::WorkerQueue::claim(&notices, 20, Duration::from_secs(60)).await.unwrap() {
                self.notifier.handle(claim.message).await.unwrap();
                runtime::worker::WorkerQueue::complete(&notices, &claim.id, &claim.token).await.unwrap();
                handled += 1;
            }
            let requests = self.agents.worker_queue();
            for claim in requests.claim(20, Duration::from_secs(60)).await.unwrap() {
                self.agents.handle(claim.message).await.unwrap();
                requests.complete(&claim.id, &claim.token).await.unwrap();
                handled += 1;
            }
            if handled == 0 {
                return;
            }
        }
        panic!("the queues did not drain");
    }

    async fn due_watch(&self) {
        self.backend
            .execute(
                "UPDATE agent_run_request_queue SET due_at = now() WHERE step = $1 AND state = 'ready'",
                "UPDATE agent_run_request_queue SET due_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-1 second') WHERE step = ?1 AND state = 'ready'",
                &["watch"],
            )
            .await;
    }

    async fn rows(&self, table: &str, filter: Value) -> Vec<Values> {
        rows_of(&self.store, table, filter, None).await
    }

    async fn row(&self, table: &str, id: &str) -> Values {
        self.rows(table, json!({ "id": { "eq": id } })).await.remove(0)
    }

    async fn reply_runs(&self) -> Vec<Values> {
        rows_of(&self.store, "AgentRun", json!({ "trigger": { "eq": "reply" } }), Some("createdAt")).await
    }

    async fn review(&self, task_key: &str) -> BTreeMap<&'static str, i64> {
        {
            let mut client = self.store.client().await.unwrap();
            let tx = client.transaction().await.unwrap();
            self.notifier
                .from_behavior_event(tx.db(), "Task", "schedules", "run", task_key, Some(&json!({})))
                .await
                .unwrap();
            tx.commit().await.unwrap();
        }
        self.drain().await;
        let mut out = BTreeMap::new();
        for (who, id) in [
            ("boss", &self.ids.boss),
            ("ann", &self.ids.ann),
            ("entered", &self.ids.entered),
            ("customer", &self.ids.customer),
        ] {
            let notices = self.rows("Notice", json!({ "recipient": { "eq": id }, "subjectKey": { "eq": task_key } })).await;
            if let Some(notice) = notices.first() {
                out.insert(who, number(notice, "reference"));
            }
        }
        out
    }

    async fn answered(&self, reply_id: &str) {
        self.drain().await;
        let deadline = Instant::now() + Duration::from_secs(20);
        loop {
            if self.reply_runs().await.iter().any(|r| r["input"]["reply"] == json!(reply_id)) {
                break;
            }
            assert!(Instant::now() < deadline, "timed out waiting for reply run");
            tokio::time::sleep(Duration::from_millis(25)).await;
        }
        loop {
            if self.sandbox.all_done() {
                break;
            }
            assert!(Instant::now() < deadline, "timed out waiting for sandbox exit");
            tokio::time::sleep(Duration::from_millis(25)).await;
        }
        self.due_watch().await;
        self.drain().await;
        loop {
            if text(&self.row("Reply", reply_id).await, "outcome") != "interpreting" {
                return;
            }
            assert!(Instant::now() < deadline, "timed out waiting for reply outcome");
            tokio::time::sleep(Duration::from_millis(25)).await;
        }
    }
}

async fn natural_language_reply_runs_and_echoes_with_undo() {
    case("a reply no keyword reads is read by an agent run that acts for its sender, and its action is repeated back with an undo");
    let w = world().await;
    let refs = w.review(&w.ids.a).await;
    let outcome = w
        .notifier
        .reply(ReplyInput::of("sms", PHONE_BOSS, r#"call reply {"verb":"close"}"#))
        .await
        .unwrap();
    assert_eq!(outcome.outcome, "interpreting");
    let reply_id = outcome.reply.clone().unwrap();
    let notice_id = outcome.notice.clone().unwrap();
    let initial = w.row("Reply", &reply_id).await;
    assert_eq!(text(&initial, "channelKind"), "sms");
    assert_eq!(text(&initial, "interpreter"), "agent:reader");
    assert_eq!(text(&initial, "outcome"), "interpreting");
    assert_eq!(number(&initial, "reference"), refs["boss"]);

    w.answered(&reply_id).await;
    let runs = w.reply_runs().await;
    assert_eq!(runs.len(), 1);
    let run = &runs[0];
    assert_eq!(text(run, "trigger"), "reply");
    assert_eq!(text(run, "triggerTable"), "Task");
    assert_eq!(text(run, "triggerKey"), w.ids.a);
    assert_eq!(text(run, "actingForKind"), "user");
    assert_eq!(text(run, "actingFor"), w.ids.boss);
    assert_eq!(text(run, "status"), "done");
    assert_eq!(run["targets"], json!([{ "table": "Task", "key": w.ids.a }]));
    assert_eq!(run["input"]["reply"], json!(reply_id));

    assert_eq!(text(&w.row("Task", &w.ids.a).await, "state"), "closed");
    let notice = w.row("Notice", &notice_id).await;
    assert_eq!(text(&notice, "state"), "done");
    let done = w.row("Reply", &reply_id).await;
    assert_eq!(text(&done, "interpreter"), "agent:reader");
    assert_eq!(text(&done, "verb"), "close");
    assert_eq!(text(&done, "outcome"), "done");
    let want_echo = format!("Closed {}: {}. Reply UNDO {} to undo.", refs["boss"], text(&notice, "title"), refs["boss"]);
    assert!(w.sms.to(PHONE_BOSS).contains(&want_echo), "echoes: {:?}", w.sms.to(PHONE_BOSS));

    let undone = w
        .notifier
        .reply(ReplyInput::of("sms", PHONE_BOSS, format!("undo {}", refs["boss"])))
        .await
        .unwrap();
    assert_eq!((undone.outcome.as_str(), undone.verb.as_deref()), ("done", Some("undo")));
    assert_eq!(text(&w.row("Task", &w.ids.a).await, "state"), "open");
    answer("interpret", json!({
        "initial": [text(&initial, "channelKind"), text(&initial, "interpreter"), text(&initial, "outcome")],
        "run": [text(run, "trigger"), text(run, "triggerTable"), text(run, "actingForKind"), text(run, "status")],
        "done": [text(&done, "interpreter"), text(&done, "verb"), text(&done, "outcome"), text(&notice, "state")],
        "undone": [undone.outcome, undone.verb, text(&w.row("Task", &w.ids.a).await, "state")],
    }));
    w.drop().await;
}

async fn inline_reference_selects_notice_and_ack_works() {
    case("an inline #reference selects its notice when multiple notices wait, and ack works through the reply tool");
    let w = world().await;
    let refs_a = w.review(&w.ids.a).await;
    let refs_b = w.review(&w.ids.b).await;
    let ambig = w
        .notifier
        .reply(ReplyInput::of("sms", PHONE_BOSS, r#"call reply {"verb":"ack"}"#))
        .await
        .unwrap();
    assert_eq!(ambig.outcome, "ambiguous");

    let body = format!(r#"call reply {{"verb":"ack","note":"please handle #{}."}}"#, refs_b["boss"]);
    let outcome = w
        .notifier
        .reply(ReplyInput::of("sms", PHONE_BOSS, body))
        .await
        .unwrap();
    assert_eq!(outcome.outcome, "interpreting");
    let reply_id = outcome.reply.clone().unwrap();
    let notice_id = outcome.notice.clone().unwrap();
    w.answered(&reply_id).await;

    let notice_b = w.row("Notice", &notice_id).await;
    assert_eq!(number(&notice_b, "reference"), refs_b["boss"]);
    assert_eq!(text(&notice_b, "state"), "acknowledged");
    let done = w.row("Reply", &reply_id).await;
    assert_eq!((text(&done, "verb").as_str(), text(&done, "outcome").as_str()), ("ack", "done"));
    let want_echo = format!("Acknowledged {}: {}. Reply UNDO {} to undo.", refs_b["boss"], text(&notice_b, "title"), refs_b["boss"]);
    assert!(w.sms.to(PHONE_BOSS).contains(&want_echo));

    let undone = w
        .notifier
        .reply(ReplyInput::of("sms", PHONE_BOSS, format!("undo {}", refs_b["boss"])))
        .await
        .unwrap();
    assert_eq!((undone.outcome.as_str(), undone.verb.as_deref()), ("done", Some("undo")));
    let after_undo = text(&w.row("Notice", &notice_id).await, "state");
    answer("inline_ref", json!({
        "refs": [refs_a["boss"], refs_b["boss"]],
        "ambiguous": ambig.outcome,
        "ack": [text(&done, "verb"), text(&done, "outcome"), text(&notice_b, "state")],
        "afterUndo": after_undo,
    }));
    w.drop().await;
}

async fn keywords_stay_default_and_entered_or_party_not_interpreted() {
    case("keywords stay the default, and an entered or non-user sender is not interpreted");
    let w = world().await;
    let refs = w.review(&w.ids.a).await;
    let keyword = w
        .notifier
        .reply(ReplyInput::of("sms", PHONE_BOSS, format!("close {}", refs["boss"])))
        .await
        .unwrap();
    assert_eq!((keyword.outcome.as_str(), keyword.verb.as_deref()), ("done", Some("close")));
    let kw_row = w.row("Reply", keyword.reply.as_deref().unwrap()).await;
    assert_eq!(text(&kw_row, "interpreter"), "keyword");

    let entered = w
        .notifier
        .reply(ReplyInput::of("sms", PHONE_ENTERED, "please shut it"))
        .await
        .unwrap();
    assert_eq!(entered.outcome, "refused");
    let entered_row = w.row("Reply", entered.reply.as_deref().unwrap()).await;
    assert_eq!(text(&entered_row, "interpreter"), "keyword");

    let party = w
        .notifier
        .reply(ReplyInput::of("sms", PHONE_CUSTOMER, "please shut it"))
        .await
        .unwrap();
    assert_eq!(party.outcome, "refused");
    let party_row = w.row("Reply", party.reply.as_deref().unwrap()).await;
    assert_eq!(text(&party_row, "interpreter"), "keyword");

    assert!(w.reply_runs().await.is_empty());
    answer("guards", json!({
        "keyword": [keyword.outcome, text(&kw_row, "interpreter")],
        "entered": [entered.outcome, text(&entered_row, "interpreter")],
        "party": [party.outcome, text(&party_row, "interpreter")],
        "runs": 0,
    }));
    w.drop().await;
}

async fn permissions_channel_trust_and_unacted_or_refused_runs() {
    case("the run holds its sender's permissions, respects channel trust, and ends refused when it does not act");
    let w = world().await;
    let refs = w.review(&w.ids.a).await;

    // Ann lacks tasks.write: reply tool refuses and commits refusal on SQLite.
    let ann = w
        .notifier
        .reply(ReplyInput::of("sms", PHONE_ANN, r#"call reply {"verb":"close"}"#))
        .await
        .unwrap();
    let ann_id = ann.reply.clone().unwrap();
    w.answered(&ann_id).await;
    let ann_row = w.row("Reply", &ann_id).await;
    let want_ann = format!("You may not close {}.", refs["ann"]);
    assert_eq!((text(&ann_row, "outcome"), text(&ann_row, "detail")), ("refused".to_owned(), want_ann.clone()));
    assert_eq!(text(&w.row("Task", &w.ids.a).await, "state"), "open");
    assert!(w.sms.to(PHONE_ANN).contains(&want_ann));

    // Boss on low-trust channel (chat has no channel_trust row -> low): refused by channel trust.
    let low_body = format!(r#"call reply {{"verb":"close","note":"for #{}."}}"#, refs["boss"]);
    let low = w
        .notifier
        .reply(ReplyInput::of("chat", CHAT_BOSS, low_body))
        .await
        .unwrap();
    let low_id = low.reply.clone().unwrap();
    w.answered(&low_id).await;
    let low_row = w.row("Reply", &low_id).await;
    let want_low = "A reply by chat may not close: its trust is low. Use the app.";
    assert_eq!((text(&low_row, "outcome"), text(&low_row, "detail")), ("refused".to_owned(), want_low.to_owned()));
    assert!(w.chat.to(CHAT_BOSS).contains(&want_low.to_owned()));

    // Boss's run attempts an out-of-scope write to task b and never calls reply:
    // Agents::finish calls reply_run_ended.
    let wide = w
        .notifier
        .reply(ReplyInput::of("sms", PHONE_BOSS, format!(r#"call note_task {{"key":"{}","details":"moved"}}"#, w.ids.b)))
        .await
        .unwrap();
    let wide_id = wide.reply.clone().unwrap();
    w.answered(&wide_id).await;
    assert_eq!(text(&w.row("Task", &w.ids.b).await, "details"), "a pump in storage");
    let wide_row = w.row("Reply", &wide_id).await;
    assert_eq!((text(&wide_row, "outcome"), text(&wide_row, "detail")), ("refused".to_owned(), "the interpreter did not act on it".to_owned()));
    let want_unacted = format!("Your reply was not acted on ({}). Reply with a word it takes, or use the app.", refs["boss"]);
    assert_eq!(w.sms.to(PHONE_BOSS).last().map(String::as_str), Some(want_unacted.as_str()));

    // Paused interpreter agent: Agents::refuse_run calls reply_run_ended.
    w.agents.pause(&w.boss, Some("reader"), Some("maintenance")).await.unwrap();
    let paused = w
        .notifier
        .reply(ReplyInput::of("sms", PHONE_BOSS, r#"call reply {"verb":"close"}"#))
        .await
        .unwrap();
    let paused_id = paused.reply.clone().unwrap();
    w.drain().await;
    let paused_row = w.row("Reply", &paused_id).await;
    assert_eq!(text(&paused_row, "outcome"), "refused");
    assert!(text(&paused_row, "detail").starts_with("the interpreter's run ended paused"), "detail: {}", text(&paused_row, "detail"));

    answer("refusals", json!({
        "ann": [text(&ann_row, "outcome"), text(&ann_row, "detail")],
        "lowTrust": [text(&low_row, "outcome"), text(&low_row, "detail")],
        "wide": [text(&wide_row, "outcome"), text(&wide_row, "detail"), text(&w.row("Task", &w.ids.b).await, "details")],
        "paused": [text(&paused_row, "outcome"), text(&paused_row, "detail")],
    }));
    w.drop().await;
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn reply_interpreter_end_to_end() {
    scoped(cases()).await;
}

async fn cases() {
    natural_language_reply_runs_and_echoes_with_undo().await;
    inline_reference_selects_notice_and_ack_works().await;
    keywords_stay_default_and_entered_or_party_not_interpreted().await;
    permissions_channel_trust_and_unacted_or_refused_runs().await;
}
