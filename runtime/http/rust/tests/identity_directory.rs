//! The issuer's directory (#1323), as the TypeScript runtime's
//! `directory.test.ts` holds it: `UserDirectory::sync`, what a disable
//! revokes, the guards on its teams and the SCIM routes' secret, on every
//! database the store tests run on. `identity_scim.rs` holds the SCIM
//! answers.

mod support;

use std::collections::HashMap;
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime};

use async_trait::async_trait;
use axum::body::Body;
use bytes::Bytes;
use http::{HeaderMap, Request, StatusCode};
use serde_json::{json, Map, Value};
use superschematic_http_runtime::identity::{
    sync_directory, Config, Descriptor, DirectoryGroupEntry, DirectoryListing,
    DirectoryMembersChange, DirectoryPage, DirectoryRefusalKind, DirectorySettings,
    DirectorySyncError, DirectorySyncResult, DirectoryTeamChange, DirectoryTeamsWritten,
    DirectoryUserChange, DirectoryUserEntry, DirectoryUsersWritten, ExternalCaller, ExternalSignIn,
    ExternalSubject, IdentityAuthenticator, NewDirectoryTeam, NewSession, NewUser,
    PushDeviceRevoker, Service, SqlStore, SqlValue, Store, StoreError, Transport, UserDirectory,
};
use superschematic_http_runtime::tenancy::{scope_tenant, TenantContext};
use superschematic_http_runtime::{ApiError, Authenticator, RouterOptions};
use support::{at, databases_of, fixture, sqlite, sqlite_with, TestDb};
use tower::ServiceExt;

const ISSUER: &str = "https://auth.example.com/oauth";
const SECRET: &str = "scim-secret-of-at-least-32-characters";
const PAGE: DirectoryPage = DirectoryPage {
    offset: 0,
    limit: 100,
};

struct SignIn {
    link_by_email: bool,
    directory: Option<DirectorySettings>,
}

#[async_trait]
impl ExternalSignIn for SignIn {
    fn link_by_email(&self) -> bool {
        self.link_by_email
    }

    fn directory(&self) -> Option<&DirectorySettings> {
        self.directory.as_ref()
    }

    /// The test's credential is the subject itself.
    async fn authenticate(&self, headers: &HeaderMap) -> Result<Option<ExternalCaller>, ApiError> {
        let subject = headers
            .get("authorization")
            .and_then(|value| value.to_str().ok())
            .and_then(|value| value.strip_prefix("Bearer "))
            .filter(|subject| *subject != SECRET);
        Ok(subject.map(caller))
    }
}

fn caller(subject: &str) -> ExternalCaller {
    ExternalCaller {
        external: ExternalSubject {
            issuer: ISSUER.to_owned(),
            subject: subject.to_owned(),
        },
        email: None,
        email_verified: true,
        name: None,
        issued_at: None,
        permissions: Vec::new(),
        claims: Map::new(),
        grant: None,
        client: false,
        transport: Transport::Bearer,
    }
}

/// The users whose push devices were revoked.
#[derive(Default)]
struct Devices(Mutex<Vec<String>>);

#[async_trait]
impl PushDeviceRevoker for Devices {
    async fn revoke_session_push_devices(
        &self,
        _: &str,
    ) -> Result<usize, Box<dyn std::error::Error + Send + Sync>> {
        Ok(0)
    }

    async fn revoke_principal_push_devices(
        &self,
        principal_id: &str,
        _: Option<&str>,
    ) -> Result<usize, Box<dyn std::error::Error + Send + Sync>> {
        self.0.lock().unwrap().push(principal_id.to_owned());
        Ok(1)
    }
}

struct Harness {
    db: TestDb,
    store: Arc<SqlStore>,
    service: Arc<Service>,
    directory: Arc<UserDirectory>,
    devices: Arc<Devices>,
    now: Arc<Mutex<SystemTime>>,
}

fn harness_with(db: TestDb, link_by_email: bool, secret: Option<&str>, edit: &str) -> Harness {
    let mut descriptor: Value = serde_json::from_str(&fixture("directory/people-db.json")).unwrap();
    descriptor.as_object_mut().unwrap().remove(edit);
    harness_over(db, link_by_email, secret, &descriptor)
}

