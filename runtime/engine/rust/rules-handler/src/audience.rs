//! A type's `@audience` (D156, #1324) as the handler holds its rows to it:
//! who may read, comment on and change a row, resolved by the database's
//! triggers into the row's own columns, and compared here with the caller.
//! The rule is the compiled repositories' (`audienceConditions`): a
//! publish and a build give one table one answer.
//!
//! A row names the principals of its audience by id. The caller's ids are
//! its subject, whom an agent run acts for, and the teams the host says it
//! belongs to ([`superschematic_rules::Caller::teams`]), each that is a
//! UUID ([`Reader`]). A caller with none reads the rows everyone may. The
//! background `system` caller, which runs the deadlines and the changes,
//! reads and writes every row, as a job of a compiled server does.
//!
//! A list, a lookup, an aggregate and each read of rows a behavior makes as
//! its caller are held in the store's query ([`crate::StoreRead`]'s
//! `reader`), so a page is full and a count holds no row the caller may not
//! read. A request about one row reads the row and compares it here
//! ([`reach`]): a row the caller may not read is answered as one that is
//! not there, and one it reads and may not write so as `forbidden`, the
//! level it lacks in `details.needs`.

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use superschematic_rules::{Caller, Code, PermissionMatcher, Refusal, SchemaIssue};

use crate::declarations::DeclaredOperation;
use crate::document::{Field, Kind, Model};
use crate::store::StoredRow;
use crate::values::uuid_of;

/// The levels an audience may list, from the least (`ir.AudienceLevels`).
pub const LEVELS: [&str; 3] = ["read", "comment", "edit"];

/// The columns every audience adds, as the loader names them.
pub const AUDIENCE: &str = "audience";
pub const NAMED: &str = "audienceNamed";
pub const AGENT_ACCESS: &str = "agentAccess";
pub const EFFECTIVE_AUDIENCE: &str = "effectiveAudience";
pub const EFFECTIVE_AGENTS: &str = "effectiveAgents";
/// The column a table with levels adds: the level everyone holds.
pub const EVERYONE: &str = "audienceEveryone";

/// What a row lets an agent run do, the first of them all its principals
/// may.
pub const AGENT_ACCESSES: [&str; 3] = ["followRole", "readOnly", "none"];
const UUID: &str = "Identity.UUID";

/// What a caller lacks when it may not change whom a row is shared with, in
/// `details.needs`.
pub const SHARE: &str = "share";

fn capitalized(name: &str) -> String {
    let mut chars = name.chars();
    chars.next().map_or_else(String::new, |first| {
        first.to_uppercase().chain(chars).collect()
    })
}

/// The column that lists the principals a row names at a level.
pub fn named_field(level: &str) -> String {
    if level == LEVELS[0] {
        NAMED.to_owned()
    } else {
        format!("audience{}", capitalized(level))
    }
}

/// The column that holds the principals who hold a level, resolved.
pub fn effective_field(level: &str) -> String {
    if level == LEVELS[0] {
        EFFECTIVE_AUDIENCE.to_owned()
    } else {
        format!("effective{}", capitalized(level))
    }
}

/// The relation a row inherits its audience through: the member a row
/// holds its parent's key under, and the parent's type.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Parent {
    pub member: String,
    pub target: String,
}

/// A type's `@audience` declaration, as its document gives it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Audience {
    /// The member that holds the owner's id: a relation's `<name>Id`,
    /// `createdBy` when the declaration names none.
    pub owner: String,
    pub parent: Option<Parent>,
    /// The levels it lists, from the least; none for a type whose readers
    /// may write its rows.
    pub levels: Vec<String>,
    /// The permission that lets a caller who does not own a row change
    /// whom it is shared with.
    pub share_permission: Option<String>,
    /// The levels of the operations that differ from their declarations',
    /// by `Behavior.operation`.
    pub operation_levels: BTreeMap<String, String>,
    default: String,
    agents: String,
}

fn text(given: &Map<String, Value>, name: &str) -> Option<String> {
    given
        .get(name)
        .and_then(Value::as_str)
        .filter(|text| !text.is_empty())
        .map(str::to_owned)
}

