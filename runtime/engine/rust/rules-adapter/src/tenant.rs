//! Row-level multi-tenancy enforcement for the behaviors store (#923): wraps
//! any [`Store`] so every statement touching a table in `layout.tenant_tables`
//! stamps or filters by `"tenant_id"` using the active [`TenantScope`] on
//! [`Host`], and fails closed when no tenant context is present.

use std::collections::HashSet;

use crate::convert::{internal, Bind, Cell};
use crate::host::{Host, TenantScope};
use crate::run::{Statement, Store};
use crate::sql::{quote, Dialect};
use crate::Error;

/// A [`Store`] wrapper enforcing row-level tenant scoping on every statement
/// that touches a table listed in `layout.tenant_tables`.
pub(crate) struct TenantStore<'a, S: Store> {
    inner: &'a S,
    tables: HashSet<&'a str>,
    scope: Option<&'a TenantScope>,
}

impl<'a, S: Store> TenantStore<'a, S> {
    pub(crate) fn new(inner: &'a S, host: &'a Host<'_>) -> Self {
        let tables: HashSet<&'a str> = host
            .layout
            .tenant_tables
            .iter()
            .map(String::as_str)
            .collect();
        TenantStore {
            inner,
            tables,
            scope: host.tenant_scope(),
        }
    }

    fn rewrite(&self, text: &str, values: &[Bind]) -> Result<(String, Vec<Bind>), Error> {
        if self.tables.is_empty() {
            return Ok((text.to_owned(), values.to_vec()));
        }
        rewrite_tenant_sql(text, values, &self.tables, self.scope, self.inner.dialect())
    }
}

impl<S: Store> Store for TenantStore<'_, S> {
    fn dialect(&self) -> Dialect {
        self.inner.dialect()
    }

    fn fenced(&self) -> bool {
        self.inner.fenced()
    }

    async fn query(&self, text: &str, values: &[Bind]) -> Result<Vec<Vec<Cell>>, Error> {
        if self.tables.is_empty() {
            return self.inner.query(text, values).await;
        }
        let (rewritten, bound) = self.rewrite(text, values)?;
        self.inner.query(&rewritten, &bound).await
    }

    async fn apply(&self, statements: &[Statement]) -> Result<bool, Error> {
        if self.tables.is_empty() || statements.is_empty() {
            return self.inner.apply(statements).await;
        }
        let mut rewritten = Vec::with_capacity(statements.len());
        for st in statements {
            let (text, values) = self.rewrite(&st.text, &st.values)?;
            rewritten.push(Statement {
                text,
                values,
                expect: st.expect,
                check: st.check,
            });
        }
        self.inner.apply(&rewritten).await
    }

    async fn lock(&self, key: &str) -> Result<(), Error> {
        if let Some(TenantScope::Tenant(tid)) = self.scope {
            if !tid.is_empty() {
                let scoped = format!("{tid}:{key}");
                return self.inner.lock(&scoped).await;
            }
        }
        self.inner.lock(key).await
    }

    fn busy(&self, error: &Error) -> bool {
        self.inner.busy(error)
    }

    fn constraint(&self, error: &Error) -> Option<String> {
        self.inner.constraint(error)
    }
}

fn placeholder(dialect: Dialect, n: usize) -> String {
    match dialect {
        Dialect::Postgres => format!("${n}::uuid"),
        Dialect::Sqlite => format!("?{n}"),
    }
}

fn need_tenant(scope: Option<&TenantScope>, for_insert: bool) -> Result<Option<&str>, Error> {
    match scope {
        Some(TenantScope::Tenant(tid)) if !tid.is_empty() => Ok(Some(tid.as_str())),
        Some(TenantScope::Bypass) if !for_insert => Ok(None),
        _ => Err(internal("tenant context is required for tenant-scoped table").into()),
    }
}

pub(crate) fn rewrite_tenant_sql(
    text: &str,
    values: &[Bind],
    tables: &HashSet<&str>,
    scope: Option<&TenantScope>,
    dialect: Dialect,
) -> Result<(String, Vec<Bind>), Error> {
    let trimmed = text.trim_start();
    let upper = trimmed.to_ascii_uppercase();
    let out_values = values.to_vec();

    if upper.starts_with("INSERT INTO ") {
        rewrite_tenant_insert(text, out_values, tables, scope, dialect)
    } else if upper.starts_with("UPDATE ") {
        rewrite_tenant_update(text, out_values, tables, scope, dialect)
    } else if upper.starts_with("DELETE FROM ") {
        rewrite_tenant_delete(text, out_values, tables, scope, dialect)
    } else {
        rewrite_tenant_select(text, out_values, tables, scope, dialect, 0)
    }
}

