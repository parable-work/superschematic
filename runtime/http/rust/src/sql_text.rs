//! The SQL text the stores write alike for Postgres and SQLite, as
//! runtime/http/typescript's `sql-text.ts` writes it: a quoted identifier,
//! and `?` placeholders numbered as Postgres reads them. A rewrite leaves
//! quoted names and string literals alone, so a configured table or column
//! name, or a literal, may hold `?`. A doubled quote inside one closes it
//! and opens it again, so it needs no case of its own.

#![cfg_attr(not(any(feature = "postgres", feature = "sqlite")), allow(dead_code))]

// The identity store uses its own transaction adapter, including for
// identity-postgres builds without the ORM. Both adapters use SET LOCAL.
#[cfg(any(feature = "postgres", feature = "identity"))]
pub(crate) const SET_TENANT: &str = "SELECT set_config('app.tenant_id', $1, true)";
#[cfg(any(feature = "postgres", feature = "identity"))]
pub(crate) const BYPASS_TENANT: &str = "SELECT set_config('app.tenant_bypass', 'on', true)";

/// Quotes an identifier as Postgres and SQLite both read it: the name in
/// double quotes, each double quote doubled.
pub(crate) fn quote_identifier(name: &str) -> String {
    format!("\"{}\"", name.replace('"', "\"\""))
}

/// Writes each `?` placeholder outside quoted names and literals as
/// Postgres numbers them, `$1`, `$2` and on.
pub(crate) fn postgres_placeholders(sql: &str) -> String {
    let mut out = String::with_capacity(sql.len() + 8);
    let mut n = 0;
    let mut quote: Option<char> = None;
    for c in sql.chars() {
        match quote {
            Some(open) => {
                if c == open {
                    quote = None;
                }
                out.push(c);
            }
            None if c == '"' || c == '\'' => {
                quote = Some(c);
                out.push(c);
            }
            None if c == '?' => {
                n += 1;
                out.push('$');
                out.push_str(&n.to_string());
            }
            None => out.push(c),
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::{postgres_placeholders, quote_identifier};

    #[test]
    fn numbers_placeholders_outside_quotes() {
        assert_eq!(
            postgres_placeholders("SELECT a FROM t WHERE b = ? AND c = ?"),
            "SELECT a FROM t WHERE b = $1 AND c = $2"
        );
        assert_eq!(
            postgres_placeholders("SELECT to_timestamp(?::float8 / 1000.0)"),
            "SELECT to_timestamp($1::float8 / 1000.0)"
        );
    }

    #[test]
    fn leaves_quoted_names_and_literals_alone() {
        let table = quote_identifier("why?");
        assert_eq!(table, "\"why?\"");
        assert_eq!(
            postgres_placeholders(&format!(
                "SELECT \"a?b\" FROM {table} WHERE c = '?' AND d = ?"
            )),
            "SELECT \"a?b\" FROM \"why?\" WHERE c = '?' AND d = $1"
        );
        // A doubled quote closes the quoted run and opens it again.
        assert_eq!(
            postgres_placeholders("SELECT 'it''s ?' , \"a\"\"?\" , ?"),
            "SELECT 'it''s ?' , \"a\"\"?\" , $1"
        );
        assert_eq!(quote_identifier("a\"b"), "\"a\"\"b\"");
    }
}
