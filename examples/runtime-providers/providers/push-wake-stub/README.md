# push-wake-stub

Local reference mobile push wake channel adapter (`deliveryMode: "wake"`, `#932`, `D159`).

Records every outbound blind wake signal in memory without sending any network
requests. Set `INVALID_TOKENS` to a comma-separated list of device handles to
simulate APNs `410 Unregistered` or FCM `UNREGISTERED` (`tokenInvalid: true`)
and exercise automatic device revocation and channel fallthrough locally.
