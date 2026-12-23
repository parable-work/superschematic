//! Runtime mode keeps the files of a row in the bucket its host passes in
//! (D154, #1325): `rowfeatures_access_parity.json` holds it to a build's
//! answers (`common::rowfeatures`), and these to the row a file is of on
//! every path, to what the bucket holds, and to the objects no file names.

use std::sync::Arc;

use serde_json::{json, Value};
use superschematic_rules::{Caller, Code};
use superschematic_rules_handler::access::{system_caller, Policy};
use superschematic_rules_runtime::{Binaries, Publish, Runtime};

use super::audience::{create, does, host, http, lacks, of, refused, text, unseen, update, uuid};
use super::bucket::{sha256, MemoryBucket};
use super::rowfeatures::{code, publish};
use super::{document, key, Clock, Open};

fn person(n: u128) -> Caller {
    Caller::new(uuid(n), Vec::<String>::new())
}

/// Pages with levels and topics anyone reads, whose files `files` bounds.
fn wiki(files: Option<Value>) -> Value {
    let field = |name: &str, of: &str| json!({"name": name, "typeRef": {"name": of}});
    let mut types = json!({
        "Topic": {"name": "Topic", "role": "DBTable", "fields": [key(), field("title", "string")]},
        "Page": {"name": "Page", "role": "DBTable",
            "audience": {"owner": "owner", "levels": ["read", "edit"]},
            "fields": [key(), field("owner", "Identity.UUID"), field("title", "string")]}
    });
    if let Some(files) = files {
        types["Released"] = json!({"name": "Released", "role": "EmbeddedStruct",
            "queue": {"retries": 5}, "fields": []});
        types["Cleared"] = json!({"name": "Cleared", "role": "EmbeddedStruct",
            "queue": {"retries": 5}, "fields": []});
        for holder in ["Topic", "Page"] {
            types[holder]["attachments"] = files.clone();
            types[holder]["attachments"]["released"] = json!("Released");
            types[holder]["rowReferences"] = json!({"cleared": "Cleared"});
        }
    }
    document(types)
}

/// A request of a row's files.
fn files(kind: &str, (type_name, id): (&str, &str), more: Value) -> Value {
    let mut request = more;
    request["kind"] = json!(kind);
    request["type"] = json!(type_name);
    request["id"] = json!(id);
    request
}

fn begins(row: (&str, &str), name: &str, bytes: &[u8]) -> Value {
    files(
        "beginUpload",
        row,
        json!({"name": name, "mediaType": "text/plain", "size": bytes.len(), "sha256": sha256(bytes)}),
    )
}

/// A wiki whose owner holds a page a reader reads and an editor writes, one
/// it keeps, and a topic, each with a file.
struct Wiki {
    runtime: Runtime,
    bucket: Arc<MemoryBucket>,
    owner: Caller,
    reader: Caller,
    editor: Caller,
    topic: String,
    shared: String,
    kept: String,
    plan: String,
    secret: String,
}

impl Wiki {
    fn open(open: Open<'_>, binaries: &Binaries, bounds: Value) -> Wiki {
        let bucket = MemoryBucket::shared();
        let mut runtime = host(open, binaries, &Clock::now()).with_bucket(bucket.clone());
        publish(&mut runtime, wiki(Some(bounds)));
        let (owner, reader, editor) = (person(1), person(2), person(3));
        let mut make = |type_name: &str, data: Value| {
            text(&does(&mut runtime, &owner, create(type_name, data))["id"])
        };
        let topic = make("Topic", json!({"title": "Gardens"}));
        let shared = make(
            "Page",
            json!({"title": "Shared", "owner": of(&owner), "audience": "named",
                "audienceNamed": [of(&reader)], "audienceEdit": [of(&editor)]}),
        );
        let kept = make(
            "Page",
            json!({"title": "Kept", "owner": of(&owner), "audience": "private"}),
        );
        let mut at = Wiki {
            runtime,
            bucket,
            reader,
            editor,
            topic,
            shared: shared.clone(),
            kept: kept.clone(),
            plan: String::new(),
            secret: String::new(),
            owner: owner.clone(),
        };
        at.plan = at.attach(&owner, ("Page", &shared), "plan.txt", b"The plan.");
        at.secret = at.attach(&owner, ("Page", &kept), "secret.txt", b"The secret.");
        at
    }

