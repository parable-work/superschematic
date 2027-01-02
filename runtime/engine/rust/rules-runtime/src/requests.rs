//! The requests runtime mode serves that development mode does not
//! (#1325): the reads and writes of a table's features, a route and a tool
//! each beside the handler's. Each asks the policy, runs in one transaction
//! of the store and is held to the caller's audience by the feature it is
//! of.

use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use superschematic_http_runtime::orm::rowfeatures::steps::UploadRead;
use superschematic_http_runtime::orm::rowfeatures::{BeginFile, FileOnto, FileRef, RowRef};
use superschematic_http_runtime::orm::search_tables::{
    search_mcp_tool, search_tool_request, SearchRequest,
};
use superschematic_rules::{Caller, Refusal};
use superschematic_rules_handler::access::{is_valid_namespace, Action, Question};
use superschematic_rules_handler::http::{
    decode_segment, problem, query_pairs, refusal_problem, required_body, HttpRequest,
    HttpResponse, JSON,
};
use superschematic_rules_handler::tools::{input, snake_case, tool};
use superschematic_rules_handler::Handler;

use crate::attachments::{wait, Asked, BucketCall};
use crate::db::Db;
use crate::orm::{refusal_of, Asking, ROW_FEATURE_ERROR};
use crate::record::Types;
use crate::store::RuntimeStore;
use crate::values::internal;
use crate::Runtime;

/// A request of a feature.
#[derive(Clone, Debug, PartialEq)]
pub(crate) enum FeatureRequest {
    /// A search across the searchable types.
    Search(SearchRequest),
    /// The references a row holds.
    References(RowRef),
    /// Makes a row point at another.
    AddReference {
        from: RowRef,
        to: RowRef,
        role: String,
    },
    /// Stops a row pointing at another, with one role or with any.
    RemoveReference {
        from: RowRef,
        to: RowRef,
        role: Option<String>,
    },
    /// The rows that point at a row.
    Backlinks { row: RowRef, limit: Option<u32> },
    /// The ready files of a row.
    Attachments(RowRef),
    /// A URL that downloads a row's file.
    Download {
        row: RowRef,
        file: FileRef,
        variant: Option<String>,
    },
    /// Starts an upload of a file to a row.
    BeginUpload(BeginFile),
    /// Checks an upload's bytes, and makes its file ready.
    CompleteUpload { row: RowRef, file: FileRef },
    /// Sets or removes a file's caption.
    CaptionAttachment {
        row: RowRef,
        file: FileRef,
        caption: Option<String>,
    },
    /// Files a row's file onto another row.
    FileAttachment { row: RowRef, input: FileOnto },
    /// Removes a file from its row.
    RemoveAttachment { row: RowRef, file: FileRef },
}

/// A feature's request as far as the database takes it: answered, or a
/// question of the bucket.
pub(crate) enum Step {
    Answer(Value),
    Bucket(Box<BucketCall>),
}

/// What an upload's begin declares.
#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Declared {
    name: String,
    media_type: String,
    size: u64,
    sha256: String,
    #[serde(default)]
    caption: Option<String>,
}

/// The file a request names.
#[derive(Deserialize)]
struct NamedFile {
    file: String,
    #[serde(default)]
    variant: Option<String>,
}

#[derive(Deserialize)]
struct Captioned {
    #[serde(default)]
    caption: Option<String>,
}

/// Where a file is filed.
#[derive(Deserialize)]
struct Filed {
    to: RowRef,
    #[serde(default)]
    r#move: Option<bool>,
    #[serde(default)]
    role: Option<String>,
}

/// The kinds of the requests of a row's references and files.
const ROW_KINDS: [&str; 11] = [
    "references",
    "addReference",
    "removeReference",
    "backlinks",
    "attachments",
    "download",
    "beginUpload",
    "completeUpload",
    "captionAttachment",
    "fileAttachment",
    "removeAttachment",
];

/// The row a request names.
#[derive(Deserialize)]
struct Named {
    #[serde(rename = "type")]
    type_name: String,
    id: String,
}

