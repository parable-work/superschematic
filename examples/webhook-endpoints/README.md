# webhook-endpoints

An issue tracker that tells other systems what happens in it: each registers a
URL, and is sent a signed POST when an issue is opened or changed. The build
writes every route, the signing, the retries and the log of what was sent. The
[Webhooks](https://parable-work.github.io/superschematic/guides/webhooks/)
guide covers it in full.

| | |
| --- | --- |
| `schemas/services/issues-db/src/issues.schema.ts` | `Issue`, whose writes raise `issue.opened` and `issue.changed` |
| `schemas/services/issues-db/src/events.schema.ts` | The log, who is told, the queue of deliveries, and the notifier that fills them |
| `schemas/services/issues-api/src/webhooks.schema.ts` | Which events another system may be told, the endpoints' routes, and the two workers |
| `schemas/services/issues-stack` | Where it runs, and which targets a URL may name there |
| `typescript/issues-api` | The implementation, which has nothing to write, and the tests |
| `scripts/other-system.ts` | The other system, which has nothing of superschematic's: it registers a URL, checks each signature, and skips an event it has seen |

## Run it

You need Bun, `jq`, and `bin/superschematic` and `bin/superschematic-migrate` from
`make cli` at the root of the checkout, with `bin` on your `PATH`. The
database is a SQLite file. `scripts/check.sh` builds the runtime once and runs
the tests; then give the stack its one secret, the key the signing secrets are
sealed with, in a file git ignores:

```sh
scripts/check.sh
mkdir -p schemas/.superschematic/local/issues-stack/Dev
echo "IssuesApiConfig.ISSUES_FIELD_KEYS=$(openssl rand -base64 32)" \
  > schemas/.superschematic/local/issues-stack/Dev/secrets.env
superschematic stack dev schemas/services/issues-stack
```

In another terminal, make an account and an API key for the other system, and
start it:

```sh
api=http://127.0.0.1:8080/api
json='content-type: application/json'
password=$(openssl rand -hex 16)
token=$(curl -s $api/auth/register -H "$json" \
  -d "{\"login\":\"ada@example.com\",\"password\":\"$password\"}" | jq -r .data.token)
export ISSUES_API_KEY=$(curl -s $api/auth/keys -H "$json" -H "authorization: Bearer $token" \
  -d '{"name":"the other system","permissions":["issues.read","webhooks.use"]}' | jq -r .data.token)
bun scripts/other-system.ts &
```

Open an issue there too, and the other system prints it:

```sh
curl -s $api/issues -H "$json" -H "authorization: Bearer $token" -d '{"title":"The door sticks"}'
```

## What it shows

- **A write is enough.** No handler sends anything. `raise` on the `@event`
  queues the event in the write's own transaction.
- **An endpoint hears what its owner may read.** A private issue reaches its
  opener's endpoints and nobody else's.
- **The secret is answered once.** `rotateWebhookEndpointSecret` makes another,
  and both sign while the other system changes over.
- **An event sent again has the id it had.** The other system keeps the ids it
  has seen, and does nothing twice.
- **A dead delivery waits for its owner.** An answer such as 401 is not tried
  again. `redeliverWebhookDelivery` sends it once the cause is gone.
- **An administrator stops an endpoint and does not use it.** They see its
  origin, and neither its path nor what it was sent.

The notifier needs a channel in every environment, though this example tells no
person anything. It has `examples/deploy-smoke`'s stub, which sends nowhere.