    /// Uploads a file to a row, which it answers the id of.
    fn attach(&mut self, by: &Caller, row: (&str, &str), name: &str, bytes: &[u8]) -> String {
        let begun = does(&mut self.runtime, by, begins(row, name, bytes));
        assert_eq!(begun["attachment"]["state"], "pending");
        self.bucket.upload(&begun["upload"], bytes);
        let file = text(&begun["attachment"]["id"]);
        let completes = files("completeUpload", row, json!({"file": file}));
        assert_eq!(does(&mut self.runtime, by, completes)["state"], "ready");
        file
    }

    fn names(&mut self, by: &Caller, row: (&str, &str)) -> Vec<String> {
        let listed = does(&mut self.runtime, by, files("attachments", row, json!({})));
        listed
            .as_array()
            .expect("files")
            .iter()
            .map(|file| text(&file["name"]))
            .collect()
    }
}

/// A file is a read of its row and attaching one a write of it: a caller is
/// told nothing of the files of a row it may not read, by the row, by the
/// file's id under another row or by whence it was filed, and signs no URL.
pub fn files_hold_their_row(open: Open<'_>, binaries: &Binaries) {
    let mut at = Wiki::open(open, binaries, json!({}));
    let (owner, reader, editor) = (at.owner.clone(), at.reader.clone(), at.editor.clone());
    let (topic, shared, kept) = (at.topic.clone(), at.shared.clone(), at.kept.clone());
    let (plan, secret) = (at.plan.clone(), at.secret.clone());
    let page = ("Page", shared.as_str());
    let hidden = ("Page", kept.as_str());

    assert_eq!(at.names(&reader, page), ["plan.txt"]);
    let url = does(
        &mut at.runtime,
        &reader,
        files("download", page, json!({"file": plan})),
    );
    assert_eq!(at.bucket.download(&text(&url["url"])), b"The plan.");
    let asked = at.bucket.asked();

    // A row the caller may not read answers as one that is not there.
    let to_topic = json!({"table": "Topic", "key": topic});
    for request in [
        files("attachments", hidden, json!({})),
        files("download", hidden, json!({"file": secret})),
        begins(hidden, "mine.txt", b"Mine."),
        files("completeUpload", hidden, json!({"file": secret})),
        files(
            "captionAttachment",
            hidden,
            json!({"file": secret, "caption": "Mine"}),
        ),
        files(
            "fileAttachment",
            hidden,
            json!({"file": secret, "to": to_topic}),
        ),
        files("removeAttachment", hidden, json!({"file": secret})),
    ] {
        unseen(&mut at.runtime, &reader, &kept, &request);
    }
    // A file of another row is none of this one's, in the same words as one
    // that is nowhere.
    for kind in [
        "download",
        "completeUpload",
        "captionAttachment",
        "removeAttachment",
    ] {
        let mut said = |file: &str| {
            let request = files(kind, page, json!({"file": file}));
            let refusal = refused(&mut at.runtime, &editor, request);
            (refusal.code, refusal.message.replace(file, "it"))
        };
        assert_eq!(said(&secret), said(&uuid(0xfff)), "{kind}");
        assert_eq!(said(&secret).0, Code::NotFound, "{kind}");
    }
    // One the caller reads and may not write says which level it lacks.
    for request in [
        begins(page, "mine.txt", b"Mine."),
        files("completeUpload", page, json!({"file": plan})),
        files(
            "captionAttachment",
            page,
            json!({"file": plan, "caption": "Mine"}),
        ),
        files(
            "fileAttachment",
            page,
            json!({"file": plan, "to": to_topic}),
        ),
        files("removeAttachment", page, json!({"file": plan})),
        // What it is filed onto is written too.
        files("beginUpload", page, begins(page, "a.txt", b"a")),
    ] {
        lacks(&mut at.runtime, &reader, "edit", request);
    }
    let loose = at.attach(&reader, ("Topic", &topic), "loose.txt", b"Loose.");
    let onto = |to: &str| {
        files(
            "fileAttachment",
            ("Topic", topic.as_str()),
            json!({"file": loose, "to": {"table": "Page", "key": to}}),
        )
    };
    lacks(&mut at.runtime, &reader, "edit", onto(&shared));
    unseen(&mut at.runtime, &reader, &kept, &onto(&kept));
    // None of those asked the bucket for more than the upload did.
    assert_eq!(at.bucket.asked(), (asked.0 + 1, asked.1 + 1));

    // A file says which row it was filed from to who reads that row.
    does(
        &mut at.runtime,
        &owner,
        files(
            "fileAttachment",
            hidden,
            json!({"file": secret, "to": to_topic}),
        ),
    );
    let listed = |runtime: &mut Runtime, by: &Caller| {
        does(
            runtime,
            by,
            files("attachments", ("Topic", topic.as_str()), json!({})),
        )
    };
    let told = listed(&mut at.runtime, &owner);
    assert_eq!(told[1]["filedFrom"], format!("Page:{kept}:{secret}"));
    let untold = listed(&mut at.runtime, &reader);
    assert_eq!(untold[1]["name"], "secret.txt");
    assert!(!untold.to_string().contains(&kept), "{untold}");

    // An audience that narrows holds at once, an upload under way too.
    let begun = does(&mut at.runtime, &editor, begins(page, "late.txt", b"Late."));
    at.bucket.upload(&begun["upload"], b"Late.");
    does(
        &mut at.runtime,
        &owner,
        update(
            "Page",
            &shared,
            json!({"audience": "private", "audienceEdit": []}),
        ),
    );
    let asked = at.bucket.asked();
    for request in [
        files(
            "completeUpload",
            page,
            json!({"file": begun["attachment"]["id"]}),
        ),
        files("download", page, json!({"file": plan})),
        files("attachments", page, json!({})),
    ] {
        unseen(&mut at.runtime, &editor, &shared, &request);
    }
    assert_eq!(at.bucket.asked(), asked);
    assert_eq!(at.names(&system_caller(), page), ["plan.txt"]);
}