fn harness_over(
    db: TestDb,
    link_by_email: bool,
    secret: Option<&str>,
    descriptor: &Value,
) -> Harness {
    let store = Arc::new(db.store(&descriptor.to_string()));
    let now = Arc::new(Mutex::new(at(Duration::ZERO)));
    let clock = Arc::clone(&now);
    let devices = Arc::new(Devices::default());
    let sign_in = SignIn {
        link_by_email,
        directory: Some(DirectorySettings::new(ISSUER, secret).unwrap()),
    };
    // The clock and the push devices come after the sign-in, and its
    // directory has them.
    let service = Service::new(Arc::clone(&store) as Arc<dyn Store>, Config::default())
        .unwrap()
        .with_external_sign_in(Arc::new(sign_in))
        .unwrap()
        .with_clock(Arc::new(move || *clock.lock().unwrap()))
        .with_push_device_revoker(Arc::clone(&devices) as Arc<dyn PushDeviceRevoker>);
    let directory = Arc::clone(service.directory().unwrap());
    Harness {
        db,
        store,
        service: Arc::new(service),
        directory,
        devices,
        now,
    }
}

async fn harnesses() -> Vec<Harness> {
    databases_of("directory/create.sql", "directory/sqlite/create.sql")
        .await
        .into_iter()
        .map(|db| harness_with(db, false, Some(SECRET), ""))
        .collect()
}

fn sqlite_directory() -> TestDb {
    sqlite_with(&fixture("directory/sqlite/create.sql"))
}

type NoError = std::convert::Infallible;

impl Harness {
    async fn sync(
        &self,
        listing: DirectoryListing,
    ) -> Result<DirectorySyncResult, DirectorySyncError> {
        self.directory
            .sync(|| async { Ok::<_, NoError>(listing) })
            .await
    }

    async fn users(&self) -> Vec<String> {
        let mut users: Vec<String> = self
            .directory
            .list_users(PAGE, None)
            .await
            .unwrap()
            .items
            .iter()
            .map(|user| {
                let state = if user.active { "" } else { " (inactive)" };
                format!("{} {} {}{state}", user.subject, user.login, user.name)
            })
            .collect();
        users.sort();
        users
    }

    async fn teams(&self) -> Vec<String> {
        let teams = self
            .directory
            .list_teams(PAGE, None, true)
            .await
            .unwrap()
            .items;
        let mut names: HashMap<String, String> = teams
            .iter()
            .map(|team| (team.id.clone(), format!("[{}]", team.name)))
            .collect();
        for user in self.directory.list_users(PAGE, None).await.unwrap().items {
            names.insert(user.id, user.subject);
        }
        teams
            .iter()
            .map(|team| {
                let mut members: Vec<&str> =
                    team.members.iter().map(|m| names[&m.id].as_str()).collect();
                members.sort_unstable();
                format!(
                    "{} {}: {}",
                    team.external_id.as_deref().unwrap_or("-"),
                    team.name,
                    members.join(", ")
                )
            })
            .collect()
    }

    async fn query(&self, sql: &str) -> Result<Vec<Vec<SqlValue>>, String> {
        self.db
            .client
            .query(sql, &[])
            .await
            .map_err(|err| format!("{err:?}"))
    }

    /// `sql` is refused by the directory's guard.
    async fn guarded(&self, sql: &str) {
        let err = self.query(sql).await.expect_err(sql);
        assert!(err.contains("directory"), "{}: {sql}: {err}", self.db.name);
    }

    async fn close(self) {
        self.db.close().await;
    }
}

fn person(subject: &str, name: &str) -> DirectoryUserEntry {
    DirectoryUserEntry {
        name: Some(name.to_owned()),
        ..DirectoryUserEntry::new(subject, format!("{subject}@example.com"))
    }
}

fn ada() -> DirectoryUserEntry {
    person("ada", "Ada Lovelace")
}

fn bob() -> DirectoryUserEntry {
    person("bob", "Bob Hope")
}

fn cy() -> DirectoryUserEntry {
    person("cy", "Cy Young")
}

fn with_login(entry: DirectoryUserEntry, login: &str) -> DirectoryUserEntry {
    DirectoryUserEntry {
        login: login.to_owned(),
        ..entry
    }
}

fn group(external_id: &str, name: &str, users: &[&str], groups: &[&str]) -> DirectoryGroupEntry {
    let owned = |list: &[&str]| list.iter().map(|&s| s.to_owned()).collect();
    DirectoryGroupEntry {
        external_id: external_id.to_owned(),
        name: name.to_owned(),
        users: owned(users),
        groups: owned(groups),
    }
}

