//! Runtime mode serves a type whose rows may be public or be opened by a
//! share link (`@audience({ public, links })`, #1360): who a member, a
//! guest, a share link with nobody signed in and an agent run read, write
//! and find, as a compiled server's repositories admit them
//! (`rules-runtime`'s `audience_tests`, which holds the two conditions to
//! each other). The database's triggers resolve each row; the host resolves
//! a request's links and gives their ids among the caller's teams.

use serde_json::{json, Value};
use superschematic_rules::{Caller, Code};
use superschematic_rules_runtime::{Binaries, Drain, Publish, Runtime};

use super::audience::{
    create, does, get, host, http, lacks, needs, of, operation, refused, text, unseen, update, uuid,
};
use super::{document, key, Clock, Open};

/// The id that stands for every member, in its wire form.
const MEMBERS: &str = "00000000-0000-8000-8000-000000000e01";

fn person(n: u128) -> Caller {
    Caller::new(uuid(n), Vec::<String>::new())
}

/// Pages under one another that may be public or be opened by a link, notes
/// a link opens, a board everyone reads, and a label of a page, with no
/// audience.
fn pages() -> Value {
    let field = |name: &str, of: &str| json!({"name": name, "typeRef": {"name": of}});
    let to = |name: &str, target: &str| json!({"name": name, "typeRef": {"name": target}, "relation": {"type": target, "onDelete": "SET NULL"}});
    let owner = || field("owner", "Identity.UUID");
    document(json!({
        "ShareLink": {"name": "ShareLink", "role": "DBTable", "shareLinks": {}, "fields": []},
        "Indexing": {"name": "Indexing", "role": "EmbeddedStruct", "queue": {"retries": 1}, "fields": []},
        "Page": {"name": "Page", "role": "DBTable",
            "audience": {"owner": "owner", "inheritFrom": "parent", "default": "private",
                "levels": ["read", "comment", "edit"], "sharePermission": "pages.share", "operationLevels": {"Comments.pin": "edit"},
                "public": true, "links": "ShareLink"},
            "searchable": {"title": "title", "queue": "Indexing"},
            "rowReferences": {"tables": ["Page"]},
            "behaviors": [
                {"name": "Comments", "implements": true, "config": {}},
                {"name": "Moderation", "implements": true, "config": {"reasons": ["spam"],
                    "moderatorPermission": "pages.moderate", "tombstoneField": "title", "authorField": "owner"}}
            ],
            "fields": [key(), owner(), field("title", "string"), to("parent", "Page")]},
        "Note": {"name": "Note", "role": "DBTable",
            "audience": {"owner": "owner", "default": "everyone", "levels": ["read", "edit"], "links": "ShareLink"},
            "fields": [key(), owner(), field("title", "string")]},
        "Board": {"name": "Board", "role": "DBTable", "audience": {"owner": "owner", "default": "everyone"},
            "fields": [key(), owner(), field("title", "string")]},
        "Label": {"name": "Label", "role": "DBTable",
            "fields": [key(), field("title", "string"), to("page", "Page")]}
    }))
}

/// The rows of the pages, by what each is, and who asks for them.
struct Shared {
    runtime: Runtime,
    owner: Caller,
    member: Caller,
    guest: Caller,
    /// The share link with nobody signed in.
    link: Caller,
    ids: std::collections::BTreeMap<&'static str, String>,
}

