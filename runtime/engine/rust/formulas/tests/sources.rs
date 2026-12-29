//! The evaluator's cases (#1314): the fixture the TypeScript and the Go
//! evaluator run too, and what is this host's alone.

use serde_json::{json, Map, Value};
use superschematic_formulas::{Error, Evaluator, FailureClass, Options, MAX_MEMORY_LIMIT_BYTES};

const FIXTURE: &str = include_str!("../../../testdata/formulas/sources.json");

fn object(value: Value) -> Map<String, Value> {
    match value {
        Value::Object(members) => members,
        other => panic!("{other} is no object"),
    }
}

// same holds two values equal to the bit: a number by the number it is, not
// by its text, and an object with its members in one order.
fn same(a: &Value, b: &Value) -> bool {
    match (a, b) {
        (Value::Number(a), Value::Number(b)) => {
            a.as_f64().map(f64::to_bits) == b.as_f64().map(f64::to_bits)
        }
        (Value::Array(a), Value::Array(b)) => {
            a.len() == b.len() && a.iter().zip(b).all(|(a, b)| same(a, b))
        }
        (Value::Object(a), Value::Object(b)) => {
            a.len() == b.len() && a.iter().zip(b).all(|((m, a), (n, b))| m == n && same(a, b))
        }
        (a, b) => a == b,
    }
}

#[test]
fn the_shared_sources_come_to_what_the_other_evaluators_give() {
    let fixture: Value = serde_json::from_str(FIXTURE).unwrap();
    let cases = fixture["cases"].as_array().unwrap();
    assert!(cases.len() > 80, "{} cases", cases.len());
    let mut wrong = Vec::new();
    for case in cases {
        let mut options = Options::default();
        let limit = |name: &str| case["limits"][name].as_u64();
        if let Some(steps) = limit("steps") {
            options.steps = steps;
        }
        if let Some(bytes) = limit("memoryLimitBytes") {
            options.memory_limit_bytes = usize::try_from(bytes).unwrap();
        }
        if let Some(bytes) = limit("maxResultBytes") {
            options.max_result_bytes = usize::try_from(bytes).unwrap();
        }
        let evaluator = Evaluator::with(options).unwrap();
        let source = case["source"].as_str().unwrap();
        let gave = evaluator.evaluate(source, &object(case["inputs"].clone()));
        let held = match (&gave, case.get("value")) {
            (Ok(value), Some(wanted)) => same(value, wanted),
            (Err(Error::Failed(failure)), None) => {
                case["error"]
                    == json!({"class": failure.class.as_str(), "message": failure.message})
            }
            _ => false,
        };
        if !held {
            wrong.push(format!("{}: {gave:?}", case["name"]));
        }
        // A check refuses what does not compile and nothing else.
        let compiles = case["error"]["class"] != "compile" && !source.starts_with("(() => { for");
        if evaluator.check(source).is_ok() != compiles {
            wrong.push(format!("{}: the check says otherwise", case["name"]));
        }
    }
    assert!(wrong.is_empty(), "{}", wrong.join("\n"));
}

#[test]
fn a_call_sees_nothing_of_another_whatever_stopped_it() {
    let evaluator = Evaluator::with(Options {
        steps: 2_000_000,
        memory_limit_bytes: 8 << 20,
        ..Options::default()
    })
    .unwrap();
    // Two thousand calls of a loop, a throw, an out of heap and a deep call
    // between one source and itself: its value and its steps are the same.
    let inputs = object(json!({"items": [{"price": 1.1, "count": 3}, {"price": 2.2, "count": 7}]}));
    let source = "({ items }) => items.map(i => i.price * i.count).reduce((a, b) => a + b, 0)";
    let first = evaluator.evaluate(source, &inputs).unwrap();
    for round in 0..200 {
        for stopped in [
            "() => { for (;;) {} }",
            "() => { throw 1; }",
            "() => { const kept = []; for (;;) kept.push(new Array(9999).fill(1)); }",
            "() => { const f = () => f(); f(); }",
        ] {
            if round % 20 == 0 {
                evaluator.evaluate(stopped, &Map::new()).unwrap_err();
            }
        }
        assert_eq!(evaluator.evaluate(source, &inputs).unwrap(), first);
    }
}

#[test]
fn threads_with_small_stacks_run_one_evaluator_at_once() {
    let evaluator = Evaluator::new().unwrap();
    std::thread::scope(|scope| {
        for tenant in 0..12_i64 {
            let evaluator = &evaluator;
            std::thread::Builder::new()
                .stack_size(128 * 1024)
                .spawn_scoped(scope, move || {
                    for call in 0..20_i64 {
                        let inputs = object(json!({"a": tenant * 1000 + call}));
                        assert_eq!(
                            evaluator.evaluate("({ a }) => a", &inputs),
                            Ok(json!(tenant * 1000 + call))
                        );
                        let deep = evaluator.evaluate("() => { const f = () => f(); f(); }", &inputs);
                        assert!(matches!(deep, Err(Error::Failed(failure)) if failure.class == FailureClass::Threw));
                    }
                })
                .unwrap();
        }
    });
}

#[test]
fn inputs_longer_than_the_heap_are_out_of_memory_and_a_heap_is_bounded() {
    let evaluator = Evaluator::with(Options {
        memory_limit_bytes: 4 << 20,
        ..Options::default()
    })
    .unwrap();
    let inputs = object(json!({"text": "x".repeat(5 << 20)}));
    let gave = evaluator.evaluate("({ text }) => text.length", &inputs);
    assert!(
        matches!(&gave, Err(Error::Failed(failure)) if failure.class == FailureClass::Memory),
        "{gave:?}"
    );
    let more = Evaluator::with(Options {
        memory_limit_bytes: MAX_MEMORY_LIMIT_BYTES + 1,
        ..Options::default()
    });
    assert!(matches!(more, Err(Error::Host(_))));
}

#[test]
fn every_host_holds_the_same_engine_and_its_licenses() {
    for (file, held) in [
        (
            "quickjs.wasm",
            &include_bytes!("../engine/quickjs.wasm")[..],
        ),
        ("LICENSE", &include_bytes!("../engine/LICENSE")[..]),
    ] {
        for host in ["typescript", "go"] {
            let path = format!(
                "{}/../../../formulas/{host}/engine/{file}",
                env!("CARGO_MANIFEST_DIR")
            );
            assert!(std::fs::read(&path).unwrap() == held, "{path} differs");
        }
    }
    // The other hosts run the prelude the engine carries.
    let wasm = include_bytes!("../engine/quickjs.wasm");
    assert!(wasm.ends_with(include_bytes!("../src/prelude.js")));
}