fn complete(
    users: Vec<DirectoryUserEntry>,
    groups: Option<Vec<DirectoryGroupEntry>>,
) -> DirectoryListing {
    DirectoryListing {
        users,
        groups,
        complete: true,
    }
}

fn wrote_users(
    created: usize,
    updated: usize,
    removed: usize,
    unchanged: usize,
) -> DirectoryUsersWritten {
    DirectoryUsersWritten {
        created,
        updated,
        removed,
        unchanged,
    }
}

fn wrote_teams(
    created: usize,
    updated: usize,
    deleted: usize,
    unchanged: usize,
) -> DirectoryTeamsWritten {
    DirectoryTeamsWritten {
        created,
        updated,
        deleted,
        unchanged,
    }
}

#[tokio::test]
async fn a_sync_creates_updates_and_takes_out_and_writes_nothing_the_second_time() {
    for h in harnesses().await {
        let listing = complete(
            vec![
                ada(),
                bob(),
                DirectoryUserEntry {
                    active: false,
                    ..cy()
                },
            ],
            // The first is named before the group it holds.
            Some(vec![
                group("g-all", "Everyone", &["cy"], &["g-eng"]),
                group("g-eng", "Engineering", &["ada", "bob"], &[]),
            ]),
        );
        let first = h.sync(listing.clone()).await.unwrap();
        assert_eq!(first.users, wrote_users(3, 0, 0, 0));
        assert_eq!(first.teams, wrote_teams(2, 0, 0, 0));
        assert_eq!(first.refused, []);
        assert_eq!(
            h.users().await,
            [
                "ada ada@example.com Ada Lovelace",
                "bob bob@example.com Bob Hope",
                "cy cy@example.com Cy Young (inactive)",
            ]
        );
        assert_eq!(
            h.teams().await,
            [
                "g-eng Engineering: ada, bob",
                "g-all Everyone: [Engineering], cy"
            ]
        );
        let second = h.sync(listing).await.unwrap();
        assert_eq!(second.users, wrote_users(0, 0, 0, 3));
        assert_eq!(second.teams, wrote_teams(0, 0, 0, 2));

        *h.now.lock().unwrap() = at(Duration::from_secs(60));
        let king = DirectoryUserEntry::new("ada", "ada.king@example.com");
        let third = h
            .sync(complete(
                vec![king, cy()],
                Some(vec![group("g-eng", "Platform", &["ada"], &[])]),
            ))
            .await
            .unwrap();
        assert_eq!(third.users, wrote_users(0, 2, 1, 0));
        assert_eq!(third.teams, wrote_teams(0, 1, 1, 0));
        assert_eq!(third.refused, []);
        assert_eq!(
            h.users().await,
            [
                "ada ada.king@example.com ada.king@example.com",
                "cy cy@example.com Cy Young",
            ]
        );
        assert_eq!(h.teams().await, ["g-eng Platform: ada"]);

        // Disabled, not deleted.
        let find_bob = || async {
            let users = h.store.list_users().await.unwrap();
            users
                .into_iter()
                .find(|user| user.login == "bob@example.com")
                .unwrap()
        };
        let left = find_bob().await;
        assert!(left.disabled);
        let refused = h
            .service
            .external_users()
            .unwrap()
            .resolve(&caller("bob"))
            .await
            .unwrap_err();
        assert_eq!(refused.status, StatusCode::FORBIDDEN);
        assert_eq!(*h.devices.0.lock().unwrap().last().unwrap(), left.id);

        // Back in the listing, they are the same user, who may sign in. A
        // listing with no groups member leaves the teams.
        let back = h
            .sync(complete(vec![ada(), bob(), cy()], None))
            .await
            .unwrap();
        assert_eq!((back.users.created, back.users.removed), (1, 0));
        let returned = find_bob().await;
        assert_eq!((returned.id, returned.disabled), (left.id, false));
        assert_eq!(h.teams().await, ["g-eng Platform: ada"]);
        h.close().await;
    }
}