impl Shared {
    fn open(open: Open<'_>, binaries: &Binaries) -> Shared {
        let mut runtime = host(open, binaries, &Clock::now()).with_drain(Drain::WhenAsked);
        runtime
            .publish(&Publish::of(vec![pages()]))
            .expect("the pages publish");
        let (owner, member) = (person(1), person(2));
        let guest = person(3).of_kind("guest");
        let link = person(4).of_kind("link");
        let mut ids = std::collections::BTreeMap::new();
        for (name, type_name, data) in [
            ("public", "Page", json!({"audience": "public"})),
            (
                "everyones",
                "Page",
                json!({"audience": "everyone", "audienceEveryone": "edit"}),
            ),
            ("kept", "Page", json!({"audience": "private"})),
            (
                "guests",
                "Page",
                json!({"audience": "named", "audienceNamed": [of(&guest)]}),
            ),
            (
                "linked",
                "Page",
                json!({"audience": "named", "audienceComment": [of(&link)]}),
            ),
            (
                "below",
                "Page",
                json!({"audience": "inherit", "parentId": "$public"}),
            ),
            ("note", "Note", json!({})),
            (
                "linked note",
                "Note",
                json!({"audience": "named", "audienceEdit": [of(&link)]}),
            ),
            ("board", "Board", json!({})),
            ("label", "Label", json!({"pageId": "$everyones"})),
            ("public label", "Label", json!({"pageId": "$public"})),
        ] {
            let mut data = data;
            data["title"] = json!(name);
            if type_name != "Label" {
                data["owner"] = json!(of(&owner));
            }
            for member in ["parentId", "pageId"] {
                if let Some(named) = data[member].as_str().map(|id| id[1..].to_owned()) {
                    data[member] = json!(ids[named.as_str()]);
                }
            }
            let made = does(&mut runtime, &owner, create(type_name, data));
            ids.insert(name, text(&made["id"]));
        }
        Shared {
            runtime,
            owner,
            member,
            guest,
            link,
            ids,
        }
    }

    fn id(&self, name: &str) -> String {
        self.ids[name].clone()
    }

    /// The titles a caller lists of a type, which an aggregate counts alike.
    fn titles(&mut self, caller: &Caller, type_name: &str, filter: Value) -> Vec<String> {
        let listed = does(
            &mut self.runtime,
            caller,
            json!({"kind": "list", "type": type_name, "filter": filter}),
        );
        let mut titles: Vec<String> = listed["items"]
            .as_array()
            .expect("items")
            .iter()
            .map(|row| text(&row["title"]))
            .collect();
        titles.sort();
        let counted = does(
            &mut self.runtime,
            caller,
            json!({"kind": "aggregate", "type": type_name, "filter": filter,
                "measures": [{"name": "rows", "op": "count"}]}),
        );
        assert_eq!(
            counted
                .pointer("/groups/0/measures/rows")
                .cloned()
                .unwrap_or(json!(0)),
            json!(titles.len()),
            "{type_name} {counted}"
        );
        titles
    }
}

