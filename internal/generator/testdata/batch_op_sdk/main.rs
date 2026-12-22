//! Calls the SDK of fixture-batch-op-api (#819, #820).
use schemas_fixture_batch_op_api_sdk::namespaces::tasks::{ExportTasksFilter, ExportTasksQueryParams, ExportTasksSortTerm};
use schemas_fixture_batch_op_api_sdk::types::{BatchOnError, UpdateTaskBatchInput, UpdateTaskInput};
use schemas_fixture_batch_op_api_sdk::{ClientConfig, FixtureBatchOpApiSdk, SDKError, Text};

const BOARD: &str = "018f0000-0000-7000-8000-00000000000a";
const IDS: [&str; 2] = ["018f0000-0000-7000-8000-000000000001", "018f0000-0000-7000-8000-000000000002"];

fn query(title: &str) -> ExportTasksQueryParams {
    ExportTasksQueryParams {
        sort: Some(vec![ExportTasksSortTerm::PriorityDesc].into()),
        filter: Some(ExportTasksFilter {
            title: Some(Text {
                eq: Some(title.to_string()),
                ..Default::default()
            }),
            ..Default::default()
        }),
    }
}

fn batch(on_error: Option<BatchOnError>) -> UpdateTaskBatchInput {
    UpdateTaskBatchInput {
        ids: IDS.iter().map(|id| id.parse().unwrap()).collect(),
        input: UpdateTaskInput {
            title: Some("Renamed".to_string()),
            note: None,
            priority: None,
        },
        on_error,
    }
}

fn ending(err: SDKError) -> String {
    match err {
        SDKError::Api { status_code: 403, code, .. } => code.unwrap(),
        SDKError::Api { status_code, code, problem, .. } => {
            format!("{} {status_code} {}", code.unwrap(), problem.request_id.unwrap())
        }
        SDKError::Contract(message) if message.contains("was cut after 2 rows") => "cut".to_string(),
        SDKError::Network(_) => "cut".to_string(),
        err => err.to_string(),
    }
}

#[tokio::main(flavor = "current_thread")]
async fn main() {
    let url = std::env::var("BATCH_OP_URL").unwrap();
    let sdk = FixtureBatchOpApiSdk::new(ClientConfig::with_base_url(url.clone(), None, None)).unwrap();
    let board = || BOARD.parse().unwrap();

    for title in ["whole", "fails", "cut", "dropped", "refused"] {
        let mut said = Vec::new();
        match sdk.tasks.export_tasks(board(), Some(&query(title)), None).await {
            Err(err) => said.push(ending(err)),
            Ok(mut rows) => loop {
                match rows.next().await {
                    Some(Ok(task)) => said.push(task.title),
                    Some(Err(err)) => {
                        said.push(ending(err));
                        assert!(rows.next().await.is_none(), "an error ends the rows");
                        break;
                    }
                    None => {
                        said.push(".".to_string());
                        break;
                    }
                }
            },
        }
        println!("{title}: {}", said.join(" "));
    }

    let mut rows = sdk.tasks.export_tasks(board(), Some(&query("left")), None).await.unwrap();
    let mut had = Vec::new();
    while had.len() < 2 {
        had.push(rows.next().await.unwrap().unwrap().title);
    }
    drop(rows);
    let ended = reqwest::get(format!("{url}/left")).await.unwrap().text().await.unwrap();
    println!("left: {}, and the request {ended}", had.join(" "));

    let answer = sdk.tasks.batch_update_task(batch(Some(BatchOnError::Continue)), None).await.unwrap();
    let (first, second) = (&answer.results[0], &answer.results[1]);
    let problem = second.problem.as_ref().unwrap();
    println!(
        "batch: {} {}, {} {} {:?}",
        if first.ok { "ok" } else { "refused" },
        first.value.as_ref().unwrap().title,
        problem.code.as_deref().unwrap(),
        problem.status,
        problem.detail,
    );

    match sdk.tasks.batch_update_task(batch(None), None).await {
        Err(SDKError::Api { code, problem, .. }) => println!("aborted: {} {}", code.unwrap(), problem.details.unwrap()),
        answer => panic!("an aborting batch answered {answer:?}"),
    }
}
