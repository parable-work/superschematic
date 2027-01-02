//! SQL text and values as the adapter writes them for either database,
//! and as runtime mode (`superschematic-rules-runtime`) writes its own
//! statements: the dialect, a quoted identifier, a placeholder, and with
//! the `postgres` feature a value bound as text.

/// The SQL a store's statements are written in.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Dialect {
    /// `$n` placeholders; a column read as `to_jsonb`'s JSON.
    Postgres,
    /// `?n` placeholders; a column read as it is stored.
    Sqlite,
}

impl Dialect {
    /// The dialect as a migration plan names it.
    pub fn as_str(self) -> &'static str {
        match self {
            Dialect::Sqlite => "sqlite",
            Dialect::Postgres => "postgres",
        }
    }
}

/// An identifier quoted as Postgres and SQLite both read one.
pub fn quote(identifier: &str) -> String {
    format!("\"{}\"", identifier.replace('"', "\"\""))
}

/// The nth placeholder in a dialect: `$n` on Postgres, `?n` on SQLite.
pub fn placeholder(dialect: Dialect, n: usize) -> String {
    match dialect {
        Dialect::Postgres => format!("${n}"),
        Dialect::Sqlite => format!("?{n}"),
    }
}

#[cfg(feature = "postgres")]
pub use superschematic_engine_pg::Text;

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn an_identifier_is_quoted_and_a_placeholder_numbered_per_dialect() {
        assert_eq!(quote("order"), "\"order\"");
        assert_eq!(quote("a\"b"), "\"a\"\"b\"");
        assert_eq!(placeholder(Dialect::Postgres, 3), "$3");
        assert_eq!(placeholder(Dialect::Sqlite, 3), "?3");
        assert_eq!(Dialect::Postgres.as_str(), "postgres");
        assert_eq!(Dialect::Sqlite.as_str(), "sqlite");
    }
}
