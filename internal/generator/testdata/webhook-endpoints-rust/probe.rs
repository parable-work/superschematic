//! What the end-to-end test of the webhook endpoints' Rust server (#821) asks
//! of the runtime, as a program: `run <file>` runs a file's statements on the
//! database PROBE_DATABASE_URL names, `query <sql>` prints a query's rows as
//! JSON, each value as text, and `verify <secret> <id> <timestamp>
//! <signature> <body>` says whether the runtime's verifier takes a webhook.

mod database;

use std::collections::HashMap;
use std::time::{SystemTime, UNIX_EPOCH};

use superschematic_http_runtime::mcp::verify_standard_webhook;

#[tokio::main]
async fn main() {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let args: Vec<&str> = args.iter().map(String::as_str).collect();
    match args[..] {
        ["run", file] => {
            let statements = std::fs::read_to_string(file).expect("the file");
            database::run(&url(), &statements).await;
        }
        ["query", sql] => {
            let rows = database::query(&url(), sql).await;
            println!("{}", serde_json::to_string(&rows).expect("the rows"));
        }
        ["verify", secret, id, timestamp, signature, body] => {
            let headers = HashMap::from([
                ("webhook-id".to_owned(), id.to_owned()),
                ("webhook-timestamp".to_owned(), timestamp.to_owned()),
                ("webhook-signature".to_owned(), signature.to_owned()),
            ]);
            let now = SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .expect("the time")
                .as_secs();
            let now = i64::try_from(now).expect("the time");
            println!(
                "{}",
                verify_standard_webhook(secret, &headers, body.as_bytes(), now, 300)
            );
        }
        _ => panic!("probe: run, query or verify"),
    }
}

fn url() -> String {
    std::env::var("PROBE_DATABASE_URL").expect("PROBE_DATABASE_URL")
}
