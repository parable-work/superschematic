//! `GuardRequest::call` through the core's public API (#1260): the call of
//! an operation a guard's request comes from, which an operation's own
//! request names and so does an update its handler makes of the row's own
//! fields, a caller's, one a use's code made on its row or on another, one
//! made as the caller's own and one a deadline made; each write names the
//! call its handler ran for and not the one around it, and a caller's
//! update and an `update_on` name none.

use std::collections::BTreeMap;

use serde_json::{json, Map, Value};

use superschematic_rules::{
    Action, Answer, Behavior, Caller, Command, ConfigError, ConfigTarget, Core, Cx, Declaration,
    GuardRequest, Hook, Outcome, ReadRequest, Refusal, Row, Source, TypeSpec, UseSpec, Veto, View,
};

// Scribe: `write` writes the row's title, and every other operation has
// another write it in turn, one way each; so does its deadline. Its guard
// vetoes an update to the title `held` and a write asked with the title
// `asked`, and says in the details whose write it was and by which call.
struct Scribe;

impl Behavior for Scribe {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Scribe")
            .operation("write", true)
            .operation("relay", true)
            .operation("relayAsCaller", true)
            .operation("reach", true)
            .operation("updateOn", true)
            .veto("seen")
            .arms_deadlines()
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn guard(&self, _view: &View<'_, ()>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        let (seen, writer) = match request {
            GuardRequest::Update { patch, writer, .. } => {
                (patch.get("title") == Some(&json!("held")), *writer)
            }
            GuardRequest::Operation { params, .. } => {
                (params.get("title") == Some(&json!("asked")), None)
            }
            _ => (false, None),
        };
        let call = request.call().map(|call| {
            json!([
                call.use_id,
                call.behavior,
                call.operation,
                call.caller,
                call.caller_type,
                call.fired,
                call.as_caller
            ])
        });
        let details = Map::from_iter([
            ("writer".to_owned(), json!(writer)),
            ("call".to_owned(), json!(call)),
        ]);
        Ok(seen.then(|| Veto::new("seen").with_code("seen").with_details(details)))
    }

    fn operation(&self, cx: &Cx<'_, ()>, name: &str, params: &Value) -> Hook<Value> {
        match name {
            "write" => cx.update(params).map(Value::Bool),
            "relay" => cx.call("Scribe", "write", params),
            "relayAsCaller" => cx.call_as_caller("Scribe", "write", params),
            "reach" => cx.call_on("Page", "p2", "Scribe", "write", params),
            _ => cx
                .update_on(cx.type_name(), cx.key().unwrap_or_default(), params)
                .map(Value::Bool),
        }
    }

    fn deadline(&self, cx: &Cx<'_, ()>, _name: &str, payload: &Value) -> Hook<()> {
        cx.call("Scribe", "write", payload).map(|_| ())
    }
}

// Pages: two rows of one type.
struct Pages(BTreeMap<String, Row>);

impl Source for Pages {
    fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
        match request {
            ReadRequest::Row { key, .. } => Ok(Answer::Row(self.0.get(key).cloned())),
            other => Err(Refusal::internal(format!(
                "no read of this kind: {other:?}"
            ))),
        }
    }
}

#[test]
fn a_guard_is_told_the_call_an_operations_own_write_comes_from() {
    let core = Core::new().with(Scribe);
    let spec = TypeSpec::new("Page").with(UseSpec::on_type("Scribe", None));
    let told = |action: Action| {
        let row = Row {
            own: Map::from_iter([("title".to_owned(), json!("Old"))]),
            owned: BTreeMap::new(),
            version: 1,
        };
        let mut pages = Pages(["p1", "p2"].map(|key| (key.to_owned(), row.clone())).into());
        let caller = Caller::new("alice", Vec::<String>::new());
        match core.drive(&spec, &Command::new(caller, 1_000_000, action), &mut pages) {
            Outcome::Refused(refusal) => {
                let details = refusal.details.expect("a veto's details");
                let veto = &details["vetoDetails"];
                json!([veto["writer"], veto["call"]])
            }
            Outcome::Changed(changes) => panic!("changed: {changes:?}"),
        }
    };
    let titled = |title: &str| Map::from_iter([("title".to_owned(), json!(title))]);
    let invoke = |operation: &str, title: &str| Action::Operation {
        key: "p1".into(),
        use_id: "Scribe".into(),
        operation: operation.into(),
        params: Value::Object(titled(title)),
    };
    let call = |caller: Value, caller_type: Value, fired: bool, as_caller: bool| {
        json!([
            "Scribe",
            "Scribe",
            "write",
            caller,
            caller_type,
            fired,
            as_caller
        ])
    };
    let wrote = |call: Value| json!(["Scribe", call]);

    // The operation's own request, and the write its handler makes.
    let callers = call(json!(null), json!(null), false, false);
    assert_eq!(told(invoke("write", "asked")), json!([null, callers]));
    assert_eq!(told(invoke("write", "held")), wrote(callers));
    // A write another operation's handler leads to comes from the call that
    // handler made, and not from the operation around it.
    assert_eq!(
        told(invoke("relay", "held")),
        wrote(call(json!("Scribe"), json!(null), false, false))
    );
    assert_eq!(
        told(invoke("relayAsCaller", "held")),
        wrote(call(json!("Scribe"), json!(null), false, true))
    );
    assert_eq!(
        told(invoke("reach", "held")),
        wrote(call(json!("Scribe"), json!("Page"), false, false))
    );
    let deadline = Action::Deadline {
        key: "p1".into(),
        use_id: "Scribe".into(),
        name: "later".into(),
        at: 1_000_000,
        payload: Value::Object(titled("held")),
    };
    assert_eq!(
        told(deadline),
        wrote(call(json!("Scribe"), json!(null), true, false))
    );
    // A caller's update, and one that runs as a caller's, come from none.
    let update = Action::Update {
        key: "p1".into(),
        patch: titled("held"),
        list_ops: BTreeMap::new(),
    };
    assert_eq!(told(update), json!([null, null]));
    assert_eq!(told(invoke("updateOn", "held")), json!([null, null]));
}
