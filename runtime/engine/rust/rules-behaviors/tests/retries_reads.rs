//! What recordAttempt reads of the attempts a row recorded (#1260): the
//! attempts that decide and no more, asked for in one round and a backoff's
//! count in a second, and the same decisions over many histories made by
//! chance as a read of every attempt gives (`Full`, the rules over the whole
//! sub-table, kept here alone).

mod support;

use serde_json::{json, Map, Value};
use superschematic_rules::{
    Action, Answers, Command, FieldSpec, ReadRequest, Source, Step, SubRow, TypeSpec, UseSpec,
};
use support::{caller, changed, object, refused, Host, START};

const RETRIES: &str = "Retries";
const ATTEMPTS: &str = "attempts";

fn job(config: Value) -> TypeSpec {
    let flow = json!({
        "states": ["queued", "waiting", "failed"],
        "transitions": [
            {"from": "queued", "to": "waiting"},
            {"from": "waiting", "to": "queued"},
            {"from": "queued", "to": "failed"},
            {"from": "waiting", "to": "failed"}
        ]
    });
    TypeSpec::new("Job")
        .with(UseSpec::on_type(RETRIES, config))
        .with(UseSpec::on_field("status", "Workflow", flow))
        .with_field(FieldSpec::new("revision", "string"))
}

// hosting is a job j1 whose host answers a page of its attempts as a
// statement does: the rows asked for alone.
fn hosting(config: Value, own: Value) -> Host {
    let mut host = Host::new(superschematic_rules_behaviors::core(), job(config));
    host.memory
        .pages
        .insert(ATTEMPTS.to_owned(), "number".to_owned());
    changed(host.create(&caller("alice", &[]), "j1", own));
    host
}

fn record(now: i64, params: Value) -> Command {
    let action = Action::Operation {
        key: "j1".into(),
        use_id: RETRIES.into(),
        operation: "recordAttempt".into(),
        params,
    };
    Command::new(caller("alice", &[]), now, action).with_request("r1")
}

// attempt records an attempt and answers its result with what each round
// asked of the attempts: a page or a count, and how many rows or what count
// the host answered.
fn attempt(host: &mut Host, now: i64, params: Value) -> (Value, Vec<Vec<(Value, usize)>>) {
    let command = record(now, params);
    let mut answers = Answers::new();
    let mut rounds = Vec::new();
    loop {
        match host.core.run(&host.spec, &command, &answers) {
            Step::Read(requests) => {
                host.memory.asked.clear();
                for request in requests {
                    let answer = host.memory.answer(&request).expect("an answer");
                    answers.answer(request, answer);
                }
                let asked = host.memory.asked.iter();
                rounds.push(asked.map(|(read, n)| (told(read), *n)).collect());
            }
            Step::Done(outcome) => {
                let changes = changed(outcome);
                host.memory.apply(&command, &changes);
                rounds.retain(|round: &Vec<_>| !round.is_empty());
                return (changes.result, rounds);
            }
            Step::Lock(_) => panic!("recordAttempt takes no lock"),
        }
    }
}

// told is a read without what every one of them has.
fn told(read: &ReadRequest) -> Value {
    let mut read = object(serde_json::to_value(read).expect("JSON"));
    for member in ["type", "key", "useId", "table"] {
        read.shift_remove(member);
    }
    Value::Object(read)
}

// past writes n attempts before the ones a case records, as a host holds
// them.
fn past(host: &mut Host, from: usize, n: usize, values: Value) {
    for number in from..from + n {
        let at = (
            "j1".to_owned(),
            RETRIES.to_owned(),
            ATTEMPTS.to_owned(),
            format!("{number:010}"),
        );
        let mut values = object(values.clone());
        values.insert("at".into(), json!(START - 1));
        host.memory.sub_rows.insert(at, values);
    }
}