/// What an add and a remove of a reference take beside their row.
#[derive(Deserialize)]
struct Pointed {
    to: RowRef,
    #[serde(default)]
    role: Option<String>,
}

#[derive(Deserialize)]
struct Limited {
    #[serde(default)]
    limit: Option<u32>,
}

/// Members of a request, as they read.
fn members<T: DeserializeOwned>(request: &Value) -> Result<T, Refusal> {
    T::deserialize(request)
        .map_err(|error| Refusal::invalid_argument(format!("not a request: {error}")))
}

pub(crate) fn answer(value: impl Serialize) -> Result<Value, Refusal> {
    serde_json::to_value(value).map_err(|error| internal(error.to_string()))
}

/// A refusal as the problem a route and a tool answer: one of a
/// declaration's rules by the rule's own code, as a build's server does.
pub(crate) fn problem_of(refusal: &Refusal, request_id: &str) -> HttpResponse {
    if refusal.class != ROW_FEATURE_ERROR {
        return refusal_problem(refusal, request_id);
    }
    let mut details = refusal.details.as_deref().cloned().unwrap_or_default();
    let rule = match details.shift_remove("rule") {
        Some(Value::String(rule)) => rule,
        _ => refusal.code.as_str().to_owned(),
    };
    let details = (!details.is_empty()).then_some(Value::Object(details));
    problem(refusal.status, &refusal.message, &rule, details, request_id)
}

impl FeatureRequest {
    /// A request in its JSON form ([`Runtime::answer`]); `None` for a kind
    /// that is no feature's.
    pub fn of(request: &Value) -> Result<Option<Self>, Refusal> {
        let none = Map::new();
        Self::called(request, request.as_object().unwrap_or(&none))
    }

    /// The request a call of a tool makes with its arguments; `None` for a
    /// tool that is no feature's.
    pub fn called(call: &Value, arguments: &Map<String, Value>) -> Result<Option<Self>, Refusal> {
        Ok(match call.get("kind").and_then(Value::as_str) {
            Some("search") => Some(FeatureRequest::Search(
                search_tool_request(arguments).map_err(|error| refusal_of(&error))?,
            )),
            Some(kind) if ROW_KINDS.contains(&kind) => {
                // What the tool names holds over what its arguments say.
                let mut request = arguments.clone();
                for (name, value) in call.as_object().into_iter().flatten() {
                    request.insert(name.clone(), value.clone());
                }
                Some(Self::of_row(kind, &Value::Object(request))?)
            }
            _ => None,
        })
    }

