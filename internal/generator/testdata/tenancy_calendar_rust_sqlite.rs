//! The calendar's occurrences on a SQLite file (D152, D188) over a tenant's
//! rows, run by TestRustTenantScopedOccurrencesOnSQLite over
//! fixture-recurrence-db with each table a Workspace's: one statement of the
//! runtime's own reads them, up to the read's limit, before the rows they
//! belong to are read through the repository. tenancy_statements_rust.rs
//! holds the same on Postgres.

use std::time::{SystemTime, UNIX_EPOCH};

use runtime::orm::calendar::sqlite::read_calendar;
use runtime::orm::calendar::{iso, CalendarOptions, CalendarRead};
use runtime::orm::sqlite::{rusqlite, Repositories};
use runtime::tenancy::TenantContext;
use runtime::Principal;

const ALPHA: &str = "00000000-0000-4000-8000-0000000000a1";
const BETA: &str = "00000000-0000-4000-8000-0000000000b2";

#[test]
fn occurrences_are_the_tenants() {
    println!("case: the calendar's occurrences on SQLite are the tenant's alone, within the read's limit");
    let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_millis() as i64;
    let day = 86_400_000;
    let connection = rusqlite::Connection::open_in_memory().unwrap();
    connection.execute_batch(include_str!("../create.sql")).unwrap();
    // A filing of each tenant with an occurrence, alpha's due first.
    let mut seed = format!("INSERT INTO workspace (id, name) VALUES ('{ALPHA}', 'Alpha'), ('{BETA}', 'Beta');");
    for (tenant, id, title, days) in [
        (ALPHA, "00000000-0000-4000-8000-0000000000e5", "Alpha''s return", 5),
        (BETA, "00000000-0000-4000-8000-0000000000f6", "Beta''s return", 10),
    ] {
        let due = iso(now + days * day);
        seed += &format!(
            "INSERT INTO filing (tenant_id, id, title) VALUES ('{tenant}', '{id}', '{title}');
             INSERT INTO filing_recurrence_occurrences (tenant_id, filing_id, key, due, due_at, state)
               VALUES ('{tenant}', '{id}', 'first', '{}', '{due}', 'open');",
            &due[..19]
        );
    }
    connection.execute_batch(&seed).unwrap();
    let worker = Principal::new("worker", ["filings.work"]);
    let read = CalendarRead {
        from: now.to_string(),
        to: (now + 45 * day).to_string(),
        sources: Some(vec!["filing".to_owned()]),
        limit: Some(1),
        ..CalendarRead::default()
    };
    for (tenant, title) in [(ALPHA, "Alpha's return"), (BETA, "Beta's return")] {
        let repositories = Repositories::new(&connection, types::orm::sqlite_definition().unwrap())
            .unwrap()
            .with_tenant(TenantContext::for_test(tenant, None));
        let calendar = read_calendar(&repositories, Some(&worker), &read, &CalendarOptions::default()).unwrap();
        assert_eq!(calendar.entries.iter().map(|entry| entry.title.as_str()).collect::<Vec<_>>(), [title]);
        // Another tenant's occurrence is no more of this one's calendar.
        assert!(!calendar.more);
    }
}
