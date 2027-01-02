//! Inputs Derived and Formulas read through paths of to-one relations.

use serde_json::{Map, Value};
use superschematic_rules::{key_of, ConfigError, ConfigTarget, Hook, ReadRequest, Row, View};

/// An input a path of to-one relations reaches (#1315): `customer.tier`,
/// the tier of the row the customer relation holds the key of.
#[derive(Clone, Debug, PartialEq)]
pub struct LinkedInput {
    /// The path as `from` gives it, which names the input.
    pub path: String,
    /// The own field that holds the first relation's key.
    pub key_field: String,
    /// The type the first relation points at.
    pub target_type: String,
    /// The relations after the first, each of the type the one before
    /// reaches, by name.
    pub hops: Vec<String>,
    /// The field read of the last row reached.
    pub field: String,
}

#[derive(Clone, Copy, PartialEq)]
pub(crate) enum Reader {
    Derived,
    Formula,
}

// The first relation belongs to the declaring type. Check further hops
// only while they stay on that type. The host checks other types' fields.
// A formula may read another formula across rows, so return that edge for
// its cycle check. Derived refuses all such dependencies.
pub(crate) fn parse(
    reader: Reader,
    target: &ConfigTarget<'_>,
    given: &Map<String, Value>,
    name: &str,
    input: &str,
) -> Result<(LinkedInput, Option<String>), ConfigError> {
    let type_name = target.type_name();
    let verb = match reader {
        Reader::Derived => "is derived from",
        Reader::Formula => "reads",
    };
    let prefix = || format!("fields: {name} {verb} {input}");
    let segments: Vec<&str> = input.split('.').collect();
    if segments.len() < 2 || segments.iter().any(|segment| segment.is_empty()) {
        let reason = match reader {
            Reader::Derived => "not a valid relation path",
            Reader::Formula => "no path of to-one relations to a field",
        };
        return Err(format!("{}, which is {reason}", prefix()).into());
    }
    let leaf = segments[segments.len() - 1];
    let hops = &segments[1..segments.len() - 1];
    let relation = |hop: &str| {
        target
            .to_one(hop)
            .map_err(|reason| format!("{}: {reason}", prefix()))
    };
    let (first, relation_spec) = relation(segments[0])?;
    let mut at = relation_spec.type_name.as_str();
    for hop in hops {
        if at != type_name {
            break;
        }
        at = &relation(hop)?.1.type_name;
    }
    let mut formula = None;
    if at == type_name {
        if leaf == name {
            let reason = match reader {
                Reader::Derived => "cycles back to itself".to_owned(),
                Reader::Formula => format!("is the field itself on another {type_name}"),
            };
            return Err(format!("{}, which {reason}", prefix()).into());
        }
        if reader == Reader::Derived && given.contains_key(leaf) {
            return Err(format!("{}, which is derived too", prefix()).into());
        }
        if !target.fields().iter().any(|field| field.name == leaf) {
            return Err(format!("{}: {type_name} has no field {leaf}", prefix()).into());
        }
        if given.contains_key(leaf) {
            formula = Some(leaf.to_owned());
        }
    }
    Ok((
        LinkedInput {
            path: input.to_owned(),
            key_field: first.name.clone(),
            target_type: relation_spec.type_name.clone(),
            hops: hops.iter().map(|hop| (*hop).to_owned()).collect(),
            field: leaf.to_owned(),
        },
        formula,
    ))
}

// Borrow the route to the final row from either public input type.
// The reader decides how to interpret its leaf (e.g. Formulas may
// decode a structured field, while Derived hashes the stored value).
#[derive(Clone, Copy)]
pub(crate) struct Path<'a> {
    pub key_field: &'a str,
    pub target_type: &'a str,
    pub hops: &'a [String],
}

impl LinkedInput {
    pub(crate) fn route(&self) -> Path<'_> {
        Path {
            key_field: &self.key_field,
            target_type: &self.target_type,
            hops: &self.hops,
        }
    }
}

// The next relation's target and key. A missing spec, relation or key
// leaves no input and stops prefetching this path too.
fn next<'r, C>(
    view: &View<'r, C>,
    at: &str,
    row: &Row,
    hop: &str,
) -> Hook<Option<(&'r str, String)>> {
    let Some((field, relation)) = view.read_spec(at)?.and_then(|spec| spec.to_one(hop)) else {
        return Ok(None);
    };
    Ok(row
        .own
        .get(&field.name)
        .and_then(key_of)
        .map(|key| (relation.type_name.as_str(), key)))
}

impl<'a> Path<'a> {
    pub(crate) fn resolve<'r: 'a, C>(
        self,
        view: &View<'r, C>,
        own: &Map<String, Value>,
    ) -> Hook<Option<(&'a str, Row)>> {
        let Some(key) = own.get(self.key_field).and_then(key_of) else {
            return Ok(None);
        };
        let mut at = self.target_type;
        let Some(mut row) = view.row_of(at, &key)? else {
            return Ok(None);
        };
        for hop in self.hops {
            let Some((target, key)) = next(view, at, &row, hop)? else {
                return Ok(None);
            };
            let Some(reached) = view.row_of(target, &key)? else {
                return Ok(None);
            };
            at = target;
            row = reached;
        }
        Ok(Some((at, row)))
    }
}

fn push(reads: &mut Vec<ReadRequest>, read: ReadRequest) {
    if !reads.contains(&read) {
        reads.push(read);
    }
}

