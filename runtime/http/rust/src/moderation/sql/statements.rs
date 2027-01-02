//! Only immutable table metadata and statement text live across calls.
//! Neither tenant IDs nor the rows (including restriction decisions) do.

use super::{quote_ident, Cell, TargetConfig};
use std::collections::BTreeMap;

/// Resolved key and author types on Postgres, and the presence of
/// tenant_id on either provider. No tenant value is part of a plan.
pub(super) struct Layout {
    pub columns: BTreeMap<String, String>,
    pub pg: bool,
}

impl Layout {
    pub fn scoped(&self) -> bool {
        self.columns.contains_key("tenant_id")
    }

    fn bind(&self, n: usize, kind: &str) -> String {
        if self.pg {
            format!("${n}::text::{kind}")
        } else {
            format!("?{n}")
        }
    }

    fn condition(&self, preceding: usize) -> String {
        if self.scoped() {
            format!(" AND tenant_id = {}", self.bind(preceding + 1, "uuid"))
        } else {
            String::new()
        }
    }

    /// A fixed-shape parameter for any number of subjects or report IDs.
    fn list(&self, n: usize) -> String {
        if self.pg {
            format!("SELECT jsonb_array_elements_text(${n}::text::jsonb)")
        } else {
            format!("SELECT value FROM json_each(?{n})")
        }
    }

    pub fn insert(&self, table: &str, cells: &[Cell]) -> String {
        let mut names = Vec::with_capacity(cells.len() + 1);
        let mut marks = Vec::with_capacity(cells.len() + 1);
        for Cell(column, kind, _) in cells {
            names.push(*column);
            marks.push(self.bind(marks.len() + 1, kind));
        }
        if self.scoped() {
            names.push("tenant_id");
            marks.push(self.bind(marks.len() + 1, "uuid"));
        }
        format!(
            "INSERT INTO {} ({}) VALUES ({})",
            quote_ident(table),
            names.join(", "),
            marks.join(", ")
        )
    }
}

pub(in crate::moderation) struct Restrictions {
    pub active: String,
    pub count: String,
}

impl Restrictions {
    pub(super) fn new(table: &str, layout: &Layout) -> Self {
        let table = quote_ident(table);
        let subjects = layout.list(1);
        let scope = layout.bind(2, "text");
        let now = layout.bind(3, "timestamptz");
        // SQLite stores this column as text. Leave it bare so the principal
        // index remains usable on every authenticated request.
        let principal = if layout.pg {
            "principal_id::text"
        } else {
            "principal_id"
        };
        let of = format!(
            "FROM {table} WHERE {principal} IN ({subjects}) AND (scope_id = {scope} OR scope_id = '')"
        );
        let scoped = layout.pg && layout.scoped();
        let tenant = if scoped {
            " AND tenant_id = _tenant_scope.tid".to_owned()
        } else {
            layout.condition(3)
        };
        let select = format!(
            "SELECT CAST(id AS TEXT), CAST(principal_id AS TEXT), CAST(kind AS TEXT), \
             sanitized_reason, starts_at, expires_at {of} \
             AND revoked_at IS NULL AND starts_at <= {now} \
             AND (expires_at IS NULL OR expires_at > {now}){tenant} \
             ORDER BY CASE WHEN CAST(kind AS TEXT) = 'ban' THEN 0 ELSE 1 END, starts_at DESC LIMIT 1"
        );
        // The limited lateral read depends on the setting's *result*.
        // A pair of WHERE predicates could run in either order. Consume
        // the tenant before scanning RLS-protected rows, and retain the
        // explicit predicate even for a pool role that bypasses RLS.
        let active = if scoped {
            format!(
                "WITH _tenant_scope AS MATERIALIZED (\
                 SELECT set_config('app.tenant_id', $4::text, true)::uuid AS tid) \
                 SELECT restriction.* FROM _tenant_scope CROSS JOIN LATERAL ({select}) AS restriction"
            )
        } else {
            select
        };
        Self {
            active,
            count: format!("SELECT COUNT(*) {of}{}", layout.condition(2)),
        }
    }
}

