//! Calls the SDK of fixture-enum-part-api.
use schemas_fixture_enum_part_api_sdk::namespaces::notices::ByChannelQueryParams;
use schemas_fixture_enum_part_api_sdk::types::Channel;
use schemas_fixture_enum_part_api_sdk::{ClientConfig, FixtureEnumPartApiSdk, SDKError};

#[tokio::main(flavor = "current_thread")]
async fn main() {
    let url = std::env::var("PART_URL").unwrap();
    let sdk = FixtureEnumPartApiSdk::new(ClientConfig::with_base_url(url, None, None)).unwrap();
    for (must, again) in [
        (Channel::Push, None),
        (Channel::Letter, None),
        (Channel::Email, Some(Channel::Letter)),
    ] {
        let query = ByChannelQueryParams { must, again };
        match sdk.notices.by_channel(Channel::Push, Some(&query), None).await {
            Ok(view) => println!("sent: {}", view.channel),
            Err(SDKError::Config(message)) => println!("refused: {message}"),
            Err(error) => panic!("{error}"),
        }
    }
}
