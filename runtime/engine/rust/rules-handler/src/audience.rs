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
//! On a type whose rows may be public or be opened by a share link
//! (`public`, `links`, #1360), everyone is every member: the triggers write
//! [`MEMBERS_PRINCIPAL`] in the lists, which a member has among its ids
//! there, and a row with no list is one anybody reads. A caller is a member
//! unless its kind is `guest`, it is an agent run that acts for one, or its
//! kind is `link`: a share link with nobody signed in, which reads the rows
//! of types with `links` alone and writes no row's own fields. The host
//! resolves a request's share links and gives each one's id among the
//! caller's teams.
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

/// The reserved principal that stands, in the lists of a type with `public`
/// or `links`, for every caller who is a member (`ir.MembersPrincipal`,
/// #1360). No caller is it, and no write names it.
pub const MEMBERS_PRINCIPAL: &str = "00000000-0000-8000-8000-000000000e01";

/// Whether a value is [`MEMBERS_PRINCIPAL`], in either form of a UUID.
pub(crate) fn is_members(value: &str) -> bool {
    uuid_of(value).is_some_and(|id| hyphenated(id) == MEMBERS_PRINCIPAL)
}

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
    /// Whether a row may be public, which anybody reads (#1360).
    pub public: bool,
    /// Whether a share link may open a row (#1360).
    pub links: bool,
    default: String,
    agents: String,
    /// What the type's lists mean where that is not what it declares.
    moved: Option<Moved>,
}

/// What the resolved lists of a type mean once a compiled service changed
/// the audience they come from (#1325): its own of a borrowed type, or that
/// of a borrowed row a published type's rows inherit from. The published
/// type still declares what it was published with until the next publish,
/// so what it declares holds only as far as the lists still say it.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Moved {
    /// Whether a list with no value is still a public row's alone. Where it
    /// is not it may be everyone's, signed in, so it admits members only.
    pub public: bool,
    /// Whether a share link still opens the rows.
    pub links: bool,
    /// Whether a list may name [`MEMBERS_PRINCIPAL`], or did.
    pub members: bool,
    /// The rows that whoever reads them wrote, and does no more.
    pub unwritten: Unwritten,
}

/// Which rows of a type with no levels take no write, because the audience
/// they are read by has come to list levels (#1325): a list says who reads
/// the row, and not who of them may change it.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum Unwritten {
    #[default]
    None,
    /// Those that inherit their audience.
    Inheriting,
    Every,
}

/// The value of [`AUDIENCE`] on a row that has its parent's.
pub const INHERIT: &str = "inherit";

fn text(given: &Map<String, Value>, name: &str) -> Option<String> {
    given
        .get(name)
        .and_then(Value::as_str)
        .filter(|text| !text.is_empty())
        .map(str::to_owned)
}

