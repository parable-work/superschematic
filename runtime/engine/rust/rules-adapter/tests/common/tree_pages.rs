//! The real `Tree` (#1360) over the same pages: its moves, its delete, its
//! restore and its purge on both databases, and two commands at once on
//! Postgres, whose locks keep a cycle out and a live row's parent live.

use superschematic_rules::{FieldSpec, RelationSpec};

use super::*;

fn tree() -> Core {
    superschematic_rules_behaviors::core()
}

/// The pages' layout with `Tree` in the place of the toy behavior.
fn tree_layout(config: Value, tenants: bool) -> Layout {
    let mut layout = layout(json!({}), tenants);
    let page = layout.types.get_mut("Page").expect("the page");
    page.uses = vec![Use {
        id: "Tree".into(),
        behavior: "Tree".into(),
        member: "tree".into(),
        anchor: None,
        fields: vec![OwnedField {
            name: "deletedWith".into(),
            column: Column::new("treeDeletedWith", "tree_deleted_with", "string"),
            value: false,
        }],
        shared: Vec::new(),
        operations: vec![
            Operation::new("moveTo", true),
            Operation::new("ancestors", false),
            Operation::new("subtree", false),
        ],
        tables: Vec::new(),
        view: Vec::new(),
    }];
    let mut parent = FieldSpec::new("parentId", "string");
    parent.relation = Some(RelationSpec {
        name: "parent".into(),
        type_name: "Page".into(),
    });
    page.spec = TypeSpec::new("Page")
        .with_field(FieldSpec::new("title", "string"))
        .with_field(parent)
        .with(UseSpec::on_type("Tree", config));
    layout
}

fn config() -> Value {
    json!({"parent": "parent", "label": "title", "maxDepth": 5, "trash": {"purgeAfterDays": 30}})
}

fn tree_operation(key: &str, name: &str, params: Value) -> Action {
    Action::Operation {
        key: key.into(),
        use_id: "Tree".into(),
        operation: name.into(),
        params,
    }
}

fn move_to(key: &str, parent: Option<&str>) -> Action {
    tree_operation(key, "moveTo", json!({"parent": parent}))
}

fn put_under(key: &str, parent: &str) -> Action {
    Action::Update {
        key: key.into(),
        patch: json!({"parentId": parent})
            .as_object()
            .cloned()
            .unwrap_or_default(),
        list_ops: Default::default(),
    }
}

/// p1 > p2 > p4, p1 > p3, and p9 beside them.
async fn plant(host: &Host<'_>, db: &mut Db) {
    for (key, parent) in [
        ("p1", None),
        ("p2", Some("p1")),
        ("p3", Some("p1")),
        ("p4", Some("p2")),
        ("p9", None),
    ] {
        db.run(host, create(key, parent)).await.expect("created");
    }
}

fn planted<'a>(host: &'a Host<'a>, db: &'a mut Db) -> Seeding<'a> {
    Box::pin(plant(host, db))
}

/// A veto's own code, or the refusal's.
fn why(outcome: Result<Executed, Error>) -> String {
    match outcome {
        Err(Error::Refused(refusal)) => {
            let refusal = serde_json::to_value(&refusal).expect("a refusal");
            let veto = refusal.pointer("/details/vetoCode");
            veto.or_else(|| refusal.get("code"))
                .and_then(Value::as_str)
                .map_or_else(|| refusal.to_string(), str::to_owned)
        }
        other => panic!("not refused: {other:?}"),
    }
}

impl Db {
    /// Every row as `key<parent`, a deleted one with `~` and its mark.
    async fn rows(&mut self) -> Vec<String> {
        self.text(
            "SELECT id || '<' || COALESCE(parent_id, '') || CASE WHEN deleted_at IS NULL THEN '' ELSE '~' || COALESCE(tree_deleted_with, '') END || CASE WHEN deleted_at IS NULL AND tree_deleted_with IS NOT NULL THEN '!' ELSE '' END FROM page ORDER BY id",
            &[],
        )
        .await
    }
}