#[tokio::test]
async fn a_read_that_fails_or_names_none_of_the_users_held_writes_nothing() {
    for h in harnesses().await {
        h.sync(complete(
            vec![ada(), bob()],
            Some(vec![group("g-1", "One", &["ada"], &[])]),
        ))
        .await
        .unwrap();
        let before = (h.users().await, h.teams().await);
        let failed = h
            .directory
            .sync(|| async { Err::<DirectoryListing, _>("the directory is down") })
            .await
            .unwrap_err();
        assert!(matches!(failed, DirectorySyncError::Read(_)));
        assert!(failed.to_string().contains("the directory is down"));
        for (listing, says) in [
            (complete(vec![], Some(vec![])), "it wrote nothing"),
            (complete(vec![cy()], None), "names none of the 2"),
            (
                complete(vec![DirectoryUserEntry::new("x", "")], None),
                "function answered a user",
            ),
            (
                complete(vec![ada()], Some(vec![group("", "x", &[], &[])])),
                "function answered a group",
            ),
        ] {
            let refused = h.sync(listing).await.unwrap_err();
            assert!(matches!(refused, DirectorySyncError::Refused(_)));
            assert!(refused.to_string().contains(says), "{refused}");
        }
        assert_eq!((h.users().await, h.teams().await), before);
        // No groups at all is a read that saw none, and keeps the teams.
        let none = h
            .sync(complete(vec![ada(), bob()], Some(vec![])))
            .await
            .unwrap();
        assert_eq!(none.teams.deleted, 0);
        assert_eq!(h.teams().await, before.1);
        h.close().await;
    }
}

#[tokio::test]
async fn a_listing_that_is_not_complete_takes_no_one_out() {
    for h in harnesses().await {
        h.sync(complete(
            vec![ada(), bob()],
            Some(vec![group("g-1", "One", &[], &[])]),
        ))
        .await
        .unwrap();
        let result = h
            .sync(DirectoryListing {
                users: vec![cy()],
                groups: Some(vec![group("g-2", "Two", &["cy", "ada"], &[])]),
                complete: false,
            })
            .await
            .unwrap();
        assert_eq!(result.users, wrote_users(1, 0, 0, 0));
        assert_eq!(result.teams, wrote_teams(1, 0, 0, 0));
        assert_eq!(result.refused, []);
        assert_eq!(h.users().await.len(), 3);
        assert_eq!(h.teams().await, ["g-1 One: ", "g-2 Two: ada, cy"]);
        h.close().await;
    }
}

#[tokio::test]
async fn two_people_trade_logins_and_what_the_tables_refuse_is_reported() {
    for h in harnesses().await {
        h.store
            .create_user(new_user("local@example.com", "Local User", "x"))
            .await
            .unwrap();
        h.sync(complete(
            vec![ada(), bob(), cy()],
            Some(vec![
                group("g-1", "One", &[], &[]),
                group("g-2", "Two", &[], &[]),
            ]),
        ))
        .await
        .unwrap();
        let result = h
            .sync(complete(
                vec![
                    with_login(ada(), "ada.new@example.com"),
                    with_login(bob(), "ada@example.com"),
                    with_login(cy(), "local@example.com"),
                    DirectoryUserEntry::new("dee", "local@example.com"),
                    DirectoryUserEntry::new("eve", "not an address"),
                    bob(),
                ],
                Some(vec![
                    group("g-1", "Two", &[], &[]),
                    group("g-2", "Three", &["dee", "cy"], &["g-9"]),
                    group("g-2", "Again", &[], &[]),
                ]),
            ))
            .await
            .unwrap();
        assert_eq!(result.users, wrote_users(0, 2, 0, 0));
        assert_eq!(result.teams, wrote_teams(0, 2, 0, 0));
        let mut refused: Vec<String> = result
            .refused
            .iter()
            .map(|refusal| {
                let kind = match refusal.kind {
                    DirectoryRefusalKind::User => "user",
                    DirectoryRefusalKind::Group => "group",
                    DirectoryRefusalKind::Member => "member",
                };
                format!("{kind} {}", refusal.id)
            })
            .collect();
        refused.sort();
        assert_eq!(
            refused,
            [
                "group g-2",
                "member g-2",
                "member g-2",
                "user bob",
                "user cy",
                "user dee",
                "user eve"
            ]
        );
        assert_eq!(
            h.users().await,
            [
                "ada ada.new@example.com Ada Lovelace",
                "bob ada@example.com Bob Hope",
                "cy cy@example.com Cy Young",
            ]
        );
        assert_eq!(h.teams().await, ["g-2 Three: cy", "g-1 Two: "]);
        h.close().await;
    }
}

#[tokio::test]
async fn a_group_deleted_from_the_listing_leaves_its_name_to_a_new_one() {
    for h in harnesses().await {
        let one = |id| complete(vec![ada()], Some(vec![group(id, "One", &["ada"], &[])]));
        h.sync(one("g-1")).await.unwrap();
        let result = h.sync(one("g-2")).await.unwrap();
        assert_eq!(result.teams, wrote_teams(1, 0, 1, 0));
        assert_eq!(result.refused, []);
        assert_eq!(h.teams().await, ["g-2 One: ada"]);
        h.close().await;
    }
}

