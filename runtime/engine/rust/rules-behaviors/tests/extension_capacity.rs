//! Pool discovers a project's Capacity provider from its declaration.
//! The extension has no entry in the built-in list.

mod tables;

use std::collections::BTreeMap;

use serde_json::{json, Value};
use superschematic_rules::{
    Action, Behavior, Caller, Code, ConfigError, ConfigTarget, ContractQuery, Declaration,
    FieldSpec, Outcome, Row, SubRow, TypeSpec, UseSpec,
};
use superschematic_rules_behaviors::{capacity, core, pool};
use tables::Host;

struct Limit {
    malformed: bool,
}

impl Behavior for Limit {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("acme.Limit").contract(capacity::NAME)
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn answer(
        &self,
        _config: &(),
        query: &ContractQuery<'_>,
        row: &Row,
        _tables: &BTreeMap<String, Vec<SubRow>>,
        now: i64,
    ) -> Option<Value> {
        if query.contract != capacity::NAME || query.query != capacity::HAS_ROOM {
            return None;
        }
        assert_eq!(query.params, &json!({}));
        if self.malformed {
            return Some(json!({"room": "yes"}));
        }
        let until = row.own["freeAt"].as_i64().filter(|at| *at > now);
        Some(
            capacity::Room {
                room: until.is_none(),
                until,
            }
            .to_json(),
        )
    }
}

fn accounts(provider: Limit) -> Host {
    let spec = TypeSpec::new("Account")
        .with(UseSpec::on_type(
            "Pool",
            json!({"order":"rank", "permission":"accounts.pool"}),
        ))
        .with(UseSpec::on_type("acme.Limit", None))
        .with_field(FieldSpec::new("rank", "Generic.Int64"))
        .with_field(FieldSpec::new("freeAt", "Generic.Int64"));
    let mut host = Host::new(core().with(provider), [spec]);
    for (key, rank, free_at) in [("a", 1, 3000), ("b", 2, 2000)] {
        host.create(
            "Account",
            &alice(),
            0,
            key,
            json!({"rank":rank,"freeAt":free_at}),
        )
        .into_result()
        .unwrap();
    }
    host
}

fn alice() -> Caller {
    Caller::new("alice", ["accounts.pool"])
}

fn pick(host: &mut Host, now: i64) -> Outcome {
    host.run(
        "Account",
        &alice(),
        now,
        Action::TableOperation {
            use_id: "Pool".into(),
            operation: pool::PICK.into(),
            params: json!({}),
        },
    )
}

#[test]
fn pool_picks_only_members_the_extension_reports_open() {
    let mut host = accounts(Limit { malformed: false });
    let mut at = |now| pick(&mut host, now).into_result().unwrap().result;
    assert_eq!(at(1000), json!({"member": null, "until": 2000}));
    assert_eq!(at(2000)["member"]["key"], "b");
    assert_eq!(at(3000)["member"]["key"], "a");
}

#[test]
fn an_invalid_capacity_answer_is_a_defect() {
    let mut host = accounts(Limit { malformed: true });
    let err = pick(&mut host, 3000).into_result().unwrap_err();
    assert_eq!(err.code, Code::BehaviorError);
    assert!(
        err.message
            .contains("acme.Limit answered Capacity's hasRoom"),
        "{err:?}"
    );
}
