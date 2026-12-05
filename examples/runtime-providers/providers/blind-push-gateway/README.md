# blind-push-gateway

Reference HTTP client adapter for a stateless blind mobile push wake gateway
(`deliveryMode: "wake"`, `#932`, `D159`).

Sends `POST <URL>/v1/wake` authenticated by `Authorization: Bearer <TOKEN>`
with only `{ deviceHandle, platform, wakeId, priority, badge?, idempotencyKey? }`
and maps `410 Gone` (or `{ "tokenInvalid": true }`) to `tokenInvalid: true` so
`@notifier` durably revokes dead device registrations and falls through to the
recipient's next preference channel.