fn new_user(login: &str, name: &str, password_hash: &str) -> NewUser {
    NewUser {
        login: login.to_owned(),
        name: name.to_owned(),
        password_hash: password_hash.to_owned(),
        at: at(Duration::ZERO),
    }
}

fn active(active: bool) -> DirectoryUserChange {
    DirectoryUserChange {
        active: Some(active),
        ..DirectoryUserChange::default()
    }
}

#[tokio::test]
async fn a_disable_revokes_sessions_which_an_enable_does_not_bring_back() {
    for h in harnesses().await {
        let user = h.directory.create_user(&ada()).await.unwrap();
        h.store
            .create_session(NewSession {
                user_id: user.id.clone(),
                token_hash: "1".repeat(64),
                created_at: at(Duration::ZERO),
                expires_at: at(Duration::from_secs(3600)),
            })
            .await
            .unwrap();
        h.directory
            .update_user(&user.id, &active(false))
            .await
            .unwrap();
        assert_eq!(*h.devices.0.lock().unwrap(), std::slice::from_ref(&user.id));
        let back = h
            .directory
            .update_user(&user.id, &active(true))
            .await
            .unwrap();
        assert!(back.active);
        let revoked = h.query("SELECT revoked_at FROM session").await.unwrap();
        assert_eq!(revoked.len(), 1);
        assert_ne!(revoked[0][0], SqlValue::Null, "{}", h.db.name);
        h.close().await;
    }
}

#[tokio::test]
async fn a_users_password_and_other_issuers_rows_stay_as_they_are() {
    for db in databases_of("directory/create.sql", "directory/sqlite/create.sql").await {
        let h = harness_with(db, true, Some(SECRET), "");
        let made = h
            .store
            .create_user(new_user("ada@example.com", "Ada", "a-hash"))
            .await
            .unwrap();
        let other = ExternalSubject {
            issuer: "https://other.example.com".to_owned(),
            subject: "x".to_owned(),
        };
        h.store
            .link_external_identity("ada@example.com", &other, at(Duration::ZERO))
            .await
            .unwrap();
        h.sync(complete(vec![ada()], None)).await.unwrap();
        let users = h.directory.list_users(PAGE, None).await.unwrap().items;
        assert_eq!(
            users.iter().map(|user| &user.id).collect::<Vec<_>>(),
            [&made.id]
        );
        h.directory.remove_user(&made.id).await.unwrap();
        h.sync(complete(vec![ada()], None)).await.unwrap();
        assert_eq!(
            h.query("SELECT password_hash, disabled_at FROM user_credential")
                .await
                .unwrap(),
            [vec![SqlValue::Text("a-hash".to_owned()), SqlValue::Null]]
        );
        assert_eq!(
            h.query("SELECT deactivated_at, removed_at FROM user_external_identity WHERE issuer = 'https://other.example.com'")
                .await
                .unwrap(),
            [vec![SqlValue::Null, SqlValue::Null]]
        );
        h.close().await;
    }
}

#[tokio::test]
async fn many_creates_of_one_person_at_once_make_one() {
    for h in harnesses().await {
        let creates = |entries: Vec<DirectoryUserEntry>| async {
            let tasks: Vec<_> = entries
                .into_iter()
                .map(|entry| {
                    let directory = Arc::clone(&h.directory);
                    tokio::spawn(async move { directory.create_user(&entry).await })
                })
                .collect();
            let mut refused = Vec::new();
            for task in tasks {
                refused.extend(task.await.unwrap().err());
            }
            refused
        };
        let same = creates(vec![ada(); 5]).await;
        assert_eq!(same.len(), 4);
        // Which of the two is taken first is the race's; both are the 409.
        for err in same {
            assert!(
                matches!(
                    err,
                    StoreError::ExternalIdentityTaken | StoreError::LoginTaken
                ),
                "{}: {err}",
                h.db.name
            );
        }
        let one = |subject| DirectoryUserEntry::new(subject, "one@example.com");
        let login = creates(vec![one("x"), one("y"), one("z")]).await;
        assert_eq!(login.len(), 2);
        for err in login {
            assert!(
                matches!(err, StoreError::LoginTaken),
                "{}: {err}",
                h.db.name
            );
        }
        assert_eq!(h.users().await.len(), 2);
        h.close().await;
    }
}