    /// A request of a row's, its members beside the row it names.
    fn of_row(kind: &str, request: &Value) -> Result<Self, Refusal> {
        let Named { type_name, id } = members(request)?;
        let row = RowRef::new(type_name, id);
        let file = || -> Result<(FileRef, Option<String>), Refusal> {
            let NamedFile { file, variant } = members(request)?;
            Ok((FileRef::new(&row.table, file), variant))
        };
        Ok(match kind {
            "references" => FeatureRequest::References(row),
            "backlinks" => FeatureRequest::Backlinks {
                limit: members::<Limited>(request)?.limit,
                row,
            },
            "addReference" => {
                let Pointed { to, role } = members(request)?;
                FeatureRequest::AddReference {
                    from: row,
                    to,
                    role: role.unwrap_or_default(),
                }
            }
            "removeReference" => {
                let Pointed { to, role } = members(request)?;
                FeatureRequest::RemoveReference {
                    from: row,
                    to,
                    role,
                }
            }
            "attachments" => FeatureRequest::Attachments(row),
            "download" => {
                let (file, variant) = file()?;
                FeatureRequest::Download { row, file, variant }
            }
            "beginUpload" => {
                let declared: Declared = members(request)?;
                FeatureRequest::BeginUpload(BeginFile {
                    to: row,
                    name: declared.name,
                    media_type: declared.media_type,
                    size: declared.size,
                    sha256: declared.sha256,
                    caption: declared.caption,
                })
            }
            "completeUpload" => FeatureRequest::CompleteUpload {
                file: file()?.0,
                row,
            },
            "captionAttachment" => FeatureRequest::CaptionAttachment {
                file: file()?.0,
                caption: members::<Captioned>(request)?.caption,
                row,
            },
            "fileAttachment" => {
                let Filed { to, r#move, role } = members(request)?;
                FeatureRequest::FileAttachment {
                    input: FileOnto {
                        file: file()?.0,
                        to,
                        r#move: r#move.unwrap_or_default(),
                        role,
                    },
                    row,
                }
            }
            "removeAttachment" => FeatureRequest::RemoveAttachment {
                file: file()?.0,
                row,
            },
            other => {
                return Err(Refusal::invalid_argument(format!(
                    "not a request: no kind is {other}"
                )))
            }
        })
    }

    /// The types a request is of, and whether it writes a row of each; none
    /// for one of the namespace, which asks the policy of each type.
    fn asks(&self) -> Vec<(&str, Action)> {
        match self {
            FeatureRequest::Search(_) => Vec::new(),
            FeatureRequest::References(row)
            | FeatureRequest::Backlinks { row, .. }
            | FeatureRequest::Attachments(row)
            | FeatureRequest::Download { row, .. } => vec![(&row.table, Action::Read)],
            FeatureRequest::AddReference { from, .. }
            | FeatureRequest::RemoveReference { from, .. } => vec![(&from.table, Action::Write)],
            FeatureRequest::BeginUpload(input) => vec![(&input.to.table, Action::Write)],
            FeatureRequest::CompleteUpload { row, .. }
            | FeatureRequest::CaptionAttachment { row, .. }
            | FeatureRequest::RemoveAttachment { row, .. } => vec![(&row.table, Action::Write)],
            // The row the file is of points at the one it goes to.
            FeatureRequest::FileAttachment { row, input } => vec![
                (&row.table, Action::Write),
                (&input.to.table, Action::Write),
            ],
        }
    }

    /// Whether the request asks the bucket, before its answer or after what
    /// it writes.
    pub fn asks_bucket(&self) -> bool {
        matches!(
            self,
            FeatureRequest::Download { .. }
                | FeatureRequest::BeginUpload(_)
                | FeatureRequest::CompleteUpload { .. }
        )
    }

    /// The database's part of the request, in one transaction of a store.
    /// The inner refusal is one whose work stays: an upload's whose bytes
    /// are not those it declared.
    pub fn step<C: Db>(
        &self,
        store: &mut RuntimeStore<C>,
        asking: &Asking<'_>,
        read: Option<&UploadRead>,
    ) -> Result<Result<Step, Refusal>, Refusal> {
        store.overtaking(|store| {
            // A write is undone with its transaction where the types it was
            // held to no longer stand.
            let ran = store.unit(|store| {
                let step = self.ran(store, asking, read)?;
                if store.beside_holds()? {
                    Ok(step)
                } else {
                    Err(None)
                }
            });
            match ran {
                Ok(step) => Ok(Some(step)),
                Err(None) => Ok(None),
                Err(Some(refusal)) => Err(refusal),
            }
        })
    }

    /// [`Self::step`] in the store's transaction.
    fn ran<C: Db>(
        &self,
        store: &mut RuntimeStore<C>,
        asking: &Asking<'_>,
        read: Option<&UploadRead>,
    ) -> Result<Result<Step, Refusal>, Refusal> {
        // unit began the transaction and followed the latest publish.
        let types = store.types();
        let backlinks = matches!(self, FeatureRequest::Backlinks { .. });
        for (type_name, _) in self.asks() {
            types.asked(type_name, backlinks)?;
        }
        let done = match self {
            FeatureRequest::Search(search) => answer(store.search(search, asking)?),
            FeatureRequest::References(row) => answer(store.references_of(row, asking)?),
            FeatureRequest::AddReference { from, to, role } => {
                answer(store.add_reference(from, to, role, asking)?)
            }
            FeatureRequest::RemoveReference { from, to, role } => Ok(json!({
                "removed": store.remove_reference(from, to, role.as_deref(), asking)?
            })),
            FeatureRequest::Backlinks { row, limit } => {
                answer(store.backlinks(row, *limit, asking)?)
            }
            FeatureRequest::Attachments(row) => answer(store.attachments(row, asking)?),
            FeatureRequest::Download { row, file, variant } => {
                let call = store.download(row, file, variant.as_deref(), asking)?;
                return Ok(Ok(Step::Bucket(Box::new(call))));
            }
            FeatureRequest::BeginUpload(input) => {
                return Ok(Ok(Step::Bucket(Box::new(
                    store.begin_upload(input, asking)?,
                ))));
            }
            FeatureRequest::CompleteUpload { row, file } => match read {
                None => {
                    return Ok(Ok(Step::Bucket(Box::new(
                        store.uploading(row, file, asking)?,
                    ))))
                }
                Some(read) => match store.complete_upload(row, file, read, asking)? {
                    Ok(ready) => answer(ready),
                    Err(refused) => return Ok(Err(refused)),
                },
            },
            FeatureRequest::CaptionAttachment { row, file, caption } => {
                answer(store.caption_attachment(row, file, caption.as_deref(), asking)?)
            }
            FeatureRequest::FileAttachment { row, input } => {
                answer(store.file_attachment(row, input, asking)?)
            }
            FeatureRequest::RemoveAttachment { row, file } => {
                store.remove_attachment(row, file, asking)?;
                Ok(Value::Bool(true))
            }
        }?;
        Ok(Ok(Step::Answer(done)))
    }

    /// The request and the namespace a route names; `None` for a route that
    /// is no feature's.
    pub fn route(
        request: &HttpRequest,
        request_id: &str,
    ) -> Result<Option<(String, Self)>, HttpResponse> {
        // A path that does not decode, and a namespace that is none, are
        // the handler's router's to refuse.
        let Some(segments) = request
            .path
            .split('/')
            .skip(1)
            .map(decode_segment)
            .collect::<Option<Vec<String>>>()
        else {
            return Ok(None);
        };
        let segments: Vec<&str> = segments.iter().map(String::as_str).collect();
        let ["namespaces", namespace, rest @ ..] = segments.as_slice() else {
            return Ok(None);
        };
        if !is_valid_namespace(namespace) {
            return Ok(None);
        }
        let query = query_pairs(&request.query);
        let bad = |detail: &str| problem(400, detail, "bad_request", None, request_id);
        let method = request.method.to_uppercase();
        if let ["schemas", type_name, "instances", id, feature @ ..] = rest {
            let (kind, file, takes_body) = match (method.as_str(), feature) {
                ("GET", ["references"]) => ("references", None, false),
                ("POST", ["references"]) => ("addReference", None, true),
                ("POST", ["references", "remove"]) => ("removeReference", None, true),
                ("GET", ["backlinks"]) => ("backlinks", None, false),
                ("GET", ["files"]) => ("attachments", None, false),
                ("POST", ["files"]) => ("beginUpload", None, true),
                ("GET", ["files", file]) => ("download", Some(file), false),
                ("PATCH", ["files", file]) => ("captionAttachment", Some(file), true),
                ("DELETE", ["files", file]) => ("removeAttachment", Some(file), false),
                ("POST", ["files", file, "complete"]) => ("completeUpload", Some(file), false),
                ("POST", ["files", file, "file"]) => ("fileAttachment", Some(file), true),
                _ => return Ok(None),
            };
            let mut named = Map::new();
            if takes_body {
                match required_body(request, JSON, request_id)? {
                    Value::Object(members) => named = members,
                    _ => return Err(bad("the body is no JSON object")),
                }
            }
            for name in ["limit", "variant"] {
                if let Some((_, given)) = query.iter().find(|(given, _)| given == name) {
                    let given = match name {
                        "limit" => json!(whole(Some(given), name).map_err(|detail| bad(&detail))?),
                        _ => json!(given),
                    };
                    named.insert(name.to_owned(), given);
                }
            }
            // What the path names holds over the body's members.
            named.insert("type".to_owned(), json!(type_name));
            named.insert("id".to_owned(), json!(id));
            if let Some(file) = file {
                named.insert("file".to_owned(), json!(file));
            }
            let routed = Self::of_row(kind, &Value::Object(named))
                .map_err(|refusal| bad(&refusal.message))?;
            return Ok(Some(((*namespace).to_owned(), routed)));
        }
        let routed = match (method.as_str(), rest) {
            ("GET", ["search"]) => {
                FeatureRequest::Search(search_of(&query).map_err(|detail| bad(&detail))?)
            }
            _ => return Ok(None),
        };
        Ok(Some(((*namespace).to_owned(), routed)))
    }
}

/// `?q&tables&scope&limit&offset`, a list comma-separated or repeated, as a
/// build's search route reads it.
fn search_of(query: &[(String, String)]) -> Result<SearchRequest, String> {
    let one = |name: &str| {
        query
            .iter()
            .find(|(given, _)| given == name)
            .map(|(_, value)| value.as_str())
    };
    let list = |name: &str| {
        let values: Vec<String> = query
            .iter()
            .filter(|(given, _)| given == name)
            .flat_map(|(_, value)| value.split(','))
            .filter(|value| !value.is_empty())
            .map(str::to_owned)
            .collect();
        (!values.is_empty()).then_some(values)
    };
    Ok(SearchRequest {
        q: one("q").unwrap_or_default().to_owned(),
        tables: list("tables"),
        scope: list("scope"),
        limit: whole(one("limit"), "limit")?,
        offset: whole(one("offset"), "offset")?,
        vector: None,
    })
}

fn whole(given: Option<&str>, name: &str) -> Result<Option<i64>, String> {
    given
        .map(|value| {
            value
                .parse()
                .map_err(|_| format!("{name} is a whole number, not {value}"))
        })
        .transpose()
}

/// The refusal of a request of a namespace that has no database.
pub(crate) fn nothing_published(namespace: &str) -> Refusal {
    Refusal::not_found(format!("nothing is published in {namespace}"))
}

impl Runtime {
    /// Asks the policy for what a request of a feature reads and writes.
    pub(crate) fn admit_feature(
        &self,
        namespace: &str,
        caller: &Caller,
        request: &FeatureRequest,
    ) -> Result<(), Refusal> {
        Handler::new(&self.core, &self.declarations).admit_caller(caller)?;
        for (type_name, action) in request.asks() {
            self.policy.require(
                &Question::new(caller, action, type_name).in_namespace(namespace.to_owned()),
                self.core.matcher(),
            )?;
        }
        Ok(())
    }

