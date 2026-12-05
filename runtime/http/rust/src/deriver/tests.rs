//! The loop over tables in memory, on tokio's paused clock: each test's
//! clock starts at zero and jumps to the next timer whenever every task
//! waits, so a wait of seconds takes none. A table's fields are stale
//! until a settle writes a value or counts an attempt, as Derived's core
//! would; a settle of a hash the table did not hand out is skipped.

use super::*;
use std::sync::Mutex;

/// A table in memory and what it was asked.
#[derive(Default)]
struct Table {
    items: Vec<DerivationItem>,
    values: HashMap<String, Value>,
    failures: HashMap<String, Vec<Value>>,
    pulls: Vec<Value>,
    settles: Vec<Vec<Value>>,
    /// Errors the next calls return, one each.
    errors: Vec<orm::Error>,
}

/// The tables of a test, by name.
type Tables = Arc<Mutex<HashMap<String, Table>>>;

fn item(id: &str) -> DerivationItem {
    DerivationItem {
        id: id.to_owned(),
        field: "category".to_owned(),
        source_hash: format!("h-{id}"),
        attempt: 1,
        instruction: "Classify it.".to_owned(),
        model: "standard".to_owned(),
        provider_model: None,
        inputs: json!({ "subject": id })
            .as_object()
            .cloned()
            .unwrap_or_default(),
        output: json!({ "type": "string" }),
    }
}

fn tables(of: &[(&str, &[&str])]) -> Tables {
    let mut out = HashMap::new();
    for (name, ids) in of {
        let table = Table {
            items: ids.iter().map(|id| item(id)).collect(),
            ..Table::default()
        };
        out.insert((*name).to_owned(), table);
    }
    Arc::new(Mutex::new(out))
}

/// The table's derived operations, as the generated `main.rs` runs them.
fn call(
    tables: &Tables,
    table: &str,
    operation: &str,
    params: &Value,
) -> Result<Value, orm::Error> {
    let mut tables = tables.lock().unwrap();
    let t = tables.get_mut(table).expect("a table of the test");
    if !t.errors.is_empty() {
        return Err(t.errors.remove(0));
    }
    match operation {
        "staleDerivations" => {
            t.pulls.push(params.clone());
            let open: Vec<&DerivationItem> = t
                .items
                .iter()
                .filter(|item| {
                    !t.values.contains_key(&item.id)
                        && t.failures.get(&item.id).map_or(0, Vec::len) < 2
                })
                .collect();
            let start = params["cursor"].as_str().map_or(0, |c| c.parse().unwrap());
            let limit = usize::try_from(params["limit"].as_u64().unwrap()).unwrap();
            let end = (start + limit).min(open.len());
            let items: Vec<Value> = open[start..end]
                .iter()
                .map(|item| {
                    json!({
                        "id": item.id, "field": item.field, "sourceHash": item.source_hash,
                        "attempt": t.failures.get(&item.id).map_or(0, Vec::len) + 1,
                        "instruction": item.instruction, "model": item.model,
                        "inputs": item.inputs, "output": item.output,
                    })
                })
                .collect();
            let next = (end < open.len()).then(|| end.to_string());
            Ok(json!({ "items": items, "next": next }))
        }
        "settleDerivations" => {
            let items = params["items"].as_array().unwrap().clone();
            t.settles.push(items.clone());
            let (mut settled, mut failed, mut skipped) = (0, 0, Vec::new());
            for s in items {
                let id = s["id"].as_str().unwrap().to_owned();
                if s["sourceHash"] != json!(format!("h-{id}")) {
                    skipped.push(json!({ "id": id, "field": s["field"], "reason": "moved" }));
                } else if let Some(failure) = s.get("failure") {
                    t.failures.entry(id).or_default().push(failure.clone());
                    failed += 1;
                } else {
                    t.values.insert(id, s["value"].clone());
                    settled += 1;
                }
            }
            Ok(json!({ "settled": settled, "failed": failed, "skipped": skipped }))
        }
        other => panic!("no operation {other}"),
    }
}