fn team(external_id: Option<&str>, name: &str, members: &[&String]) -> NewDirectoryTeam {
    NewDirectoryTeam {
        external_id: external_id.map(str::to_owned),
        name: name.to_owned(),
        members: members.iter().map(|&id| id.clone()).collect(),
    }
}

#[tokio::test]
async fn members_added_at_once_are_all_there() {
    for h in harnesses().await {
        let mut ids = Vec::new();
        for user in [ada(), bob(), cy()] {
            ids.push(h.directory.create_user(&user).await.unwrap().id);
        }
        let one = h
            .directory
            .create_team(&team(None, "One", &[]))
            .await
            .unwrap();
        let tasks: Vec<_> = ids
            .iter()
            .chain(&ids[..1])
            .map(|id| {
                let (directory, team, id) = (Arc::clone(&h.directory), one.id.clone(), id.clone());
                tokio::spawn(async move {
                    let change = DirectoryTeamChange {
                        members: Some(DirectoryMembersChange {
                            add: vec![id],
                            ..DirectoryMembersChange::default()
                        }),
                        ..DirectoryTeamChange::default()
                    };
                    directory.update_team(&team, &change).await
                })
            })
            .collect();
        for task in tasks {
            task.await.unwrap().unwrap();
        }
        let members = h.directory.get_team(&one.id).await.unwrap().members;
        let mut found: Vec<String> = members.into_iter().map(|member| member.id).collect();
        found.sort();
        ids.sort();
        assert_eq!(found, ids);
        assert!(h
            .query("SELECT id FROM directory_sync")
            .await
            .unwrap()
            .is_empty());
        h.close().await;
    }
}

fn key(value: &SqlValue) -> String {
    match value {
        SqlValue::Text(text) => text.clone(),
        other => panic!("{other:?} is no key"),
    }
}

#[tokio::test]
async fn a_write_of_a_directory_team_outside_the_sync_is_refused() {
    const OWN: &str = "0b9d1c1e-8f0a-4a52-9d53-3d2f0f3f7a11";
    for h in harnesses().await {
        let user = h.directory.create_user(&ada()).await.unwrap();
        let kept = h
            .directory
            .create_team(&team(Some("g-1"), "Kept", &[&user.id]))
            .await
            .unwrap();
        let rows = h.query("SELECT team, member FROM team_member").await;
        let row = rows.unwrap().remove(0);
        let (team_key, member) = (key(&row[0]), key(&row[1]));
        h.guarded("UPDATE team SET name = 'Mine'").await;
        h.guarded("DELETE FROM team").await;
        h.guarded("DELETE FROM team_member").await;
        h.guarded("UPDATE team_member SET directory_synced_at = NULL")
            .await;
        h.guarded(&format!(
            "INSERT INTO team (id, name, directory_external_id) VALUES ('{OWN}', 'Mine', 'g-2')"
        ))
        .await;
        h.query(&format!(
            "INSERT INTO team (id, name) VALUES ('{OWN}', 'Mine')"
        ))
        .await
        .unwrap();
        let add = |team: &str, member: &str| {
            format!("INSERT INTO team_member (team, member) VALUES ('{team}', '{member}')")
        };
        h.guarded(&add(&team_key, OWN)).await;
        // The app may put a directory team in its own.
        h.query(&add(OWN, &team_key)).await.unwrap();
        h.query(&add(OWN, &member)).await.unwrap();
        let teams = h.directory.list_teams(PAGE, None, true).await.unwrap();
        assert_eq!(
            teams.items.iter().map(|team| &team.id).collect::<Vec<_>>(),
            [&kept.id]
        );
        h.directory.remove_user(&user.id).await.unwrap();
        assert_eq!(h.directory.get_team(&kept.id).await.unwrap().members, []);
        // Their membership of the app's team is the app's.
        let members = "SELECT member FROM team_member";
        assert_eq!(h.query(members).await.unwrap().len(), 2);
        h.directory.delete_team(&kept.id).await.unwrap();
        assert_eq!(h.query(members).await.unwrap().len(), 1);
        h.close().await;
    }
}