fn read_table_ident(s: &str, mut pos: usize) -> Option<(String, usize)> {
    let bytes = s.as_bytes();
    while pos < bytes.len() && bytes[pos].is_ascii_whitespace() {
        pos += 1;
    }
    if pos >= bytes.len() {
        return None;
    }
    if bytes[pos] == b'"' {
        let mut name = String::new();
        let mut i = pos + 1;
        while i < bytes.len() {
            if bytes[i] == b'"' {
                if i + 1 < bytes.len() && bytes[i + 1] == b'"' {
                    name.push('"');
                    i += 2;
                    continue;
                }
                return Some((name, i + 1));
            }
            let ch = s[i..].chars().next()?;
            name.push(ch);
            i += ch.len_utf8();
        }
        return None;
    }
    read_plain_ident(s, pos)
}

fn read_plain_ident(s: &str, mut pos: usize) -> Option<(String, usize)> {
    let bytes = s.as_bytes();
    while pos < bytes.len() && (bytes[pos] == b' ' || bytes[pos] == b'\t') {
        pos += 1;
    }
    let start = pos;
    while pos < bytes.len() && (bytes[pos].is_ascii_alphanumeric() || bytes[pos] == b'_') {
        pos += 1;
    }
    if pos == start {
        return None;
    }
    Some((s[start..pos].to_owned(), pos))
}

fn find_outside_quotes(s: &str, needle: &str, start: usize) -> Option<usize> {
    let sb = s.as_bytes();
    let nb = needle.as_bytes();
    if nb.len() > sb.len() || start > sb.len() - nb.len() {
        return None;
    }
    let mut in_single = false;
    let mut in_double = false;
    let mut i = start;
    while i <= sb.len() - nb.len() {
        let c = sb[i];
        if c == b'\'' && !in_double {
            if in_single && i + 1 < sb.len() && sb[i + 1] == b'\'' {
                i += 2;
                continue;
            }
            in_single = !in_single;
            i += 1;
            continue;
        }
        if c == b'"' && !in_single {
            if in_double && i + 1 < sb.len() && sb[i + 1] == b'"' {
                i += 2;
                continue;
            }
            in_double = !in_double;
            i += 1;
            continue;
        }
        if !in_single && !in_double && sb[i..i + nb.len()].eq_ignore_ascii_case(nb) {
            return Some(i);
        }
        i += 1;
    }
    None
}

fn find_top_level_outside_quotes(s: &str, needle: &str, start: usize, end: usize) -> Option<usize> {
    let sb = s.as_bytes();
    let nb = needle.as_bytes();
    let limit = end.min(sb.len());
    if nb.len() > limit || start > limit - nb.len() {
        return None;
    }
    let mut depth: usize = 0;
    let mut in_single = false;
    let mut in_double = false;
    let mut i = start;
    while i <= limit - nb.len() {
        let c = sb[i];
        if c == b'\'' && !in_double {
            if in_single && i + 1 < limit && sb[i + 1] == b'\'' {
                i += 2;
                continue;
            }
            in_single = !in_single;
            i += 1;
            continue;
        }
        if c == b'"' && !in_single {
            if in_double && i + 1 < limit && sb[i + 1] == b'"' {
                i += 2;
                continue;
            }
            in_double = !in_double;
            i += 1;
            continue;
        }
        if in_single || in_double {
            i += 1;
            continue;
        }
        if c == b'(' {
            depth += 1;
            i += 1;
            continue;
        }
        if c == b')' {
            if depth == 0 {
                return None;
            }
            depth -= 1;
            i += 1;
            continue;
        }
        if depth == 0 && sb[i..i + nb.len()].eq_ignore_ascii_case(nb) {
            return Some(i);
        }
        i += 1;
    }
    None
}

fn find_clause_end(s: &str, start: usize) -> usize {
    let sb = s.as_bytes();
    let mut depth: usize = 0;
    let mut in_single = false;
    let mut in_double = false;
    let mut i = start;
    while i < sb.len() {
        let c = sb[i];
        if c == b'\'' && !in_double {
            if in_single && i + 1 < sb.len() && sb[i + 1] == b'\'' {
                i += 2;
                continue;
            }
            in_single = !in_single;
            i += 1;
            continue;
        }
        if c == b'"' && !in_single {
            if in_double && i + 1 < sb.len() && sb[i + 1] == b'"' {
                i += 2;
                continue;
            }
            in_double = !in_double;
            i += 1;
            continue;
        }
        if in_single || in_double {
            i += 1;
            continue;
        }
        if c == b'(' {
            depth += 1;
        } else if c == b')' {
            if depth == 0 {
                return i;
            }
            depth -= 1;
        }
        i += 1;
    }
    sb.len()
}