/// Each kind of caller reads the rows its table says: a list and its count,
/// a get, a filter through a relation, a search, and an answer about a row
/// it may not read that is the answer about none.
pub fn guests_and_links_read_what_is_theirs(open: Open<'_>, binaries: &Binaries) {
    let mut at = Shared::open(open, binaries);
    at.runtime.run_due().expect("the background");
    let link_id = text(&json!(of(&at.link)));
    let mut guest_with_link = at.guest.clone();
    guest_with_link.teams = vec![link_id.clone()];
    let run = |for_whom: &Caller| {
        person(9)
            .of_kind("agent")
            .acting_for(of(for_whom).to_owned())
    };
    let everything = ["below", "everyones", "guests", "kept", "linked", "public"];
    type Asks<'a> = (&'a str, Caller, &'a [&'a str], &'a [&'a str], bool, bool);
    let callers: Vec<Asks> = vec![
        (
            "its owner",
            at.owner.clone(),
            &everything,
            &["linked note", "note"],
            true,
            true,
        ),
        (
            "a member",
            at.member.clone(),
            &["below", "everyones", "public"],
            &["note"],
            true,
            true,
        ),
        (
            "a service",
            Caller::new("billing", Vec::<String>::new()),
            &["below", "everyones", "public"],
            &["note"],
            true,
            true,
        ),
        (
            "a member's run",
            run(&at.member),
            &["below", "everyones", "public"],
            &["note"],
            true,
            true,
        ),
        (
            "a guest",
            at.guest.clone(),
            &["below", "guests", "public"],
            &[],
            false,
            true,
        ),
        (
            "a guest's run",
            run(&at.guest).acting_for_kind("guest"),
            &["below", "guests", "public"],
            &[],
            false,
            true,
        ),
        (
            "a link",
            at.link.clone(),
            &["below", "linked", "public"],
            &["linked note"],
            false,
            false,
        ),
        (
            "a guest with a link",
            guest_with_link,
            &["below", "guests", "linked", "public"],
            &["linked note"],
            false,
            true,
        ),
    ];
    for (name, caller, pages, notes, board, labels) in callers {
        assert_eq!(at.titles(&caller, "Page", json!({})), pages, "{name}");
        assert_eq!(at.titles(&caller, "Note", json!({})), notes, "{name}");
        assert_eq!(
            at.titles(&caller, "Board", json!({})).len(),
            usize::from(board),
            "{name}"
        );
        // A type with no audience is everyone's but a link's.
        assert_eq!(
            at.titles(&caller, "Label", json!({})).len(),
            if labels { 2 } else { 0 },
            "{name}"
        );
        // A label is found by its page's title for one who reads the page.
        let by = |title: &str| json!({"page": {"title": {"eq": title}}});
        let through = at.titles(&caller, "Label", by("everyones"));
        assert_eq!(
            through.len(),
            usize::from(pages.contains(&"everyones")),
            "{name}"
        );
        let through = at.titles(&caller, "Label", by("public"));
        assert_eq!(through.len(), usize::from(labels), "{name}");
        for page in everything {
            let id = at.id(page);
            if pages.contains(&page) {
                assert_eq!(
                    does(&mut at.runtime, &caller, get("Page", &id))["title"],
                    page
                );
            } else {
                unseen(&mut at.runtime, &caller, &id, &get("Page", &id));
            }
            let found = does(
                &mut at.runtime,
                &caller,
                json!({"kind": "search", "q": page, "tables": ["Page"]}),
            );
            assert_eq!(
                found["total"],
                json!(usize::from(pages.contains(&page))),
                "{name}: {found}"
            );
        }
    }

    // The owner takes the page back: nobody outside has it, or what follows it.
    let (owner, guest, link) = (at.owner.clone(), at.guest.clone(), at.link.clone());
    let public = at.id("public");
    does(
        &mut at.runtime,
        &owner,
        update("Page", &public, json!({"audience": "everyone"})),
    );
    assert_eq!(at.titles(&guest, "Page", json!({})), ["guests"]);
    assert_eq!(at.titles(&link, "Page", json!({})), ["linked"]);
    let member = at.member.clone();
    assert_eq!(
        at.titles(&member, "Page", json!({})),
        ["below", "everyones", "public"]
    );
}

