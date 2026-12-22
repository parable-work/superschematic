//! SCIM 2.0 over the users and teams an issuer's directory keeps (#1323):
//! the scenarios of `runtime/http/testdata/scim_parity.json`, whose comment
//! states the harness, on every database the store tests run on. The
//! TypeScript runtime's `scim-parity.test.ts` reads the same file and writes
//! its answers.

mod support;

use std::sync::{Arc, Mutex};
use std::time::{Duration, UNIX_EPOCH};

use async_trait::async_trait;
use axum::body::Body;
use http::{HeaderMap, Request};
use serde::Deserialize;
use serde_json::{json, Map, Value};
use superschematic_http_runtime::identity::{
    Config, DirectorySettings, ExternalCaller, ExternalSignIn, ExternalSubject, NewUser, Service,
    Store, Transport,
};
use superschematic_http_runtime::{ApiError, RouterOptions};
use support::{databases_of, fixture, TestDb};
use tower::ServiceExt;

#[derive(Deserialize)]
struct Corpus {
    issuer: String,
    secret: String,
    base: String,
    scenarios: Vec<Scenario>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Scenario {
    name: String,
    #[serde(default)]
    link_by_email: bool,
    steps: Vec<Step>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Step {
    name: String,
    r#do: String,
    method: Option<String>,
    path: Option<String>,
    json: Option<Value>,
    text: Option<String>,
    secret: Option<String>,
    issuer: Option<String>,
    subject: Option<String>,
    email: Option<String>,
    verified: Option<bool>,
    calls: Option<String>,
    login: Option<String>,
    called: Option<String>,
    user: Option<String>,
    seconds: Option<u64>,
    save: Option<String>,
    same: Option<String>,
    answer: Option<Value>,
}

struct SignIn {
    link_by_email: bool,
    directory: DirectorySettings,
}

#[async_trait]
impl ExternalSignIn for SignIn {
    fn link_by_email(&self) -> bool {
        self.link_by_email
    }

    fn directory(&self) -> Option<&DirectorySettings> {
        Some(&self.directory)
    }

    async fn authenticate(&self, _: &HeaderMap) -> Result<Option<ExternalCaller>, ApiError> {
        Ok(None)
    }
}

/// The ids the steps saved, by name, in order.
#[derive(Default)]
struct Saved(Vec<(String, String)>);

impl Saved {
    fn fill(&self, text: &str) -> String {
        self.0.iter().fold(text.to_owned(), |text, (name, id)| {
            text.replace(&format!("{{{{{name}}}}}"), id)
        })
    }

    fn save(&mut self, step: &Step, id: &str) {
        if let Some(same) = &step.same {
            let first = self.0.iter().find(|(name, _)| name == same);
            assert_eq!(Some(id), first.map(|(_, id)| id.as_str()), "{}", step.name);
        }
        self.0.push((step.save.clone().unwrap(), id.to_owned()));
    }

    /// The answer with every saved id as its name, the first one's when two
    /// names are one id, and members in one order.
    fn named(&self, answer: &Value) -> Value {
        let text = self.0.iter().fold(answer.to_string(), |text, (name, id)| {
            text.replace(id, &format!("{{{{{name}}}}}"))
        });
        let mut answer = serde_json::from_str(&text).unwrap();
        sort_members(&mut answer);
        answer
    }
}

fn sort_members(value: &mut Value) {
    match value {
        Value::Object(object) => {
            for (key, inner) in object.iter_mut() {
                if let (true, Value::Array(members)) = (key == "members", &mut *inner) {
                    members.sort_by_key(|member| member["value"].to_string());
                }
                sort_members(inner);
            }
        }
        Value::Array(list) => list.iter_mut().for_each(sort_members),
        _ => {}
    }
}

/// Takes a scalar's own reason off a refusal of its value: the catalog of
/// these tests stands in for superscalar's, and words them another way.
fn without_reason(answer: &mut Value) {
    if let Some(Value::String(detail)) = answer.pointer_mut("/body/detail") {
        if let Some(at) = detail.find(" is not a ") {
            let end = detail[at..]
                .find(": ")
                .map_or(detail.len(), |colon| at + colon);
            detail.truncate(end);
        }
    }
}

async fn run(db: &TestDb, corpus: &Corpus, scenario: &Scenario) {
    let store = Arc::new(db.store(&fixture("directory/people-db.json")));
    let now = Arc::new(Mutex::new(UNIX_EPOCH + Duration::from_secs(1_767_323_045)));
    let clock = Arc::clone(&now);
    let sign_in = SignIn {
        link_by_email: scenario.link_by_email,
        directory: DirectorySettings::new(corpus.issuer.as_str(), Some(&corpus.secret)).unwrap(),
    };
    let service = Service::new(Arc::clone(&store) as Arc<dyn Store>, Config::default())
        .unwrap()
        .with_clock(Arc::new(move || *clock.lock().unwrap()))
        .with_external_sign_in(Arc::new(sign_in))
        .unwrap();
    let service = Arc::new(service);
    let router = service.scim_router(&RouterOptions::default());

    let mut saved = Saved::default();
    for step in &scenario.steps {
        let at = *now.lock().unwrap();
        let place = format!("{}: {}: {}", db.name, scenario.name, step.name);
        let answer = match step.r#do.as_str() {
            "tick" => {
                *now.lock().unwrap() += Duration::from_secs(step.seconds.unwrap());
                continue;
            }
            "user" => {
                let user = store
                    .create_user(NewUser {
                        login: step.login.clone().unwrap(),
                        name: step.called.clone().unwrap(),
                        password_hash: "x".to_owned(),
                        at,
                    })
                    .await
                    .unwrap();
                saved.save(step, &user.id);
                continue;
            }
            action @ ("disable" | "enable") => {
                let user = saved.fill(step.user.as_ref().unwrap());
                store
                    .set_disabled(&user, action == "disable", at)
                    .await
                    .unwrap();
                continue;
            }
            "signIn" => {
                let caller = ExternalCaller {
                    external: ExternalSubject {
                        issuer: step.issuer.clone().unwrap_or_else(|| corpus.issuer.clone()),
                        subject: step.subject.clone().unwrap(),
                    },
                    email: step.email.clone(),
                    email_verified: step.verified == Some(true),
                    name: step.calls.clone(),
                    issued_at: None,
                    permissions: Vec::new(),
                    claims: Map::new(),
                    grant: None,
                    client: false,
                    transport: Transport::Bearer,
                };
                match service.external_users().unwrap().resolve(&caller).await {
                    Ok(user) => json!({ "id": user.id, "login": user.login, "name": user.name }),
                    Err(err) => json!({ "status": err.status.as_u16(), "detail": err.message }),
                }
            }
            "scim" => {
                let uri = format!(
                    "{}/scim/v2{}",
                    corpus.base,
                    saved.fill(step.path.as_ref().unwrap())
                );
                let mut request = Request::builder()
                    .method(step.method.as_deref().unwrap())
                    .uri(&uri)
                    .header("content-type", "application/scim+json");
                let host = corpus.base.split("://").nth(1).unwrap();
                request = request.header("host", host.split('/').next().unwrap());
                match step.secret.as_deref() {
                    Some("none") => {}
                    Some("wrong") => {
                        request = request.header(
                            "authorization",
                            "Bearer another-secret-of-32-or-more-characters",
                        );
                    }
                    _ => {
                        request =
                            request.header("authorization", format!("Bearer {}", corpus.secret));
                    }
                }
                let body = step
                    .text
                    .clone()
                    .or_else(|| step.json.as_ref().map(|json| saved.fill(&json.to_string())))
                    .unwrap_or_default();
                let request = request.body(Body::from(body.clone())).unwrap();
                let response = router.clone().oneshot(request).await.unwrap();
                let status = response.status();
                let headers = response.headers().clone();
                let bytes = axum::body::to_bytes(response.into_body(), usize::MAX)
                    .await
                    .unwrap();
                let content_type = headers.get("content-type").map(|v| v.to_str().unwrap());
                let mut answer = json!({ "status": status.as_u16(), "body": null });
                if bytes.is_empty() {
                    assert_eq!(content_type, None, "{place}");
                } else {
                    assert_eq!(content_type, Some("application/scim+json"), "{place}");
                    answer["body"] = serde_json::from_slice(&bytes).unwrap();
                }
                if let Some(location) = headers.get("location") {
                    answer["location"] = location.to_str().unwrap().into();
                }
                if step.save.is_some() && status.is_success() {
                    let id = answer["body"]["id"].as_str().unwrap().to_owned();
                    saved.save(step, &id);
                }
                answer
            }
            other => panic!("{place}: no step does {other:?}"),
        };
        let mut want = step.answer.clone().unwrap();
        let mut got = saved.named(&answer);
        sort_members(&mut want);
        without_reason(&mut want);
        without_reason(&mut got);
        assert_eq!(got, want, "{place}");
    }
}

#[tokio::test]
async fn scim_answers_the_shared_scenarios() {
    let path = concat!(env!("CARGO_MANIFEST_DIR"), "/../testdata/scim_parity.json");
    let corpus: Corpus = serde_json::from_str(&std::fs::read_to_string(path).unwrap()).unwrap();
    assert!(!corpus.scenarios.is_empty());
    for scenario in &corpus.scenarios {
        for db in databases_of("directory/create.sql", "directory/sqlite/create.sql").await {
            run(&db, &corpus, scenario).await;
            db.close().await;
        }
    }
}