const CLAUSE_TAILS: [&str; 7] = [
    " ORDER BY ",
    " GROUP BY ",
    " HAVING ",
    " LIMIT ",
    " FOR UPDATE",
    " RETURNING ",
    " UNION ",
];

fn find_where_end(s: &str, start: usize, clause_end: usize) -> usize {
    let mut pos = clause_end;
    for kw in CLAUSE_TAILS {
        if let Some(idx) = find_top_level_outside_quotes(s, kw, start, clause_end) {
            if idx < pos {
                pos = idx;
            }
        }
    }
    pos
}

fn rewrite_tenant_insert(
    text: &str,
    mut values: Vec<Bind>,
    tables: &HashSet<&str>,
    scope: Option<&TenantScope>,
    dialect: Dialect,
) -> Result<(String, Vec<Bind>), Error> {
    let Some(prefix_idx) = find_outside_quotes(text, "INSERT INTO ", 0) else {
        return Ok((text.to_owned(), values));
    };
    let Some((table, after_table)) = read_table_ident(text, prefix_idx + "INSERT INTO ".len())
    else {
        return Ok((text.to_owned(), values));
    };
    if !tables.contains(table.as_str()) {
        return Ok((text.to_owned(), values));
    }
    let Some(rel_open) = text[after_table..].find('(') else {
        return Ok((text.to_owned(), values));
    };
    let col_open = after_table + rel_open;
    let Some(rel_close) = text[col_open..].find(')') else {
        return Ok((text.to_owned(), values));
    };
    let col_close = col_open + rel_close;
    let col_list = &text[col_open + 1..col_close];
    let has_col = col_list.contains("\"tenant_id\"");

    let mut out = text.to_owned();
    if !has_col {
        let tid = need_tenant(scope, true)?.expect("insert requires active tenant");
        values.push(Bind::Text(tid.to_owned()));
        let p = placeholder(dialect, values.len());
        let Some(val_idx) = find_outside_quotes(&out, " VALUES (", col_close) else {
            return Err(internal(format!(
                "unexpected INSERT form for tenant table \"{table}\""
            ))
            .into());
        };
        let val_start = val_idx + " VALUES (".len();
        out = format!(
            "{}\"tenant_id\", {}{}, {}",
            &out[..col_open + 1],
            &out[col_open + 1..val_start],
            p,
            &out[val_start..]
        );
    }

    if let Some(conflict_idx) = find_outside_quotes(&out, " ON CONFLICT (", 0) {
        let ck_start = conflict_idx + " ON CONFLICT (".len();
        if let Some(rel_ck_close) = out[ck_start..].find(')') {
            let ck_body = &out[ck_start..ck_start + rel_ck_close];
            if !ck_body.contains("\"tenant_id\"") {
                out = format!("{}\"tenant_id\", {}", &out[..ck_start], &out[ck_start..]);
            }
        }
    }
    Ok((out, values))
}

fn rewrite_tenant_update(
    text: &str,
    mut values: Vec<Bind>,
    tables: &HashSet<&str>,
    scope: Option<&TenantScope>,
    dialect: Dialect,
) -> Result<(String, Vec<Bind>), Error> {
    let Some(prefix_idx) = find_outside_quotes(text, "UPDATE ", 0) else {
        return Ok((text.to_owned(), values));
    };
    let Some((table, after_table)) = read_table_ident(text, prefix_idx + "UPDATE ".len()) else {
        return Ok((text.to_owned(), values));
    };
    let mut out = text.to_owned();
    if tables.contains(table.as_str()) {
        if let Some(tid) = need_tenant(scope, false)? {
            values.push(Bind::Text(tid.to_owned()));
            let p = placeholder(dialect, values.len());
            let clause_end = find_clause_end(&out, after_table);
            if let Some(where_idx) =
                find_top_level_outside_quotes(&out, " WHERE ", after_table, clause_end)
            {
                let cond_start = where_idx + " WHERE ".len();
                let cond_end = find_where_end(&out, cond_start, clause_end);
                out = format!(
                    "{}\"tenant_id\" = {} AND ({}){}",
                    &out[..cond_start],
                    p,
                    &out[cond_start..cond_end],
                    &out[cond_end..]
                );
            } else {
                let insert_at = find_where_end(&out, after_table, clause_end);
                out = format!(
                    "{} WHERE \"tenant_id\" = {}{}",
                    &out[..insert_at],
                    p,
                    &out[insert_at..]
                );
            }
        }
    }
    rewrite_tenant_select(&out, values, tables, scope, dialect, after_table)
}

