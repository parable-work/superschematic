//! Calls the SDK of fixture-importer-api (#820).
use std::collections::HashMap;

use schemas_fixture_importer_api_sdk::namespaces::contact_imports::{ListLinesFilter, ListLinesQueryParams, StartFiles};
use schemas_fixture_importer_api_sdk::runtime::{RequestOptions, UploadFile};
use schemas_fixture_importer_api_sdk::types::{ContactImportsInput, ImportExisting, ImportView};
use schemas_fixture_importer_api_sdk::{ClientConfig, FixtureImporterApiSdk, SDKError, Text};

fn people(name: &str) -> StartFiles {
    StartFiles {
        file: UploadFile {
            filename: name.to_string(),
            bytes: "Email,name\nann@example.com,Aé\n".as_bytes().to_vec(),
            content_type: Some("text/csv".to_string()),
        },
    }
}

fn plain() -> ContactImportsInput {
    ContactImportsInput {
        file: String::new(),
        columns: None,
        existing: None,
        dry_run: None,
    }
}

fn said(run: &ImportView) -> String {
    format!(
        "{} {}, {} lines: {} {} {} {}",
        run.state, run.file_name, run.line_count, run.created, run.updated, run.skipped, run.refused
    )
}

#[tokio::main(flavor = "current_thread")]
async fn main() {
    let url = std::env::var("IMPORTER_URL").unwrap();
    let sdk = FixtureImporterApiSdk::new(ClientConfig::with_base_url(url, Some("a-token".to_string()), None)).unwrap();
    let imports = &sdk.contact_imports;

    let input = ContactImportsInput {
        columns: Some(HashMap::from([("Email".to_string(), Some("handle".to_string())), ("Notes".to_string(), None)])),
        existing: Some(ImportExisting::Skip),
        dry_run: Some(true),
        ..plain()
    };
    let keyed = RequestOptions {
        idempotency_key: Some("file-7".to_string()),
        ..Default::default()
    };
    let run = imports.start(input, people("people.csv"), Some(&keyed)).await.unwrap();
    println!("started: {}, ignores {}", said(&run), serde_json::to_string(&run.ignored_columns).unwrap());
    println!("again: {}", said(&imports.start(plain(), people("people.csv"), None).await.unwrap()));
    match imports.start(plain(), people("service.csv"), None).await {
        Err(SDKError::Api { status_code, code, .. }) => println!("refused: {status_code} {}", code.unwrap()),
        answer => panic!("a refused start answered {answer:?}"),
    }

    println!("read: {}", said(&imports.get(run.id, None).await.unwrap()));
    let query = ListLinesQueryParams {
        filter: Some(ListLinesFilter {
            outcome: Some(Text {
                eq: Some("refused".to_string()),
                ..Default::default()
            }),
            ..Default::default()
        }),
        ..Default::default()
    };
    let page = imports.list_lines(run.id, Some(&query), None).await.unwrap();
    let line = &page.items[0];
    println!(
        "line: {} {} {} {} {}",
        line.line,
        line.outcome,
        line.status.unwrap(),
        line.code.as_deref().unwrap(),
        serde_json::to_string(&line.errors).unwrap(),
    );
    let mut rows = imports.export_lines(run.id, None, None).await.unwrap();
    let mut outcomes = Vec::new();
    while let Some(line) = rows.next().await {
        let line = line.unwrap();
        outcomes.push(format!("{} {}", line.line, line.outcome));
    }
    println!("lines: {}", outcomes.join(", "));
    let cancelled = imports.cancel(run.id, None).await.unwrap();
    println!("cancelled: {}", cancelled.state);
}