/// The routes and the tool make the requests a caller would, for whom an
/// agent run acts with leave to, and none of a type the policy refuses.
pub fn files_over_http_and_tools(open: Open<'_>, binaries: &Binaries) {
    let mut at = Wiki::open(open, binaries, json!({}));
    let (owner, reader) = (at.owner.clone(), at.reader.clone());
    let (topic, shared, kept) = (at.topic.clone(), at.shared.clone(), at.kept.clone());
    let (plan, secret) = (at.plan.clone(), at.secret.clone());
    let files_of = |id: &str| format!("/schemas/Page/instances/{id}/files");

    let of_kept = files_of(&kept);
    let onto = json!({"to": {"table": "Topic", "key": topic}});
    let declared = begins(("Page", &kept), "mine.txt", b"Mine.");
    for (method, path, body) in [
        ("GET", String::new(), None),
        ("POST", String::new(), Some(declared.clone())),
        ("GET", format!("/{secret}"), None),
        (
            "PATCH",
            format!("/{secret}"),
            Some(json!({"caption": "Mine"})),
        ),
        ("DELETE", format!("/{secret}"), None),
        ("POST", format!("/{secret}/complete"), None),
        ("POST", format!("/{secret}/file"), Some(onto.clone())),
    ] {
        let path = format!("{of_kept}{path}");
        let answer = http(&mut at.runtime, &reader, (method, &path), body, &[]);
        assert_eq!(answer.status, 404, "{method} {path}: {:?}", answer.json());
    }

    // The whole of a file's life through the routes, as its owner.
    let mut serves = |method: &str, path: &str, body: Option<Value>| {
        let path = format!("{}{path}", files_of(&shared));
        let answer = http(&mut at.runtime, &owner, (method, &path), body, &[]);
        assert_eq!(answer.status, 200, "{method} {path}: {:?}", answer.json());
        answer.json()["data"].clone()
    };
    let begun = serves("POST", "", Some(declared));
    at.bucket.upload(&begun["upload"], b"Mine.");
    let file = text(&begun["attachment"]["id"]);
    let ready = serves("POST", &format!("/{file}/complete"), None);
    assert_eq!(
        (&ready["state"], &ready["key"]),
        (&json!("ready"), &json!(shared))
    );
    let named = serves(
        "PATCH",
        &format!("/{file}"),
        Some(json!({"caption": "Ours"})),
    );
    assert_eq!(named["caption"], "Ours");
    let filed = serves("POST", &format!("/{file}/file"), Some(onto));
    assert_eq!(
        (&filed["table"], &filed["key"]),
        (&json!("Topic"), &json!(topic))
    );
    let signed = serves("GET", &format!("/{file}"), None);
    assert_eq!(at.bucket.download(&text(&signed["url"])), b"Mine.");
    assert_eq!(serves("DELETE", &format!("/{file}"), None), true);
    assert_eq!(serves("GET", "", None).as_array().map(Vec::len), Some(1));

    // Whom a run acts for widens what it reads, with leave to alone.
    let acting = [("Acting-For", of(&reader))];
    let run = Caller::new(uuid(9), Vec::<String>::new()).of_kind("agent");
    let allowed = Caller::new(uuid(9), ["actFor"]).of_kind("agent");
    let mut read = |caller: &Caller, more: &[(&str, &str)]| {
        let path = format!("{}/{plan}", files_of(&shared));
        http(&mut at.runtime, caller, ("GET", &path), None, more).status
    };
    assert_eq!(read(&run, &[]), 404);
    assert_eq!(read(&run, &acting), 403);
    assert_eq!(read(&allowed, &acting), 200);

    let mut call = |id: &str| {
        let arguments = json!({"id": id});
        at.runtime
            .call_tool(
                &reader,
                "page_attachments",
                arguments.as_object().expect("arguments"),
            )
            .expect("the tools")
            .expect("a tool offered")
    };
    assert_eq!(call(&shared).expect("files")[0]["name"], "plan.txt");
    assert_eq!(call(&kept).expect_err("a row kept").code, Code::NotFound);
}

