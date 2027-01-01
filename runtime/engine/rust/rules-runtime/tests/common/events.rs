//! Runtime event cursors across independent connections.
use super::{audience, document, host, key, Clock, Open};
use serde_json::{json, Value};
use superschematic_rules::Caller;
use superschematic_rules_handler::access::system_caller;
use superschematic_rules_handler::events::EventsQuery;
use superschematic_rules_handler::http::HttpRequest;
use superschematic_rules_runtime::{Binaries, Publish, Runtime, Served};

fn schema() -> Value {
    let moderated = |name: &str| {
        json!({"name": name, "role": "DBTable", "fields": [
            key(),
            {"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true},
            {"name": "body", "typeRef": {"name": "string"}}
        ], "behaviors": [{"name": "Moderation", "implements": true, "config": {
            "reasons": ["spam"], "moderatorPermission": "books.moderate",
            "tombstoneField": "body", "authorField": "owner"
        }}]})
    };
    document(json!({"Book": moderated("Book"), "Note": moderated("Note")}))
}

fn report(runtime: &mut Runtime, name: &str) -> String {
    let caller = system_caller();
    let data = json!({"owner": audience::uuid(1), "body": "text"});
    let row = audience::does(runtime, &caller, audience::create(name, data));
    let id = audience::text(&row["id"]);
    let op = audience::operation(name, &id, "Moderation", "report", json!({"reason": "spam"}));
    audience::does(runtime, &caller, op);
    id
}

fn page(runtime: &mut Runtime, after: &str) -> Value {
    let caller = system_caller();
    let path = format!("/events?limit=1&after={after}");
    let answer = audience::http(runtime, &caller, ("GET", &path), None, &[]);
    assert_eq!(answer.status, 200, "{:?}", answer.json());
    answer.json()["data"].clone()
}

fn stream(a: &mut Runtime) -> (EventsQuery, Caller, i64) {
    let caller = system_caller();
    // Open the stream at the first commit, as the server does before it
    // starts polling. The other server then writes an earlier timestamp.
    let request = HttpRequest {
        method: "GET".into(),
        path: "/namespaces/default/events".into(),
        query: "after=head".into(),
        headers: vec![("Accept".into(), "text/event-stream".into())],
        body: None,
    };
    let Served::Stream {
        query,
        caller: reader,
    } = a.http(Some(&caller), &request, "stream")
    else {
        panic!("expected an event stream");
    };
    let start = query.start(a.events_head_as(query.namespace(), &reader).unwrap());
    (query, reader, start)
}

fn prune(a: &mut Runtime) {
    let prune = "DELETE FROM book_event_queue";
    if let Some(db) = a.sqlite() {
        assert_eq!(db.execute(prune, []).unwrap(), 1);
    }
    #[cfg(feature = "postgres")]
    if let Some(db) = a.postgres_client() {
        assert_eq!(db.execute(prune, &[]).unwrap(), 1);
    }
}

/// Event cursors follow commits across tables and servers, even if the
/// second writer's clock is behind and the first event is later pruned.
pub fn cursors(open: Open<'_>, binaries: &Binaries) {
    let slow = Clock::now();
    let fast = Clock::now();
    fast.advance(3_600_000);
    let mut a = host(open, binaries, &fast);
    a.publish(&Publish::of(vec![schema()])).expect("publish");
    let mut b = host(open, binaries, &slow);
    let book = report(&mut a, "Book");
    let first = page(&mut b, "0");
    assert_eq!(first["events"][0]["instanceId"], book, "{first}");
    let cursor = first["next"].as_i64().expect("first cursor");
    assert_eq!(first["events"][0]["cursor"], cursor);
    assert_eq!(first["more"], false);

    let (query, reader, start) = stream(&mut a);
    assert_eq!(start, cursor);

    let note = report(&mut b, "Note");
    let second = page(&mut a, &cursor.to_string());
    assert_eq!(second["events"][0]["instanceId"], note, "{second}");
    assert_eq!(second["events"][0]["payload"]["reportedAt"], slow.get());
    let next = second["next"].as_i64().expect("second cursor");
    assert!(next > cursor);
    assert_eq!(second["events"][0]["cursor"], next);
    assert_eq!(second["more"], false);
    let limited = page(&mut b, "0");
    assert_eq!(limited["events"], first["events"]);
    assert_eq!(limited["next"], cursor);
    assert_eq!(limited["more"], true);
    let head = page(&mut b, "head");
    assert_eq!(head, json!({"events": [], "next": next, "more": false}));
    let read_one = |runtime: &mut Runtime, cursor: i64, id: &str| {
        let (events, next) = runtime.events_since(&reader, &query, cursor).unwrap();
        assert_eq!(events.len(), 1);
        assert_eq!(events[0].id, id);
        assert_eq!(events[0].seq, next);
        next
    };
    let resumed = read_one(&mut a, start, &note);
    assert_eq!(resumed, next);

    prune(&mut a);
    assert_eq!(page(&mut b, "0"), second);
    assert_eq!(b.events_head().unwrap(), next);
    assert_eq!(page(&mut b, &cursor.to_string()), second);
    assert_eq!(page(&mut b, &next.to_string()), head);

    let another = report(&mut b, "Book");
    let last = read_one(&mut a, resumed, &another);
    assert!(last > resumed);

    upgrade(open, binaries, &mut a, &another, &note);
}

fn upgrade(open: Open<'_>, binaries: &Binaries, a: &mut Runtime, another: &str, note: &str) {
    // Simulate a pre-index database with both queues populated. The
    // legacy order has the Book first despite its later commit.
    let legacy = "UPDATE book_event_queue SET at = 1;
                  UPDATE note_event_queue SET at = 2;
                  DROP TABLE superschematic_event_log;";
    let postgres = a.sqlite().is_none();
    if let Some(db) = a.sqlite() {
        db.execute_batch(
            "DROP TRIGGER superschematic_event_insert_book_event_queue;
                          DROP TRIGGER superschematic_event_delete_book_event_queue;
                          DROP TRIGGER superschematic_event_insert_note_event_queue;
                          DROP TRIGGER superschematic_event_delete_note_event_queue;",
        )
        .unwrap();
        db.execute_batch(legacy).unwrap();
    }
    #[cfg(feature = "postgres")]
    if let Some(db) = a.postgres_client() {
        db.batch_execute(
            "DROP TRIGGER superschematic_index_event ON book_event_queue;
                          DROP TRIGGER superschematic_index_event ON note_event_queue;
                          DROP FUNCTION superschematic_index_event();",
        )
        .unwrap();
        db.batch_execute(legacy).unwrap();
    }
    let mut upgraded = host(open, binaries, &Clock::now());
    if postgres {
        upgraded
            .publish(&Publish::of(vec![schema()]))
            .expect("re-publish for the migrator's grants");
    }
    assert_eq!(page(&mut upgraded, "0")["events"][0]["instanceId"], another);
    assert_eq!(page(&mut upgraded, "1")["events"][0]["instanceId"], note);
    assert_eq!(upgraded.events_head().unwrap(), 2);

    // A filter can span several index windows before the next match.
    let many = "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<260)
                INSERT INTO book_event_queue (row_key, use_id, kind, at, payload)
                SELECT row_key, use_id, kind, at, payload FROM book_event_queue CROSS JOIN n";
    if let Some(db) = upgraded.sqlite() {
        db.execute_batch(many).unwrap();
    }
    #[cfg(feature = "postgres")]
    if let Some(db) = upgraded.postgres_client() {
        db.batch_execute(many).unwrap();
    }
    let newest = report(&mut upgraded, "Note");
    let filtered = page(&mut upgraded, "2&schema=Note");
    assert_eq!(filtered["events"][0]["instanceId"], newest);
    assert_eq!(filtered["more"], false);
    assert_eq!(filtered["next"], upgraded.events_head().unwrap());
}