pub(crate) fn push_spec(reads: &mut Vec<ReadRequest>, own_type: &str, target: &str) {
    if target != own_type {
        push(reads, ReadRequest::spec(target));
    }
}

// Formulas combines the first hop with its set and lookup specs, leaving
// later hops to resolution. Derived also prefetches the later hops below.
// A row hook already has the current row, unlike a scan over a whole page.
pub(crate) fn first_reads<'a, 'r>(
    own_type: &str,
    own_key: Option<&str>,
    paths: impl IntoIterator<Item = Path<'a>>,
    rows: impl Iterator<Item = &'r Map<String, Value>> + Clone,
) -> Vec<ReadRequest> {
    let mut reads = Vec::new();
    for path in paths {
        if !path.hops.is_empty() {
            push_spec(&mut reads, own_type, path.target_type);
        }
        for key in rows
            .clone()
            .filter_map(|own| own.get(path.key_field).and_then(key_of))
        {
            if path.target_type != own_type || own_key != Some(key.as_str()) {
                push(&mut reads, ReadRequest::row(path.target_type, &key));
            }
        }
    }
    reads
}

// Ask for every path's next row and any spec needed to go on from it
// in a single host round per hop. Preserve field and row order.
pub(crate) fn prefetch<C>(
    view: &View<'_, C>,
    paths: &[Path<'_>],
    rows: &[&Map<String, Value>],
) -> Hook<()> {
    if paths.is_empty() || rows.is_empty() {
        return Ok(());
    }
    let reads = first_reads(
        view.type_name(),
        view.key(),
        paths.iter().copied(),
        rows.iter().copied(),
    );
    if !reads.is_empty() {
        view.read_many(&reads)?;
    }
    let max_hops = paths
        .iter()
        .map(|path| path.hops.len())
        .max()
        .unwrap_or_default();
    for step in 0..max_hops {
        let mut reads = Vec::new();
        for &path in paths {
            let Some(hop) = path.hops.get(step) else {
                continue;
            };
            let prefix = Path {
                hops: &path.hops[..step],
                ..path
            };
            for own in rows {
                let Some((at, row)) = prefix.resolve(view, own)? else {
                    continue;
                };
                let Some((target, key)) = next(view, at, &row, hop)? else {
                    continue;
                };
                if step + 1 < path.hops.len() {
                    push_spec(&mut reads, view.type_name(), target);
                }
                if target != view.type_name() || view.key() != Some(key.as_str()) {
                    push(&mut reads, ReadRequest::row(target, &key));
                }
            }
        }
        if !reads.is_empty() {
            view.read_many(&reads)?;
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use serde_json::json;
    use superschematic_rules::{FieldSpec, TypeSpec};

    use super::*;

    #[test]
    fn the_same_path_keeps_each_readers_dependency_rules() {
        let spec = TypeSpec::new("Task")
            .with_field(FieldSpec::new("cost", "number"))
            .with_field(FieldSpec::new("total", "number"))
            .with_field(FieldSpec::relation("parentId", "string", "parent", "Task"))
            .with_field(FieldSpec::relation("orderId", "string", "order", "Order"));
        let target = ConfigTarget::new(&spec, 0);
        let given = json!({"cost": {}, "total": {}});
        let read = |reader, path| parse(reader, &target, given.as_object().unwrap(), "total", path);

        // On leaving Task, the rest belongs to the host, even when a
        // field's name would be a cycle on Task.
        let path = "parent.order.account.total";
        let derived = read(Reader::Derived, path).unwrap();
        assert_eq!(derived, read(Reader::Formula, path).unwrap());
        assert_eq!(derived.0.hops, ["order", "account"]);
        assert_eq!(derived.1, None);

        let path = "parent.parent.cost";
        assert_eq!(
            read(Reader::Formula, path).unwrap().1.as_deref(),
            Some("cost")
        );
        assert_eq!(
            read(Reader::Derived, path).unwrap_err(),
            ConfigError::from(
                "fields: total is derived from parent.parent.cost, which is derived too"
            )
        );
        assert_eq!(
            read(Reader::Formula, "parent..cost").unwrap_err(),
            ConfigError::from(
                "fields: total reads parent..cost, which is no path of to-one relations to a field"
            )
        );
    }

    #[test]
    fn a_batch_deduplicates_reads_in_input_order_and_skips_only_the_current_row() {
        let parent = Path {
            key_field: "parentId",
            target_type: "Task",
            hops: &[],
        };
        let order = Path {
            key_field: "orderId",
            target_type: "Order",
            hops: &["account".to_owned()],
        };
        let rows = [
            json!({"parentId": "t1", "orderId": "o2"}),
            json!({"parentId": "t2", "orderId": "o2"}),
            json!({"parentId": null, "orderId": "o1"}),
        ];
        let reads = |key| {
            first_reads(
                "Task",
                key,
                [parent, order, order],
                rows.iter().filter_map(Value::as_object),
            )
        };
        let mut wanted = vec![
            ReadRequest::row("Task", "t2"),
            ReadRequest::spec("Order"),
            ReadRequest::row("Order", "o2"),
            ReadRequest::row("Order", "o1"),
        ];
        assert_eq!(reads(Some("t1")), wanted);
        wanted.insert(0, ReadRequest::row("Task", "t1"));
        assert_eq!(reads(None), wanted);
    }
}