impl Audience {
    /// Reads a type's `audience` against its fields, pushing each issue it
    /// finds; `None` for a type that declares none.
    pub fn read(
        given: Option<&Value>,
        path: &str,
        fields: &[Field],
        issues: &mut Vec<SchemaIssue>,
    ) -> Option<Audience> {
        let given = given.filter(|given| !given.is_null())?;
        let Some(given) = given.as_object() else {
            issues.push(SchemaIssue::new(path, "an audience is a JSON object"));
            return None;
        };
        // Both change who reads a row the audience shares with everyone, so
        // a handler that does not resolve them refuses the type and never
        // serves its rows by the older rule (#1360).
        for (name, given) in [
            (
                "public",
                given
                    .get("public")
                    .and_then(Value::as_bool)
                    .unwrap_or(false),
            ),
            ("links", text(given, "links").is_some()),
        ] {
            if given {
                issues.push(SchemaIssue::new(
                    format!("{path}/{name}"),
                    format!("an audience's {name} is not served in runtime mode (#1360)"),
                ));
            }
        }
        let member = |name: &str| {
            fields.iter().find(|field| {
                field.name == name
                    || field
                        .relation
                        .as_ref()
                        .is_some_and(|relation| relation.name == name)
            })
        };
        let owner = text(given, "owner").unwrap_or_else(|| "createdBy".to_owned());
        let owner = match member(&owner) {
            Some(field)
                if !field.list && (field.kind == Kind::Uuid || field.relation.is_some()) =>
            {
                field.name.clone()
            }
            _ => {
                issues.push(SchemaIssue::new(
                    format!("{path}/owner"),
                    format!("the owner {owner} is no field of the type that holds an id"),
                ));
                return None;
            }
        };
        let parent = match text(given, "inheritFrom") {
            None => None,
            Some(name) => {
                let found = member(&name).and_then(|field| {
                    let relation = field.relation.as_ref()?;
                    Some(Parent {
                        member: field.name.clone(),
                        target: relation.target.clone(),
                    })
                });
                if found.is_none() {
                    issues.push(SchemaIssue::new(
                        format!("{path}/inheritFrom"),
                        format!("{name} is no to-one relation of the type"),
                    ));
                }
                found
            }
        };
        let levels: Vec<String> = given
            .get("levels")
            .and_then(Value::as_array)
            .map(|levels| {
                levels
                    .iter()
                    .filter_map(Value::as_str)
                    .map(str::to_owned)
                    .collect()
            })
            .unwrap_or_default();
        let ranks: Vec<Option<usize>> = levels.iter().map(|level| rank(level)).collect();
        if !levels.is_empty()
            && (ranks[0] != Some(0)
                || ranks.iter().any(Option::is_none)
                || ranks.windows(2).any(|pair| pair[0] >= pair[1]))
        {
            issues.push(SchemaIssue::new(
                format!("{path}/levels"),
                format!(
                    "levels are drawn from {} in order, the first read",
                    LEVELS.join(", ")
                ),
            ));
            return None;
        }
        let default = text(given, "default").unwrap_or_else(|| {
            if parent.is_some() {
                "inherit"
            } else {
                "everyone"
            }
            .to_owned()
        });
        Some(Audience {
            owner,
            parent,
            levels,
            share_permission: text(given, "sharePermission"),
            operation_levels: given
                .get("operationLevels")
                .and_then(Value::as_object)
                .map(|levels| {
                    levels
                        .iter()
                        .filter_map(|(name, level)| {
                            Some((name.clone(), level.as_str()?.to_owned()))
                        })
                        .collect()
                })
                .unwrap_or_default(),
            default,
            agents: text(given, "agents").unwrap_or_else(|| AGENT_ACCESSES[0].to_owned()),
        })
    }