fn rewrite_tenant_delete(
    text: &str,
    mut values: Vec<Bind>,
    tables: &HashSet<&str>,
    scope: Option<&TenantScope>,
    dialect: Dialect,
) -> Result<(String, Vec<Bind>), Error> {
    let Some(prefix_idx) = find_outside_quotes(text, "DELETE FROM ", 0) else {
        return Ok((text.to_owned(), values));
    };
    let Some((table, after_table)) = read_table_ident(text, prefix_idx + "DELETE FROM ".len())
    else {
        return Ok((text.to_owned(), values));
    };
    let mut out = text.to_owned();
    if tables.contains(table.as_str()) {
        if let Some(tid) = need_tenant(scope, false)? {
            values.push(Bind::Text(tid.to_owned()));
            let p = placeholder(dialect, values.len());
            let clause_end = find_clause_end(&out, after_table);
            if let Some(where_idx) =
                find_top_level_outside_quotes(&out, " WHERE ", after_table, clause_end)
            {
                let cond_start = where_idx + " WHERE ".len();
                let cond_end = find_where_end(&out, cond_start, clause_end);
                out = format!(
                    "{}\"tenant_id\" = {} AND ({}){}",
                    &out[..cond_start],
                    p,
                    &out[cond_start..cond_end],
                    &out[cond_end..]
                );
            } else {
                let insert_at = find_where_end(&out, after_table, clause_end);
                out = format!(
                    "{} WHERE \"tenant_id\" = {}{}",
                    &out[..insert_at],
                    p,
                    &out[insert_at..]
                );
            }
        }
    }
    rewrite_tenant_select(&out, values, tables, scope, dialect, after_table)
}

