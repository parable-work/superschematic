# tracker

A test of how much of an issue tracker's backend superschematic says by
declaration: the database, the API and the MCP endpoint of something like
Linear, with no front end. This is its second build, on `main` at
`5a88d00d5` (2026-12-01). The first was on the D106 branch, on 2026-11-11.

It is four services, one implementation file and two stub adapters:

| | |
| --- | --- |
| `schemas/services/tracker-db` | 31 declared classes, 17 with fields of the tracker's own and 14 empty ones the build fills; 62 tables in the database |
| `schemas/services/tracker-api` | 57 declared operations, 4 behavior and row-feature sets, 9 workers, 1 job, sign-in, API keys, OAuth |
| `schemas/services/tracker-files` | the bucket an issue's files go to |
| `schemas/services/tracker-stack` | the stack `stack init` wrote, with the two provider slots named |
| `typescript/tracker-api/index.ts` | all the hand-written code: 1 operation, 6 worker handlers, 1 job, each a line or two |
| `providers/stub-mail`, `providers/text-files` | a mail adapter that reaches no mailbox, and a file processor for text files |
| `scripts/smoke.sh` | 119 checks over HTTP and MCP against a running stack |

## Run it

From a checkout that `make setup && make build && make cli` has prepared,
with `bin/` on `PATH`, the TypeScript runtimes built (`bun run build` in
`runtime/schema/typescript`, `runtime/http/typescript` and
`runtime/rules/typescript`) and Docker running:

```sh
cd examples/tracker
mkdir -p schemas/.superschematic/local/tracker-stack/Dev
printf 'TrackerConfig.MCP_CONFIRMATION_KEY=%s\n' "$(openssl rand -hex 32)" \
  > schemas/.superschematic/local/tracker-stack/Dev/secrets.env
superschematic stack dev schemas/services/tracker-stack     # Postgres, the bucket, the API, nine workers, one job
scripts/smoke.sh                                            # in another terminal
```

The smoke script runs again against the same database: the first run
registers the admin and keeps its password under
`schemas/.superschematic/local`, and every run makes teams and people of
its own.

## What it measures

| | This build | The first |
| --- | --- | --- |
| Schema, comments included | 1,678 lines | 2,367 |
| Hand-written TypeScript | 52 lines, 36 of them code | 136, 99 of them code |
| SQL written by hand | none | about 55 lines |
| Stub adapters (mail, file text) | 65 lines | none |
| Routes in the OpenAPI document | 134 | 103 |
| Routes with a handler of the tracker's | 1 | 5 |
| MCP tools | 99 for an admin, 89 for a member, 24 for a guest | 84, 74, 29 |
| Smoke checks | 119 | 92 |

The generated server also serves the inbox, the search, the calendar, the
MCP endpoint and the OAuth routes, which the OpenAPI document does not
list.

## What is declared, and what is not