/// What each may change: everyone is the members, a link writes no row's own
/// fields and may comment where its level lets it, and nobody writes or
/// claims the id that stands for every member.
pub fn guests_and_links_write_what_is_theirs(open: Open<'_>, binaries: &Binaries) {
    let mut at = Shared::open(open, binaries);
    let (owner, member) = (at.owner.clone(), at.member.clone());
    let (guest, link) = (at.guest.clone(), at.link.clone());
    let (everyones, public, linked) = (at.id("everyones"), at.id("public"), at.id("linked"));
    let post = |id: &str| operation("Page", id, "Comments", "post", json!({"body": "Hello"}));

    // Everyone may edit the page, which is every member.
    does(
        &mut at.runtime,
        &member,
        update("Page", &everyones, json!({"title": "edited"})),
    );
    unseen(
        &mut at.runtime,
        &guest,
        &everyones,
        &update("Page", &everyones, json!({"title": "mine"})),
    );
    unseen(&mut at.runtime, &link, &everyones, &post(&everyones));
    // A public page is read by anybody and changed by whom it names.
    for caller in [&member, &guest, &link] {
        lacks(&mut at.runtime, caller, "comment", post(&public));
    }
    lacks(
        &mut at.runtime,
        &guest,
        "edit",
        update("Page", &public, json!({"title": "mine"})),
    );

    // A link comments where its level lets it, and writes no row of its own.
    does(&mut at.runtime, &link, post(&linked));
    let note = at.id("linked note");
    for (does_, request) in [
        (
            "create a row",
            create("Page", json!({"title": "mine", "owner": of(&link)})),
        ),
        ("create a row", create("Label", json!({"title": "mine"}))),
        (
            "update a row",
            update("Note", &note, json!({"title": "mine"})),
        ),
        (
            "delete a row",
            json!({"kind": "delete", "type": "Note", "id": note}),
        ),
        (
            "write a row",
            json!({"kind": "upsert", "type": "Note", "key": {"id": note}, "data": {"title": "mine"}}),
        ),
        (
            "change a row",
            operation("Page", &linked, "Comments", "pin", json!({"message": 1})),
        ),
        (
            "update a row",
            json!({"kind": "batch", "items": [update("Note", &note, json!({"title": "mine"}))]}),
        ),
    ] {
        let refusal = refused(&mut at.runtime, &link, request.clone());
        assert_eq!(
            (refusal.code, needs(&refusal)),
            (Code::Forbidden, None),
            "{request}: {refusal:?}"
        );
        assert!(
            refusal
                .message
                .contains(&format!("a share link does not {does_}; sign in to")),
            "{refusal:?}"
        );
    }
    let to = json!({"table": "Page", "key": public});
    let refusal = refused(
        &mut at.runtime,
        &link,
        json!({"kind": "addReference", "type": "Page", "id": linked, "to": to}),
    );
    assert_eq!(refusal.code, Code::Forbidden, "{refusal:?}");
    // A member who also carries the link may comment by it, and shares nothing.
    let carrying = person(5).in_teams([of(&link).to_owned()]);
    does(&mut at.runtime, &carrying, post(&linked));
    lacks(
        &mut at.runtime,
        &carrying,
        "edit",
        update("Page", &linked, json!({"audience": "public"})),
    );
    let share = refused(
        &mut at.runtime,
        &member,
        update("Page", &everyones, json!({"audience": "public"})),
    );
    assert_eq!(needs(&share), Some("share"), "{share:?}");

    // The members' id is in the lists the database resolves, and no write
    // names it and no caller is it.
    let read = does(&mut at.runtime, &owner, get("Page", &everyones));
    let stands: Vec<&Value> = read["effectiveAudience"]
        .as_array()
        .expect("ids")
        .iter()
        .collect();
    let members = superschematic_rules_handler::values::base62(
        superschematic_rules_handler::values::uuid_of(MEMBERS).expect("a UUID"),
    );
    assert!(stands.contains(&&json!(members)), "{read}");
    assert!(does(&mut at.runtime, &owner, get("Page", &public))
        .get("effectiveAudience")
        .is_none());
    for named in [MEMBERS, members.as_str()] {
        for request in [
            create("Page", json!({"title": "mine", "owner": named})),
            create(
                "Page",
                json!({"title": "mine", "owner": of(&owner), "audience": "named", "audienceNamed": [named]}),
            ),
            update("Page", &public, json!({"audienceEdit": [named]})),
        ] {
            let refusal = refused(&mut at.runtime, &owner, request.clone());
            assert_eq!(
                refusal.code,
                Code::InvalidInstance,
                "{request}: {refusal:?}"
            );
            assert!(
                serde_json::to_string(&refusal)
                    .expect("JSON")
                    .contains("every member"),
                "{refusal:?}"
            );
        }
        for claims in [
            Caller::new(named, Vec::<String>::new()),
            person(5).in_teams([named.to_owned()]),
            person(5).of_kind("agent").acting_for(named.to_owned()),
        ] {
            let refusal = refused(&mut at.runtime, &claims, get("Page", &public));
            assert_eq!(refusal.code, Code::InvalidArgument, "{refusal:?}");
        }
    }

    // The events of a row are its readers'.
    for page in ["public", "everyones", "guests", "linked"] {
        let id = at.id(page);
        does(
            &mut at.runtime,
            &owner,
            operation(
                "Page",
                &id,
                "Moderation",
                "report",
                json!({"reason": "spam"}),
            ),
        );
    }
    for (caller, pages) in [
        (&member, ["public", "everyones"]),
        (&guest, ["public", "guests"]),
        (&link, ["public", "linked"]),
    ] {
        let page = http(&mut at.runtime, caller, ("GET", "/events"), None, &[]).json();
        let mut about: Vec<String> = page["data"]["events"]
            .as_array()
            .unwrap_or_else(|| panic!("{page}"))
            .iter()
            .map(|event| text(&event["instanceId"]))
            .collect();
        about.dedup();
        assert_eq!(about, pages.map(|page| at.id(page)), "{caller:?}");
    }
}
