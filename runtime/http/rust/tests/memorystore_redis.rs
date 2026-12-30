//! The Redis memory store (D75) against a real server: the Valkey
//! `SUPERSCHEMATIC_TEST_MEMORY_STORE` names, a `redis://` URL whose host
//! is loopback and whose database is not 0, so a test never touches the
//! keys of a running `stack dev`; unset skips those tests. Each test keys
//! under a store name of its own. A TCP proxy in the test's process stands
//! between the store and the server where a test takes the server away.
//! The sets' test runs the `sets` of the runtimes' shared vectors,
//! `runtime/http/testdata/memorystore_parity.json`, on the server (#1036).
//!
//! The `auth: iam` test runs over TLS when
//! `SUPERSCHEMATIC_TEST_MEMORY_STORE_TLS` names a `rediss://` Valkey whose
//! default user's password is `SUPERSCHEMATIC_TEST_MEMORY_STORE_PASSWORD`,
//! with the PEM of its CA at the path `SUPERSCHEMATIC_TEST_MEMORY_STORE_CA`
//! names, the server and the variables the TypeScript runtime's TLS tests
//! read, against a fake metadata server that gives the password as the
//! token; it skips otherwise.

use std::net::SocketAddr;
use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant, SystemTime};

use axum::http::{HeaderMap, StatusCode};
use axum::routing::get;
use axum::Router;
use superschematic_http_runtime::memorystore::redis::{
    open, open_or_disabled, open_with, RedisOptions, Timings,
};
use superschematic_http_runtime::memorystore::{
    Channel, Key, MemberSet, MemoryStore, MemoryStoreError, Signal, MAX_MESSAGE_BYTES,
};
use superschematic_http_runtime::stackconfig::{MemoryStore as Connection, MemoryStoreAuth};
use tokio::net::{TcpListener, TcpStream};
use tokio::task::JoinHandle;

const STORE_ENV: &str = "SUPERSCHEMATIC_TEST_MEMORY_STORE";
const TLS_ENV: &str = "SUPERSCHEMATIC_TEST_MEMORY_STORE_TLS";
const TLS_CA_ENV: &str = "SUPERSCHEMATIC_TEST_MEMORY_STORE_CA";
const TLS_PASSWORD_ENV: &str = "SUPERSCHEMATIC_TEST_MEMORY_STORE_PASSWORD";

/// The test server's URL, refused unless its host is loopback and its
/// database is not 0; `None` when the variable is unset.
fn server_url() -> Option<String> {
    let url = std::env::var(STORE_ENV)
        .ok()
        .filter(|url| !url.is_empty())?;
    let rest = url
        .strip_prefix("redis://")
        .unwrap_or_else(|| panic!("{STORE_ENV} is no redis:// URL"));
    let (host, db) = rest
        .split_once('/')
        .unwrap_or_else(|| panic!("{STORE_ENV} names no database; name one other than 0"));
    let host = host.rsplit_once(':').map_or(host, |(host, _)| host);
    assert!(
        matches!(host, "127.0.0.1" | "localhost" | "[::1]"),
        "{STORE_ENV} must name a loopback host"
    );
    assert!(
        db.parse::<u32>().is_ok_and(|db| db != 0),
        "{STORE_ENV} must name a database other than 0"
    );
    Some(url)
}

macro_rules! server_or_skip {
    () => {
        match server_url() {
            Some(url) => url,
            None => {
                eprintln!("{STORE_ENV} is unset; skipping");
                return;
            }
        }
    };
}

/// A store name no other test uses.
fn unique(stem: &str) -> String {
    static NEXT: AtomicUsize = AtomicUsize::new(0);
    format!(
        "{stem}-{}-{}",
        std::process::id(),
        NEXT.fetch_add(1, Ordering::Relaxed)
    )
}

fn connection(store: &str, url: &str) -> Connection {
    Connection {
        store: store.to_string(),
        url: url.to_string(),
        auth: MemoryStoreAuth::None,
        ca: None,
        member: None,
    }
}

/// Short timings, so a test of a lost server runs in a second or two.
fn quick() -> Timings {
    Timings {
        dial: Duration::from_millis(300),
        op: Duration::from_millis(300),
        ping: Duration::from_millis(300),
        health_interval: Duration::from_millis(100),
        min_backoff: Duration::from_millis(20),
        max_backoff: Duration::from_millis(100),
        receive_idle: Duration::from_millis(500),
    }
}

/// How long a test waits for what a slow machine takes its time over.
const PATIENCE: Duration = Duration::from_secs(5);

/// A connection of the test's own, which sends no CLIENT command either and
/// gives a server that is slow to answer [`PATIENCE`].
async fn admin(url: &str) -> redis::aio::MultiplexedConnection {
    let info = redis::IntoConnectionInfo::into_connection_info(url).unwrap();
    let settings = info.redis_settings().clone().set_skip_set_lib_name();
    let patient = redis::AsyncConnectionConfig::new()
        .set_connection_timeout(Some(PATIENCE))
        .set_response_timeout(Some(PATIENCE));
    redis::Client::open(info.set_redis_settings(settings))
        .unwrap()
        .get_multiplexed_async_connection_with_config(&patient)
        .await
        .unwrap()
}