/// A `call` over `tables` for `run_deriver`.
fn caller(
    tables: &Tables,
) -> impl Fn(String, &'static str, Value) -> std::future::Ready<Result<Value, orm::Error>>
       + Send
       + Sync
       + 'static {
    let tables = Arc::clone(tables);
    move |table, operation, params| std::future::ready(call(&tables, &table, operation, &params))
}

fn settled(tables: &Tables, table: &str) -> usize {
    tables.lock().unwrap()[table].values.len()
}

/// Runs the deriver until `done`, then stops it, and returns what it
/// returned.
async fn run_until<A, AF>(
    tables: &Tables,
    names: &[&str],
    answer: A,
    options: DeriverOptions,
    done: impl Fn() -> bool,
) -> Result<(), DeriverFailure>
where
    A: Fn(String, DerivationItem) -> AF + Send + Sync + 'static,
    AF: Future<Output = DerivationAnswer> + Send + 'static,
{
    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let names = names.iter().map(|name| (*name).to_owned()).collect();
    let running = tokio::spawn(run_deriver(names, caller(tables), answer, options, async {
        let _ = stopped.await;
    }));
    for _ in 0..10_000 {
        if done() || running.is_finished() {
            break;
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    let _ = stop.send(());
    running.await.expect("the deriver did not panic")
}

fn quick() -> DeriverOptions {
    DeriverOptions {
        idle: Duration::from_millis(50),
        ..DeriverOptions::default()
    }
}

#[tokio::test(start_paused = true)]
async fn pulls_each_table_answers_and_settles_with_the_hash_it_pulled() {
    let t = tables(&[("Ticket", &["t1", "t2"]), ("Article", &["a1"])]);
    let answer = |table: String, item: DerivationItem| async move {
        DerivationAnswer::value(format!("{table}:{}", item.id))
    };
    let done = || settled(&t, "Ticket") == 2 && settled(&t, "Article") == 1;
    run_until(&t, &["Ticket", "Article"], answer, quick(), done)
        .await
        .unwrap();
    let tables = t.lock().unwrap();
    assert_eq!(tables["Ticket"].values["t2"], json!("Ticket:t2"));
    for s in &tables["Ticket"].settles[0] {
        assert_eq!(
            s["sourceHash"],
            json!(format!("h-{}", s["id"].as_str().unwrap()))
        );
    }
}

#[tokio::test(start_paused = true)]
async fn pages_a_table_by_its_cursor_and_settles_each_page() {
    let t = tables(&[("Ticket", &["1", "2", "3", "4", "5"])]);
    let options = DeriverOptions {
        batch_size: 2,
        ..quick()
    };
    let answer = |_: String, item: DerivationItem| async move { DerivationAnswer::value(item.id) };
    run_until(&t, &["Ticket"], answer, options, || {
        settled(&t, "Ticket") == 5
    })
    .await
    .unwrap();
    let tables = t.lock().unwrap();
    assert_eq!(tables["Ticket"].settles[0].len(), 2);
    assert_eq!(tables["Ticket"].pulls[0]["limit"], json!(2));
}

#[tokio::test(start_paused = true)]
async fn a_panic_a_failure_and_an_answer_of_no_shape_fail_their_own_items() {
    let t = tables(&[("Ticket", &["panic", "failure", "sure", "ok"])]);
    let answer = |_: String, item: DerivationItem| async move {
        match item.id.as_str() {
            "panic" => panic!("boom"),
            "failure" => DerivationAnswer::failure("refused", "x".repeat(3000)),
            "sure" => DerivationAnswer::Value {
                value: json!("x"),
                confidence: Some(1.5),
                usage: None,
            },
            _ => DerivationAnswer::Value {
                value: json!("ok"),
                confidence: Some(0.9),
                usage: Some(json!({ "inputTokens": 12.4, "outputTokens": -1, "other": true })),
            },
        }
    };
    let done = || {
        t.lock().unwrap()["Ticket"]
            .failures
            .get("sure")
            .map_or(0, Vec::len)
            == 2
    };
    run_until(&t, &["Ticket"], answer, quick(), done)
        .await
        .unwrap();
    let tables = t.lock().unwrap();
    let ticket = &tables["Ticket"];
    assert_eq!(ticket.failures["panic"][0]["class"], json!("panicked"));
    assert_eq!(
        ticket.failures["failure"][0]["message"]
            .as_str()
            .unwrap()
            .len(),
        MAX_FAILURE
    );
    assert_eq!(ticket.failures["sure"][0]["class"], json!("invalid_answer"));
    assert_eq!(ticket.values["ok"], json!("ok"));
    let ok = ticket.settles[0]
        .iter()
        .find(|s| s["id"] == json!("ok"))
        .unwrap();
    assert_eq!(ok["usage"], json!({ "inputTokens": 12 }));
    assert_eq!(ok["confidence"], json!(0.9));
}

#[tokio::test(start_paused = true)]
async fn waits_out_what_time_cures_while_the_next_table_goes_on() {
    let t = tables(&[("Ticket", &["t1"]), ("Article", &["a1"])]);
    t.lock().unwrap().get_mut("Ticket").unwrap().errors = vec![
        orm::Error::Database("connection refused".into()),
        orm::Error::Busy("busy".into()),
    ];
    let answer = |_: String, item: DerivationItem| async move { DerivationAnswer::value(item.id) };
    let options = DeriverOptions {
        idle: Duration::from_secs(3600),
        ..DeriverOptions::default()
    };
    let done = || settled(&t, "Ticket") == 1 && settled(&t, "Article") == 1;
    run_until(&t, &["Ticket", "Article"], answer, options, done)
        .await
        .unwrap();
    // The article settled before the ticket's second try, a second on.
    assert_eq!(t.lock().unwrap()["Article"].settles.len(), 1);
}

#[tokio::test(start_paused = true)]
async fn a_refusal_time_does_not_cure_ends_the_loop_with_the_table_named() {
    let t = tables(&[("Ticket", &["t1"])]);
    let refusal = orm::Refusal {
        code: "forbidden".into(),
        status: 403,
        message: "the caller holds no tickets.derive".into(),
        details: Value::Null,
    };
    t.lock().unwrap().get_mut("Ticket").unwrap().errors =
        vec![orm::Error::Refused(Box::new(refusal))];
    let answer = |_: String, item: DerivationItem| async move { DerivationAnswer::value(item.id) };
    let failed = run_until(&t, &["Ticket"], answer, quick(), || false)
        .await
        .unwrap_err();
    assert_eq!(failed.table, "Ticket");
    assert!(failed.to_string().contains("table Ticket"), "{failed}");
}

#[tokio::test(start_paused = true)]
async fn a_pass_that_settles_nothing_waits_before_it_pulls_again() {
    let t = tables(&[("Ticket", &["t1"])]);
    // Every answer settles with a hash that moved, which the core skips.
    let moved = Arc::clone(&t);
    let call = move |table: String, operation: &'static str, mut params: Value| {
        if operation == "settleDerivations" {
            for item in params["items"].as_array_mut().unwrap() {
                item["sourceHash"] = json!("moved");
            }
        }
        std::future::ready(super::tests::call(&moved, &table, operation, &params))
    };
    let answer = |_: String, item: DerivationItem| async move { DerivationAnswer::value(item.id) };
    let options = DeriverOptions {
        idle: Duration::from_secs(60),
        ..DeriverOptions::default()
    };
    let shutdown = tokio::time::sleep(Duration::from_secs(30));
    run_deriver(vec!["Ticket".into()], call, answer, options, shutdown)
        .await
        .unwrap();
    assert_eq!(
        t.lock().unwrap()["Ticket"].pulls.len(),
        1,
        "a pass that settled nothing pulled again before its idle wait"
    );
}

#[tokio::test(start_paused = true)]
async fn a_vetoed_item_backs_off_exponentially_up_to_retry_max_while_other_items_settle() {
    let t = tables(&[("Ticket", &["t1", "t2"])]);
    let vetoed_t1 = Arc::clone(&t);
    let call = move |table: String, operation: &'static str, params: Value| {
        if operation == "settleDerivations" {
            let mut guard = vetoed_t1.lock().unwrap();
            let tab = guard.get_mut(&table).unwrap();
            let items = params["items"].as_array().unwrap().clone();
            tab.settles.push(items.clone());
            let (mut settled, mut skipped) = (0, Vec::new());
            for s in items {
                let id = s["id"].as_str().unwrap().to_owned();
                if id == "t1" {
                    skipped.push(json!({ "id": id, "field": s["field"], "reason": "vetoed" }));
                } else {
                    tab.values.insert(id, s["value"].clone());
                    settled += 1;
                }
            }
            return std::future::ready(Ok(
                json!({ "settled": settled, "failed": 0, "skipped": skipped }),
            ));
        }
        std::future::ready(super::tests::call(&vetoed_t1, &table, operation, &params))
    };

    let t1_times: Arc<Mutex<Vec<Instant>>> = Arc::new(Mutex::new(Vec::new()));
    let times_clone = Arc::clone(&t1_times);
    let answer = move |_: String, item: DerivationItem| {
        let times_clone = Arc::clone(&times_clone);
        async move {
            if item.id == "t1" {
                times_clone.lock().unwrap().push(Instant::now());
            }
            DerivationAnswer::value(item.id)
        }
    };
    let options = DeriverOptions {
        idle: Duration::from_millis(100),
        retry_min: Duration::from_secs(1),
        retry_max: Duration::from_secs(4),
        ..DeriverOptions::default()
    };
    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let running = tokio::spawn(run_deriver(
        vec!["Ticket".into()],
        call,
        answer,
        options,
        async {
            let _ = stopped.await;
        },
    ));
    for _ in 0..10_000 {
        if t1_times.lock().unwrap().len() >= 5 {
            break;
        }
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    let _ = stop.send(());
    running.await.unwrap().unwrap();

    assert_eq!(settled(&t, "Ticket"), 1);
    let times = t1_times.lock().unwrap();
    assert!(times.len() >= 5, "times = {:?}", *times);
    // Backoff sequence: 1s, 2s, 4s, 4s (capped at retry_max = 4s).
    let gaps: Vec<Duration> = times
        .windows(2)
        .map(|w| w[1].duration_since(w[0]))
        .collect();
    assert!(gaps[0] >= Duration::from_secs(1), "gap 0: {:?}", gaps[0]);
    assert!(gaps[1] >= Duration::from_secs(2), "gap 1: {:?}", gaps[1]);
    assert!(gaps[2] >= Duration::from_secs(4), "gap 2: {:?}", gaps[2]);
    assert!(
        gaps[3] >= Duration::from_secs(4) && gaps[3] < Duration::from_secs(5),
        "gap 3: {:?}",
        gaps[3]
    );
    assert!(
        t.lock().unwrap()["Ticket"].pulls.len() > times.len(),
        "expected pulls without answering backed-off t1"
    );
}

#[tokio::test(start_paused = true)]
async fn skip_backoff_clears_on_hash_change_settle_and_absence() {
    let t = tables(&[("Ticket", &["t1", "t2"])]);
    let held: Arc<Mutex<HashSet<String>>> = Arc::new(Mutex::new(
        ["t1".to_owned(), "t2".to_owned()].into_iter().collect(),
    ));
    let t_call = Arc::clone(&t);
    let held_call = Arc::clone(&held);
    let call = move |table: String, operation: &'static str, params: Value| {
        if operation == "settleDerivations" {
            let mut guard = t_call.lock().unwrap();
            let tab = guard.get_mut(&table).unwrap();
            let held = held_call.lock().unwrap();
            let items = params["items"].as_array().unwrap().clone();
            tab.settles.push(items.clone());
            let (mut settled, mut skipped) = (0, Vec::new());
            for s in items {
                let id = s["id"].as_str().unwrap().to_owned();
                if held.contains(&id) {
                    skipped.push(json!({ "id": id, "field": s["field"], "reason": "vetoed" }));
                } else {
                    tab.values.insert(id, s["value"].clone());
                    settled += 1;
                }
            }
            return std::future::ready(Ok(
                json!({ "settled": settled, "failed": 0, "skipped": skipped }),
            ));
        }
        std::future::ready(super::tests::call(&t_call, &table, operation, &params))
    };

    let answered: Arc<Mutex<HashMap<String, usize>>> = Arc::new(Mutex::new(HashMap::new()));
    let ans_clone = Arc::clone(&answered);
    let answer = move |_: String, item: DerivationItem| {
        let ans_clone = Arc::clone(&ans_clone);
        async move {
            *ans_clone
                .lock()
                .unwrap()
                .entry(item.id.clone())
                .or_insert(0) += 1;
            DerivationAnswer::value(item.source_hash)
        }
    };
    let options = DeriverOptions {
        idle: Duration::from_millis(50),
        retry_min: Duration::from_secs(3600),
        retry_max: Duration::from_secs(3600),
        ..DeriverOptions::default()
    };
    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let running = tokio::spawn(run_deriver(
        vec!["Ticket".into()],
        call,
        answer,
        options,
        async {
            let _ = stopped.await;
        },
    ));

    async fn wait_for(cond: impl Fn() -> bool) {
        for _ in 0..10_000 {
            if cond() {
                return;
            }
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
        panic!("condition was not met");
    }

    // 1. Both t1 and t2 are answered once and backed off for 1 hour.
    wait_for(|| {
        let a = answered.lock().unwrap();
        a.get("t1") == Some(&1) && a.get("t2") == Some(&1)
    })
    .await;
    let pulls_before = t.lock().unwrap()["Ticket"].pulls.len();
    wait_for(|| t.lock().unwrap()["Ticket"].pulls.len() >= pulls_before + 2).await;
    {
        let a = answered.lock().unwrap();
        assert_eq!(a.get("t1"), Some(&1));
        assert_eq!(a.get("t2"), Some(&1));
    }

    // 2. Changing t1's source_hash clears its backoff immediately.
    held.lock().unwrap().remove("t1");
    t.lock().unwrap().get_mut("Ticket").unwrap().items[0].source_hash = "h-t1-v2".into();
    wait_for(|| t.lock().unwrap()["Ticket"].values.contains_key("t1")).await;
    assert_eq!(answered.lock().unwrap().get("t1"), Some(&2));
    assert_eq!(answered.lock().unwrap().get("t2"), Some(&1));

    // 3. Settling cleared t1's entry: making t1 stale again with the same hash
    // answers it immediately.
    t.lock()
        .unwrap()
        .get_mut("Ticket")
        .unwrap()
        .values
        .remove("t1");
    wait_for(|| t.lock().unwrap()["Ticket"].values.contains_key("t1")).await;
    assert_eq!(answered.lock().unwrap().get("t1"), Some(&3));

    // 4. Removing t2 from staleDerivations for a complete pass prunes its
    // backoff: restoring t2 with the same source_hash answers it immediately.
    let saved_t2 = t.lock().unwrap().get_mut("Ticket").unwrap().items.remove(1);
    let pulls_before = t.lock().unwrap()["Ticket"].pulls.len();
    wait_for(|| t.lock().unwrap()["Ticket"].pulls.len() >= pulls_before + 2).await;
    held.lock().unwrap().remove("t2");
    t.lock()
        .unwrap()
        .get_mut("Ticket")
        .unwrap()
        .items
        .push(saved_t2);
    wait_for(|| t.lock().unwrap()["Ticket"].values.contains_key("t2")).await;
    assert_eq!(answered.lock().unwrap().get("t2"), Some(&2));

    let _ = stop.send(());
    running.await.unwrap().unwrap();
}

#[tokio::test(start_paused = true)]
async fn mid_pagination_error_does_not_prune_skip_backoff() {
    let call = |_table: String, _op: &'static str, params: Value| {
        if params.get("cursor").is_none() {
            std::future::ready(Ok(json!({
                "items": [{
                    "id": "t1", "field": "category", "sourceHash": "h-t1",
                    "attempt": 1, "instruction": "i", "model": "m",
                    "inputs": {}, "output": {}
                }],
                "next": "1"
            })))
        } else {
            std::future::ready(Err(orm::Error::Busy("page 2 failed".into())))
        }
    };
    let answer = Arc::new(|_: String, _: DerivationItem| async move {
        panic!("answer must not be called for backed-off items");
    });
    let options = DeriverOptions::default().normalized();
    let far = Instant::now() + Duration::from_secs(3600);
    let mut backed_off: HashMap<(String, String), ItemBackoff> = HashMap::from([
        (
            ("t1".into(), "category".into()),
            ItemBackoff {
                source_hash: "h-t1".into(),
                backoff: Duration::from_secs(3600),
                retry_at: far,
            },
        ),
        (
            ("t2".into(), "category".into()),
            ItemBackoff {
                source_hash: "h-t2".into(),
                backoff: Duration::from_secs(3600),
                retry_at: far,
            },
        ),
    ]);
    let (budget, models) = (SharedBudget::default(), Arc::default());
    let shared = Shared {
        budget: &budget,
        models: &models,
    };
    let (_, err) = derive("Ticket", &call, &answer, &options, &shared, &mut backed_off).await;
    assert!(err.is_some());
    assert!(backed_off.contains_key(&("t2".into(), "category".into())));
}

