//! The writes a batch holds, a tool calls and HTTP routes. Transport code
//! supplies path segments, headers or a tool's fixed target. The members
//! below describe the same request after that step, including which ones
//! a caller supplies. The MCP input schemas use these same members.

use serde_json::{Map, Value};

use crate::handler::Request;

#[derive(Clone, Copy, PartialEq)]
pub(super) enum Kind {
    Create,
    Update,
    Upsert,
    Delete,
    Restore,
    Operation,
}

#[derive(Clone, Copy)]
pub(super) enum Source<'a> {
    Batch,
    Http(&'a str),
    Tool(&'a Value),
}

pub(super) struct Spec {
    pub name: &'static str,
    required: &'static [&'static str],
    optional: &'static [&'static str],
}

impl Kind {
    pub const ALL: [Self; 6] = [
        Self::Create,
        Self::Update,
        Self::Upsert,
        Self::Delete,
        Self::Restore,
        Self::Operation,
    ];

    pub fn named(name: &str) -> Option<Self> {
        Self::ALL.into_iter().find(|kind| kind.spec().name == name)
    }

    pub fn spec(self) -> Spec {
        match self {
            Self::Create => Spec {
                name: "create",
                required: &["data"],
                optional: &["id", "behaviors"],
            },
            Self::Update => Spec {
                name: "update",
                required: &["id", "patch"],
                optional: &["expectedVersion", "preconditions"],
            },
            Self::Upsert => Spec {
                name: "upsert",
                required: &["key"],
                optional: &["data", "behaviors"],
            },
            Self::Delete => Spec {
                name: "delete",
                required: &["id"],
                optional: &["expectedVersion", "preconditions"],
            },
            Self::Restore => Spec {
                name: "restore",
                required: &["id"],
                optional: &["patch", "expectedVersion", "preconditions"],
            },
            Self::Operation => Spec {
                name: "operation",
                required: &["id", "operation"],
                optional: &["use", "params", "expectedVersion", "preconditions"],
            },
        }
    }

    // A single-row create takes its key in data. An operation tool has
    // already been bound to a particular use and operation by the handler.
    pub fn members(self, tool: bool) -> impl Iterator<Item = (&'static str, bool)> {
        let spec = self.spec();
        spec.required
            .iter()
            .map(|&name| (name, true))
            .chain(spec.optional.iter().map(|&name| (name, false)))
            .filter(move |&(name, _)| {
                !tool
                    || !matches!(
                        (self, name),
                        (Self::Create, "id") | (Self::Operation, "use" | "operation")
                    )
            })
    }

    fn validate(self, source: Source<'_>, values: &Map<String, Value>) -> Result<(), String> {
        let tool = matches!(source, Source::Tool(_));
        let allowed = |name: &str| {
            let metadata = match source {
                Source::Batch => matches!(name, "type" | "kind"),
                Source::Tool(call) => {
                    name == crate::tools::CONFIRMATION_ARGUMENT
                        || (name == "type" && call["type"].as_str().is_none())
                }
                Source::Http(_) => false,
            };
            metadata || self.members(tool).any(|(member, _)| member == name)
        };
        if let Some(unknown) = values.keys().find(|name| !allowed(name)) {
            if self == Self::Create && matches!(source, Source::Http(_)) {
                return Err(format!(
                    r#"A create body has only "id", "data" and "behaviors", not "{unknown}""#
                ));
            }
            let article = if matches!(self, Self::Update | Self::Upsert | Self::Operation) {
                "an"
            } else {
                "a"
            };
            return Err(format!(
                "{article} {} has no \"{unknown}\"",
                self.spec().name
            ));
        }
        Ok(())
    }