/// A row with a long history reads its last attempt alone for the next
/// one's number, and what keepBest, stuckAfter and a backoff each need of
/// it in the same round, however long the history is. Only a backoff's
/// count, which starts at the newest success, takes a second.
#[test]
fn an_attempt_reads_the_attempts_that_decide() {
    let config = json!({
        "classes": {
            "timeout": {"attempts": 9000, "backoff": {"firstMs": 1000, "maxMs": 60_000}},
            "invalid": {"attempts": 9000}
        },
        "totalAttempts": 9999,
        "exhaustedState": "failed",
        "keepBest": {"neverRegress": ["tests"]},
        "stuckAfter": 4,
        "keyField": "revision",
        "then": {"transition": "queued", "from": ["waiting"]}
    });
    let history = || {
        let mut host = hosting(config.clone(), json!({"revision": "v2"}));
        let kept = json!({"kept": true, "keyedBy": "v1", "failure": "timeout", "predicates": {"tests": true}});
        let failed = |key: &str, class: &str| json!({"kept": false, "keyedBy": key, "failure": class, "signature": "s", "detail": {"log": "long"}});
        past(&mut host, 1, 300, kept);
        past(&mut host, 301, 1, json!({"kept": true, "keyedBy": "v2"}));
        past(&mut host, 302, 200, failed("v2", "timeout"));
        past(&mut host, 502, 2, failed("v2", "invalid"));
        past(&mut host, 504, 100, failed("v1", "timeout"));
        host
    };
    let number = json!({"kind": "subRows", "descending": true, "limit": 1, "without": ["detail", "predicates"]});

    // A success asks for the last attempt, and nothing else.
    let mut host = history();
    let (_, rounds) = attempt(&mut host, START, json!({}));
    assert_eq!(rounds, [[(number.clone(), 1)]]);
    let rows = host.sub_rows("j1", RETRIES, ATTEMPTS);
    assert_eq!(rows.last().expect("its row").key, "0000000604");

    // A failure that may be kept asks for the last kept attempt, and with
    // it for the streak and the success it needs if it is not.
    let mut host = history();
    let (result, rounds) = attempt(
        &mut host,
        START,
        json!({"failure": "timeout", "score": 1, "signature": "s"}),
    );
    assert_eq!(result["kept"], true, "v1's predicates hold nothing for v2");
    assert_eq!(result["retryAt"], START + 60_000);
    let under = |member: &str, test: Value| json!({"keyedBy": {"eq": "v2"}, member: test});
    assert_eq!(
        rounds,
        [
            vec![
                (number, 1),
                (
                    json!({"kind": "subRows", "where": under("kept", json!({"eq": true})), "descending": true, "limit": 1, "without": ["detail"]}),
                    1
                ),
                (
                    json!({"kind": "subRows", "where": {"keyedBy": {"eq": "v2"}}, "descending": true, "limit": 3, "without": ["detail", "predicates"]}),
                    3
                ),
                (
                    json!({"kind": "subRows", "where": under("failure", json!({"isNull": true})), "descending": true, "limit": 1, "without": ["detail", "predicates"]}),
                    1
                ),
            ],
            vec![(
                json!({"kind": "count", "where": {"failure": {"eq": "timeout"}, "keyedBy": {"eq": "v2"}, "number": {"gt": "0000000301"}}}),
                200
            )],
        ]
    );

    // A failure with no score is not kept, and v2's last three attempts
    // repeat its signature.
    let (result, rounds) = attempt(
        &mut history(),
        START,
        json!({"failure": "timeout", "signature": "s"}),
    );
    assert_eq!(
        (&result["stuck"], &result["exhausted"]),
        (&json!(true), &json!(true))
    );
    assert_eq!(rounds.iter().map(Vec::len).collect::<Vec<_>>(), [3]);
}