fn rewrite_tenant_select(
    text: &str,
    mut values: Vec<Bind>,
    tables: &HashSet<&str>,
    scope: Option<&TenantScope>,
    dialect: Dialect,
    start_at: usize,
) -> Result<(String, Vec<Bind>), Error> {
    let mut out = text.to_owned();

    // Scope JOIN "<table>" [AS <alias>] ON ...
    let mut search_from = start_at;
    while let Some(idx) = find_outside_quotes(&out, " JOIN ", search_from) {
        let Some((table, after_table)) = read_table_ident(&out, idx + " JOIN ".len()) else {
            search_from = idx + " JOIN ".len();
            continue;
        };
        if !tables.contains(table.as_str()) {
            search_from = idx + " JOIN ".len();
            continue;
        }
        let mut alias = String::new();
        let mut pos = after_table;
        if out.len() >= pos + 4 && out[pos..pos + 4].eq_ignore_ascii_case(" AS ") {
            if let Some((a, end)) = read_plain_ident(&out, pos + 4) {
                alias = a;
                pos = end;
            }
        }
        let Some(on_idx) = find_outside_quotes(&out, " ON ", pos) else {
            search_from = pos;
            continue;
        };
        let Some(tid) = need_tenant(scope, false)? else {
            search_from = on_idx + " ON ".len();
            continue;
        };
        values.push(Bind::Text(tid.to_owned()));
        let p = placeholder(dialect, values.len());
        let qual = if alias.is_empty() {
            format!("{}.\"tenant_id\"", quote(&table))
        } else {
            format!("{alias}.\"tenant_id\"")
        };
        let insert_at = on_idx + " ON ".len();
        let addition = format!("{qual} = {p} AND ");
        out = format!("{}{}{}", &out[..insert_at], addition, &out[insert_at..]);
        search_from = insert_at + addition.len();
    }

    // Scope FROM "<table>" [AS <alias>] ...
    search_from = start_at;
    while let Some(idx) = find_outside_quotes(&out, " FROM ", search_from) {
        let Some((table, after_table)) = read_table_ident(&out, idx + " FROM ".len()) else {
            search_from = idx + " FROM ".len();
            continue;
        };
        if !tables.contains(table.as_str()) {
            search_from = idx + " FROM ".len();
            continue;
        }
        let mut alias = String::new();
        let mut pos = after_table;
        if out.len() >= pos + 4 && out[pos..pos + 4].eq_ignore_ascii_case(" AS ") {
            if let Some((a, end)) = read_plain_ident(&out, pos + 4) {
                alias = a;
                pos = end;
            }
        }
        let Some(tid) = need_tenant(scope, false)? else {
            search_from = pos;
            continue;
        };
        values.push(Bind::Text(tid.to_owned()));
        let p = placeholder(dialect, values.len());
        let qual = if alias.is_empty() {
            format!("{}.\"tenant_id\"", quote(&table))
        } else {
            format!("{alias}.\"tenant_id\"")
        };
        let clause_end = find_clause_end(&out, pos);
        if let Some(where_idx) = find_top_level_outside_quotes(&out, " WHERE ", pos, clause_end) {
            let cond_start = where_idx + " WHERE ".len();
            let cond_end = find_where_end(&out, cond_start, clause_end);
            let addition = format!("{qual} = {p} AND (");
            out = format!(
                "{}{}{}{}){}",
                &out[..cond_start],
                addition,
                &out[cond_start..cond_end],
                "",
                &out[cond_end..]
            );
            search_from = cond_start + addition.len();
        } else {
            let insert_at = find_where_end(&out, pos, clause_end);
            let addition = format!(" WHERE {qual} = {p}");
            out = format!("{}{}{}", &out[..insert_at], addition, &out[insert_at..]);
            search_from = insert_at + addition.len();
        }
    }

    Ok((out, values))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn rewrites_insert_update_delete_select_and_fails_closed() {
        let tables: HashSet<&str> = ["order", "order_seats", "invoice_number_counts"]
            .into_iter()
            .collect();
        let tenant = TenantScope::Tenant("00000000-0000-0000-0000-000000000001".to_owned());

        let (sql, vals) = rewrite_tenant_sql(
            r#"INSERT INTO "invoice_number_counts" ("scope", "_version", "last") VALUES ($1, $2, $3) ON CONFLICT ("scope") DO NOTHING"#,
            &[Bind::Text("2026".into()), Bind::Int(1), Bind::Int(1)],
            &tables,
            Some(&tenant),
            Dialect::Postgres,
        )
        .unwrap();
        assert_eq!(
            sql,
            r#"INSERT INTO "invoice_number_counts" ("tenant_id", "scope", "_version", "last") VALUES ($4::uuid, $1, $2, $3) ON CONFLICT ("tenant_id", "scope") DO NOTHING"#
        );
        assert_eq!(vals.len(), 4);

        let (sql, vals) = rewrite_tenant_sql(
            r#"SELECT "id" FROM "order" WHERE "id" = $1 ORDER BY "id""#,
            &[Bind::Text("o1".into())],
            &tables,
            Some(&tenant),
            Dialect::Postgres,
        )
        .unwrap();
        assert_eq!(
            sql,
            r#"SELECT "id" FROM "order" WHERE "order"."tenant_id" = $2::uuid AND ("id" = $1) ORDER BY "id""#
        );
        assert_eq!(vals.len(), 2);

        // DELETE with NOT EXISTS subquery scopes BOTH tables!
        let (sql, vals) = rewrite_tenant_sql(
            r#"DELETE FROM "order_seats" WHERE "order_id" = $1 AND NOT EXISTS (SELECT 1 FROM "order" WHERE "id" = $2)"#,
            &[Bind::Text("o1".into()), Bind::Text("o1".into())],
            &tables,
            Some(&tenant),
            Dialect::Postgres,
        )
        .unwrap();
        assert_eq!(
            sql,
            r#"DELETE FROM "order_seats" WHERE "tenant_id" = $3::uuid AND ("order_id" = $1 AND NOT EXISTS (SELECT 1 FROM "order" WHERE "order"."tenant_id" = $4::uuid AND ("id" = $2)))"#
        );
        assert_eq!(vals.len(), 4);

        // Missing tenant fails closed.
        assert!(rewrite_tenant_sql(
            r#"SELECT "id" FROM "order" WHERE "id" = $1"#,
            &[Bind::Text("o1".into())],
            &tables,
            None,
            Dialect::Postgres,
        )
        .is_err());

        // Bypass allows reads, refuses inserts.
        let (sql, _) = rewrite_tenant_sql(
            r#"SELECT "id" FROM "order" WHERE "id" = $1"#,
            &[Bind::Text("o1".into())],
            &tables,
            Some(&TenantScope::Bypass),
            Dialect::Postgres,
        )
        .unwrap();
        assert_eq!(sql, r#"SELECT "id" FROM "order" WHERE "id" = $1"#);
        assert!(rewrite_tenant_sql(
            r#"INSERT INTO "order" ("id") VALUES ($1)"#,
            &[Bind::Text("o1".into())],
            &tables,
            Some(&TenantScope::Bypass),
            Dialect::Postgres,
        )
        .is_err());
    }
}
