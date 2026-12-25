
/// What a run reads of its task through the agent routes, with its token,
/// while the person it acts for is a guest and while they are not (#1360).
async fn a_guests_run_reads_as_a_guest() {
    case("a run reads as a guest while the person it acts for is one");
    let w = world().await;
    let (a, boss) = (w.ids.a.clone(), w.ids.boss.clone());
    let run = w.ask("reviewer", &a, Some("nothing to do")).await;
    w.exited(&run).await;
    let mut answers = Vec::new();
    // The person's own row says what they are, read again at each request.
    for guest in [false, true, false, true] {
        w.update("Account", &boss, json!({ "guest": guest })).await;
        let principal = w.principal_of(&run).await;
        assert_eq!((principal.kind, principal.guest), (PrincipalKind::Agent, guest));
        assert_eq!(principal.acting_for.as_ref().map(|person| &person.subject), Some(&boss));
        let (status, row, problem) = w.mcp(&run, "read_task", json!({ "key": a })).await;
        assert_eq!(status, 200);
        assert_eq!(row["title"] == json!("Pump overhaul"), !guest, "{row} {problem}");
        answers.push(json!({ "guest": guest, "title": row["title"], "status": problem["status"] }));
    }
    // A guest's run reads a task that names the guest.
    w.update("Task", &a, json!({ "audience": "named", "audienceNamed": [boss] })).await;
    let (_, row, problem) = w.mcp(&run, "read_task", json!({ "key": a })).await;
    assert_eq!(row["title"], "Pump overhaul", "{problem}");
    // One whose person is gone reads as a guest too.
    w.update("Task", &a, json!({ "audience": "everyone", "audienceNamed": [] })).await;
    w.update("Account", &boss, json!({ "guest": false })).await;
    for (table, column) in [("user_role_grant", "user_id"), ("account", "id")] {
        let gone = format!("DELETE FROM {table} WHERE {column} = (SELECT id FROM account WHERE email = 'boss@example.test')");
        assert_eq!(w.backend.execute(&gone, &gone, &[]).await, 1, "{table}");
    }
    assert!(w.principal_of(&run).await.guest);
    answer("a guest's run", json!(answers));
    w.watch().await;
    w.drop().await;
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn guest_runs_end_to_end() {
    scoped(a_guests_run_reads_as_a_guest()).await;
}