#[tokio::test]
async fn the_moves_of_a_tree_keep_a_cycle_and_a_dead_parent_out() {
    async fn case(mut db: Db) {
        let (core, layout) = (tree(), tree_layout(config(), false));
        let host = Host::new(&core, &layout);
        plant(&host, &mut db).await;
        for action in [
            move_to("p1", Some("p4")),
            move_to("p1", Some("p1")),
            put_under("p1", "p2"),
        ] {
            assert_eq!(why(db.run(&host, action).await), "cycle");
        }
        // p9 > p1 > p2 > p4 is four levels; two more are one too many.
        db.run(&host, move_to("p1", Some("p9")))
            .await
            .expect("moved");
        for (key, parent) in [("q1", None), ("q2", Some("q1"))] {
            db.run(&host, create(key, parent)).await.expect("created");
        }
        assert_eq!(
            why(db.run(&host, move_to("q1", Some("p4"))).await),
            "too_deep"
        );
        db.run(&host, move_to("q2", Some("p4")))
            .await
            .expect("the fifth level");
        let above = db
            .run(&host, tree_operation("q2", "ancestors", json!({})))
            .await
            .expect("its path");
        assert_eq!(
            above.result,
            json!({"ancestors": [
                {"id": "p9", "label": "p9"}, {"id": "p1", "label": "p1"},
                {"id": "p2", "label": "p2"}, {"id": "p4", "label": "p4"}]})
        );
        let first = db
            .run(&host, tree_operation("p9", "subtree", json!({"limit": 3})))
            .await
            .expect("a page")
            .result;
        let ids = |page: &Value| -> Vec<String> {
            page["rows"]
                .as_array()
                .expect("rows")
                .iter()
                .map(|row| format!("{}@{}", row["id"].as_str().expect("a key"), row["depth"]))
                .collect()
        };
        assert_eq!(ids(&first), ["p1@1", "p2@2", "p3@2"]);
        let rest = db
            .run(
                &host,
                tree_operation("p9", "subtree", json!({"after": first["next"]})),
            )
            .await
            .expect("the rest")
            .result;
        assert_eq!(ids(&rest), ["p4@3", "q2@4"]);

        db.run(&host, move_to("p2", None))
            .await
            .expect("to the top");
        db.run(&host, delete("p3")).await.expect("deleted");
        assert_eq!(
            why(db.run(&host, move_to("q1", Some("p3"))).await),
            "not_found"
        );
        for action in [put_under("q1", "p3"), create("q3", Some("p3"))] {
            assert_eq!(why(db.run(&host, action).await), "parent_deleted");
        }
        assert_eq!(
            db.rows().await,
            ["p1<p9", "p2<", "p3<p1~", "p4<p2", "p9<", "q1<", "q2<p4"]
        );
    }
    on_both!(false, case);
}

#[tokio::test]
async fn a_tree_comes_back_whole_in_part_or_under_another_parent() {
    async fn case(mut db: Db) {
        let (core, layout) = (tree(), tree_layout(config(), false));
        let host = Host::new(&core, &layout);
        plant(&host, &mut db).await;
        // p3 was in the trash before p1's delete, and stays there.
        db.run(&host, delete("p3")).await.expect("deleted");
        db.run(&host, delete("p1")).await.expect("deleted");
        let deleted = ["p1<~", "p2<p1~p1", "p3<p1~", "p4<p2~p1", "p9<"];
        assert_eq!(db.rows().await, deleted);
        assert_eq!(db.armed().await, ["p1.purge", "p3.purge"]);
        db.run(&host, restore("p1", json!({})))
            .await
            .expect("restored");
        assert_eq!(db.rows().await, ["p1<", "p2<p1", "p3<p1~", "p4<p2", "p9<"]);
        assert_eq!(db.armed().await, ["p3.purge"]);

        // One taken along, its parent still deleted: at the top, with what
        // is below it.
        db.run(&host, delete("p1")).await.expect("deleted");
        assert_eq!(db.rows().await, deleted);
        assert_eq!(
            why(db
                .run(&host, restore("p2", json!({"parentId": "p1"})))
                .await),
            "parent_deleted"
        );
        db.run(&host, restore("p2", json!({})))
            .await
            .expect("restored");
        assert_eq!(db.rows().await, ["p1<~", "p2<", "p3<p1~", "p4<p2", "p9<"]);

        // Under another parent, which the caller names.
        db.run(&host, restore("p3", json!({"parentId": "p9"})))
            .await
            .expect("restored");
        db.run(&host, restore("p1", json!({"parentId": "p4"})))
            .await
            .expect("restored");
        assert_eq!(db.rows().await, ["p1<p4", "p2<", "p3<p9", "p4<p2", "p9<"]);
        assert_eq!(db.armed().await, Vec::<String>::new());
        assert_eq!(
            why(db.run(&host, restore("p1", json!({}))).await),
            "not_found"
        );
    }
    on_both!(false, case);
}

