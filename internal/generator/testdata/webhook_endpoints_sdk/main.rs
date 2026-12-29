//! Calls the webhook endpoints of fixture-webhook-endpoints-api through its
//! SDK (#821).
use schemas_fixture_webhook_endpoints_api_sdk::namespaces::webhooks::ListWebhookDeliveriesQueryParams;
use schemas_fixture_webhook_endpoints_api_sdk::types::{CreateWebhookEndpointInput, RotateWebhookEndpointSecretInput, WebhookDeliveryState};
use schemas_fixture_webhook_endpoints_api_sdk::{ClientConfig, FixtureWebhookEndpointsApiSdk};

#[tokio::main(flavor = "current_thread")]
async fn main() {
    let url = std::env::var("WEBHOOK_ENDPOINTS_URL").unwrap();
    let sdk = FixtureWebhookEndpointsApiSdk::new(ClientConfig::with_base_url(url, None, None)).unwrap();
    let webhooks = &sdk.webhooks;

    let events = webhooks.list_webhook_events(None).await.unwrap();
    let names: Vec<_> = events.iter().map(|event| event.name.as_str()).collect();
    println!("events: {}", names.join(" "));

    let made = webhooks
        .create_webhook_endpoint(
            CreateWebhookEndpointInput {
                event: "ticket.changed".to_string(),
                url: "https://hooks.example.com/tickets".to_string(),
                filter: Some(serde_json::json!({ "status": "open" })),
                description: None,
                secret: None,
            },
            None,
        )
        .await
        .unwrap();
    let id = made.endpoint.id;
    println!("created: {} {} {}", made.endpoint.status, made.endpoint.mine, made.secret);

    let input = RotateWebhookEndpointSecretInput {
        secret: None,
        overlap_seconds: Some(60),
    };
    let rotated = webhooks.rotate_webhook_endpoint_secret(id, input, None).await.unwrap();
    println!("rotated: {}", rotated.secret);

    let query = ListWebhookDeliveriesQueryParams {
        state: Some(WebhookDeliveryState::Dead),
        cursor: None,
        limit: Some(1),
    };
    let page = webhooks.list_webhook_deliveries(id, Some(&query), None).await.unwrap();
    let delivery = &page.items[0];
    println!("dead: {} {} {} next {}", delivery.event_id, delivery.attempts, delivery.state, page.next.as_deref().unwrap_or("none"));

    let again = webhooks.redeliver_webhook_delivery(id, delivery.id, None).await.unwrap();
    println!("redelivered: {} {}", again.event_id, again.state);

    println!("deleted: {}", webhooks.delete_webhook_endpoint(id, None).await.unwrap());
}