| Feature | How | Hand-written |
| --- | --- | --- |
| People, sign-in, roles, guests | `User`, `UserRole`, `@seedRoles`, `@userSessions`, `@userAdministration` | none |
| API keys; OAuth for MCP clients | `@userSessions({ apiKeys: true, oauth: true })` | none |
| Teams, named states, labels | tables and `@tableOperation` | none |
| Private teams | `@team`, `@teamMembers`, `@audience`; an issue inherits its team's | none |
| Issues: create, read, update, trash | table and `@tableOperation`; a delete is a soft delete | none |
| `ENG-12` numbers | `Numbering<{ format: "{seq}"; scope: { link: "team" } }>` | none |
| Status: any open state to any other, close, reopen | `Workflow` with list transitions and `finished` | none |
| A status at create | the create's body holds `status` | none |
| A create a client may retry | `@idempotent`, `IdempotencyKeys` | none |
| Sub-issues close their parent; an issue starts its project; a project completes with its issues | `Reactions` | none |
| Blocking and blocked by | `Dependencies` | none |
| Comments, threads, edits, emoji, mentions, read markers, follows | `Comments` | none |
| Activity | `Revisions` | none |
| Links between rows and backlinks; files | `@references`, `@attachments`, `@rowFeatureOperations` | one line: release a deleted file's object |
| Search across issues, projects and documents, each caller kept to what they may read | `@searchable` | none |
| An issue found by the text of its file | a `files` provider slot | one line: a job runs the generated pass |
| The inbox; who hears of what | `@notifier`, `@event`, routes as `@seedRows` | four one-line handlers hand a change to the notifier |
| My issues; watching | `@tableOperation({ by: [...] })` | none |
| Filters, sorts, pages, text search | `FilterBy` (`ne`, `notIn`, `isNull`, `createdBy`), `SortBy`, `SearchQuery`, `@paginated` | none |
| Saved views, private or shared | `@audience({ default: "private" })`, a row rule | none |
| Projects, milestones, updates, initiatives, documents | tables, `Workflow`, `@tableOperation` | none |
| Cycles start and end on time | `Timers` from `startsAt` and `endsAt` | none |
| The calendar: due dates, targets, cycles | `@calendarSource` | none |
| Merging two labels | `Mergeable` | 5 lines: the generator refuses the route |
| MCP, with tools that ask first | `outputs.api.mcp`, `@mcp({ invocationPolicy: "ask" })` | none |

## What it still could not say

- **A team's own states.** A `Workflow`'s states are the build's.
  `TeamState` names states per team, and nothing holds an issue's
  `stateId` to its status.
- **Idle for 180 days.** A deadline starts at the create, a state's entry
  or a field of the table's own. `updatedAt` is refused, now at `check`.
- **Rolling unfinished issues into the next cycle.** `Reactions` moves a
  status and sets no field.
- **Progress of a project or a cycle.** `Rollups` counts the rows that
  point at a row, and no route serves its values yet; a declared query,
  with its SQL, still does. Not rebuilt here.
- **Issues by label, as issues.** A filter reads the view's own fields, so
  `labels/{labelId}/issues` answers the join's rows. A projection would.
- **Or.** Every filter of a request holds at once.
- **Adding to a list.** A subscriber is added by an update that sends the
  whole list.
- **Email.** The notifier sends to a verified channel identity, and a
  person's login address is not one until the app writes its row.
- **Left out on purpose:** tenancy (one deployment is one workspace), a
  change stream for a UI, webhooks to other systems, bulk edits, imports,
  and the integrations with other products.
- **Declared by the platform and not built here:** recurring issues
  (`Recurrence`), requests from outside by email or text (`@party`,
  `@triageOperations`), agents as rows (`@agents`), fields a model fills
  (`Derived`).

## Defects and friction met on the way

1. A merge `@tableOperation`, `POST labels/{id}/merge/{into}`, passes
   `check` and fails the build of a TypeScript server, which the guide
   says serves it: `tsrestgen` has no branch for the kind.
2. `stack init` run inside the schemas root looks for `./schemas/services`
   and fails; `new service` takes the schemas root as its directory.
3. A provider package outside the project that imports the runtime
   resolves at `check`, `build` and `stack dev`'s own checks, and each
   server then fails as it starts: `Cannot find module
   '@superschematic/http-runtime/providers'`.
4. A notifier route whose recipient path names a relation, `assignee`, and
   not its key, `assigneeId`, reaches no one and says nothing. A seed row
   of the routes is not held to the table it names.
5. A `@teamMembers` row takes a member that is no user and no team.
6. `new service --kind API` writes a Go server and SDK; switching the
   config to TypeScript leaves the Go packages in `dist`, which the next
   build refuses for the SDK and the types and leaves in place for the
   server.

Of the first build's eight: `init` now writes the rules paths, and a
`Timers` deadline's config is checked at the build. The others were not
met again.