    /// Serves a request of a feature in `namespace` as the caller, its
    /// bucket's part too.
    pub(crate) fn feature_in(
        &mut self,
        namespace: &str,
        caller: &Caller,
        request: &FeatureRequest,
    ) -> Result<Value, Refusal> {
        let mut read = None;
        loop {
            match self.feature_step(namespace, caller, request, read.as_ref())? {
                Step::Answer(answer) => return Ok(answer),
                Step::Bucket(call) => match wait(call.run())? {
                    Asked::Answer(answer) => return Ok(answer),
                    Asked::Read(bytes) => read = Some(bytes),
                },
            }
        }
    }

    /// The database's part of a request, whose bucket's part the caller of
    /// this runs: `read` is what the bucket held of the upload it completes,
    /// once it was asked. Then, unless the host drains when asked, runs the
    /// queues. The caller, the policy and the row are asked each time.
    pub(crate) fn feature_step(
        &mut self,
        namespace: &str,
        caller: &Caller,
        request: &FeatureRequest,
        read: Option<&UploadRead>,
    ) -> Result<Step, Refusal> {
        let ns = self.effective_namespace(namespace).to_owned();
        self.admit_feature(&ns, caller, request)?;
        let core = self.core.clone();
        let policy = self.policy.clone();
        let Some(store) = self.store_for_mut(&ns, false)? else {
            return Err(nothing_published(&ns));
        };
        let may_read = |name: &str| {
            policy.allows(
                &Question::new(caller, Action::Read, name).in_namespace(ns.clone()),
                core.matcher(),
            )
        };
        let asking = Asking::new(caller, &may_read);
        let step = request.step(store, &asking, read);
        self.drain_after_response(
            &ns,
            if step.is_ok() {
                crate::DrainFrom::CurrentRequest
            } else {
                crate::DrainFrom::DetachedRequest
            },
        );
        step?
    }

