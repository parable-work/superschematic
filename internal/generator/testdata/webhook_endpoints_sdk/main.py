"""Calls the webhook endpoints of fixture-webhook-endpoints-api through its
SDK (#821)."""

import os

from schemas_fixture_webhook_endpoints_api_sdk import ClientConfig, FixtureWebhookEndpointsApiSDK

sdk = FixtureWebhookEndpointsApiSDK(ClientConfig(base_url=os.environ["WEBHOOK_ENDPOINTS_URL"], auth_token="a caller's"))
webhooks = sdk.webhooks

print("events:", " ".join(event.name for event in webhooks.list_webhook_events()))

made = webhooks.create_webhook_endpoint(
    {"event": "ticket.changed", "url": "https://hooks.example.com/tickets", "filter": {"status": "open"}}
)
endpoint = str(made.endpoint.id)
print("created:", made.endpoint.status, str(made.endpoint.mine).lower(), made.secret)

rotated = webhooks.rotate_webhook_endpoint_secret(endpoint, {"overlapSeconds": 60})
print("rotated:", rotated.secret)

page = webhooks.list_webhook_deliveries(endpoint, state="dead", limit=1)
delivery = page.items[0]
print("dead:", delivery.event_id, delivery.attempts, delivery.state, "next", page.next)

again = webhooks.redeliver_webhook_delivery(endpoint, str(delivery.id))
print("redelivered:", again.event_id, again.state)

print("deleted:", str(webhooks.delete_webhook_endpoint(endpoint)).lower())