/// Waits until `check` holds, for at most [`PATIENCE`].
async fn eventually(what: &str, check: impl Fn() -> bool) {
    let deadline = Instant::now() + PATIENCE;
    while !check() {
        assert!(Instant::now() < deadline, "{what} did not happen in time");
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
}

/// Waits until `store` is up. An open whose server does not answer within
/// the ping's bound returns the store down, and a background task brings it
/// up: on a CI runner the first connections to the server can take a second,
/// so a test waits for the store before it calls on it.
async fn up(store: &impl MemoryStore) {
    eventually("the store coming up", || store.available()).await;
}

#[tokio::test]
async fn a_server_that_is_down_opens_unavailable_and_refuses_at_once() {
    // A port nothing listens on.
    let nowhere = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = nowhere.local_addr().unwrap();
    drop(nowhere);
    let started = Instant::now();
    let store = open(&connection("down", &format!("redis://{address}/1")))
        .await
        .expect("a server that is down is no error");
    assert!(
        started.elapsed() < Duration::from_millis(1500),
        "open waited"
    );
    assert!(!store.available());
    let key = Key::new("k", "k", Duration::from_secs(5));
    let started = Instant::now();
    assert_eq!(
        key.increment(&store).await,
        Err(MemoryStoreError::Unavailable)
    );
    let viewers = MemberSet::new("page-viewers", "page-viewers:p1", Duration::from_secs(5), 8);
    assert_eq!(
        viewers.add(&store, "ada").await,
        Err(MemoryStoreError::Unavailable)
    );
    assert_eq!(
        viewers.remove(&store, "ada").await,
        Err(MemoryStoreError::Unavailable)
    );
    assert_eq!(
        viewers.members(&store).await,
        Err(MemoryStoreError::Unavailable)
    );
    assert!(
        started.elapsed() < Duration::from_millis(50),
        "a call waited"
    );
    store.close().await;
}

#[tokio::test]
async fn a_refused_connection_runs_disabled() {
    let mut refused = connection("shop-cache", "redis://127.0.0.1:1/1");
    refused.ca = Some("-----BEGIN CERTIFICATE-----".to_string());
    assert!(matches!(
        open(&refused).await,
        Err(MemoryStoreError::Config(_))
    ));
    let store = open_or_disabled("shop-cache", "SHOP_CACHE_MEMORY_STORE", Some(&refused)).await;
    assert!(!store.available());
    let store = open_or_disabled("shop-cache", "SHOP_CACHE_MEMORY_STORE", None).await;
    assert_eq!(store.name(), "shop-cache");
    assert!(!store.available());
}

#[tokio::test]
async fn counters_and_claims_expire_and_count_on_the_server() {
    let url = server_or_skip!();
    let name = unique("keys");
    // An open whose server answers within the ping's bound returns the store
    // up; the bound is long here, so a slow server does not pass it.
    let patient = Timings {
        dial: PATIENCE,
        ping: PATIENCE,
        ..Timings::default()
    };
    let store = open_with(
        &connection(&name, &url),
        RedisOptions::new().with_timings(patient),
    )
    .await
    .unwrap();
    assert!(store.available());
    let mut admin = admin(&url).await;

    let counter = Key::new("views", "views:p1", Duration::from_secs(30));
    assert_eq!(counter.count(&store).await, Ok(0));
    assert_eq!(counter.increment(&store).await, Ok(1));
    assert_eq!(counter.increment(&store).await, Ok(2));
    assert_eq!(counter.count(&store).await, Ok(2));
    let ttl: i64 = redis::cmd("PTTL")
        .arg(format!("{name}:views:p1"))
        .query_async(&mut admin)
        .await
        .unwrap();
    assert!(
        ttl > 25_000 && ttl <= 30_000,
        "the counter's TTL is {ttl}ms"
    );

    let claim = Key::new(
        "receipt-sent",
        "receipt-sent:o1",
        Duration::from_millis(300),
    );
    assert_eq!(claim.claim(&store).await, Ok(true));
    assert_eq!(claim.claim(&store).await, Ok(false));
    claim.delete(&store).await.unwrap();
    assert_eq!(claim.claim(&store).await, Ok(true));
    tokio::time::sleep(Duration::from_millis(400)).await;
    assert_eq!(claim.claim(&store).await, Ok(true), "the claim expired");
    store.close().await;
    assert!(!store.available());
    assert_eq!(
        counter.count(&store).await,
        Err(MemoryStoreError::Unavailable)
    );
}

/// The `sets` of the runtimes' shared vectors.
#[derive(serde::Deserialize)]
#[serde(rename_all = "camelCase")]
struct SetVector {
    name: String,
    ttl_ms: u64,
    max_members: usize,
    steps: Vec<SetStep>,
}

#[derive(serde::Deserialize)]
#[serde(rename_all = "camelCase")]
struct SetStep {
    at_ms: u64,
    op: String,
    member: Option<String>,
    max_members: Option<usize>,
    #[serde(default)]
    refused: bool,
    want: Option<Vec<String>>,
}

fn set_vectors() -> Vec<SetVector> {
    #[derive(serde::Deserialize)]
    struct File {
        sets: Vec<SetVector>,
    }
    let path = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../testdata/memorystore_parity.json");
    let data = std::fs::read_to_string(&path)
        .unwrap_or_else(|err| panic!("read {}: {err}", path.display()));
    let file: File = serde_json::from_str(&data).unwrap();
    assert!(!file.sets.is_empty());
    file.sets
}

/// How often the server has run the commands `names` holds, their
/// subcommands' (`cmdstat_script|load`) among them.
async fn command_calls(admin: &mut redis::aio::MultiplexedConnection, names: &[&str]) -> u64 {
    let stats: String = redis::cmd("INFO")
        .arg("commandstats")
        .query_async(admin)
        .await
        .unwrap();
    stats
        .lines()
        .filter_map(|line| line.trim().strip_prefix("cmdstat_")?.split_once(":calls="))
        .filter(|(command, _)| names.contains(&command.split('|').next().unwrap_or_default()))
        .filter_map(|(_, rest)| rest.split(',').next()?.parse::<u64>().ok())
        .sum()
}

/// The commands that run a script or a function on the server.
const SCRIPTED: &[&str] = &[
    "eval",
    "evalsha",
    "eval_ro",
    "evalsha_ro",
    "fcall",
    "fcall_ro",
    "function",
    "script",
];

#[tokio::test]
async fn a_set_answers_the_shared_vectors_on_the_server() {
    let url = server_or_skip!();
    let name = unique("sets");
    let now = Arc::new(AtomicU64::new(0));
    let clock = Arc::clone(&now);
    let store = open_with(
        &connection(&name, &url),
        RedisOptions::new().with_clock(move || {
            SystemTime::UNIX_EPOCH + Duration::from_millis(clock.load(Ordering::SeqCst))
        }),
    )
    .await
    .unwrap();
    up(&store).await;
    let mut admin = admin(&url).await;
    for (n, v) in set_vectors().iter().enumerate() {
        let key = format!("page-viewers:v{n}");
        let ttl = Duration::from_millis(v.ttl_ms);
        let set = MemberSet::new("page-viewers", key.clone(), ttl, v.max_members);
        for (i, step) in v.steps.iter().enumerate() {
            now.store(step.at_ms, Ordering::SeqCst);
            let at = format!("{}: step {i}, {}", v.name, step.op);
            match step.op.as_str() {
                "add" | "remove" => {
                    let member = step.member.as_deref().expect(&at);
                    let result = if step.op == "add" {
                        set.add(&store, member).await
                    } else {
                        set.remove(&store, member).await
                    };
                    if step.refused {
                        assert!(
                            matches!(result, Err(MemoryStoreError::Name(_))),
                            "{at}: {result:?}"
                        );
                    } else {
                        assert_eq!(result, Ok(()), "{at}");
                    }
                    // The server never holds more than maxMembers,
                    // whatever a read asks for.
                    let held: usize = redis::cmd("ZCARD")
                        .arg(format!("{name}:{key}"))
                        .query_async(&mut admin)
                        .await
                        .unwrap();
                    assert!(held <= v.max_members, "{at}: the server holds {held}");
                }
                "delete" => assert_eq!(set.delete(&store).await, Ok(()), "{at}"),
                "members" => {
                    let max_members = step.max_members.unwrap_or(v.max_members);
                    let reader = MemberSet::new("page-viewers", key.clone(), ttl, max_members);
                    let want = step.want.as_ref().expect(&at);
                    assert_eq!(reader.members(&store).await.as_ref(), Ok(want), "{at}");
                }
                other => panic!("{at}: an op this runtime does not run: {other}"),
            }
        }
        set.delete(&store).await.unwrap();
    }
    store.close().await;
}

#[tokio::test]
async fn a_set_is_one_sorted_set_that_expires_with_its_last_member() {
    let url = server_or_skip!();
    let name = unique("set");
    let mut admin = admin(&url).await;
    let before = command_calls(&mut admin, SCRIPTED).await;
    let store = open(&connection(&name, &url)).await.unwrap();
    up(&store).await;
    let full = format!("{name}:page-viewers:p1");
    let millis = |at: SystemTime| {
        i64::try_from(
            at.duration_since(SystemTime::UNIX_EPOCH)
                .unwrap()
                .as_millis(),
        )
        .unwrap()
    };

    let viewers = MemberSet::new(
        "page-viewers",
        "page-viewers:p1",
        Duration::from_secs(60),
        3,
    );
    let started = millis(SystemTime::now());
    viewers.add(&store, "ada").await.unwrap();
    let kind: String = redis::cmd("TYPE")
        .arg(&full)
        .query_async(&mut admin)
        .await
        .unwrap();
    assert_eq!(kind, "zset");
    let score: i64 = redis::cmd("ZSCORE")
        .arg(&full)
        .arg("ada")
        .query_async(&mut admin)
        .await
        .unwrap();
    assert!(
        score >= started + 60_000 && score <= millis(SystemTime::now()) + 60_000,
        "the member's score is {score}, not its expiry in Unix milliseconds"
    );
    let ttl: i64 = redis::cmd("PTTL")
        .arg(&full)
        .query_async(&mut admin)
        .await
        .unwrap();
    assert!(ttl > 55_000 && ttl <= 60_000, "the set's TTL is {ttl}ms");

    // A member whose score has passed is no member, and the next add
    // drops it.
    let _: i64 = redis::cmd("ZADD")
        .arg(&full)
        .arg(started - 1)
        .arg("gone")
        .query_async(&mut admin)
        .await
        .unwrap();
    assert_eq!(viewers.members(&store).await.unwrap(), ["ada"]);
    viewers.add(&store, "bob").await.unwrap();
    let gone: Option<i64> = redis::cmd("ZSCORE")
        .arg(&full)
        .arg("gone")
        .query_async(&mut admin)
        .await
        .unwrap();
    assert_eq!(gone, None, "an add left the expired member");
    viewers.remove(&store, "bob").await.unwrap();
    assert_eq!(viewers.members(&store).await.unwrap(), ["ada"]);

    // A short TTL: the member goes by the clock, and the key with it. A
    // second, so a slow machine still reads the member before it goes.
    let brief = MemberSet::new(
        "page-viewers",
        "page-viewers:brief",
        Duration::from_secs(1),
        3,
    );
    brief.add(&store, "cy").await.unwrap();
    assert_eq!(brief.members(&store).await.unwrap(), ["cy"]);
    tokio::time::sleep(Duration::from_millis(1200)).await;
    assert!(brief.members(&store).await.unwrap().is_empty());
    let left: i64 = redis::cmd("EXISTS")
        .arg(format!("{name}:page-viewers:brief"))
        .query_async(&mut admin)
        .await
        .unwrap();
    assert_eq!(left, 0, "the server kept a set with no live member");

    viewers.delete(&store).await.unwrap();
    let left: i64 = redis::cmd("EXISTS")
        .arg(&full)
        .query_async(&mut admin)
        .await
        .unwrap();
    assert_eq!(left, 0, "delete left the set");
    assert_eq!(
        command_calls(&mut admin, SCRIPTED).await,
        before,
        "the server ran a script for the set"
    );
    assert!(
        command_calls(&mut admin, &["zadd"]).await > 0,
        "the server counted no ZADD: the command statistics were not read"
    );
    store.close().await;
    assert_eq!(
        viewers.members(&store).await,
        Err(MemoryStoreError::Unavailable)
    );
}

#[tokio::test]
async fn a_message_reaches_each_subscription_until_it_stops() {
    let url = server_or_skip!();
    let name = unique("channels");
    let publisher = open(&connection(&name, &url)).await.unwrap();
    let subscriber = open(&connection(&name, &url)).await.unwrap();
    up(&publisher).await;
    let samples: Channel<Vec<u32>> = Channel::new("samples", "samples:p1");
    let got = Arc::new(Mutex::new(Vec::new()));
    let seen = Arc::clone(&got);
    let subscription = samples
        .subscribe(&subscriber, move |m| seen.lock().unwrap().push(m))
        .await
        .unwrap();
    let waits = Arc::new(AtomicUsize::new(0));
    let woken = Arc::clone(&waits);
    let signal = Channel::signal("stock-changed", "stock-changed:p1");
    let _signal = signal
        .subscribe(&subscriber, move |Signal| {
            woken.fetch_add(1, Ordering::SeqCst);
        })
        .await
        .unwrap();

    // The subscriber connection subscribes in the background.
    let deadline = Instant::now() + Duration::from_secs(5);
    while got.lock().unwrap().is_empty() {
        assert!(Instant::now() < deadline, "no message arrived");
        samples.publish(&publisher, &vec![1, 2]).await.unwrap();
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    signal.publish(&publisher, &Signal).await.unwrap();
    eventually("the signal", || waits.load(Ordering::SeqCst) >= 1).await;

    // A message over 64 KiB is refused before it is sent.
    let big = Channel::<String>::new("samples", "samples:p1");
    assert!(matches!(
        big.publish(&publisher, &"x".repeat(MAX_MESSAGE_BYTES))
            .await,
        Err(MemoryStoreError::TooLarge(_))
    ));

    subscription.unsubscribe();
    let before = got.lock().unwrap().len();
    tokio::time::sleep(Duration::from_millis(100)).await;
    samples.publish(&publisher, &vec![9]).await.unwrap();
    tokio::time::sleep(Duration::from_millis(200)).await;
    assert_eq!(
        got.lock().unwrap().len(),
        before,
        "a stopped subscription heard"
    );
    assert!(got.lock().unwrap().iter().all(|m| m == &vec![1, 2]));
    publisher.close().await;
    subscriber.close().await;
}

/// The calls of each CLIENT subcommand the server has run.
async fn client_calls(admin: &mut redis::aio::MultiplexedConnection) -> Vec<String> {
    let stats: String = redis::cmd("INFO")
        .arg("commandstats")
        .query_async(admin)
        .await
        .unwrap();
    stats
        .lines()
        .filter(|line| line.starts_with("cmdstat_client"))
        .map(str::to_string)
        .collect()
}

#[tokio::test]
async fn no_connection_sends_a_client_command() {
    let url = server_or_skip!();
    let mut admin = admin(&url).await;
    let before = client_calls(&mut admin).await;
    let store = open(&connection(&unique("client"), &url)).await.unwrap();
    up(&store).await;
    let key = Key::new("k", "k", Duration::from_secs(5));
    key.increment(&store).await.unwrap();
    let _subscription = Channel::signal("c", "c")
        .subscribe(&store, |_| {})
        .await
        .unwrap();
    tokio::time::sleep(Duration::from_millis(300)).await;
    assert_eq!(client_calls(&mut admin).await, before);
    store.close().await;
}

/// A TCP proxy to `upstream` on a port of its own, which a test stops, so
/// every connection through it drops, and starts again on the same port.
struct Proxy {
    address: SocketAddr,
    upstream: SocketAddr,
    tasks: Arc<Mutex<Vec<JoinHandle<()>>>>,
}

impl Proxy {
    async fn new(upstream: &str) -> Self {
        let upstream = tokio::net::lookup_host(upstream)
            .await
            .unwrap()
            .next()
            .unwrap();
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let proxy = Self {
            address: listener.local_addr().unwrap(),
            upstream,
            tasks: Arc::default(),
        };
        proxy.serve(listener);
        proxy
    }

    fn serve(&self, listener: TcpListener) {
        let (upstream, tasks) = (self.upstream, Arc::clone(&self.tasks));
        let accept = tokio::spawn(async move {
            while let Ok((mut client, _)) = listener.accept().await {
                let pipe = tokio::spawn(async move {
                    if let Ok(mut server) = TcpStream::connect(upstream).await {
                        let _ = tokio::io::copy_bidirectional(&mut client, &mut server).await;
                    }
                });
                tasks.lock().unwrap().push(pipe);
            }
        });
        self.tasks.lock().unwrap().push(accept);
    }

    fn stop(&self) {
        for task in self.tasks.lock().unwrap().drain(..) {
            task.abort();
        }
    }

    async fn start(&self) {
        let listener = loop {
            match TcpListener::bind(self.address).await {
                Ok(listener) => break listener,
                Err(_) => tokio::time::sleep(Duration::from_millis(20)).await,
            }
        };
        self.serve(listener);
    }
}

#[tokio::test]
async fn a_lost_server_is_unavailable_until_it_returns_and_subscriptions_come_back() {
    let url = server_or_skip!();
    let rest = url.strip_prefix("redis://").unwrap();
    let (host, db) = rest.split_once('/').unwrap();
    let proxy = Proxy::new(host).await;
    let name = unique("lost");
    let store = open_with(
        &connection(&name, &format!("redis://{}/{db}", proxy.address)),
        RedisOptions::new().with_timings(quick()),
    )
    .await
    .unwrap();
    let publisher = open(&connection(&name, &url)).await.unwrap();
    up(&store).await;
    up(&publisher).await;
    let heard = Arc::new(AtomicUsize::new(0));
    let counted = Arc::clone(&heard);
    let channel = Channel::signal("wake", "wake:1");
    let _subscription = channel
        .subscribe(&store, move |Signal| {
            counted.fetch_add(1, Ordering::SeqCst);
        })
        .await
        .unwrap();
    let deadline = Instant::now() + Duration::from_secs(5);
    while heard.load(Ordering::SeqCst) == 0 {
        assert!(Instant::now() < deadline, "the subscription heard nothing");
        channel.publish(&publisher, &Signal).await.unwrap();
        tokio::time::sleep(Duration::from_millis(50)).await;
    }

    proxy.stop();
    let key = Key::new("k", "k", Duration::from_secs(5));
    // A call on the lost connection fails, once retried, and marks the
    // store down; the health ping does too.
    let _ = key.increment(&store).await;
    eventually("the store going down", || !store.available()).await;
    let started = Instant::now();
    assert_eq!(
        key.increment(&store).await,
        Err(MemoryStoreError::Unavailable)
    );
    assert!(started.elapsed() < Duration::from_millis(50));

    proxy.start().await;
    eventually("the store coming back", || store.available()).await;
    assert!(key.increment(&store).await.is_ok());
    let before = heard.load(Ordering::SeqCst);
    let deadline = Instant::now() + Duration::from_secs(5);
    while heard.load(Ordering::SeqCst) == before {
        assert!(
            Instant::now() < deadline,
            "the subscription did not come back"
        );
        channel.publish(&publisher, &Signal).await.unwrap();
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    proxy.stop();
    store.close().await;
    publisher.close().await;
}

/// A fake metadata server, which gives `token` to a request that carries
/// `Metadata-Flavor: Google`, and counts the requests.
async fn metadata_server(token: &str) -> (String, Arc<AtomicUsize>) {
    let asked = Arc::new(AtomicUsize::new(0));
    let counted = Arc::clone(&asked);
    let body =
        serde_json::json!({"access_token": token, "expires_in": 3599, "token_type": "Bearer"})
            .to_string();
    let app = Router::new().route(
        "/computeMetadata/v1/instance/service-accounts/default/token",
        get(move |headers: HeaderMap| {
            let counted = Arc::clone(&counted);
            let body = body.clone();
            async move {
                if headers.get("metadata-flavor").and_then(|v| v.to_str().ok()) != Some("Google") {
                    return (StatusCode::FORBIDDEN, String::new());
                }
                counted.fetch_add(1, Ordering::SeqCst);
                (StatusCode::OK, body)
            }
        }),
    );
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap().to_string();
    tokio::spawn(async move { axum::serve(listener, app).await.unwrap() });
    (address, asked)
}

#[tokio::test]
async fn iam_sends_the_metadata_servers_token_over_tls() {
    let Some(url) = std::env::var(TLS_ENV).ok().filter(|url| !url.is_empty()) else {
        eprintln!("{TLS_ENV} is unset; skipping");
        return;
    };
    let ca = std::fs::read_to_string(std::env::var(TLS_CA_ENV).expect("the CA's path")).unwrap();
    let password = std::env::var(TLS_PASSWORD_ENV).expect("the server's password");
    let (metadata, asked) = metadata_server(&password).await;
    let mut tls = connection(&unique("iam"), &url);
    tls.auth = MemoryStoreAuth::Iam;
    tls.ca = Some(ca);
    let store = open_with(&tls, RedisOptions::new().with_metadata_host(&metadata))
        .await
        .unwrap();
    eventually("the server taking the token over TLS", || store.available()).await;
    assert!(asked.load(Ordering::SeqCst) >= 1);
    let key = Key::new("k", "k", Duration::from_secs(5));
    assert_eq!(key.increment(&store).await, Ok(1));
    let _subscription = Channel::signal("c", "c")
        .subscribe(&store, |_| {})
        .await
        .unwrap();
    store.close().await;

    // A bundle whose first certificate is another CA's still holds the
    // server's: every certificate of it is read.
    let mut bundle = tls.clone();
    bundle.ca = Some(format!(
        "{}\n{}",
        include_str!("testdata/memorystore/other-ca.pem"),
        tls.ca.as_deref().unwrap_or_default()
    ));
    let store = open_with(&bundle, RedisOptions::new().with_metadata_host(&metadata))
        .await
        .unwrap();
    eventually("the bundle's second CA being trusted", || store.available()).await;
    store.close().await;

    // A wrong CA is no server the store trusts.
    let mut wrong = tls.clone();
    wrong.ca = Some(include_str!("testdata/memorystore/other-ca.pem").to_string());
    let store = open_with(&wrong, RedisOptions::new().with_metadata_host(&metadata))
        .await
        .unwrap();
    assert!(!store.available());
    store.close().await;
}

#[cfg(feature = "otel")]
mod metrics_tests {
    use super::*;
    use opentelemetry::KeyValue;
    use opentelemetry_sdk::error::OTelSdkResult;
    use opentelemetry_sdk::metrics::data::{AggregatedMetrics, MetricData, ResourceMetrics};
    use opentelemetry_sdk::metrics::exporter::PushMetricExporter;
    use opentelemetry_sdk::metrics::{PeriodicReader, SdkMeterProvider, Temporality};
    use std::collections::HashMap;
    use superschematic_http_runtime::memorystore::{
        ATTR_DECLARATION, ATTR_OP, ATTR_OUTCOME, ATTR_STORE, METRIC_CONNECTION_UP,
        METRIC_DECODE_FAILURE, METRIC_KEY, METRIC_PUBLISH, METRIC_RECEIVE, OP_CLAIM, OP_COUNT,
        OP_DELETE, OP_INCREMENT, OUTCOME_ERROR, OUTCOME_OK, OUTCOME_TOO_LARGE, OUTCOME_UNAVAILABLE,
    };
    use tokio::io::{AsyncReadExt as _, AsyncWriteExt as _};
    use tokio::sync::mpsc;

    #[derive(Clone, Debug)]
    struct CapturedMetric {
        name: String,
        unit: String,
        is_gauge: bool,
        points: Vec<(u64, Vec<(String, String)>)>,
    }

    #[derive(Clone, Default)]
    struct CaptureExporter(Arc<Mutex<Vec<CapturedMetric>>>);

    fn attrs_of<'a>(attrs: impl Iterator<Item = &'a KeyValue>) -> Vec<(String, String)> {
        attrs
            .map(|kv| (kv.key.as_str().to_string(), kv.value.as_str().into_owned()))
            .collect()
    }

    impl PushMetricExporter for CaptureExporter {
        async fn export(&self, metrics: &ResourceMetrics) -> OTelSdkResult {
            let mut out = Vec::new();
            for sm in metrics.scope_metrics() {
                for metric in sm.metrics() {
                    let (is_gauge, points) = match metric.data() {
                        AggregatedMetrics::U64(MetricData::Sum(sum)) => (
                            false,
                            sum.data_points()
                                .map(|p| (p.value(), attrs_of(p.attributes())))
                                .collect(),
                        ),
                        AggregatedMetrics::U64(MetricData::Gauge(gauge)) => (
                            true,
                            gauge
                                .data_points()
                                .map(|p| (p.value(), attrs_of(p.attributes())))
                                .collect(),
                        ),
                        _ => continue,
                    };
                    out.push(CapturedMetric {
                        name: metric.name().to_string(),
                        unit: metric.unit().to_string(),
                        is_gauge,
                        points,
                    });
                }
            }
            *self.0.lock().unwrap() = out;
            Ok(())
        }

        fn force_flush(&self) -> OTelSdkResult {
            Ok(())
        }

        fn shutdown_with_timeout(&self, _timeout: Duration) -> OTelSdkResult {
            Ok(())
        }

        fn temporality(&self) -> Temporality {
            Temporality::Cumulative
        }
    }

    struct MetricHarness {
        provider: SdkMeterProvider,
        exporter: CaptureExporter,
    }

    impl MetricHarness {
        fn new() -> Self {
            let exporter = CaptureExporter::default();
            let reader = PeriodicReader::builder(exporter.clone())
                .with_interval(Duration::from_secs(3600))
                .build();
            let provider = SdkMeterProvider::builder().with_reader(reader).build();
            Self { provider, exporter }
        }

        fn collect(&self) -> Vec<CapturedMetric> {
            self.exporter.0.lock().unwrap().clear();
            self.provider.force_flush().unwrap();
            self.exporter.0.lock().unwrap().clone()
        }

        fn unit(&self, name: &str) -> Option<String> {
            self.collect()
                .into_iter()
                .find(|m| m.name == name)
                .map(|m| m.unit)
        }

        fn counter_sum(
            &self,
            name: &str,
            store: &str,
            declaration: &str,
            op: Option<&str>,
            outcome: Option<&str>,
        ) -> u64 {
            self.collect()
                .into_iter()
                .filter(|m| !m.is_gauge && m.name == name)
                .flat_map(|m| m.points)
                .filter(|(_, attrs)| {
                    has_attr(attrs, ATTR_STORE, store)
                        && has_attr(attrs, ATTR_DECLARATION, declaration)
                        && op.is_none_or(|want| has_attr(attrs, ATTR_OP, want))
                        && outcome.is_none_or(|want| has_attr(attrs, ATTR_OUTCOME, want))
                })
                .map(|(value, _)| value)
                .sum()
        }

        fn connection_up(&self, store: &str) -> Option<u64> {
            self.collect()
                .into_iter()
                .filter(|m| m.is_gauge && m.name == METRIC_CONNECTION_UP)
                .flat_map(|m| m.points)
                .find(|(_, attrs)| has_attr(attrs, ATTR_STORE, store))
                .map(|(value, _)| value)
        }

        fn assert_no_part(&self, part: &str) {
            for metric in self.collect() {
                for (_, attrs) in metric.points {
                    for (key, value) in attrs {
                        assert!(
                            !value.contains(part),
                            "metric {} attribute {key} holds part {part:?}: {value:?}",
                            metric.name
                        );
                    }
                }
            }
        }
    }

    impl Drop for MetricHarness {
        fn drop(&mut self) {
            let _ = self.provider.shutdown();
        }
    }

    fn has_attr(attrs: &[(String, String)], key: &str, value: &str) -> bool {
        attrs.iter().any(|(k, v)| k == key && v == value)
    }

    type Subscribers = Arc<Mutex<HashMap<String, Vec<mpsc::UnboundedSender<Vec<u8>>>>>>;

    struct FakeRespServer {
        address: SocketAddr,
        subscribers: Subscribers,
        tasks: Arc<Mutex<Vec<JoinHandle<()>>>>,
    }

    impl FakeRespServer {
        async fn start() -> Self {
            let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
            let address = listener.local_addr().unwrap();
            let subscribers: Subscribers = Arc::default();
            let tasks: Arc<Mutex<Vec<JoinHandle<()>>>> = Arc::default();
            let accept_subs = Arc::clone(&subscribers);
            let accept_tasks = Arc::clone(&tasks);
            let accept = tokio::spawn(async move {
                while let Ok((socket, _)) = listener.accept().await {
                    let subs = Arc::clone(&accept_subs);
                    let handle = tokio::spawn(serve_resp_client(socket, subs));
                    accept_tasks.lock().unwrap().push(handle);
                }
            });
            tasks.lock().unwrap().push(accept);
            Self {
                address,
                subscribers,
                tasks,
            }
        }

        fn is_subscribed(&self, channel: &str) -> bool {
            self.subscribers
                .lock()
                .unwrap()
                .get(channel)
                .is_some_and(|list| !list.is_empty())
        }

        fn stop(&self) {
            for task in self.tasks.lock().unwrap().drain(..) {
                task.abort();
            }
            self.subscribers.lock().unwrap().clear();
        }
    }

    impl Drop for FakeRespServer {
        fn drop(&mut self) {
            self.stop();
        }
    }

    fn resp_bulk(s: &[u8]) -> Vec<u8> {
        let mut out = format!("${}\r\n", s.len()).into_bytes();
        out.extend_from_slice(s);
        out.extend_from_slice(b"\r\n");
        out
    }

    fn find_crlf(buf: &[u8], start: usize) -> Option<usize> {
        buf[start..]
            .windows(2)
            .position(|w| w == b"\r\n")
            .map(|p| start + p)
    }

    fn parse_resp_command(buf: &[u8]) -> Option<(Vec<Vec<u8>>, usize)> {
        if *buf.first()? != b'*' {
            return None;
        }
        let header_end = find_crlf(buf, 0)?;
        let count: usize = std::str::from_utf8(&buf[1..header_end])
            .ok()?
            .parse()
            .ok()?;
        let mut pos = header_end + 2;
        let mut args = Vec::with_capacity(count);
        for _ in 0..count {
            if *buf.get(pos)? != b'$' {
                return None;
            }
            let len_end = find_crlf(buf, pos)?;
            let len: usize = std::str::from_utf8(&buf[pos + 1..len_end])
                .ok()?
                .parse()
                .ok()?;
            let start = len_end + 2;
            let end = start + len;
            if buf.len() < end + 2 {
                return None;
            }
            args.push(buf[start..end].to_vec());
            pos = end + 2;
        }
        Some((args, pos))
    }

    fn handle_resp_command(
        args: &[Vec<u8>],
        in_multi: &mut bool,
        tx: &mpsc::UnboundedSender<Vec<u8>>,
        subscribers: &Subscribers,
    ) -> Vec<u8> {
        let cmd = String::from_utf8_lossy(args.first().map_or(&[][..], Vec::as_slice))
            .to_ascii_uppercase();
        if cmd == "MULTI" {
            *in_multi = true;
            return b"+OK\r\n".to_vec();
        }
        if cmd == "EXEC" {
            *in_multi = false;
            return b"*2\r\n:1\r\n:1\r\n".to_vec();
        }
        if *in_multi {
            return b"+QUEUED\r\n".to_vec();
        }
        match cmd.as_str() {
            "PING" => b"+PONG\r\n".to_vec(),
            "GET" => {
                let key = String::from_utf8_lossy(args.get(1).map_or(&[][..], Vec::as_slice));
                if key.contains(":oom:") {
                    b"-ERR OOM command not allowed\r\n".to_vec()
                } else {
                    b"$1\r\n1\r\n".to_vec()
                }
            }
            "SET" => b"$-1\r\n".to_vec(),
            "DEL" => b":1\r\n".to_vec(),
            "SUBSCRIBE" => handle_subscribe(&args[1..], tx, subscribers),
            "UNSUBSCRIBE" => handle_unsubscribe(&args[1..], subscribers),
            "PUBLISH" => handle_publish(args, subscribers),
            _ => b"+OK\r\n".to_vec(),
        }
    }

    fn handle_subscribe(
        channels: &[Vec<u8>],
        tx: &mpsc::UnboundedSender<Vec<u8>>,
        subscribers: &Subscribers,
    ) -> Vec<u8> {
        let mut out = Vec::new();
        let mut map = subscribers.lock().unwrap();
        for ch_bytes in channels {
            let ch = String::from_utf8_lossy(ch_bytes).into_owned();
            let list = map.entry(ch).or_default();
            list.push(tx.clone());
            out.extend_from_slice(b"*3\r\n");
            out.extend_from_slice(&resp_bulk(b"subscribe"));
            out.extend_from_slice(&resp_bulk(ch_bytes));
            out.extend_from_slice(format!(":{}\r\n", list.len()).as_bytes());
        }
        out
    }

    fn handle_unsubscribe(channels: &[Vec<u8>], subscribers: &Subscribers) -> Vec<u8> {
        let mut out = Vec::new();
        let mut map = subscribers.lock().unwrap();
        for ch_bytes in channels {
            let ch = String::from_utf8_lossy(ch_bytes).into_owned();
            map.remove(&ch);
            out.extend_from_slice(b"*3\r\n");
            out.extend_from_slice(&resp_bulk(b"unsubscribe"));
            out.extend_from_slice(&resp_bulk(ch_bytes));
            out.extend_from_slice(b":0\r\n");
        }
        out
    }

    fn handle_publish(args: &[Vec<u8>], subscribers: &Subscribers) -> Vec<u8> {
        let ch_bytes = args.get(1).map_or(&[][..], Vec::as_slice);
        let payload = args.get(2).map_or(&[][..], Vec::as_slice);
        let ch = String::from_utf8_lossy(ch_bytes);
        if ch.contains(":oom-ch:") {
            return b"-ERR OOM command not allowed\r\n".to_vec();
        }
        let mut frame = b"*3\r\n".to_vec();
        frame.extend_from_slice(&resp_bulk(b"message"));
        frame.extend_from_slice(&resp_bulk(ch_bytes));
        frame.extend_from_slice(&resp_bulk(payload));
        let mut count = 0usize;
        if let Some(list) = subscribers.lock().unwrap().get(ch.as_ref()) {
            for sub in list {
                if sub.send(frame.clone()).is_ok() {
                    count += 1;
                }
            }
        }
        format!(":{count}\r\n").into_bytes()
    }

    async fn serve_resp_client(socket: TcpStream, subscribers: Subscribers) {
        let (mut reader, mut writer) = socket.into_split();
        let (tx, mut rx) = mpsc::unbounded_channel::<Vec<u8>>();
        let writer_task = tokio::spawn(async move {
            while let Some(bytes) = rx.recv().await {
                if writer.write_all(&bytes).await.is_err() {
                    break;
                }
            }
        });
        let mut pending = Vec::new();
        let mut chunk = [0u8; 4096];
        let mut in_multi = false;
        while let Ok(n) = reader.read(&mut chunk).await {
            if n == 0 {
                break;
            }
            pending.extend_from_slice(&chunk[..n]);
            while let Some((args, consumed)) = parse_resp_command(&pending) {
                pending.drain(..consumed);
                let reply = handle_resp_command(&args, &mut in_multi, &tx, &subscribers);
                if tx.send(reply).is_err() {
                    break;
                }
            }
        }
        writer_task.abort();
    }

    #[tokio::test]
    async fn metrics_recorded_on_down_server_and_gauge_stops_on_close() {
        let nowhere = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = nowhere.local_addr().unwrap();
        drop(nowhere);

        let harness = MetricHarness::new();
        let mut conn = connection("shop-cache", &format!("redis://{address}/1"));
        conn.member = Some("pr-7".to_string());
        let store = open_with(
            &conn,
            RedisOptions::new()
                .with_timings(quick())
                .with_meter_provider(harness.provider.clone()),
        )
        .await
        .unwrap();

        assert_eq!(harness.connection_up("shop-cache@pr-7"), Some(0));
        let views = Key::new("views", "views:secret-part", Duration::from_secs(60));
        let ch = Channel::signal("stock-changed", "stock-changed:secret-part");
        assert_eq!(
            views.increment(&store).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            views.count(&store).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            views.claim(&store).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            views.delete(&store).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            ch.publish(&store, &Signal).await,
            Err(MemoryStoreError::Unavailable)
        );

        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache@pr-7",
                "views",
                Some(OP_INCREMENT),
                Some(OUTCOME_UNAVAILABLE)
            ),
            1
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache@pr-7",
                "views",
                Some(OP_COUNT),
                Some(OUTCOME_UNAVAILABLE)
            ),
            1
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache@pr-7",
                "views",
                Some(OP_CLAIM),
                Some(OUTCOME_UNAVAILABLE)
            ),
            1
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache@pr-7",
                "views",
                Some(OP_DELETE),
                Some(OUTCOME_UNAVAILABLE)
            ),
            1
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_PUBLISH,
                "shop-cache@pr-7",
                "stock-changed",
                None,
                Some(OUTCOME_UNAVAILABLE)
            ),
            1
        );
        harness.assert_no_part("secret-part");

        store.close().await;
        assert_eq!(harness.connection_up("shop-cache@pr-7"), None);
    }

    #[tokio::test]
    async fn metrics_recorded_against_resp_server() {
        let server = FakeRespServer::start().await;
        let harness = MetricHarness::new();
        let mut conn = connection("shop-cache", &format!("redis://{}/0", server.address));
        conn.member = Some("pr-12".to_string());
        let store = open_with(
            &conn,
            RedisOptions::new()
                .with_timings(quick())
                .with_meter_provider(harness.provider.clone()),
        )
        .await
        .unwrap();
        up(&store).await;
        assert_eq!(harness.connection_up("shop-cache@pr-12"), Some(1));

        let views = Key::new("views", "views:secret-p1", Duration::from_secs(60));
        assert_eq!(views.increment(&store).await, Ok(1));
        assert_eq!(views.count(&store).await, Ok(1));
        assert_eq!(views.claim(&store).await, Ok(true));
        views.delete(&store).await.unwrap();

        // Server error replies map to outcome=error and keep the store up.
        let oom_key = Key::new("oom", "oom:secret-p1", Duration::from_secs(60));
        assert!(matches!(
            oom_key.count(&store).await,
            Err(MemoryStoreError::Failed(_))
        ));
        let oom_ch = Channel::signal("oom-ch", "oom-ch:secret-p1");
        assert!(matches!(
            oom_ch.publish(&store, &Signal).await,
            Err(MemoryStoreError::Failed(_))
        ));
        assert!(store.available());

        // Over 64 KiB maps to outcome=too_large.
        let big: Channel<String> = Channel::new("samples", "samples:secret-p1");
        assert!(matches!(
            big.publish(&store, &"x".repeat(MAX_MESSAGE_BYTES)).await,
            Err(MemoryStoreError::TooLarge(_))
        ));

        // Two typed subscribers on one channel: receive counts once per message,
        // decode_failure counts once per handler dropping an undecodable message.
        let samples: Channel<Vec<u32>> = Channel::new("samples", "samples:secret-p1");
        let got = Arc::new(Mutex::new(Vec::new()));
        let seen_a = Arc::clone(&got);
        let sub_a = samples
            .subscribe(&store, move |m| seen_a.lock().unwrap().push(("a", m)))
            .await
            .unwrap();
        let seen_b = Arc::clone(&got);
        let sub_b = samples
            .subscribe(&store, move |m| seen_b.lock().unwrap().push(("b", m)))
            .await
            .unwrap();
        eventually("subscriber registered", || {
            server.is_subscribed("shop-cache@pr-12:samples:secret-p1")
        })
        .await;

        samples.publish(&store, &vec![4]).await.unwrap();
        store
            .publish(samples.reference(), b"\"not a list\"")
            .await
            .unwrap();
        eventually("both handlers received valid message", || {
            got.lock().unwrap().len() == 2
        })
        .await;
        eventually("both handlers recorded decode failure", || {
            harness.counter_sum(
                METRIC_DECODE_FAILURE,
                "shop-cache@pr-12",
                "samples",
                None,
                None,
            ) == 2
        })
        .await;
        sub_a.unsubscribe();
        sub_b.unsubscribe();

        assert_eq!(harness.unit(METRIC_CONNECTION_UP).as_deref(), Some("1"));
        assert_eq!(harness.unit(METRIC_PUBLISH).as_deref(), Some("{message}"));
        assert_eq!(harness.unit(METRIC_RECEIVE).as_deref(), Some("{message}"));
        assert_eq!(
            harness.unit(METRIC_DECODE_FAILURE).as_deref(),
            Some("{message}")
        );
        assert_eq!(harness.unit(METRIC_KEY).as_deref(), Some("{operation}"));

        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache@pr-12",
                "views",
                Some(OP_INCREMENT),
                Some(OUTCOME_OK)
            ),
            1
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache@pr-12",
                "views",
                Some(OP_COUNT),
                Some(OUTCOME_OK)
            ),
            1
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache@pr-12",
                "views",
                Some(OP_CLAIM),
                Some(OUTCOME_OK)
            ),
            1
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache@pr-12",
                "views",
                Some(OP_DELETE),
                Some(OUTCOME_OK)
            ),
            1
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache@pr-12",
                "oom",
                Some(OP_COUNT),
                Some(OUTCOME_ERROR)
            ),
            1
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_PUBLISH,
                "shop-cache@pr-12",
                "oom-ch",
                None,
                Some(OUTCOME_ERROR)
            ),
            1
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_PUBLISH,
                "shop-cache@pr-12",
                "samples",
                None,
                Some(OUTCOME_TOO_LARGE)
            ),
            1
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_PUBLISH,
                "shop-cache@pr-12",
                "samples",
                None,
                Some(OUTCOME_OK)
            ),
            2
        );
        assert_eq!(
            harness.counter_sum(METRIC_RECEIVE, "shop-cache@pr-12", "samples", None, None),
            2
        );

        // Stopping the server marks the store down and records unavailable.
        server.stop();
        assert_eq!(
            views.count(&store).await,
            Err(MemoryStoreError::Unavailable)
        );
        eventually("store goes unavailable", || !store.available()).await;
        assert_eq!(harness.connection_up("shop-cache@pr-12"), Some(0));
        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "shop-cache@pr-12",
                "views",
                Some(OP_COUNT),
                Some(OUTCOME_UNAVAILABLE)
            ),
            1
        );
        harness.assert_no_part("secret-p1");

        store.close().await;
        assert_eq!(harness.connection_up("shop-cache@pr-12"), None);
    }

    #[tokio::test]
    async fn default_uses_global_meter_provider_and_disabled_records_nothing() {
        use superschematic_http_runtime::memorystore::{DisabledMemoryStore, InProcessMemoryStore};

        let harness = MetricHarness::new();
        opentelemetry::global::set_meter_provider(harness.provider.clone());

        let inproc = InProcessMemoryStore::new("global-inproc");
        let views = Key::new("views", "views:p1", Duration::from_secs(60));
        assert_eq!(views.increment(&inproc).await, Ok(1));
        assert_eq!(harness.connection_up("global-inproc"), Some(1));
        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "global-inproc",
                "views",
                Some(OP_INCREMENT),
                Some(OUTCOME_OK)
            ),
            1
        );
        inproc.close().await;
        assert_eq!(harness.connection_up("global-inproc"), None);

        let nowhere = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = nowhere.local_addr().unwrap();
        drop(nowhere);
        let redis_store = open_with(
            &connection("global-redis", &format!("redis://{address}/1")),
            RedisOptions::new().with_timings(quick()),
        )
        .await
        .unwrap();
        assert_eq!(harness.connection_up("global-redis"), Some(0));
        assert_eq!(
            views.count(&redis_store).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_KEY,
                "global-redis",
                "views",
                Some(OP_COUNT),
                Some(OUTCOME_UNAVAILABLE)
            ),
            1
        );
        redis_store.close().await;
        assert_eq!(harness.connection_up("global-redis"), None);

        let disabled = DisabledMemoryStore::new("global-disabled");
        let ch = Channel::signal("stock-changed", "stock-changed:p1");
        assert_eq!(
            views.increment(&disabled).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(
            ch.publish(&disabled, &Signal).await,
            Err(MemoryStoreError::Unavailable)
        );
        assert_eq!(harness.connection_up("global-disabled"), None);
        assert_eq!(
            harness.counter_sum(METRIC_KEY, "global-disabled", "views", None, None),
            0
        );
        assert_eq!(
            harness.counter_sum(
                METRIC_PUBLISH,
                "global-disabled",
                "stock-changed",
                None,
                None
            ),
            0
        );
    }
}
