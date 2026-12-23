//! Calls the SDK of fixture-pt-servers-api (#1360).
use schemas_fixture_pt_servers_api_sdk::types::PageTreeMoveToInput;
use schemas_fixture_pt_servers_api_sdk::{ClientConfig, FixturePtServersApiSdk};

#[tokio::main(flavor = "current_thread")]
async fn main() {
    let sdk = FixturePtServersApiSdk::new(ClientConfig {
        base_url: std::env::var("BATCH_OP_URL").unwrap(),
        ..Default::default()
    })
    .unwrap();
    for parent in [None, None, Some(None), Some(Some("p1".to_string()))] {
        let input = PageTreeMoveToInput {
            after: None,
            before: None,
            parent,
        };
        let id = "018f0000-0000-7000-8000-000000000001".parse().unwrap();
        let moved = sdk.page.tree.move_to(id, input, None).await.unwrap();
        println!("{}", moved.position.unwrap());
    }
}