    /// The columns the audience adds to its type, as the loader adds them
    /// (`internal/loader/access`): each a member of a row, the resolved
    /// ones kept by the store.
    pub fn fields(&self) -> Vec<Field> {
        let mut audiences = vec!["everyone", "private", "named"];
        if self.parent.is_some() {
            audiences.push("inherit");
        }
        let one_of = |values: &[&str]| Kind::Enum(values.iter().map(|v| (*v).to_owned()).collect());
        let word =
            |name: &str, values: &[&str], default: &str, kept: bool, description: &str| Field {
                name: name.to_owned(),
                type_name: "string".to_owned(),
                kind: one_of(values),
                list: false,
                required: true,
                default: Some(Value::from(default)),
                kept,
                description: description.to_owned(),
                ..blank()
            };
        let ids = |name: String, kept: bool, description: String| Field {
            name,
            type_name: UUID.to_owned(),
            kind: Kind::Uuid,
            list: true,
            kept,
            description,
            ..blank()
        };
        let mut fields = vec![
            word(
                AUDIENCE,
                &audiences,
                &self.default,
                false,
                "Who may see the row: everyone, private (its owner alone), named (its owner and audienceNamed) or inherit (what its parent sees).",
            ),
            ids(
                NAMED.to_owned(),
                false,
                "The principals a named row is visible to beside its owner, by their ids.".to_owned(),
            ),
            word(
                AGENT_ACCESS,
                &AGENT_ACCESSES,
                &self.agents,
                false,
                "What an agent run may do with the row: followRole, readOnly or none.",
            ),
            ids(
                EFFECTIVE_AUDIENCE.to_owned(),
                true,
                "The principals the row is visible to, by their ids, or no value for everyone. The database keeps it: a write of it changes nothing.".to_owned(),
            ),
            word(
                EFFECTIVE_AGENTS,
                &AGENT_ACCESSES,
                AGENT_ACCESSES[0],
                true,
                "What an agent run may do with the row, resolved through its parent. The database keeps it: a write of it changes nothing.",
            ),
        ];
        if self.levels.is_empty() {
            return fields;
        }
        let levels: Vec<&str> = self.levels.iter().map(String::as_str).collect();
        fields.push(word(
            EVERYONE,
            &levels,
            LEVELS[0],
            false,
            &format!(
                "What every principal may do with a row whose audience is everyone: {}.",
                self.levels.join(", ")
            ),
        ));
        for level in &self.levels[1..] {
            fields.push(ids(
                named_field(level),
                false,
                format!("The principals a row that is named, or everyone, lets {level} it beside its owner, by their ids."),
            ));
            fields.push(ids(
                effective_field(level),
                true,
                format!("The principals who may {level} the row, by their ids, or no value for everyone. The database keeps it: a write of it changes nothing."),
            ));
        }
        fields
    }

    /// The level a write of a row needs: the last it lists, none for a type
    /// whose readers may write.
    pub fn last(&self) -> Option<&str> {
        self.levels.last().map(String::as_str)
    }

    // at is the level the type holds one that asks `level` to: the first it
    // lists at that level or above, or its last.
    fn at(&self, level: &str) -> Option<&str> {
        self.levels
            .iter()
            .map(String::as_str)
            .find(|listed| rank(listed) >= rank(level))
            .or_else(|| self.last())
    }

    /// What an operation of a row needs (`behaviorlayout.OperationLevel`):
    /// on a type with levels the one `operationLevels` gives it, else its
    /// declaration's, raised to one the type lists; on any other, whether
    /// it writes. An operation no declaration names needs what a write does.
    pub fn operation_needs(
        &self,
        behavior: &str,
        operation: &str,
        declared: Option<&DeclaredOperation>,
    ) -> Need {
        let Some(declared) = declared else {
            return Need::Write;
        };
        if self.levels.is_empty() {
            return if declared.writes {
                Need::Write
            } else {
                Need::Read
            };
        }
        if let Some(level) = self
            .operation_levels
            .get(&format!("{behavior}.{operation}"))
        {
            return Need::Level(level.clone());
        }
        let level = if !declared.level.is_empty() {
            declared.level.as_str()
        } else if !declared.writes || declared.asks_read {
            LEVELS[0]
        } else {
            LEVELS[2]
        };
        Need::Level(self.at(level).unwrap_or(LEVELS[2]).to_owned())
    }

    /// The members that say whom a row of a type with levels is shared
    /// with, its owner among them; none for a type without.
    pub fn sharing(&self) -> Vec<String> {
        if self.levels.is_empty() {
            return Vec::new();
        }
        let mut members = vec![AUDIENCE.to_owned(), EVERYONE.to_owned()];
        members.extend(self.levels.iter().map(|level| named_field(level)));
        members.push(self.owner.clone());
        members
    }