/// With models (#651), each item reaches the answer with the provider's
/// model of its label, and an item whose label the models lack fails as
/// `unmapped_model`, which counts an attempt, with no answer.
#[tokio::test(start_paused = true)]
async fn hands_each_item_its_labels_provider_model() {
    let t = tables(&[("Ticket", &["t1", "t2"])]);
    t.lock().unwrap().get_mut("Ticket").unwrap().items[1].model = "deep".to_owned();
    type Asked = Vec<(String, Option<String>)>;
    let asked: Arc<Mutex<Asked>> = Arc::default();
    let seen = Arc::clone(&asked);
    let answer = move |_: String, item: DerivationItem| {
        seen.lock()
            .unwrap()
            .push((item.id.clone(), item.provider_model.clone()));
        async move { DerivationAnswer::value("bug") }
    };
    let options = DeriverOptions {
        models: HashMap::from([("standard".to_owned(), "claude-haiku-4-5".to_owned())]),
        ..quick()
    };
    run_until(&t, &["Ticket"], answer, options, || {
        let tables = t.lock().unwrap();
        tables["Ticket"].values.len() == 1 && tables["Ticket"].failures.contains_key("t2")
    })
    .await
    .unwrap();
    assert_eq!(
        *asked.lock().unwrap(),
        vec![("t1".to_owned(), Some("claude-haiku-4-5".to_owned()))]
    );
    let tables = t.lock().unwrap();
    let failure = &tables["Ticket"].failures["t2"][0];
    assert_eq!(failure["class"], json!("unmapped_model"));
    assert!(failure["message"]
        .as_str()
        .unwrap()
        .contains("model label deep of Ticket.category has no provider's model in DERIVER_MODELS"));
}