/// The streak is the attempts under the current key, one right before
/// another there, whatever another key's attempts between them were.
#[test]
fn a_streak_skips_another_keys_attempts() {
    let config = json!({
        "classes": {"timeout": {"attempts": 99}},
        "totalAttempts": 99,
        "exhaustedState": "failed",
        "stuckAfter": 3,
        "keyField": "revision"
    });
    let failed = |key: &str, signature: &str| json!({"kept": false, "keyedBy": key, "failure": "timeout", "signature": signature});
    let run = |before: &[(&str, &str)], own: Value| {
        let mut host = hosting(config.clone(), own);
        for (i, (key, signature)) in before.iter().enumerate() {
            let mut values = failed(key, signature);
            if key.is_empty() {
                values["keyedBy"] = Value::Null;
            }
            past(&mut host, i + 1, 1, values);
        }
        let params = json!({"failure": "timeout", "signature": "s"});
        attempt(&mut host, START, params).0["stuck"].clone()
    };
    let v2 = || json!({"revision": "v2"});
    assert_eq!(
        run(&[("v2", "s"), ("v1", "x"), ("v2", "s"), ("v1", "x")], v2()),
        true
    );
    assert_eq!(run(&[("v2", "s"), ("v2", "x"), ("v2", "s")], v2()), false);
    assert_eq!(run(&[("v1", "s"), ("v2", "s")], v2()), false);
    // A row whose key has no value counts under no value.
    assert_eq!(run(&[("", "s"), ("v1", "x"), ("", "s")], json!({})), true);
    assert_eq!(run(&[("v1", "s"), ("v1", "s")], json!({})), false);
}

// ---- the decisions, beside a read of every attempt ----

/// A small generator (xorshift*), seeded, so a failure repeats.
struct Rng(u64);

impl Rng {
    fn next(&mut self) -> u64 {
        self.0 ^= self.0 >> 12;
        self.0 ^= self.0 << 25;
        self.0 ^= self.0 >> 27;
        self.0.wrapping_mul(0x2545_F491_4F6C_DD1D)
    }

    fn below(&mut self, most: usize) -> usize {
        (self.next() >> 16) as usize % most.max(1)
    }

    fn one_in(&mut self, n: usize) -> bool {
        self.below(n) == 0
    }
}

/// A class's cap and its backoff's first wait; None for a terminal one.
type Class = Option<(i64, Option<i64>)>;

/// A config made by chance.
#[derive(Debug)]
struct Shape {
    classes: Vec<(&'static str, Class)>,
    total: i64,
    /// minDelta, and whether neverRegress names the two predicates.
    keep_best: Option<(f64, bool)>,
    stuck_after: Option<i64>,
    give_up_after: Option<i64>,
    keyed: bool,
}

const MAX_WAIT: i64 = 50_000;
const PREDICATES: [&str; 2] = ["tests", "types"];

impl Shape {
    fn made(rng: &mut Rng) -> Shape {
        let cap = |rng: &mut Rng| if rng.one_in(3) { 3 } else { 60 };
        let class = |rng: &mut Rng| {
            let backoff = (!rng.one_in(3)).then(|| 1 + rng.below(3) as i64 * 700);
            Some((cap(rng), backoff))
        };
        let mut classes = vec![("timeout", class(rng)), ("invalid", class(rng))];
        if rng.one_in(3) {
            classes.push(("rejected", None));
        }
        Shape {
            classes,
            total: if rng.one_in(4) { 6 } else { 90 },
            keep_best: (!rng.one_in(3)).then(|| (rng.below(3) as f64 / 2.0, !rng.one_in(3))),
            stuck_after: (!rng.one_in(4)).then(|| 1 + rng.below(4) as i64),
            give_up_after: rng.one_in(4).then_some(20_000),
            keyed: !rng.one_in(3),
        }
    }

    fn config(&self) -> Value {
        let mut classes = Map::new();
        for (name, class) in &self.classes {
            let class = match class {
                None => json!("terminal"),
                Some((attempts, None)) => json!({"attempts": attempts}),
                Some((attempts, Some(first))) => {
                    json!({"attempts": attempts, "backoff": {"firstMs": first, "maxMs": MAX_WAIT}})
                }
            };
            classes.insert((*name).to_owned(), class);
        }
        let mut config = json!({
            "classes": classes,
            "totalAttempts": self.total,
            "exhaustedState": "failed"
        });
        if let Some((delta, regress)) = self.keep_best {
            config["keepBest"] = json!({"minDelta": delta});
            if regress {
                config["keepBest"]["neverRegress"] = json!(PREDICATES);
            }
        }
        if let Some(after) = self.stuck_after {
            config["stuckAfter"] = json!(after);
        }
        if let Some(after) = self.give_up_after {
            config["giveUpAfterMs"] = json!(after);
        }
        if self.keyed {
            config["keyField"] = json!("revision");
        }
        if self.waits() {
            config["then"] = json!({"transition": "queued", "from": ["waiting"]});
        }
        config
    }