    /// The columns a need compares with the caller: read's, and the level's
    /// own when it is a later one.
    pub fn lists(&self, need: &Need) -> Vec<String> {
        let mut lists = vec![EFFECTIVE_AUDIENCE.to_owned()];
        if let Some(level) = self.level(need).filter(|level| *level != LEVELS[0]) {
            lists.push(effective_field(level));
        }
        lists
    }

    /// The level a need asks for, none on a type without levels.
    pub fn level<'a>(&'a self, need: &'a Need) -> Option<&'a str> {
        match need {
            Need::Read => self.levels.first().map(String::as_str),
            Need::Write => self.last(),
            Need::Level(level) => self.at(level),
        }
    }
}

fn blank() -> Field {
    Field {
        name: String::new(),
        type_name: String::new(),
        kind: Kind::Text,
        list: false,
        required: false,
        unique: false,
        secret: false,
        relation: None,
        min_length: None,
        max_length: None,
        min: None,
        max: None,
        list_min: None,
        list_max: None,
        allowed: None,
        default: None,
        description: String::new(),
        kept: false,
    }
}

fn rank(level: &str) -> Option<usize> {
    LEVELS.iter().position(|known| *known == level)
}

/// What a request needs of a row.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Need {
    /// To see it.
    Read,
    /// To change it: the type's last level.
    Write,
    /// A level, or the first the type lists above it.
    Level(String),
}

impl Need {
    /// Whether the need is more than seeing the row.
    pub fn writes(&self) -> bool {
        match self {
            Need::Read => false,
            Need::Write => true,
            Need::Level(level) => level != LEVELS[0],
        }
    }
}

/// Who asks, as an audience names principals: the ids of the caller, each a
/// UUID's hyphenated text, and whether it is an agent run.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Reader {
    #[serde(default)]
    pub ids: Vec<String>,
    #[serde(default)]
    pub agent: bool,
}

/// A UUID's value as its lowercase hyphenated text.
fn hyphenated(n: u128) -> String {
    let hex = format!("{n:032x}");
    format!(
        "{}-{}-{}-{}-{}",
        &hex[0..8],
        &hex[8..12],
        &hex[12..16],
        &hex[16..20],
        &hex[20..32]
    )
}

impl Reader {
    /// The reader a caller is, or `None` for the background `system` caller,
    /// which no audience holds.
    pub fn of(caller: &Caller) -> Option<Reader> {
        if crate::access::is_system(caller) {
            return None;
        }
        let agent = caller.kind.as_deref() == Some("agent");
        let mut ids: Vec<String> = Vec::new();
        let subjects = std::iter::once(caller.subject.as_str())
            .chain(caller.acting_for.as_deref().filter(|_| agent))
            .chain(caller.teams.iter().map(String::as_str));
        for subject in subjects {
            if let Some(id) = uuid_of(subject).map(hyphenated) {
                if !ids.contains(&id) {
                    ids.push(id);
                }
            }
        }
        Some(Reader { ids, agent })
    }

    /// Whether a value names one of the reader's ids.
    fn is(&self, value: &Value) -> bool {
        value
            .as_str()
            .and_then(uuid_of)
            .is_some_and(|id| self.ids.contains(&hyphenated(id)))
    }

    // in_list is whether a resolved list admits the reader: no value is
    // everyone, and a value that is no list no one.
    fn in_list(&self, list: Option<&Value>) -> bool {
        match list {
            None | Some(Value::Null) => true,
            Some(Value::Array(ids)) => ids.iter().any(|id| self.is(id)),
            Some(_) => false,
        }
    }

    fn admitted(&self, audience: &Audience, data: &Map<String, Value>, need: &Need) -> bool {
        // Every row of the type holds its resolved agent access, so one
        // without it was not read whole.
        let Some(agents) = data.get(EFFECTIVE_AGENTS).and_then(Value::as_str) else {
            return false;
        };
        if self.agent && (agents == "none" || (need.writes() && agents != AGENT_ACCESSES[0])) {
            return false;
        }
        audience
            .lists(need)
            .iter()
            .all(|list| self.in_list(data.get(list)))
    }
}