#[tokio::test]
async fn an_app_team_that_has_the_name_keeps_it() {
    for h in harnesses().await {
        h.query(
            "INSERT INTO team (id, name) VALUES ('0b9d1c1e-8f0a-4a52-9d53-3d2f0f3f7a11', 'Mine')",
        )
        .await
        .unwrap();
        let taken = h
            .directory
            .create_team(&team(Some("g-1"), "Mine", &[]))
            .await;
        assert!(matches!(taken, Err(StoreError::TeamTaken(_))));
        let result = h
            .sync(complete(
                vec![ada()],
                Some(vec![group("g-1", "Mine", &[], &[])]),
            ))
            .await
            .unwrap();
        assert_eq!(result.refused.len(), 1);
        assert_eq!(result.refused[0].id, "g-1");
        assert_eq!(result.refused[0].reason, "a team has the name");
        assert!(h.teams().await.is_empty());
        h.close().await;
    }
}

async fn send(h: &Harness, method: &str, path: &str, token: &str, body: Vec<u8>) -> (u16, Value) {
    let request = || {
        Request::builder()
            .method(method)
            .uri(path)
            .header("host", "api.example.com")
            .header("authorization", format!("Bearer {token}"))
    };
    let router = h.service.scim_router(&RouterOptions::default());
    let response = router
        .oneshot(request().body(Body::from(body.clone())).unwrap())
        .await
        .unwrap();
    let status = response.status().as_u16();
    let bytes = axum::body::to_bytes(response.into_body(), usize::MAX)
        .await
        .unwrap();
    // The dispatch with no router under it answers the same.
    let whole = h
        .service
        .handle_scim_bytes(&request().body(Bytes::from(body)).unwrap())
        .await;
    if method == "GET" || status >= 400 {
        assert_eq!(whole.map_or(404, |whole| whole.status().as_u16()), status);
    }
    (
        status,
        serde_json::from_slice(&bytes).unwrap_or(Value::Null),
    )
}

#[tokio::test]
async fn the_secret_opens_no_other_route_and_a_users_token_none_of_these() {
    let h = harness_with(sqlite_directory(), false, Some(SECRET), "");
    h.directory.create_user(&ada()).await.unwrap();
    let authenticator = IdentityAuthenticator::new(Arc::clone(&h.service));
    let me = |token: &str| {
        let request = Request::builder()
            .uri("/api/me")
            .header("authorization", format!("Bearer {token}"));
        request.body(()).unwrap().into_parts().0
    };
    let principal = authenticator.authenticate(&me("ada")).await.unwrap();
    assert!(principal.is_some());
    let secret = authenticator.authenticate(&me(SECRET)).await;
    assert!(!matches!(secret, Ok(Some(_))));
    assert_eq!(
        send(&h, "GET", "/scim/v2/Users", SECRET, vec![]).await.0,
        200
    );
    assert_eq!(
        send(&h, "GET", "/scim/v2/Users", "ada", vec![]).await.0,
        401
    );
    let in_query = format!("/scim/v2/Users?access_token={SECRET}");
    assert_eq!(send(&h, "GET", &in_query, "ada", vec![]).await.0, 401);
}

#[tokio::test]
async fn the_routes_are_absent_without_a_secret_and_a_short_one_is_refused() {
    let h = harness_with(sqlite_directory(), false, None, "");
    assert_eq!(
        send(&h, "GET", "/scim/v2/Users", SECRET, vec![]).await.0,
        404
    );
    assert!(!h.directory.verify_secret(""));
    let short = DirectorySettings::new(ISSUER, Some(&"x".repeat(31))).unwrap_err();
    assert!(short.contains("fewer than 32 characters"), "{short}");
    let shown = format!("{:?}", DirectorySettings::new(ISSUER, Some(SECRET)));
    assert!(!shown.contains(SECRET), "{shown}");
}

#[tokio::test]
async fn a_body_over_the_cap_is_a_scim_error_and_is_not_read_without_the_secret() {
    let h = harness_with(sqlite_directory(), false, Some(SECRET), "");
    let body = json!({ "displayName": "x".repeat(5 * 1024 * 1024) })
        .to_string()
        .into_bytes();
    let (status, refused) = send(&h, "POST", "/scim/v2/Groups", SECRET, body.clone()).await;
    assert_eq!((status, refused["status"].as_str()), (413, Some("413")));
    assert_eq!(
        send(&h, "POST", "/scim/v2/Groups", "ada", body).await.0,
        401
    );
}