    fn waits(&self) -> bool {
        self.classes
            .iter()
            .any(|(_, class)| matches!(class, Some((_, Some(_)))))
    }

    fn class(&self, name: &str) -> Option<(i64, Option<i64>)> {
        self.classes
            .iter()
            .find(|(known, _)| *known == name)
            .and_then(|(_, class)| *class)
    }
}

/// recordAttempt's rules over every attempt of the row, newest first under
/// the current key: what each decision was before it read a part of them.
struct Full<'a> {
    shape: &'a Shape,
    rows: &'a [SubRow],
    key: Option<&'a str>,
}

/// What a recorded attempt comes to, and which rules decided.
#[derive(Debug, Default, PartialEq)]
struct Decided {
    number: i64,
    total: i64,
    counted: Map<String, Value>,
    best_score: Value,
    kept: bool,
    exhausted: bool,
    stuck: bool,
    retry_at: Option<i64>,
    /// The failures of the class since the last success, for a backoff.
    nth: i64,
    /// Whether neverRegress kept it from being kept.
    regressed: bool,
}

impl Full<'_> {
    fn keyed(&self) -> impl Iterator<Item = &SubRow> {
        self.rows.iter().rev().filter(|row| {
            !self.shape.keyed || row.value("keyedBy").and_then(Value::as_str) == self.key
        })
    }

    fn last_kept(&self) -> Option<Map<String, Value>> {
        self.keyed()
            .find(|row| row.value("kept") == Some(&Value::Bool(true)))
            .and_then(|row| row.value("predicates").and_then(Value::as_object).cloned())
    }

    fn streak(&self, signature: &str) -> i64 {
        1 + self
            .keyed()
            .take_while(|row| {
                row.value("failure").is_some()
                    && row.value("kept") != Some(&Value::Bool(true))
                    && row.value("signature").and_then(Value::as_str) == Some(signature)
            })
            .count() as i64
    }

    fn failures_since_success(&self, class: &str) -> i64 {
        1 + self
            .keyed()
            .take_while(|row| row.value("failure").is_some())
            .filter(|row| row.value("failure").and_then(Value::as_str) == Some(class))
            .count() as i64
    }

    // decide applies the rules to an attempt at now, with the row's state
    // as its counts stand under the current key.
    fn decide(&self, state: &Map<String, Value>, params: &Value, now: i64) -> Decided {
        let shape = self.shape;
        let held = |field: &str| state.get(field).and_then(Value::as_i64);
        let failure = params.get("failure").and_then(Value::as_str);
        let score = params.get("score").and_then(Value::as_f64);
        let predicates = params.get("predicates").and_then(Value::as_object);
        let mut decided = Decided {
            number: 1 + self.rows.last().map_or(0, |row| row.key.parse().unwrap()),
            ..Decided::default()
        };
        // The counts, before this attempt.
        let total = held("total").unwrap_or(0);
        let counted = |class: &str| {
            let counts = state.get("classAttempts");
            counts
                .and_then(|counts| counts.get(class))
                .and_then(Value::as_i64)
                .unwrap_or(0)
        };
        decided.total = total;
        for (name, _) in &shape.classes {
            let count = Value::from(counted(name));
            decided.counted.insert((*name).to_owned(), count);
        }
        if let Some(failure) = failure {
            let class = shape.class(failure);
            if total < shape.total && class.is_none_or(|(attempts, _)| counted(failure) < attempts)
            {
                decided.total += 1;
                decided.counted[failure] = Value::from(counted(failure) + 1);
            }
            decided.exhausted = match class {
                None => true,
                Some((attempts, _)) => {
                    let (had, class) = (total, counted(failure));
                    let room = shape.classes.iter().any(|(name, class)| {
                        *name != failure
                            && class.is_some_and(|(attempts, _)| counted(name) < attempts)
                    });
                    had >= shape.total
                        || class >= attempts
                        || had + 1 >= shape.total
                        || (class + 1 >= attempts && !room)
                }
            };
        }
        decided.kept = failure.is_none();
        if let (Some(_), Some((delta, regress)), Some(score)) = (failure, shape.keep_best, score) {
            let best = state.get("bestScore").and_then(Value::as_f64);
            let beats = best.is_none_or(|best| score > best && score - best >= delta);
            let held = |predicates: Option<&Map<String, Value>>, name: &str| {
                predicates.and_then(|p| p.get(name)) == Some(&Value::Bool(true))
            };
            let baseline = self.last_kept().filter(|_| regress);
            decided.regressed = beats
                && PREDICATES
                    .iter()
                    .any(|name| held(baseline.as_ref(), name) && !held(predicates, name));
            decided.kept = beats && !decided.regressed;
        }
        // A whole score is stored by its digits: 10 for 10.0.
        let digits = |score: f64| match score.fract() == 0.0 {
            true => json!(score as i64),
            false => json!(score),
        };
        decided.best_score = score
            .filter(|_| decided.kept)
            .map(digits)
            .or_else(|| state.get("bestScore").cloned())
            .unwrap_or_default();
        if let (Some(_), false, Some(signature)) = (
            failure,
            decided.kept,
            params.get("signature").and_then(Value::as_str),
        ) {
            let streak = self.streak(signature);
            decided.stuck = shape.stuck_after.is_some_and(|after| streak >= after);
        }
        decided.exhausted |= decided.stuck;
        if let (Some(_), Some(after), Some(since)) =
            (failure, shape.give_up_after, held("failingSince"))
        {
            decided.exhausted |= now - since >= after;
        }
        if let (Some(failure), false) = (failure, decided.exhausted) {
            if let Some((_, Some(first))) = shape.class(failure) {
                decided.nth = self.failures_since_success(failure);
                let wait = first as f64 * 2f64.powi(decided.nth as i32 - 1);
                decided.retry_at = Some(now + (wait.min(MAX_WAIT as f64) as i64));
            }
        }
        decided
    }
}