/// The policy answers for the type of each row a request writes or reads,
/// before the row's audience.
pub fn a_policy_answers_for_a_files_types(open: Open<'_>, binaries: &Binaries) {
    let at = Wiki::open(open, binaries, json!({}));
    let (owner, topic, shared, plan) = (at.owner.clone(), at.topic, at.shared, at.plan);
    let bucket = at.bucket.clone();
    drop(at.runtime);
    let policy = |rule: Value| {
        Policy::from_json(&json!({"rules": [rule, {"allow": true}]})).expect("a policy")
    };
    let page = ("Page", shared.as_str());
    let onto = json!({"file": plan, "to": {"table": "Topic", "key": topic}});
    let mut runtime = host(open, binaries, &Clock::now())
        .with_bucket(bucket.clone())
        .with_policy(policy(
            json!({"schema": "Page", "subject": of(&owner), "allow": false}),
        ));
    for request in [
        files("attachments", page, json!({})),
        files("download", page, json!({"file": plan})),
        begins(page, "a.txt", b"a"),
        files("fileAttachment", page, onto.clone()),
    ] {
        assert_eq!(refused(&mut runtime, &owner, request).status, 403);
    }
    let tools = runtime.tools(&owner).expect("the tools");
    let offered = |name: &str| tools.iter().any(|tool| tool["tool"]["name"] == name);
    assert!(offered("topic_attachments") && !offered("page_attachments"));
    drop(runtime);

    // One that may read and not write, and one that may not write where a
    // file goes.
    let mut runtime = host(open, binaries, &Clock::now())
        .with_bucket(bucket)
        .with_policy(policy(
            json!({"schema": "Topic", "action": "write", "subject": of(&owner), "allow": false}),
        ));
    let onto = files("fileAttachment", page, onto);
    assert_eq!(refused(&mut runtime, &owner, onto).status, 403);
    let topic = ("Topic", topic.as_str());
    does(&mut runtime, &owner, files("attachments", topic, json!({})));
    let begins = begins(topic, "a.txt", b"a");
    assert_eq!(refused(&mut runtime, &owner, begins).status, 403);
}