/// Once the day's answers have cost the cap (#651), the loop calls no
/// answer, and settles nothing for the items it did not answer, which stay
/// stale and count no attempt.
#[tokio::test(start_paused = true)]
async fn stops_answering_once_the_day_costs_its_cap() {
    let t = tables(&[("Ticket", &["t1", "t2", "t3", "t4", "t5"])]);
    let asked = Arc::new(Mutex::new(0_usize));
    let count = Arc::clone(&asked);
    let answer = move |_: String, _: DerivationItem| {
        *count.lock().unwrap() += 1;
        async move {
            DerivationAnswer::Value {
                value: json!("bug"),
                confidence: None,
                usage: Some(json!({ "costMicros": 400 })),
            }
        }
    };
    let options = DeriverOptions {
        concurrency: 1,
        daily_cost_cap_micros: 1000,
        ..quick()
    };
    // Some idle waits at the cap after the third settles.
    let checks = std::cell::Cell::new(0);
    run_until(&t, &["Ticket"], answer, options, || {
        if settled(&t, "Ticket") == 3 {
            checks.set(checks.get() + 1);
        }
        checks.get() > 20
    })
    .await
    .unwrap();
    assert_eq!(
        *asked.lock().unwrap(),
        3,
        "1200 micros reach the cap of 1000"
    );
    let tables = t.lock().unwrap();
    assert!(
        tables["Ticket"].failures.is_empty(),
        "{:?}",
        tables["Ticket"].failures
    );
    assert_eq!(tables["Ticket"].settles.len(), 1);
    assert_eq!(tables["Ticket"].settles[0].len(), 3);
}