#[tokio::test]
async fn a_trees_purge_takes_the_deepest_first_a_bound_at_a_time() {
    async fn case(mut db: Db) {
        let mut bounded = config();
        bounded["maxRows"] = json!(3);
        let (core, layout) = (tree(), tree_layout(bounded, false));
        let host = Host::new(&core, &layout);
        plant(&host, &mut db).await;
        db.run(&host, create("p5", Some("p3")))
            .await
            .expect("created");
        // Four are below it, one more than a delete takes.
        assert_eq!(why(db.run(&host, delete("p1")).await), "too_many");
        assert_eq!(db.trash().await, Vec::<String>::new());
        db.run(&host, delete("p5")).await.expect("deleted");
        db.run(&host, delete("p1")).await.expect("deleted");
        for left in [vec!["p1", "p2"], vec![]] {
            assert!(db.due_of(&host, "Tree", "p1", "purge").await.ran());
            assert_eq!(db.trash().await, left);
        }
        assert_eq!(db.live().await, ["p9"]);
        assert_eq!(db.armed().await, Vec::<String>::new());
    }
    on_both!(false, case);
}

#[tokio::test]
async fn a_tree_is_not_deleted_past_what_its_caller_may_write() {
    async fn case(mut db: Db) {
        let (core, layout) = (tree(), tree_layout(config(), false));
        plant(&Host::new(&core, &layout), &mut db).await;
        for (key, audience) in [("p4", "read"), ("p9", "none")] {
            db.exec(
                "UPDATE page SET audience = %1 WHERE id = %2",
                &[Param::text(audience), Param::text(key)],
            )
            .await;
        }
        let postgres = db.is_postgres();
        let filter = move |compare: &'static str, value: &'static str| {
            move |_: &str, offset: usize| {
                Ok((
                    vec![format!(
                        "\"page\".\"audience\" {compare} {}",
                        p(postgres, offset + 1)
                    )],
                    vec![json!(value)],
                ))
            }
        };
        let host = Host::new(&core, &layout)
            .with_read_filter(filter("<>", "none"))
            .with_write_filter(filter("=", "write"));
        let before = db.rows().await;
        // p4 is two levels below p1, which the caller may write.
        for key in ["p1", "p2"] {
            assert_eq!(why(db.run(&host, delete(key)).await), "out_of_reach");
        }
        assert_eq!(
            why(db.run(&host, move_to("p3", Some("p4"))).await),
            "out_of_reach"
        );
        assert_eq!(
            why(db.run(&host, move_to("p3", Some("p9"))).await),
            "not_found"
        );
        assert_eq!(db.rows().await, before);
        db.run(&host, delete("p3")).await.expect("its own");
    }
    on_both!(false, case);
}