    /// The tools of the features a caller may call, each `{tool, call}`.
    pub(crate) fn feature_tools(
        &self,
        namespace: &str,
        caller: &Caller,
        handle: Option<&str>,
    ) -> Vec<Value> {
        let ns = self.effective_namespace(namespace).to_owned();
        let Some(store) = self.store_for_ref(&ns) else {
            return Vec::new();
        };
        let (policy, declarations, core) = (&self.policy, &self.declarations, &self.core);
        let types = store.types();
        let allows = |action: Action, schema: &str| {
            policy.allows(
                &Question::new(caller, action, schema).in_namespace(ns.clone()),
                core.matcher(),
            )
        };
        let invocation = declarations.invocation_policy();
        let Types { features, .. } = &*types;
        let mut tools = Vec::new();
        if features
            .searchables
            .keys()
            .any(|name| allows(Action::Read, name))
        {
            // The tool a build's MCP server lists.
            let search = search_mcp_tool();
            let text = |name: &str| search[name].as_str().unwrap_or_default().to_owned();
            tools.push(tool(
                invocation,
                text("name"),
                text("title"),
                text("description"),
                search["inputSchema"].clone(),
                true,
                json!({"kind": "search"}),
            ));
        }
        let id = json!({"type": "string", "description": "The row's key."});
        if let Some(references) = &features.references {
            for name in types.types.keys() {
                let snake = snake_case(name);
                if handle.is_some_and(|wanted| !wanted.starts_with(&snake)) {
                    continue;
                }
                let call = |kind: &str| json!({"kind": kind, "type": name});
                let (reads, holds) = (
                    allows(Action::Read, name),
                    references.holders.contains_key(name),
                );
                if holds && reads {
                    tools.push(tool(
                        invocation,
                        format!("{snake}_references"),
                        format!("References of {name}"),
                        format!("The rows a {name} points at, oldest first, each one the caller may read, with the role it points with."),
                        input(json!({"id": id}), &["id"]),
                        true,
                        call("references"),
                    ));
                }
                if holds && allows(Action::Write, name) {
                    tools.push(tool(
                        invocation,
                        format!("{snake}_add_reference"),
                        format!("Point {name} at a row"),
                        format!("Makes a {name} point at a row of any table it may, once per role."),
                        input(
                            json!({
                                "id": id,
                                "to": {
                                    "type": "object",
                                    "description": "The row it points at.",
                                    "properties": {
                                        "table": {"type": "string", "description": "The row's type."},
                                        "key": {"type": "string"},
                                    },
                                    "required": ["table", "key"],
                                    "additionalProperties": false,
                                },
                                "role": {"type": "string", "description": "What the reference is for; none unless set."},
                            }),
                            &["id", "to"],
                        ),
                        false,
                        call("addReference"),
                    ));
                }
                if reads && references.targets.contains_key(name) {
                    tools.push(tool(
                        invocation,
                        format!("{snake}_backlinks"),
                        format!("Backlinks of {name}"),
                        format!("The rows that point at a {name}, most recent first, each one the caller may read."),
                        input(
                            json!({
                                "id": id,
                                "limit": {"type": "integer", "minimum": 1, "maximum": 1000},
                            }),
                            &["id"],
                        ),
                        true,
                        call("backlinks"),
                    ));
                }
            }
        }
        // A file's bytes go to and from the bucket through a URL, which no
        // tool call carries, so the tool of a row's files lists them.
        let holders = features
            .attachments
            .iter()
            .flat_map(|files| files.holders.keys());
        for name in holders.filter(|name| allows(Action::Read, name)) {
            if handle.is_some_and(|wanted| wanted != format!("{}_attachments", snake_case(name))) {
                continue;
            }
            tools.push(tool(
                invocation,
                format!("{}_attachments", snake_case(name)),
                format!("Files of {name}"),
                format!("The files of a {name}, oldest first, each with its name, media type, size and caption."),
                input(json!({"id": id}), &["id"]),
                true,
                json!({"kind": "attachments", "type": name}),
            ));
        }
        tools
    }
}