/// A completed file is what the bucket holds, whatever was declared, and a
/// row holds what its declaration bounds.
pub fn an_upload_is_held_to_what_the_bucket_holds(open: Open<'_>, binaries: &Binaries) {
    let bounds = json!({"maxFileBytes": 32, "maxRowBytes": 48, "maxFiles": 3,
        "mediaTypes": ["text/*", "image/png"]});
    let mut at = Wiki::open(open, binaries, bounds);
    let owner = at.owner.clone();
    let topic = at.topic.clone();
    let row = ("Topic", topic.as_str());

    let mut uploads = |media_type: &str, declared: &[u8], sent: Option<&[u8]>| {
        let mut request = begins(row, "a.txt", declared);
        request["mediaType"] = json!(media_type);
        let begun = match at.runtime.answer(&owner, &request) {
            Ok(begun) => begun,
            Err(refusal) => return (code(&refusal), String::new()),
        };
        if let Some(sent) = sent {
            at.bucket.upload(&begun["upload"], sent);
        }
        let file = text(&begun["attachment"]["id"]);
        let completes = files("completeUpload", row, json!({"file": file}));
        (code(&refused(&mut at.runtime, &owner, completes)), file)
    };
    let markup = b"<html><script>1</script>";
    let mut removed = Vec::new();
    for (media_type, declared, sent, wanted) in [
        (
            "text/plain",
            b"four".as_slice(),
            b"fourteen".as_slice(),
            "mismatch",
        ),
        ("text/plain", b"four", b"flow", "mismatch"),
        ("image/png", markup, markup, "media_type_mismatch"),
    ] {
        let (said, file) = uploads(media_type, declared, Some(sent));
        assert_eq!(said, wanted);
        removed.push(file);
    }
    assert_eq!(uploads("text/plain", &[b'a'; 33], None).0, "too_large");
    assert_eq!(uploads("application/zip", b"zip", None).0, "media_type");
    // One with no bytes yet may be completed again once they are there.
    let (said, waiting) = uploads("text/plain", b"late", None);
    assert_eq!(said, "not_uploaded");
    for file in removed {
        let completes = files("completeUpload", row, json!({"file": file}));
        assert_eq!(refused(&mut at.runtime, &owner, completes).status, 404);
    }
    let download = files("download", row, json!({"file": waiting}));
    let refusal = refused(&mut at.runtime, &owner, download);
    assert_eq!(code(&refusal), "not_ready");
    assert!(at.names(&owner, row).is_empty());
    let gone = files("removeAttachment", row, json!({"file": waiting}));
    does(&mut at.runtime, &owner, gone);

    // The row's own bounds, over HTTP by the code a build answers.
    at.attach(&owner, row, "one.txt", &[b'1'; 32]);
    let path = format!("/schemas/Topic/instances/{topic}/files");
    let full = begins(row, "two.txt", &[b'2'; 17]);
    let answer = http(&mut at.runtime, &owner, ("POST", &path), Some(full), &[]);
    assert_eq!(
        (answer.status, &answer.json()["code"]),
        (422, &json!("row_full")),
        "{:?}",
        answer.json()
    );
    for name in ["two.txt", "three.txt"] {
        at.attach(&owner, row, name, b"2");
    }
    let refusal = refused(&mut at.runtime, &owner, begins(row, "four.txt", b"4"));
    assert_eq!(code(&refusal), "row_full");
}

/// The background deletes an object once no file names it: of a file
/// removed, of a row deleted, and never one another row's file names.
pub fn an_object_goes_with_its_last_file(open: Open<'_>, binaries: &Binaries) {
    let mut at = Wiki::open(open, binaries, json!({}));
    let owner = at.owner.clone();
    let (topic, shared, kept, plan) = (
        at.topic.clone(),
        at.shared.clone(),
        at.kept.clone(),
        at.plan.clone(),
    );
    let held = |at: &mut Wiki| {
        at.runtime.run_due().expect("the background");
        at.bucket.len()
    };
    assert_eq!(held(&mut at), 2);
    let page = ("Page", shared.as_str());
    let to = json!({"table": "Topic", "key": topic});
    let filed = does(
        &mut at.runtime,
        &owner,
        files("fileAttachment", page, json!({"file": plan, "to": to})),
    );
    does(
        &mut at.runtime,
        &owner,
        files("removeAttachment", page, json!({"file": plan})),
    );
    assert_eq!(held(&mut at), 2);
    let copy = files(
        "removeAttachment",
        ("Topic", topic.as_str()),
        json!({"file": filed["id"]}),
    );
    does(&mut at.runtime, &owner, copy);
    // A request's own background leaves the bucket to the server's.
    assert_eq!(at.bucket.len(), 2);
    assert_eq!(held(&mut at), 1);
    // A file goes with its row, whose delete is not held up by a bucket
    // that is away.
    at.attach(&owner, ("Topic", &topic), "more.txt", b"More.");
    at.bucket.fail_deletes(1);
    for (type_name, id) in [("Page", &kept), ("Topic", &topic)] {
        let delete = json!({"kind": "delete", "type": type_name, "id": id});
        does(&mut at.runtime, &owner, delete);
    }
    assert_eq!(held(&mut at), 1);
}