#[tokio::test]
async fn a_tree_of_a_thousand_rows_goes_comes_back_and_is_purged() {
    async fn case(mut db: Db) {
        let (core, layout) = (tree(), tree_layout(config(), false));
        let host = Host::new(&core, &layout);
        db.run(&host, create("top", None)).await.expect("created");
        for n in 1..1000 {
            let parent = if n < 10 {
                "top".to_owned()
            } else {
                format!("n{:04}", n / 10)
            };
            db.exec(
                "INSERT INTO page (id, title, parent_id) VALUES (%1, 'n', %2)",
                &[Param::text(format!("n{n:04}")), Param::text(parent)],
            )
            .await;
        }
        for round in 0..2 {
            db.run(&host, delete("top")).await.expect("deleted");
            assert_eq!(db.trash().await.len(), 1000);
            if round == 0 {
                db.run(&host, restore("top", json!({})))
                    .await
                    .expect("restored");
                assert_eq!(db.live().await.len(), 1000);
            }
        }
        assert!(db.due_of(&host, "Tree", "top", "purge").await.ran());
        assert_eq!(db.rows().await, Vec::<String>::new());
    }
    on_both!(false, case);
}

#[tokio::test]
async fn a_tree_ends_at_its_tenant() {
    async fn case(mut db: Db) {
        let (core, layout) = (tree(), tree_layout(config(), true));
        let (a, b) = (
            Host::new(&core, &layout).with_tenant(TENANT_A),
            Host::new(&core, &layout).with_tenant(TENANT_B),
        );
        for host in [&a, &b] {
            plant(host, &mut db).await;
        }
        db.run(&b, create("only-b", None)).await.expect("created");
        assert_eq!(
            why(db.run(&a, move_to("p9", Some("only-b"))).await),
            "not_found"
        );
        db.run(&a, delete("p1")).await.expect("deleted");
        let of = "SELECT SUBSTR(CAST(tenant_id AS TEXT), 1, 1) || CAST(COUNT(*) AS TEXT) || CASE WHEN deleted_at IS NULL THEN '' ELSE ' deleted' END FROM page GROUP BY tenant_id, deleted_at IS NULL, CASE WHEN deleted_at IS NULL THEN '' ELSE ' deleted' END ORDER BY 1";
        assert_eq!(db.text(of, &[]).await, ["a1", "a4 deleted", "b6"]);
        assert_eq!(why(db.run(&b, restore("p1", json!({}))).await), "not_found");
        assert!(db.due_of(&a, "Tree", "p1", "purge").await.ran());
        assert_eq!(db.text(of, &[]).await, ["a1", "b6"]);
    }
    on_both!(true, case);
}

async fn tree_race(first: Action, second: Action) -> (Vec<String>, Vec<String>, Option<Code>) {
    race_over(tree(), tree_layout(config(), false), planted, first, second).await
}

#[tokio::test]
async fn two_commands_at_once_leave_a_tree_with_no_cycle_and_no_dead_parent() {
    if common::pg::dsn("skipping the race: no database").is_none() {
        return;
    }
    // Each move alone closes no cycle, and the two together would.
    let (live, _, refused) = tree_race(move_to("p1", Some("p9")), move_to("p9", Some("p4"))).await;
    assert_eq!((live.len(), refused), (5, Some(Code::Vetoed)));
    // A move under a row whose delete came first, and the other way round.
    let (live, trash, refused) = tree_race(delete("p1"), move_to("p9", Some("p4"))).await;
    assert_eq!((live, trash.len()), (vec!["p9".to_owned()], 4));
    assert_eq!(refused, Some(Code::NotFound));
    let (live, trash, refused) = tree_race(move_to("p9", Some("p4")), delete("p1")).await;
    assert_eq!((live.len(), trash.len(), refused), (0, 5, None));
    // A create under a row of the deleted part.
    let (live, _, refused) = tree_race(delete("p1"), create("p5", Some("p4"))).await;
    assert_eq!((live, refused), (vec!["p9".to_owned()], Some(Code::Vetoed)));
    let (live, trash, refused) = tree_race(create("p5", Some("p4")), delete("p1")).await;
    assert_eq!(
        (live, trash.len(), refused),
        (vec!["p9".to_owned()], 5, None)
    );
    // Two deletes of one tree.
    let (_, trash, refused) = tree_race(delete("p2"), delete("p1")).await;
    assert_eq!(
        (trash, refused),
        (["p1", "p2", "p3", "p4"].map(str::to_owned).to_vec(), None)
    );
}