// params_of is an attempt made by chance: a class or a success, a score, a
// signature, the two predicates and a detail, each there or not.
fn params_of(rng: &mut Rng, shape: &Shape, step: usize) -> Value {
    let mut params = json!({});
    if !rng.one_in(7) {
        let class = shape.classes[rng.below(shape.classes.len())].0;
        params["failure"] = json!(class);
    }
    if !rng.one_in(4) {
        let score = rng.below(40) + step;
        params["score"] = if rng.one_in(3) {
            json!(score as f64 / 2.0)
        } else {
            json!(score)
        };
    }
    if !rng.one_in(4) {
        params["signature"] = json!(["s", "s", "t"][rng.below(3)]);
    }
    for name in PREDICATES {
        if !rng.one_in(3) {
            params["predicates"][name] = json!(!rng.one_in(4));
        }
    }
    if rng.one_in(3) {
        params["detail"] = json!({"step": step});
    }
    params
}

// decided_as holds an attempt's result, and the row, the attempt and the
// deadline it wrote, to what a read of every attempt decides.
fn decided_as(
    host: &Host,
    shape: &Shape,
    full: &Decided,
    (rows, key): (&[SubRow], Option<&str>),
    (params, now, result): (&Value, i64, &Value),
    at: &str,
) {
    assert_eq!(result["kept"], full.kept, "{at}: {params}");
    assert_eq!(result["stuck"], full.stuck, "{at}: {params}");
    assert_eq!(result["exhausted"], full.exhausted, "{at}: {params}");
    assert_eq!(result["total"], full.total, "{at}: {params}");
    let counted = Value::Object(full.counted.clone());
    assert_eq!(result["classAttempts"], counted, "{at}: {params}");
    let retry_at = full.retry_at.map_or(Value::Null, Value::from);
    assert_eq!(
        result.get("retryAt").cloned().unwrap_or(Value::Null),
        retry_at,
        "{at}: {params}"
    );
    let owned = &host.row("j1").owned[RETRIES];
    for (field, want) in [
        ("exhausted", json!(full.exhausted)),
        ("stuck", json!(full.stuck)),
        ("retryAt", retry_at),
        ("total", json!(full.total)),
        ("classAttempts", counted),
        ("bestScore", full.best_score.clone()),
    ] {
        assert_eq!(owned[field], want, "{at}: {field}");
    }
    let armed = host.memory.armed.values().copied().next();
    assert_eq!(armed, full.retry_at.filter(|_| shape.waits()), "{at}");

    // The attempt's own row, and no other's, was written.
    let after = host.sub_rows("j1", RETRIES, ATTEMPTS);
    assert_eq!(after[..rows.len()], rows[..], "{at}");
    assert_eq!(after.len(), rows.len() + 1, "{at}");
    let written = &after[rows.len()];
    assert_eq!(written.key, format!("{:010}", full.number), "{at}");
    let mut want = object(params.clone());
    want.insert("at".into(), json!(now));
    want.insert("kept".into(), json!(full.kept));
    want.insert("subject".into(), json!("alice"));
    if let (true, Some(key)) = (shape.keyed, key) {
        want.insert("keyedBy".into(), json!(key));
    }
    assert_eq!(written.values, want, "{at}");
}