pub(super) struct Reports {
    pub queue: String,
    pub author: String,
    pub resolve: String,
}

impl Reports {
    pub(super) fn new(table: &str, layout: &Layout) -> Self {
        let table = quote_ident(table);
        let scope = layout.bind(1, "text");
        let target = layout.bind(2, "text");
        let named = layout.list(4);
        let decided = format!(
            "scope_id = {scope} AND target_type = {target} AND target_id IN ({}) \
             AND status = 'open' AND ({} = '[]' OR CAST(id AS TEXT) IN ({named}))",
            layout.list(3),
            layout.bind(4, "text")
        );
        let resolve = format!(
            "UPDATE {table} SET status = {}, resolved_at = {}, resolved_by = {} \
             WHERE {decided}{} RETURNING CAST(id AS TEXT) AS id, reporter_id, created_at",
            layout.bind(5, "text"),
            layout.bind(6, "timestamptz"),
            layout.bind(7, "text"),
            layout.condition(7)
        );
        Self {
            queue: format!(
                "SELECT target_type, target_id, target_author_id, CAST(id AS TEXT), reporter_id, reason, note, created_at \
                 FROM {table} WHERE status = 'open' AND scope_id = {scope} \
                 AND ({target} IS NULL OR target_type = {target}){} ORDER BY created_at DESC, id DESC",
                 layout.condition(2)
            ),
            author: format!(
                "SELECT target_author_id FROM {table} WHERE {decided}{} AND target_author_id <> '' \
                 ORDER BY created_at, id LIMIT 1",
                layout.condition(4)
            ),
            // PostgreSQL orders the returned rows in SQL, preserving all
            // timestamp precision. SQLite orders its text values in memory.
            resolve: if layout.pg {
                format!("WITH resolved AS ({resolve}) SELECT id, reporter_id, created_at FROM resolved ORDER BY created_at, id")
            } else { resolve },
        }
    }
}

/// Postgres identifies a key by its physical type. On SQLite a text key
/// can look like a UUID, so prefer its exact spelling to alternate forms.
pub(super) struct Target {
    pub row: String,
    pub remove: String,
    pub uuid_key: bool,
    pub uuid_author: bool,
}

impl Target {
    pub(super) fn new(target: &TargetConfig, layout: &Layout) -> Self {
        let table = quote_ident(&target.sql_table);
        let key = quote_ident(target.key());
        let kind = layout
            .columns
            .get(target.key())
            .map_or("text", String::as_str);
        let select = if layout.pg {
            format!(
                "SELECT to_jsonb(r.*)::text FROM {table} AS r WHERE {key} = {}{}",
                layout.bind(1, kind),
                layout.condition(1)
            )
        } else {
            format!(
                "SELECT * FROM {table} WHERE {key} IN ({}){} ORDER BY {key} = ?2 DESC LIMIT 1",
                layout.list(1),
                layout.condition(2)
            )
        };
        let by_key = if layout.pg {
            format!("{}{}", layout.bind(4, kind), layout.condition(4))
        } else {
            let scope = layout.condition(5);
            format!(
                "(SELECT {key} FROM {table} WHERE {key} IN ({}){scope} \
                 ORDER BY {key} = ?5 DESC LIMIT 1){scope}",
                layout.list(4)
            )
        };
        Self {
            row: select,
            remove: format!(
                "UPDATE {table} SET moderation_removed_at = {}, moderation_tombstone_reason = {}, \
                 moderation_removed_by = {} WHERE {key} = {by_key}",
                layout.bind(1, "timestamptz"),
                layout.bind(2, "text"),
                layout.bind(3, "text")
            ),
            uuid_key: layout.pg && kind == "uuid",
            uuid_author: layout.pg
                && layout
                    .columns
                    .get(&target.author_column)
                    .is_some_and(|kind| kind == "uuid"),
        }
    }
}