    pub fn decode(
        self,
        source: Source<'_>,
        mut values: Map<String, Value>,
    ) -> Result<Request, String> {
        self.validate(source, &values)?;
        let type_name = match source {
            Source::Http(name) => name.to_owned(),
            Source::Tool(call) => call["type"]
                .as_str()
                .map(str::to_owned)
                .map_or_else(|| source.text(&values, "type"), Ok)?,
            Source::Batch => source.text(&values, "type")?,
        };
        for (name, required) in self.members(matches!(source, Source::Tool(_))) {
            if required && member(&values, name).is_none() {
                return Err(source.problem(name, "required"));
            }
        }
        let preconditions = source.object(&mut values, "preconditions")?;
        let expected_version = member(&values, "expectedVersion")
            .map(|value| value.as_i64().ok_or("expectedVersion is a whole number"))
            .transpose()?;
        Ok(match self {
            Self::Create => {
                let mut data = source.object(&mut values, "data")?;
                if member(&values, "id").is_some() {
                    let id = source.text(&values, "id")?;
                    data.entry("id").or_insert(Value::String(id));
                }
                Request::Create {
                    type_name,
                    data,
                    params: source.object(&mut values, "behaviors")?,
                }
            }
            Self::Upsert => Request::Upsert {
                type_name,
                key: source.object(&mut values, "key")?,
                data: source.object(&mut values, "data")?,
                params: source.object(&mut values, "behaviors")?,
            },
            Self::Update => Request::Update {
                type_name,
                id: source.text(&values, "id")?,
                patch: source.object(&mut values, "patch")?,
                preconditions,
                expected_version,
            },
            Self::Delete => Request::Delete {
                type_name,
                id: source.text(&values, "id")?,
                preconditions,
                expected_version,
            },
            Self::Restore => Request::Restore {
                type_name,
                id: source.text(&values, "id")?,
                patch: source.object(&mut values, "patch")?,
                preconditions,
                expected_version,
            },
            Self::Operation => {
                let (use_id, operation) = if let Source::Tool(call) = source {
                    (
                        call["use"].as_str().unwrap_or_default().to_owned(),
                        call["operation"].as_str().unwrap_or_default().to_owned(),
                    )
                } else {
                    let named = source.text(&values, "operation")?;
                    if member(&values, "use").is_some() {
                        (source.text(&values, "use")?, named)
                    } else {
                        operation(&named)
                    }
                };
                Request::Operation {
                    type_name,
                    id: source.text(&values, "id")?,
                    use_id,
                    operation,
                    params: values.remove("params").unwrap_or(Value::Null),
                    preconditions,
                    expected_version,
                }
            }
        })
    }
}

pub(super) fn batch_item(item: &Value) -> Result<Request, String> {
    let Value::Object(values) = item else {
        return Err("an item is an object with a kind and a type".to_owned());
    };
    let name = Source::Batch.text(values, "kind")?;
    let kind = Kind::named(&name).ok_or_else(|| {
        format!("kind is create, update, upsert, delete, restore or operation, not {name}")
    })?;
    kind.decode(Source::Batch, values.clone())
}

// An unqualified name leaves the choice of use to the handler.
pub(super) fn operation(segment: &str) -> (String, String) {
    match segment.rsplit_once('.') {
        Some((use_id, operation)) => (use_id.to_owned(), operation.to_owned()),
        None => (String::new(), segment.to_owned()),
    }
}

fn member<'a>(values: &'a Map<String, Value>, name: &str) -> Option<&'a Value> {
    values.get(name).filter(|value| !value.is_null())
}

impl Source<'_> {
    // Preserve the HTTP create route's diagnostics, including its wire
    // names. Other bodies were already unwrapped and checked by the router.
    fn problem(self, name: &str, reason: &str) -> String {
        match (self, name) {
            (Self::Http(_), "data") => r#"A create body needs the row as "data", an object"#.into(),
            (Self::Http(_), "id") => r#""id" is a string"#.into(),
            (Self::Http(_), "behaviors") => {
                r#""behaviors" is an object of each use's create parameters"#.into()
            }
            _ => format!("{name} is {reason}"),
        }
    }

    fn text(self, values: &Map<String, Value>, name: &str) -> Result<String, String> {
        match member(values, name) {
            Some(Value::String(text)) if !matches!(self, Self::Batch) || !text.is_empty() => {
                Ok(text.clone())
            }
            Some(_) => Err(self.problem(name, "a string")),
            None => Err(self.problem(name, "required")),
        }
    }

    fn object(
        self,
        values: &mut Map<String, Value>,
        name: &str,
    ) -> Result<Map<String, Value>, String> {
        match values.remove(name) {
            Some(Value::Object(object)) => Ok(object),
            None | Some(Value::Null) => Ok(Map::new()),
            Some(_) => Err(self.problem(name, "an object")),
        }
    }
}