/// Every decision, and the row, the attempt and the deadline it writes, is
/// the one a read of every attempt gives, over histories made by chance:
/// each class and success, scores and predicates that beat and lose, runs
/// of one signature, and a key that goes to another value and back, through
/// an update and around the core.
#[test]
fn the_decisions_are_those_of_a_full_read() {
    let seed = 0x1260;
    let mut rng = Rng(seed);
    let alice = caller("alice", &[]);
    // How often each rule decided, so the histories say something of each.
    let (mut regressed, mut stuck, mut waited, mut exhausted, mut returned) = (0, 0, 0, 0, 0);
    for history in 0..120 {
        let shape = Shape::made(&mut rng);
        let keys = [json!("a"), json!("b"), Value::Null];
        let mut host = hosting(shape.config(), json!({"revision": "a"}));
        let mut now = START;
        for step in 0..30 {
            let at = format!("seed {seed:#x}, history {history}, step {step}, {shape:?}");
            now += rng.below(4000) as i64;
            if rng.one_in(6) {
                let to = keys[rng.below(keys.len())].clone();
                if rng.one_in(2) {
                    changed(host.update_at(&alice, now, "j1", json!({"revision": to})));
                } else {
                    let row = host.memory.rows.get_mut("j1").expect("j1");
                    row.own.insert("revision".into(), to);
                }
            }
            let params = params_of(&mut rng, &shape, step);
            let row = host.row("j1").clone();
            let key = row.own.get("revision").and_then(Value::as_str);
            let mut state = row.owned.get(RETRIES).cloned().unwrap_or_default();
            if shape.keyed && state.get("keyedBy").and_then(Value::as_str) != key {
                state.clear();
            }
            if state.get("exhausted") == Some(&Value::Bool(true)) {
                let error = refused(host.core.drive(
                    &host.spec,
                    &record(now, params.clone()),
                    &mut host.memory,
                ));
                assert_eq!(error["details"]["vetoCode"], "exhausted", "{at}");
                // Another revision starts again; without a key it is over.
                if !shape.keyed {
                    break;
                }
                let to = if key == Some("a") { "b" } else { "a" };
                changed(host.update_at(&alice, now, "j1", json!({"revision": to})));
                returned += 1;
                continue;
            }
            let rows = host.sub_rows("j1", RETRIES, ATTEMPTS);
            let full = Full {
                shape: &shape,
                rows: &rows,
                key,
            }
            .decide(&state, &params, now);

            let (result, rounds) = attempt(&mut host, now, params.clone());
            let read: usize = rounds
                .iter()
                .flatten()
                .map(|(read, n)| if read["kind"] == "count" { 1 } else { *n })
                .sum();
            assert!(read <= 7, "{at}: it read {read} rows");
            assert!(rounds.len() <= 2, "{at}: {rounds:?}");

            decided_as(
                &host,
                &shape,
                &full,
                (&rows, key),
                (&params, now, &result),
                &at,
            );

            regressed += usize::from(full.regressed);
            stuck += usize::from(full.stuck);
            waited += usize::from(full.nth > 2);
            exhausted += usize::from(full.exhausted);
        }
    }
    for (rule, times) in [
        ("neverRegress", regressed),
        ("stuckAfter", stuck),
        ("a backoff past its second wait", waited),
        ("exhaustion", exhausted),
        ("a key after exhaustion", returned),
    ] {
        assert!(times > 30, "{rule} decided {times} times");
    }
}