/// The cap counts what answers cost in a UTC day, an answer that reports
/// no cost costing nothing, and starts again at UTC midnight; no cap is
/// never exhausted (#651).
#[test]
fn the_budget_counts_a_utc_day() {
    let cost = |micros: i64| DerivationAnswer::Value {
        value: json!("x"),
        confidence: None,
        usage: Some(json!({ "costMicros": micros })),
    };
    let late = 20_427 * DAY_SECONDS + 86_000;
    let mut budget = Budget {
        cap_micros: 1000,
        ..Budget::default()
    };
    budget.charge_at(late, &cost(600));
    budget.charge_at(late, &DerivationAnswer::value("free"));
    budget.charge_at(late, &cost(-5));
    budget.charge_at(late, &DerivationAnswer::failure("x", "y"));
    assert_eq!(budget.exhausted_at(late), None);
    budget.charge_at(late, &cost(400));
    assert_eq!(budget.exhausted_at(late), Some(1000));
    assert_eq!(
        budget.exhausted_at(late + 400),
        None,
        "the next UTC day starts a new sum"
    );
    let mut none = Budget::default();
    none.charge_at(late, &cost(5));
    assert_eq!(none.exhausted_at(late), None);
}

/// The models and the cap are read from the variables a deriver platform
/// sets (#651); unset is none, and a value of no shape is refused.
#[test]
fn reads_the_models_and_the_cap_of_its_variables() {
    let (models, cap) = limits(
        Some(r#"{"standard":"claude-haiku-4-5"}"#.to_owned()),
        Some("2500000".to_owned()),
    )
    .unwrap();
    assert_eq!(models["standard"], "claude-haiku-4-5");
    assert_eq!(cap, 2_500_000);
    assert_eq!(limits(None, None).unwrap(), (HashMap::new(), 0));
    let list = limits(Some(r#"["standard"]"#.to_owned()), None).unwrap_err();
    assert!(
        list.to_string()
            .contains("DERIVER_MODELS is no JSON object"),
        "{list}"
    );
    let zero = limits(None, Some("0".to_owned())).unwrap_err();
    assert!(
        zero.to_string()
            .contains(r#"DERIVER_DAILY_COST_CAP_MICROS is "0""#),
        "{zero}"
    );
}