impl Audience {
    /// Reads a type's `audience` against its fields, pushing each issue it
    /// finds; `None` for a type that declares none. Of a type another
    /// service defines (`borrowed`, #1325), whose document may lack a
    /// field, the owner and the parent it does not hold are left out: a
    /// read compares the resolved columns alone.
    pub fn read(
        given: Option<&Value>,
        path: &str,
        fields: &[Field],
        borrowed: bool,
        issues: &mut Vec<SchemaIssue>,
    ) -> Option<Audience> {
        let given = given.filter(|given| !given.is_null())?;
        let Some(given) = given.as_object() else {
            issues.push(SchemaIssue::new(path, "an audience is a JSON object"));
            return None;
        };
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
            _ if borrowed => String::new(),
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
                if found.is_none() && !borrowed {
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
        // Both open a row at a level, which a type with none would have to
        // write by whoever reads it (`ir.ValidateAudience`, #1360).
        let public = given.get("public").and_then(Value::as_bool) == Some(true);
        let links = text(given, "links").is_some();
        for (name, given) in [("public", public), ("links", links)] {
            if given && levels.is_empty() {
                issues.push(SchemaIssue::new(
                    format!("{path}/{name}"),
                    format!("an audience's {name} opens a row at a level, and the type lists none; add levels"),
                ));
            }
        }
        let default = text(given, "default").unwrap_or_else(|| {
            if parent.is_some() {
                INHERIT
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
            public,
            links,
            default,
            agents: text(given, "agents").unwrap_or_else(|| AGENT_ACCESSES[0].to_owned()),
            moved: None,
        })
    }

    /// The columns the audience adds to its type, as the loader adds them
    /// (`internal/loader/access`): each a member of a row, the resolved
    /// ones kept by the store.
    pub fn fields(&self) -> Vec<Field> {
        let mut audiences = vec!["everyone", "private", "named"];
        if self.parent.is_some() {
            audiences.push(INHERIT);
        }
        if self.public {
            audiences.push("public");
        }
        // Where everyone is every member, their id is in the lists and no
        // value is anybody (#1360).
        let (public, open) = if self.members() {
            (
                if self.public {
                    ", or public (anybody, signed in or not)"
                } else {
                    ""
                },
                "anybody",
            )
        } else {
            ("", "everyone")
        };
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
                &format!("Who may see the row: everyone, private (its owner alone), named (its owner and audienceNamed) or inherit (what its parent sees){public}."),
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
                format!("The principals the row is visible to, by their ids, or no value for {open}. The database keeps it: a write of it changes nothing."),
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
                format!("The principals who may {level} the row, by their ids, or no value for {open}. The database keeps it: a write of it changes nothing."),
            ));
        }
        fields
    }

    /// Whether everyone is [`MEMBERS_PRINCIPAL`] on the type
    /// (`ir.Audience.Members`, #1360).
    pub fn members(&self) -> bool {
        self.public || self.links
    }

    /// Whom the type lets in beside the principals its lists name.
    pub fn opens(&self) -> Opens {
        match self.moved {
            None => Opens {
                public: self.public,
                links: self.links,
                members: false,
            },
            Some(moved) => Opens {
                public: self.public && moved.public,
                links: self.links && moved.links,
                members: moved.members,
            },
        }
    }

    /// Reads the type's lists as a compiled service left them (#1325).
    pub fn follow(&mut self, moved: Moved) {
        self.moved = Some(moved);
    }

    /// What they mean where that is not what the type declares.
    pub fn moved(&self) -> Option<Moved> {
        self.moved
    }

    /// Which rows take no write, whoever reads them (#1325).
    pub fn unwritten(&self) -> Unwritten {
        self.moved
            .filter(|_| self.levels.is_empty())
            .map(|moved| moved.unwritten)
            .unwrap_or_default()
    }

    // keeps is whether a row takes no write, whoever reads it.
    fn keeps(&self, data: &Map<String, Value>) -> bool {
        match self.unwritten() {
            Unwritten::None => false,
            Unwritten::Inheriting => data.get(AUDIENCE).and_then(Value::as_str) == Some(INHERIT),
            Unwritten::Every => true,
        }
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

fn is_false(flag: &bool) -> bool {
    !*flag
}

/// Whom a type's audience lets in beside the principals its lists name
/// (#1360).
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct Opens {
    /// Whether a row may be public.
    #[serde(default, skip_serializing_if = "is_false")]
    pub public: bool,
    /// Whether a share link may open a row.
    #[serde(default, skip_serializing_if = "is_false")]
    pub links: bool,
    /// Whether the lists hold every member's id though the type takes
    /// neither: a compiled service changed what they mean (#1325).
    #[serde(default, skip_serializing_if = "is_false")]
    pub members: bool,
}

impl Opens {
    fn members(self) -> bool {
        self.public || self.links || self.members
    }
}

/// Who asks, as an audience names principals: the ids of the caller, each a
/// UUID's hyphenated text, whether it is an agent run, and what makes it no
/// member (#1360).
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Reader {
    #[serde(default)]
    pub ids: Vec<String>,
    #[serde(default)]
    pub agent: bool,
    /// Whether it is a guest, or an agent run that acts for one.
    #[serde(default, skip_serializing_if = "is_false")]
    pub guest: bool,
    /// Whether it is a share link with nobody signed in.
    #[serde(default, skip_serializing_if = "is_false")]
    pub link: bool,
    /// Whether it has no subject, or claims every member's.
    #[serde(default, skip_serializing_if = "is_false")]
    pub anonymous: bool,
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
                if id != MEMBERS_PRINCIPAL && !ids.contains(&id) {
                    ids.push(id);
                }
            }
        }
        Some(Reader {
            ids,
            agent,
            guest: caller.kind.as_deref() == Some("guest")
                || (agent && caller.acting_for_kind.as_deref() == Some("guest")),
            link: is_link(caller),
            anonymous: caller.subject.is_empty() || is_members(&caller.subject),
        })
    }

    /// Whether the reader is a member (#1360): somebody signed in who is no
    /// guest, whatever its subject is (`AccessCaller::has_members`).
    pub fn member(&self) -> bool {
        !self.guest && !self.link && !self.anonymous
    }

    /// The ids the lists of a type admit the reader by: its own, and every
    /// member's where the lists hold it (#1360).
    pub fn ids_on(&self, opens: Opens) -> Vec<String> {
        let mut ids = self.ids.clone();
        if opens.members() && self.member() {
            ids.push(MEMBERS_PRINCIPAL.to_owned());
        }
        ids
    }

    /// Whether no row of a type is the reader's to reach: a share link with
    /// nobody signed in and a type no link opens (#1360).
    pub fn shut_out(&self, opens: Opens) -> bool {
        self.link && !opens.links
    }

    /// Whether a list with no value admits the reader (#1360): the list of
    /// who reads a row, or a later level's. Where everyone is every member's
    /// id, no value is a public row, which anybody reads, or a row whose
    /// lists the store has yet to resolve, which stays the members'. On any
    /// other type it is everyone, a guest and a share link apart.
    pub fn open(&self, opens: Opens, reads: bool) -> bool {
        if opens.members() {
            self.member() || (reads && opens.public)
        } else {
            !self.guest && !self.link
        }
    }

    /// Whether a value names one of the reader's ids.
    fn is(&self, value: &Value) -> bool {
        value
            .as_str()
            .and_then(uuid_of)
            .is_some_and(|id| self.ids.contains(&hyphenated(id)))
    }

    // in_list is whether a resolved list admits the reader: one with no
    // value as `open` says, and a value that is no list no one.
    fn in_list(&self, opens: Opens, list: Option<&Value>, reads: bool) -> bool {
        match list {
            None | Some(Value::Null) => self.open(opens, reads),
            Some(Value::Array(ids)) => ids.iter().any(|id| {
                self.is(id)
                    || (opens.members() && self.member() && id.as_str().is_some_and(is_members))
            }),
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
        let opens = audience.opens();
        !self.shut_out(opens)
            && audience
                .lists(need)
                .iter()
                .all(|list| self.in_list(opens, data.get(list), list == EFFECTIVE_AUDIENCE))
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

/// Whether a type's rows are held to a reader: one with an audience holds
/// everyone but the system caller, `None`, and any other a share link with
/// nobody signed in alone, who has no row of a type no link opens (#1360).
pub fn holds(model: &Model, reader: Option<&Reader>) -> bool {
    reader.is_some_and(|reader| model.audience.is_some() || reader.link)
}

/// How far a reader reaches a row's own fields. A type with no audience
/// holds no one but a share link ([`holds`]), and `None` is the system
/// caller.
pub fn reach(
    model: &Model,
    data: &Map<String, Value>,
    reader: Option<&Reader>,
    need: &Need,
) -> Reach {
    let Some(reader) = reader.filter(|_| holds(model, reader)) else {
        return Reach::Held;
    };
    let Some(audience) = &model.audience else {
        return Reach::Hidden;
    };
    if reader.admitted(audience, data, need) {
        return if need.writes() && audience.keeps(data) {
            Reach::Lacks(LEVELS[2].to_owned())
        } else {
            Reach::Held
        };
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
    // Everyone who holds a share link is one caller, so it owns nothing
    // (#1360).
    let owns = !reader.link
        && row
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

/// Whether a need is to change the row itself, which neither seeing it nor
/// commenting on it lets a caller do (`AudienceNeed::edits`).
pub(crate) fn edits(model: &Model, need: &Need) -> bool {
    *need == Need::Write
        || model
            .audience
            .as_ref()
            .and_then(|audience| audience.level(need))
            == Some(LEVELS[2])
}

/// Whether a caller is a share link with nobody signed in (#1360).
pub(crate) fn is_link(caller: &Caller) -> bool {
    caller.kind.as_deref() == Some("link")
}

/// The refusal of a write by a share link with nobody signed in, whatever
/// the row's lists say (#1360): everyone who holds the link is one caller,
/// so nobody could answer for the write.
pub(crate) fn refuse_link(caller: &Caller, type_name: &str, does: &str) -> Result<(), Refusal> {
    if !is_link(caller) {
        return Ok(());
    }
    Err(Refusal::forbidden(format!(
        "{type_name}: a share link does not {does}; sign in to"
    )))
}

/// The issues of own fields that name [`MEMBERS_PRINCIPAL`] on a type whose
/// lists hold it (#1360), a row's lists and its owner among them: whoever
/// could write it could share a row with every member.
pub(crate) fn members_issues(
    model: &Model,
    own: &Map<String, Value>,
) -> Vec<superschematic_rules::ValidationIssue> {
    let holds = |audience: &Audience| audience.opens().members();
    if !model.audience.as_ref().is_some_and(holds) {
        return Vec::new();
    }
    let names = |value: &Value| value.as_str().is_some_and(is_members);
    model
        .fields
        .iter()
        .filter(|field| field.kind == Kind::Uuid)
        .filter(|field| match own.get(&field.name) {
            Some(Value::Array(ids)) => ids.iter().any(names),
            Some(value) => names(value),
            None => false,
        })
        .map(|field| {
            superschematic_rules::ValidationIssue::new(
                format!("/{}", field.name),
                "audience",
                format!("{MEMBERS_PRINCIPAL} stands for every member and is no id to write"),
            )
        })
        .collect()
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
/// streams to it: its resolved list, no value for everyone, its agent
/// access, and whom its type lets in beside them (#1360).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Readers {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ids: Option<Vec<String>>,
    pub agents: String,
    #[serde(flatten)]
    pub opens: Opens,
}

impl Readers {
    /// The readers of a row of a type, no one for a row that is gone;
    /// `None` for a type whose rows no audience holds.
    pub fn of(model: &Model, row: Option<&StoredRow>) -> Option<Readers> {
        let opens = model.audience.as_ref()?.opens();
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
            Some(Readers { ids, agents, opens })
        });
        Some(held.unwrap_or_else(|| Readers {
            ids: Some(Vec::new()),
            agents: "none".to_owned(),
            opens,
        }))
    }

    /// Whether a caller is one of them.
    pub fn admit(&self, caller: &Caller) -> bool {
        let Some(reader) = Reader::of(caller) else {
            return true;
        };
        let list = self.ids.as_ref().map(|ids| json!(ids));
        (!reader.agent || self.agents != "none")
            && !reader.shut_out(self.opens)
            && reader.in_list(self.opens, list.as_ref(), true)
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
            json!({"owner": "owner", "public": true}),
            json!({"owner": "owner", "links": "ShareLink"}),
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

    // A type whose rows may be public takes that audience and says what no
    // value of a list is there; one that takes neither says what it said
    // (#1360).
    #[test]
    fn a_public_row_is_one_of_the_audiences_of_a_type_that_takes_it() {
        let with = |extra: &str, value: Value| {
            let mut audience = json!({"owner": "owner", "levels": ["read", "edit"]});
            audience[extra] = value;
            model(audience)
        };
        let words = |model: &Model| match &model.field(AUDIENCE).expect("the audience").kind {
            Kind::Enum(values) => values.clone(),
            other => panic!("{other:?}"),
        };
        let said =
            |model: &Model, name: &str| model.field(name).expect("a field").description.clone();
        let public = with("public", json!(true));
        assert_eq!(words(&public), ["everyone", "private", "named", "public"]);
        assert!(said(&public, AUDIENCE).contains("public (anybody"));
        assert!(said(&public, EFFECTIVE_AUDIENCE).contains("no value for anybody"));
        let links = with("links", json!("ShareLink"));
        assert_eq!(words(&links), ["everyone", "private", "named"]);
        assert!(said(&links, "effectiveEdit").contains("no value for anybody"));
        let neither = with("public", json!(false));
        assert!(said(&neither, AUDIENCE).ends_with("inherit (what its parent sees)."));
        assert!(said(&neither, EFFECTIVE_AUDIENCE).contains("no value for everyone"));
    }

    // Nobody writes the id of every member where it is everyone's, and
    // nobody is it (#1360).
    #[test]
    fn the_id_of_every_member_is_nobodys_to_write_or_to_be() {
        let open = model(json!({"owner": "owner", "levels": ["read", "edit"], "public": true}));
        let held = model(json!({"owner": "owner", "levels": ["read", "edit"]}));
        let paths = |model: &Model, own: Value| -> Vec<String> {
            members_issues(model, own.as_object().expect("fields"))
                .into_iter()
                .map(|issue| issue.path)
                .collect()
        };
        let base62 = crate::values::base62(uuid_of(MEMBERS_PRINCIPAL).expect("a UUID"));
        let own = json!({"owner": base62, "audienceNamed": [OTHER, MEMBERS_PRINCIPAL], "title": MEMBERS_PRINCIPAL});
        assert_eq!(paths(&open, own.clone()), ["/owner", "/audienceNamed"]);
        assert!(paths(&held, own).is_empty());

        let claims = caller(MEMBERS_PRINCIPAL).in_teams([MEMBERS_PRINCIPAL]);
        let reader = Reader::of(&claims).expect("a reader");
        assert!(reader.ids.is_empty() && !reader.member());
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

    // What a compiled service made of the lists since they were published
    // holds over what the type declares, and only closes (#1325).
    #[test]
    fn a_type_whose_lists_mean_something_else_now_lets_in_whom_both_say() {
        let read_by = |audience: Value, moved: Option<Moved>, ids: Value| {
            let mut model = model(audience);
            if let Some(moved) = moved {
                model.audience.as_mut().expect("an audience").follow(moved);
            }
            let row = row(json!({"effectiveAudience": ids, "effectiveAgents": "followRole"}));
            let readers = Readers::of(&model, Some(&row)).expect("readers");
            [
                caller("alice"),
                caller(OTHER).of_kind("guest"),
                caller(TEAM).of_kind("link"),
                caller(""),
            ]
            .map(|caller| {
                let read = reads(&model, &row, Reader::of(&caller).as_ref());
                assert_eq!(readers.admit(&caller), read, "a signal of the row");
                read
            })
        };
        let open = || json!({"owner": "owner", "levels": ["read", "edit"], "public": true, "links": "ShareLink"});
        let shut = || json!({"owner": "owner", "levels": ["read", "edit"]});
        let now = |public: bool, links: bool| {
            Some(Moved {
                public,
                links,
                members: true,
                unwritten: Unwritten::None,
            })
        };
        let members = || json!([MEMBERS_PRINCIPAL]);
        let linked = || json!([TEAM]);
        let only_members = [true, false, false, false];
        for (declared, moved, ids, read) in [
            (open(), None, Value::Null, [true; 4]),
            (open(), now(true, true), Value::Null, [true; 4]),
            (open(), now(false, true), Value::Null, only_members),
            (open(), now(false, false), Value::Null, only_members),
            (open(), now(false, false), members(), only_members),
            (open(), now(true, false), linked(), [false; 4]),
            (
                open(),
                now(false, true),
                linked(),
                [false, false, true, false],
            ),
            // What the type does not declare opens nothing more.
            (shut(), None, Value::Null, [true, false, false, true]),
            (shut(), None, members(), [false; 4]),
            (shut(), now(true, true), Value::Null, only_members),
            (shut(), now(true, true), members(), only_members),
            (shut(), now(true, true), linked(), [false; 4]),
        ] {
            let said = format!("{declared} as {moved:?}, {ids}");
            assert_eq!(read_by(declared, moved, ids), read, "{said}");
        }
    }

    // A list that has come to say who reads a row, and not who changes it,
    // lets nobody write a row that has it (#1325).
    #[test]
    fn a_row_whose_list_no_more_says_who_writes_it_is_read_alone() {
        let reached = |audience: Value, unwritten: Unwritten, of_row: &str, need: Need| {
            let mut model = model(audience);
            model.audience.as_mut().expect("an audience").follow(Moved {
                public: false,
                links: false,
                members: false,
                unwritten,
            });
            let row = row(json!({"audience": of_row, "effectiveAudience": [OWNER],
                "effectiveEdit": [OWNER], "effectiveAgents": "followRole"}));
            reach(
                &model,
                &row.data,
                Reader::of(&caller(OWNER)).as_ref(),
                &need,
            )
        };
        let flat = || json!({"owner": "owner"});
        let lacks = || Reach::Lacks("edit".to_owned());
        for (unwritten, inherits, own) in [
            (Unwritten::None, Reach::Held, Reach::Held),
            (Unwritten::Inheriting, lacks(), Reach::Held),
            (Unwritten::Every, lacks(), lacks()),
        ] {
            assert_eq!(reached(flat(), unwritten, INHERIT, Need::Write), inherits);
            assert_eq!(reached(flat(), unwritten, "private", Need::Write), own);
            assert_eq!(reached(flat(), unwritten, INHERIT, Need::Read), Reach::Held);
            // A type that lists levels has a list of who changes a row.
            let levels = json!({"owner": "owner", "levels": ["read", "edit"]});
            assert_eq!(
                reached(levels, unwritten, INHERIT, Need::Write),
                Reach::Held
            );
        }
    }

    // A signal's readers say whom their type lets in, so a stream of a host
    // that heard it elsewhere holds it alike (#1360).
    #[test]
    fn a_signal_of_a_public_row_reaches_anybody_and_one_of_everyones_the_members() {
        let model = model(
            json!({"owner": "owner", "levels": ["read", "edit"], "public": true, "links": "ShareLink"}),
        );
        let of = |ids: Value| {
            let row = row(json!({"effectiveAudience": ids, "effectiveAgents": "followRole"}));
            let readers = Readers::of(&model, Some(&row)).expect("readers");
            let sent = serde_json::to_string(&readers).expect("JSON");
            serde_json::from_str::<Readers>(&sent).expect("readers")
        };
        let guest = caller(OTHER).of_kind("guest");
        let link = caller(TEAM).of_kind("link");
        for (ids, member, outside, linked) in [
            (Value::Null, true, true, true),
            (json!([OWNER, MEMBERS_PRINCIPAL]), true, false, false),
            (json!([OWNER, TEAM]), false, false, true),
        ] {
            let readers = of(ids.clone());
            assert_eq!(readers.admit(&caller("alice")), member, "{ids}");
            assert_eq!(readers.admit(&guest), outside, "{ids}");
            assert_eq!(readers.admit(&link), linked, "{ids}");
        }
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