/// A user whose login's channel identity is a tenant's row (#923) is refused
/// in no tenant, and created in one.
#[tokio::test]
async fn a_tenants_login_identity_needs_a_tenant() {
    let mut descriptor: Value = serde_json::from_str(&fixture("directory/people-db.json")).unwrap();
    descriptor["channelIdentity"] = json!({
        "table": "channel_identity",
        "columns": {
            "id": "id", "kind": "kind", "address": "address",
            "principalKind": "principal_kind", "principal": "principal",
            "trust": "trust", "verifiedAt": "verified_at",
            "createdAt": "created_at", "revokedAt": "revoked_at",
            "tenant": "tenant_id"
        }
    });
    let h = harness_over(sqlite_directory(), false, Some(SECRET), &descriptor);
    h.db.client
        .execute(
            "CREATE TABLE channel_identity (id TEXT DEFAULT (lower(hex(randomblob(16)))) NOT NULL PRIMARY KEY, tenant_id TEXT NOT NULL, kind TEXT NOT NULL, address TEXT NOT NULL, principal_kind TEXT NOT NULL, principal TEXT NOT NULL, trust TEXT NOT NULL, verified_at TEXT, created_at TEXT NOT NULL, revoked_at TEXT)",
            &[],
        )
        .await
        .unwrap();
    let new = json!({ "userName": "ada@example.com", "externalId": "ada" })
        .to_string()
        .into_bytes();
    let (status, refused) = send(&h, "POST", "/scim/v2/Users", SECRET, new.clone()).await;
    assert_eq!(
        (status, refused["detail"].as_str()),
        (403, Some("Tenant context required"))
    );
    assert!(h.users().await.is_empty());
    let tenant = TenantContext::for_test("tenant-1", None);
    let created = scope_tenant(tenant, send(&h, "POST", "/scim/v2/Users", SECRET, new)).await;
    assert_eq!(created.0, 201, "{}", created.1);
    let rows = h.query("SELECT tenant_id, address FROM channel_identity");
    assert_eq!(
        rows.await.unwrap(),
        [[
            SqlValue::Text("tenant-1".to_owned()),
            SqlValue::Text("ada@example.com".to_owned())
        ]]
    );
}

#[tokio::test]
async fn a_schema_without_teams_has_no_groups() {
    let h = harness_with(sqlite_directory(), false, Some(SECRET), "directory");
    assert_eq!(
        send(&h, "GET", "/scim/v2/Groups", SECRET, vec![]).await.0,
        404
    );
    let (_, types) = send(&h, "GET", "/scim/v2/ResourceTypes", SECRET, vec![]).await;
    assert_eq!(types["totalResults"], 1);
    let new = json!({ "userName": "ada@example.com", "externalId": "ada" }).to_string();
    let created = send(&h, "POST", "/scim/v2/Users", SECRET, new.into_bytes()).await;
    assert_eq!(created.0, 201);
    assert!(matches!(
        h.directory.get_team("x").await,
        Err(StoreError::NoDirectoryTeams)
    ));
    let result = h
        .sync(complete(vec![ada()], Some(vec![group("g", "G", &[], &[])])))
        .await
        .unwrap();
    assert_eq!(result.teams, DirectoryTeamsWritten::default());
}

#[tokio::test]
async fn a_store_without_the_directorys_columns_keeps_none_and_a_service_that_needs_one_says_so() {
    let db = sqlite();
    let mut d: Value = serde_json::from_str(&fixture("directory/people-db.json")).unwrap();
    let columns = |d: &mut Value, column: &str| {
        let columns = d["externalIdentity"]["columns"].as_object_mut().unwrap();
        columns.remove(column).unwrap();
    };
    columns(&mut d, "removedAt");
    let half = Descriptor::parse(&d.to_string()).unwrap_err();
    assert!(half.to_string().contains("removedAt"), "{half}");
    columns(&mut d, "deactivatedAt");
    d.as_object_mut().unwrap().remove("directory");
    let store: Arc<dyn Store> = Arc::new(db.store(&d.to_string()));
    assert!(store.directory().is_none());
    let sign_in = |directory| SignIn {
        link_by_email: false,
        directory,
    };
    let settings = DirectorySettings::new(ISSUER, None).unwrap();
    let refused = Service::new(Arc::clone(&store), Config::default())
        .unwrap()
        .with_external_sign_in(Arc::new(sign_in(Some(settings))))
        .err()
        .unwrap();
    assert!(refused.to_string().contains("directory"), "{refused}");
    let without = sign_in(None);
    let job = sync_directory(store, &without, || async {
        Ok::<_, NoError>(complete(vec![], None))
    });
    let refused = job.await.unwrap_err();
    assert!(refused.to_string().contains("keeps no directory"));
}