/// How far a reader reaches a row.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Reach {
    /// The row is one it may read or write as asked.
    Held,
    /// It reads the row and lacks this level.
    Lacks(String),
    /// The row is not there for it.
    Hidden,
}

/// How far a reader reaches a row's own fields. A type with no audience
/// holds no one, and `None` is the system caller.
pub fn reach(
    model: &Model,
    data: &Map<String, Value>,
    reader: Option<&Reader>,
    need: &Need,
) -> Reach {
    let (Some(audience), Some(reader)) = (&model.audience, reader) else {
        return Reach::Held;
    };
    if reader.admitted(audience, data, need) {
        return Reach::Held;
    }
    match audience.level(need).filter(|level| *level != LEVELS[0]) {
        Some(level) if reader.admitted(audience, data, &Need::Read) => {
            Reach::Lacks(level.to_owned())
        }
        _ => Reach::Hidden,
    }
}

/// Whether a reader may read a row.
pub fn reads(model: &Model, row: &StoredRow, reader: Option<&Reader>) -> bool {
    reach(model, &row.data, reader, &Need::Read) == Reach::Held
}

/// The refusal of a row the caller reads and may not write as it asks.
pub fn lacks(type_name: &str, id: &str, level: &str) -> Refusal {
    refused(
        level,
        format!("{type_name} {id}: the caller needs the level {level} on the row"),
    )
}

fn refused(needs: &str, message: String) -> Refusal {
    let mut details = Map::new();
    details.insert("needs".into(), json!(needs));
    Refusal {
        details: Some(Box::new(details)),
        ..Refusal::new(Code::Forbidden, message)
    }
}

/// Holds an update of a row to what its audience asks of a change of whom
/// it is shared with (#1324): its owner, or a caller who holds
/// `sharePermission`. A member given the value the row holds changes
/// nothing. `patch` holds each value in its stored form.
pub fn hold_sharing(
    model: &Model,
    row: &StoredRow,
    patch: &Map<String, Value>,
    caller: &Caller,
    reader: Option<&Reader>,
    matcher: &dyn PermissionMatcher,
) -> Result<(), Refusal> {
    let (Some(audience), Some(reader)) = (&model.audience, reader) else {
        return Ok(());
    };
    let changes = audience.sharing().iter().any(|member| {
        patch.get(member).is_some_and(|given| {
            let held = row.data.get(member).unwrap_or(&Value::Null);
            !crate::values::same(held, given)
        })
    });
    let owns = row
        .data
        .get(&audience.owner)
        .is_some_and(|owner| reader.is(owner));
    let permitted = audience
        .share_permission
        .as_deref()
        .is_some_and(|permission| caller.holds(matcher, permission));
    if !changes || owns || permitted {
        return Ok(());
    }
    let holder = audience
        .share_permission
        .as_ref()
        .map_or_else(String::new, |permission| {
            format!(", or a caller with permission {permission},")
        });
    Err(refused(
        SHARE,
        format!(
            "{} {}: its owner{holder} changes whom it is shared with",
            model.name, row.id
        ),
    ))
}

/// Holds a reader to a row as a request needs it: the not-found of a row
/// that is not there for one it may not read, and the level it lacks for
/// one it may (#1324).
pub fn hold(
    model: &Model,
    row: &StoredRow,
    reader: Option<&Reader>,
    need: &Need,
) -> Result<(), Refusal> {
    match reach(model, &row.data, reader, need) {
        Reach::Held => Ok(()),
        Reach::Lacks(level) => Err(lacks(&model.name, &row.id, &level)),
        Reach::Hidden => Err(crate::handler::not_found(&model.name, &row.id)),
    }
}

/// Who may read a row a signal is about, as the host holds the signal's
/// streams to it: its resolved list, no value for everyone, and its agent
/// access.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Readers {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ids: Option<Vec<String>>,
    pub agents: String,
}