/// A table with rows takes files, changes what it takes and drops them, on
/// a server whose host passed it a bucket: another plans and publishes no
/// type with files, and serves those there are without their bytes.
pub fn a_publish_adds_and_drops_files(open: Open<'_>, binaries: &Binaries) {
    let clock = Clock::now();
    let mut bare = host(open, binaries, &clock);
    publish(&mut bare, wiki(None));
    let owner = person(1);
    let made = does(&mut bare, &owner, create("Topic", json!({"title": "One"})));
    let topic = text(&made["id"]);
    let row = ("Topic", topic.as_str());
    let refusal = bare
        .publish(&Publish::of(vec![wiki(Some(json!({})))]))
        .expect_err("no bucket");
    assert_eq!(refusal.code, Code::InvalidSchema);
    for word in ["@attachments", "Page, Topic", "bucket"] {
        assert!(refusal.message.contains(word), "{refusal:?}");
    }
    drop(bare);

    let bucket = MemoryBucket::shared();
    let mut runtime = host(open, binaries, &clock).with_bucket(bucket.clone());
    let processed = json!({"sanitize": {"stripExif": true}});
    let refusal = runtime
        .publish(&Publish::of(vec![wiki(Some(processed))]))
        .expect_err("no processor");
    assert!(refusal.message.contains("processor"), "{refusal:?}");
    publish(&mut runtime, wiki(Some(json!({}))));
    let begun = does(&mut runtime, &owner, begins(row, "a.txt", b"a"));
    bucket.upload(&begun["upload"], b"a");
    let named = json!({"file": begun["attachment"]["id"]});
    does(
        &mut runtime,
        &owner,
        files("completeUpload", row, named.clone()),
    );
    // Another server that follows the publish, whose host passed no bucket.
    let mut bare = host(open, binaries, &clock);
    let listed = does(&mut bare, &owner, files("attachments", row, json!({})));
    assert_eq!(listed[0]["name"], "a.txt");
    let refusal = refused(&mut bare, &owner, files("download", row, named.clone()));
    assert_eq!(refusal.status, 500, "{refusal:?}");
    drop(bare);

    publish(&mut runtime, wiki(Some(json!({"mediaTypes": ["image/*"]}))));
    let refusal = refused(&mut runtime, &owner, begins(row, "b.txt", b"b"));
    assert_eq!(code(&refusal), "media_type");
    does(&mut runtime, &owner, files("download", row, named));

    publish(&mut runtime, wiki(None));
    refused(&mut runtime, &owner, files("attachments", row, json!({})));
    runtime.run_due().expect("the background");
    publish(&mut runtime, wiki(Some(json!({}))));
    let listed = does(&mut runtime, &owner, files("attachments", row, json!({})));
    assert_eq!(listed, json!([]));
}

/// An upload never completed is released, and a delete the bucket failed is
/// made again; `run` runs statements that move the clock of what waits.
pub fn an_upload_never_completed_is_released(
    open: Open<'_>,
    binaries: &Binaries,
    run: &mut dyn FnMut(&str),
) {
    let mut at = Wiki::open(open, binaries, json!({}));
    let owner = at.owner.clone();
    let topic = at.topic.clone();
    let row = ("Topic", topic.as_str());
    let begun = does(&mut at.runtime, &owner, begins(row, "late.txt", b"Late."));
    at.bucket.upload(&begun["upload"], b"Late.");
    at.runtime.run_due().expect("the background");
    assert_eq!(at.bucket.len(), 3, "an upload under way is kept");

    run("UPDATE topic_attachments SET expires_at = '2020-01-01T00:00:00.000Z' WHERE state = 'pending';");
    let named = json!({"file": begun["attachment"]["id"]});
    let completes = files("completeUpload", row, named.clone());
    let refusal = refused(&mut at.runtime, &owner, completes);
    assert_eq!(code(&refusal), "expired");

    let due =
        "UPDATE released_queue SET due_at = '2020-01-01T00:00:00.000Z' WHERE state = 'ready';";
    run(due);
    // The upload's own message, and that of its file's row, which goes.
    at.bucket.fail_deletes(2);
    at.runtime.run_due().expect("the background");
    assert_eq!(at.bucket.len(), 3, "the bucket was away");
    run(due);
    at.runtime.run_due().expect("the background");
    assert_eq!(at.bucket.len(), 2);
    let gone = refused(
        &mut at.runtime,
        &owner,
        files("removeAttachment", row, named),
    );
    assert_eq!(gone.code, Code::NotFound);
}
