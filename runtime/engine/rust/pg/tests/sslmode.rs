//! Verify the shared parser's output with the actual PostgreSQL client.

use superschematic_engine_pg::{read_ssl_mode, Verify};

#[test]
fn a_verify_ssl_mode_is_read_as_require_and_verified_by_the_tls() {
    let cases = [
        ("postgres://u:p@h/d", "postgres://u:p@h/d", Verify::Nothing),
        (
            "postgres://u:p@h/d?sslmode=disable",
            "postgres://u:p@h/d?sslmode=disable",
            Verify::Nothing,
        ),
        (
            "postgresql://h/d?application_name=a&sslmode=verify-full",
            "postgresql://h/d?application_name=a&sslmode=require",
            Verify::Host,
        ),
        (
            "postgres://h/d?ssl%6dode=verify-ca&connect_timeout=5",
            "postgres://h/d?sslmode=require&connect_timeout=5",
            Verify::Chain,
        ),
        (
            "postgres://h/d?sslmode=verify-full&sslmode=require",
            "postgres://h/d?sslmode=require&sslmode=require",
            Verify::Nothing,
        ),
        (
            "host=h  dbname=d sslmode = verify-full",
            "host=h  dbname=d sslmode=require",
            Verify::Host,
        ),
        (
            "host=h password='a b\\' c' sslmode='verify-ca'",
            "host=h password='a b\\' c' sslmode=require",
            Verify::Chain,
        ),
        (
            "host=h sslmode=require",
            "host=h sslmode=require",
            Verify::Nothing,
        ),
        // tokio-postgres refuses these; they are left to it.
        (
            "host=h password='open",
            "host=h password='open",
            Verify::Nothing,
        ),
        (
            "postgres://h/d?sslmode=%zz",
            "postgres://h/d?sslmode=%zz",
            Verify::Nothing,
        ),
    ];
    for (url, want, verify) in cases {
        assert_eq!(read_ssl_mode(url), (want.to_string(), verify), "{url}");
        if !want.contains("'open") && !want.contains("%zz") {
            assert!(
                want.parse::<tokio_postgres::Config>().is_ok(),
                "tokio-postgres reads {want}"
            );
        }
    }
}

#[test]
fn url_escapes_need_two_hex_digits() {
    for url in [
        "postgres://h/d?sslmode=%+1",
        "postgres://h/d?%+1=ok&sslmode=verify-full",
    ] {
        assert_eq!(read_ssl_mode(url), (url.to_owned(), Verify::Nothing));
        assert!(url.parse::<tokio_postgres::Config>().is_err());
    }
}

#[test]
fn disable_prefer_and_require_are_left_to_tokio_postgres_and_verify_nothing() {
    for mode in ["disable", "prefer", "require"] {
        let url = format!("postgres://u@h/d?sslmode={mode}");
        assert_eq!(read_ssl_mode(&url), (url.clone(), Verify::Nothing));
        let pairs = format!("host=h sslmode={mode}");
        assert_eq!(read_ssl_mode(&pairs), (pairs.clone(), Verify::Nothing));
    }
}