impl Readers {
    /// The readers of a row of a type, no one for a row that is gone;
    /// `None` for a type whose rows no audience holds.
    pub fn of(model: &Model, row: Option<&StoredRow>) -> Option<Readers> {
        model.audience.as_ref()?;
        let held = row.and_then(|row| {
            let agents = row.data.get(EFFECTIVE_AGENTS)?.as_str()?.to_owned();
            let ids = match row.data.get(EFFECTIVE_AUDIENCE) {
                None | Some(Value::Null) => None,
                Some(Value::Array(ids)) => Some(
                    ids.iter()
                        .filter_map(Value::as_str)
                        .map(str::to_owned)
                        .collect(),
                ),
                Some(_) => return None,
            };
            Some(Readers { ids, agents })
        });
        Some(held.unwrap_or_else(|| Readers {
            ids: Some(Vec::new()),
            agents: "none".to_owned(),
        }))
    }

    /// Whether a caller is one of them.
    pub fn admit(&self, caller: &Caller) -> bool {
        let Some(reader) = Reader::of(caller) else {
            return true;
        };
        (!reader.agent || self.agents != "none")
            && self
                .ids
                .as_ref()
                .is_none_or(|ids| ids.iter().any(|id| reader.is(&json!(id))))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::declarations::Declarations;
    use crate::document;

    const OWNER: &str = "00000000-0000-4000-8000-000000000001";
    const TEAM: &str = "00000000-0000-4000-8000-000000000002";
    const OTHER: &str = "00000000-0000-4000-8000-000000000003";

    fn model(audience: Value) -> Model {
        let document = json!({"name": "Page", "role": "DBTable", "audience": audience,
        "behaviors": [{"name": "Comments", "implements": true, "config": {}}],
        "fields": [
            {"name": "id", "typeRef": {"name": "Identity.UUID"}, "key": true},
            {"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true},
            {"name": "title", "typeRef": {"name": "string"}}
        ]});
        document::read(&document, &Declarations::ported()).expect("a type")
    }

    fn row(data: Value) -> StoredRow {
        serde_json::from_value(json!({"id": "p1", "version": 1, "data": data, "owned": {}}))
            .expect("a row")
    }

    fn caller(subject: &str) -> Caller {
        Caller::new(subject, Vec::<String>::new())
    }

    #[test]
    fn a_document_s_audience_adds_its_columns_and_refuses_one_that_names_no_owner() {
        let of = |audience: Value| -> Vec<String> {
            model(audience)
                .fields
                .iter()
                .map(|field| field.name.clone())
                .filter(|name| !["id", "owner", "title"].contains(&name.as_str()))
                .collect()
        };
        let every = [
            "audience",
            "audienceNamed",
            "agentAccess",
            "effectiveAudience",
            "effectiveAgents",
        ];
        assert_eq!(of(json!({"owner": "owner"})), every);
        assert_eq!(
            of(json!({"owner": "owner", "levels": ["read", "edit"]})),
            [
                &every[..],
                &["audienceEveryone", "audienceEdit", "effectiveEdit"]
            ]
            .concat()
        );
        for audience in [
            json!({"owner": "nobody"}),
            json!({"owner": "title"}),
            json!({"owner": "owner", "inheritFrom": "title"}),
            json!({"owner": "owner", "levels": ["edit", "read"]}),
            json!({"owner": "owner", "levels": ["read", "own"]}),
            json!({"owner": "owner", "levels": ["read", "edit"], "public": true}),
            json!({"owner": "owner", "levels": ["read", "edit"], "links": "ShareLink"}),
        ] {
            let document = json!({"name": "Page", "role": "DBTable", "audience": audience, "fields": [
                {"name": "id", "typeRef": {"name": "Identity.UUID"}, "key": true},
                {"name": "owner", "typeRef": {"name": "Identity.UUID"}},
                {"name": "title", "typeRef": {"name": "string"}}
            ]});
            let refused = document::read(&document, &Declarations::ported())
                .err()
                .unwrap_or_else(|| panic!("{audience} was read"));
            assert_eq!(refused.code, Code::InvalidSchema, "{audience}");
        }
    }

    #[test]
    fn an_operation_needs_its_level_or_the_first_the_type_lists_above_it() {
        let declarations = Declarations::ported();
        let comments = declarations.get("Comments").expect("Comments");
        let needs = |audience: &Value, behavior: &str, operation: &str| {
            let model = model(audience.clone());
            let audience = model.audience.as_ref().expect("an audience");
            let declared = comments
                .operations
                .iter()
                .find(|declared| declared.name == operation);
            let need = audience.operation_needs(behavior, operation, declared);
            audience.level(&need).map(str::to_owned)
        };
        let three = json!({"owner": "owner", "levels": ["read", "comment", "edit"]});
        let two = json!({"owner": "owner", "levels": ["read", "edit"]});
        let raised = json!({"owner": "owner", "levels": ["read", "comment", "edit"],
            "operationLevels": {"Comments.post": "edit"}});
        for (audience, operation, level) in [
            (&three, "listMessages", Some("read")),
            (&three, "markRead", Some("read")),
            (&three, "post", Some("comment")),
            (&three, "unknown", Some("edit")),
            (&two, "post", Some("edit")),
            (&raised, "post", Some("edit")),
            (&raised, "react", Some("comment")),
            (&json!({"owner": "owner"}), "post", None),
        ] {
            assert_eq!(
                needs(audience, "Comments", operation).as_deref(),
                level,
                "{operation} under {audience}"
            );
        }
    }

    #[test]
    fn a_reader_reaches_a_row_by_its_ids_and_its_kind() {
        let model = model(json!({"owner": "owner", "levels": ["read", "comment", "edit"]}));
        let shared = |agents: &str| {
            row(json!({"owner": OWNER, "effectiveAudience": [OWNER, TEAM],
                "effectiveComment": [OWNER, TEAM], "effectiveEdit": [OWNER], "effectiveAgents": agents}))
        };
        let reach_of = |caller: &Caller, row: &StoredRow, need: Need| {
            reach(&model, &row.data, Reader::of(caller).as_ref(), &need)
        };
        let lacks = |level: &str| Reach::Lacks(level.to_owned());
        let row_ = shared("followRole");
        let member = caller(OTHER).in_teams([TEAM]);
        assert_eq!(reach_of(&caller(OWNER), &row_, Need::Write), Reach::Held);
        assert_eq!(reach_of(&member, &row_, Need::Read), Reach::Held);
        assert_eq!(
            reach_of(&member, &row_, Need::Level("comment".into())),
            Reach::Held
        );
        assert_eq!(reach_of(&member, &row_, Need::Write), lacks("edit"));
        for hidden in [
            caller(OTHER),
            caller("alice"),
            caller(OTHER).acting_for(OWNER),
        ] {
            assert_eq!(reach_of(&hidden, &row_, Need::Read), Reach::Hidden);
            assert_eq!(reach_of(&hidden, &row_, Need::Write), Reach::Hidden);
        }

        // An agent run holds what whom it acts for holds, by the row's
        // agent access.
        let run = caller(OTHER).of_kind("agent").acting_for(OWNER);
        for (agents, read, write) in [
            ("followRole", Reach::Held, Reach::Held),
            ("readOnly", Reach::Held, lacks("edit")),
            ("none", Reach::Hidden, Reach::Hidden),
        ] {
            let row = shared(agents);
            assert_eq!(reach_of(&run, &row, Need::Read), read, "{agents}");
            assert_eq!(reach_of(&run, &row, Need::Write), write, "{agents}");
        }

        // The background is held to none, and a row read without its
        // resolved columns is no one's.
        assert_eq!(
            reach_of(&crate::access::system_caller(), &row_, Need::Write),
            Reach::Held
        );
        let bare = row(json!({"owner": OWNER}));
        assert_eq!(reach_of(&caller(OWNER), &bare, Need::Read), Reach::Hidden);
    }

    #[test]
    fn a_signal_reaches_the_readers_of_its_row() {
        let model = model(json!({"owner": "owner"}));
        let named = row(json!({"effectiveAudience": [OWNER], "effectiveAgents": "none"}));
        let open = row(json!({"effectiveAgents": "followRole"}));
        let of = |row| Readers::of(&model, row).expect("readers");
        assert!(of(Some(&named)).admit(&caller(OWNER)));
        assert!(!of(Some(&named)).admit(&caller(OWNER).of_kind("agent")));
        assert!(!of(Some(&named)).admit(&caller(OTHER)));
        assert!(of(Some(&open)).admit(&caller("alice")));
        assert!(!of(None).admit(&caller(OWNER)));
        assert!(of(None).admit(&crate::access::system_caller()));
    }
}
