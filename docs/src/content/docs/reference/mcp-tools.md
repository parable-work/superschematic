---
title: MCP tools
description: The @mcp and @icon decorators on operations, a tool's invocation policy, the tool documents the SDK generators write from them, the MCP endpoint a TypeScript, a Rust or a Go API serves them at, and how an extension adds its rules, vendor keys and policy.
sidebar:
  order: 4
---

An API schema publishes an operation as an MCP tool with `@mcp`. The
decorator classifies the operation and nothing more: the tool's name and
description come from the operation's
[`@docs`](/superschematic/reference/documentation/#docs-on-an-operation),
its icon from `@icon`, and its arguments from the operation's parameters.
An operation without `@mcp` is not classified and is not published.

## `@mcp` on an operation

From `@superschematic/api`, on a method of an operation set:

```ts
import { HttpMethod, docs, icon, mcp, rest } from "@superschematic/api";

export class OrderQueries {
  @docs({
    title: "Get an order",
    description: "Returns one order by its identifier.",
    capability: "orders.get",
    lifecycle: "active",
    visibility: "public",
    replayMode: "read_only"
  })
  @icon("receipt")
  @mcp({ handle: "get_order", _meta: { ui: { resourceUri: "ui://orders/detail" } } })
  @rest(HttpMethod.GET, "orders/{id}")
  getOrder(id: Identity.UUID): Order {
    throw new Error("schema declaration only");
  }

  @docs({
    title: "Cancel an order",
    description: "Cancels an order that has not shipped.",
    capability: "orders.cancel",
    lifecycle: "active",
    visibility: "public"
  })
  @mcp({ handle: "cancel_order", invocationPolicy: "ask" })
  @rest(HttpMethod.POST, "orders/{id}/cancel")
  cancelOrder(id: Identity.UUID): Order {
    throw new Error("schema declaration only");
  }

  @mcp({ hidden: true, reason: "Staff console only." })
  @rest(HttpMethod.DELETE, "orders/{id}")
  deleteOrder(id: Identity.UUID): Order {
    throw new Error("schema declaration only");
  }
}
```

A visible tool takes `{ handle, invocationPolicy?, additive?, _meta? }`; a hidden
operation takes `{ hidden: true, reason }`.

| Key | Visible | Hidden | Rule |
| --- | --- | --- | --- |
| `handle` | required | not allowed | the tool's wire identifier: lowercase `snake_case` starting with a letter, at most 48 characters |
| `hidden` | `false` or absent | `true` | |
| `reason` | not allowed | required | why the operation is not a tool; non-blank, no surrounding whitespace |
| `invocationPolicy` | optional | not allowed | `"auto"` (the default) or `"ask"`; see [the invocation policy](#the-invocation-policy) |
| `additive` | optional | not allowed | `true` when the operation writes only by adding: it never changes or deletes data that exists. Its tool's annotations then say `destructiveHint: false`. Refused on a `read_only` operation, which writes nothing (D123) |
| `task` | optional | not allowed | `{ mode?: "optional" \| "required", pollIntervalMs?, ttlSeconds?, cancellable? }` for durable asynchronous execution via MCP Tasks (`io.modelcontextprotocol/tasks`, SEP-2663); requires DB backing tables `@mcpTasks("tasks")` and `@queue() @mcpTasks("work")` |
| `_meta` | optional | not allowed | an object copied into the tool's MCP `_meta` as written |

A visible tool must also declare `@docs`: the tool's display name is the
`@docs` title and its description the `@docs` description. An operation
takes at most one `@mcp`, and every value must be a literal. A bad record
fails the load at the decorator:

```
src/notes.schema.ts:16:9: invalid @mcp config: handle "getNote" must be lowercase snake_case and begin with a letter
```

The record is `FieldDef.mcp` (`ir.OperationMCP`) in the IR: `handle`,
`hidden` (always written), `hiddenReason`, the invocation policy,
`additive` and `_meta`, in that order. The JSON and YAML forms write the
same object under the operation's `mcp` key and the loader applies the
same rules to them. `mcp` on a data field is an error. The record's
`name`, `description`, `icon` and `annotations` are generated and cannot
be declared.

## The invocation policy

A visible tool's invocation policy says whether an MCP client should run
the tool as soon as a model calls it (`"auto"`) or ask the person first
(`"ask"`). In the tool documents it is a default for the client: a client
or its user may override it. An API's own MCP endpoint enforces `"ask"`:
it runs such a tool only once the person confirms the call
([Confirming a tool that asks](#confirming-a-tool-that-asks)). The core's
key is `invocationPolicy`; a visible tool that omits it gets `"auto"` when
it loads, from any authoring form, so the IR always carries it. A hidden
operation has none.

| Where | Position | Hidden or unclassified operation |
| --- | --- | --- |
| IR and the data forms, `mcp` record | after `hiddenReason` (after `hidden` when there is no reason), before `additive` and `_meta` | absent |
| `tools/schema.json`, `mcp` object | after `description`, before `_meta` | absent |
| `tools/mcp-audit.json`, each record | after `hiddenReason`, before `requiresAuth` | `""` |
| `tools/index.ts`, `ToolDefinition.mcp` | member `invocationPolicy?: 'auto' \| 'ask';` after `description?: string;` | |
| `tools/index.ts`, `toolDefinitions` | `invocationPolicy: 'auto',` after `description` | absent |

An extension replaces the key, the values and the default with
`Registry.RegisterToolInvocationPolicy` (see
[Rules an extension adds](#rules-an-extension-adds)). Everything above
then uses its key at the same positions, and `tools/index.ts` types the
member as the union of its values in the order it registered them.

In the IR the policy is `OperationMCP.Invocation`, an `ir.MCPInvocation`
that carries the key with the value, so the IR encodes and decodes
without a registry. Its JSON and YAML encoders write the key in place; the
decoders take the one key of an `mcp` record that is not the record's own
as the policy.

A value outside the policy fails the load at the decorator:

```
src/orders.schema.ts:24:9: invalid @mcp config: invocationPolicy "always" is not one of "auto", "ask"
```

The data forms' JSON Schema lists the key with its values as an enum, and
a policy on a hidden operation fails the load in every form.

## A table's behavior operations

An operation the build adds for a `@behaviorOperations` set
([A table's behavior operations](/superschematic/guides/api-routes/#a-tables-behavior-operations))
is a visible tool, with no `@mcp` or `@docs` of yours, unless the set's
`@requireService` admits only calling services: no end user's agent can
call it then, so its `@mcp` is hidden, with the reason `Only the services
that @requireService on OrderActions admits call it (D37).`, and the tool
documents leave it out (D37):

| | `Order`'s `status`, `transition` |
| --- | --- |
| Handle | `order_status_transition`: the table, the field and the operation in snake case, at most 48 characters, or the build refuses it |
| `@docs` | title `Order status: transition`, capability `order.status.transition`, the behavior's description of the operation, replay mode `read_only` for an operation that does not write |
| Invocation policy | the behavior's declaration's for the operation, else the default |
| Tool name, `methodName` | `order.status.transition`, `status.transition`: the TypeScript SDK's method path |
| Parameters | the row's key (`id`) and the operation's parameters (`to`, an enum of the config's states), each required as the operation takes it |

A behavior the table implements takes the field's place with its name:
Timers' `fireTimer` on `Ticket` is the tool `ticket_timers_fire_timer`,
titled `Ticket timers: fire timer`, capability `ticket.timers.fire-timer`,
its tool name `ticket.timers.fireTimer`, and its parameters `id` and
`deadline`, an enum of the config's deadlines.
On a table one of whose uses takes a precondition, a Lease's fencing
token, every one of the table's tools takes `preconditions` too, by use,
`{ "Lease": { "token": 3 } }`, as the route's body does: `job_lease_heartbeat`
with `{ id, preconditions: { Lease: { token: 3 } } }` (D104,
[A precondition](/superschematic/guides/api-routes/#a-precondition-the-leases-token)).
Seats' operations on `Problem` are `problem_seats_take_seat`,
`problem_seats_leave_seat` and the read-only `problem_seats_list_seats`,
each taking `seat`, an enum of the config's seats, and a field that is a
Reconcile names its tool by the field, as a Workflow field does:
`sandbox_observed_observe`, with `state`, an enum of the Workflow's
states, and `at` (D104,
[A table's seats and observations](/superschematic/guides/api-routes/#a-tables-seats-and-observations)).
Schedules' are `problem_schedules_set_schedule`,
`problem_schedules_pause_schedule`, `problem_schedules_resume_schedule`,
`problem_schedules_cancel_schedule`, `problem_schedules_report_run` and
the read-only `problem_schedules_list_schedules`, `setSchedule` taking
only the kinds the config's `kinds` name and `reportRun`'s `outcome` an
enum of its `outcomes`. The events a schedule's runs emit reach no tool:
the API's behavior worker hands them to your `Workers` method (D104,
[A table's schedules and their events](/superschematic/guides/api-routes/#a-tables-schedules-and-their-events)),
or to the sinks its `@behaviorWorker` declares
([Event sinks](/superschematic/reference/event-sinks/), #1096).
Pool's are `account_pool_pick`, an operation of the table as a whole
whose input takes no `id`, only `match`, `prefer` and `exclude`, and
`account_pool_mark_out` and `account_pool_report_room`, which take the
member's `id`; Lease's `job_lease_expire_holder` takes no `id` either,
only `holder` and `notRenewedAfter` (D104,
[An operation of the table as a whole](/superschematic/guides/api-routes/#an-operation-of-the-table-as-a-whole)).
A pool member's recheck events reach no tool.
A behavior that keeps fields per reader, such as Comments' read state,
adds a read-only `view` operation, `GET`, whose result narrows those
fields to the caller: Comments on `Ticket` is the tool
`ticket_comments_view` (#713).

An API's MCP endpoint, a TypeScript, Go or Rust one, lists the tool and
runs it through its route, so the set's `@requirePermission` and the
core's own permission checks apply to a call as to a request, and a tool
whose policy is `"ask"` asks first. An API's own policy or hiding of a
behavior's tool, and a handle of its own, are not available yet.

## A version graph's operations and table operations

An operation the build adds for a `@graphOperations` set
([A version graph's operations](/superschematic/guides/api-routes/#a-version-graphs-operations))
is a visible tool too (D138), with no `@mcp` or `@docs` of yours:
`Recipe`'s `branch` is the tool `recipe_branch`, the graph's name and the
operation in snake case, titled `Recipe graph: branch`, capability
`recipe.graph.branch`, with the policy's default invocation, and each
read, a `GET`, replays as `read_only`. A set whose `@requireService`
admits only calling services hides them with that reason, as above. A
handle that another tool of the API takes, or one longer than 48
characters, fails the load.

An operation the build adds for a `@rowFeatureOperations` set
([A table's references and files](/superschematic/guides/api-routes/#a-tables-references-and-files))
is a visible tool when it reads, or adds a reference (#723): `Issue`'s
`references`, `backlinks`, `attachments` and `addReference` are the tools
`issue_references`, `issue_backlinks`, `issue_attachments` and
`issue_add_reference`, each run as its caller, so an agent's reads keep to
what it may read. `mentions` and `access` are tools too, on a table that
offers them. The rest, a reference's removal and a file's upload,
completion, download, filing and removal, stay routes: their `@mcp` is
hidden with the reason, since a file's bytes go to and from the bucket
through a signed URL, which no tool call carries.

The operation the build adds for an `@accessGrantsOperations` set
([The active grants as a route](/superschematic/guides/api-routes/#the-active-grants-as-a-route))
is a visible tool, `active_grants` (#735), run as its caller: it lists the
grants an administrator, a target's owner or a holder may see, as the route
does.

An operation the build adds for a `@triageOperations` set
([Serve triage as routes](/superschematic/guides/parties/#serve-triage-as-routes))
is a visible tool when it reads (#746): `triage`, the held messages, and
`triage_message`, one of them, each run as its caller, who holds the
triage permission. The settle and the dismiss stay routes, their `@mcp`
hidden with the reason: each decides who a sender is.

A `@tableOperation` that declares no `@mcp` is a visible tool whose handle
is its method's name in snake case, `list_issues`, and one that declares
no `@docs` is given them, a read and a list replaying as `read_only`
(D111). A name another operation of the API holds takes its set's name
first: `teams_list`, `Teams: list`. One that only a calling service
reaches is hidden with that reason, and so is one whose payload is
encrypted. What the method declares is kept, so its own
`@mcp({ hidden: true, reason })` keeps it out
([Docs and tools](/superschematic/guides/api-routes/#docs-and-tools)).

`@mcp` on the class of a set of `@tableOperation` methods sets the
invocation policy of the set's tools that declare no `@mcp` of their own
(#683):

```ts
@mcp({ reads: "auto", writes: "ask", delete: "ask" })
export abstract class Issues { /* @tableOperation methods */ }
```

The most specific key wins: the kind (`list`, `read`, `create`,
`update`, `delete`, `merge`, `restore`), then `reads` (`list`, `read`) or `writes`
(every kind that writes, `add` and `remove` among them), then `default`,
then the policy's default. It hides no tool and makes none of a
`@requireService` or encrypted operation visible. On a class with no
`@tableOperation`, such as a generated operation set's, it fails the
load: those sets set their tools through their own decorator's options.

## `@icon` on an operation

`@icon(name)` from `@superschematic/api` names the glyph of the
operation's tool. It writes `FieldDef.icon`, the same IR field a field's
`@icon` writes. The name is non-blank with no surrounding whitespace; the
core accepts any name. An operation takes at most one `@icon`, and a
visible tool without one has no icon.

## What the api generator checks

When the `api` generator builds an API it resolves each operation's record:
a visible tool gets `name` from the `@docs` title, `description` from the
`@docs` description and `icon: { name }` from `@icon`, and keeps its
invocation policy, or gets the policy's default when IR that did not come
through the loader has none, and `annotations` from its replay mode and
`additive` (below); a hidden record keeps its reason. An
operation whose result is a `FileDownload`
([Downloads](/superschematic/guides/api-routes/#downloads)) and that
declares no `@mcp` gets a hidden record, `It answers a file, which is no
tool result.`, as the user model's password operations get one; the loader
refuses a visible `@mcp` on it. The schema's own record is not changed. A policy under another key, or with a value the
policy does not allow, fails the build, also when a tool hook left it. It
then fails the build when two visible tools of the API:

- declare the same handle:
  `apigen: MCP handle collision: "get_order" is declared by both order.listOrders and order.getOrder`;
- or have display names that differ only by case:
  `apigen: MCP display name collision: "Get an order" is generated by both order.listOrders and order.getOrder`.

Hidden operations take no part in either check. Tools of different APIs
are the consumer's to reconcile.

`check` also warns, without failing, of a visible `read_only` tool whose
policy asks the person, of an API with more than 25 visible tools, of
all-caps emphasis or forced-reasoning phrases in `@docs` or
`outputs.api.mcpInstructions`, and of `mcpInstructions` over 4,000
characters (#1133, [`check`](/superschematic/reference/cli/#check-service-dirservices-root)).

A visible tool's `annotations` are the hints an MCP host reads (D123).
Safety is never inferred from the HTTP method or the operation's name:

| Annotation | `true` when |
| --- | --- |
| `readOnlyHint` | the `@docs` replay mode is `read_only` |
| `destructiveHint` | the replay mode is not `read_only` and `@mcp` does not say `additive: true`. The MCP specification reads `false` as "only additive updates", so a tool that may write is destructive, the specification's default, unless it declares that it only adds |
| `idempotentHint` | the replay mode is `idempotent` |

`additive: true` on a `read_only` operation fails the build:
`apigen: visible operation order.getOrder declares @mcp additive, but a read_only operation writes nothing`.

## The tool documents

An API whose config enables a TypeScript, Go or Rust SDK gets a `tools/`
directory next to the SDK. Every operation is a tool entry there; `@mcp`
decides what is published to a model.

| File | TypeScript | Go | Rust | What it holds |
| --- | --- | --- | --- | --- |
| `tools/schema.json` | yes | yes | yes | every operation: its classification, `@docs` facts, replay contract, arguments and return shape |
| `tools/mcp-audit.json` | yes | yes | yes | one flat record per operation, for review and for a registry digest |
| `tools/mcp-binding.json` | yes | yes | no | how each tool argument reaches the TypeScript SDK method |
| `tools/openai.json`, `tools/anthropic.json` | yes | yes | yes | the visible tools only, in each provider's function format |
| `tools/index.ts` | yes | no | no | the same definitions as TypeScript values, and `invokeTool` |
| `src/tool_dispatch.rs` | no | no | with `mcpDispatch` | `dispatch_tool`, a typed call for each tool by its name ([Call a tool by its name](/superschematic/install/rust/#call-a-tool-by-its-name)) |

An operation without `@mcp`, or with a hidden one, is not in the provider
lists. The Go documents are the TypeScript ones with the Go SDK's struct
name in the title; the Rust documents list tools by namespace and name and
use the Rust method names.

### `tools/schema.json`

One entry per operation, with these keys in this order: `name`
(`<namespace>.<method>`, the TypeScript SDK's method name in every SDK's
documents, so an operation `list_items` is `catalog.listItems`; a
reference's `options` names its tool so), `operationId`, `title`, `mcp`
(absent without `@mcp`), `capability`, `lifecycle`, `visibility`,
`audience`, `guidance`, `replay`, `description`, `namespace`,
`methodName`, `httpMethod`, `httpPath`, `requiresAuth`,
`requiredPermissions`, `isScoped`, `bindingStatus`, `inputSchemaDigest`,
`parameters`, `modelInputSchema` and `modelInputSchemaFull` (absent
unless [`model_input_schema_budget`](#the-model-facing-schema) is set),
`returns`.

```json
"mcp": {
  "hidden": false,
  "name": "Get an order",
  "handle": "get_order",
  "description": "Returns one order by its identifier.",
  "invocationPolicy": "auto",
  "annotations": {"readOnlyHint": true, "destructiveHint": false, "idempotentHint": false},
  "_meta": {"superschematic/operation-guidance": {...}, "ui": {"resourceUri": "ui://orders/detail"}},
  "icon": {
    "name": "receipt"
  }
}
```

- `mcp` is `{ hidden, hiddenReason }` for a hidden operation. A visible
  tool carries its invocation policy after `description`, then its
  `annotations`. Its `_meta` is
  the declared `_meta` plus its `@docs` guidance under
  `superschematic/operation-guidance`; `icon` is present when the
  operation has `@icon`, with `family` and `style` when a tool hook set
  them.
- `guidance` is `{ useWhen, doNotUseWhen, success, errors }` from `@docs`,
  every member present (empty strings and `[]` without them).
- `replay` is `{ mode, idempotencyKeyPointers, expectedRevisionPointers }`
  when `@docs` declares a replay mode, else `null`.
- `description` is the `@docs` description; without `@docs` it is the
  operation's comment, with ` (Requires authentication)` appended when the
  route requires it.
- `bindingStatus` is `ready`, or `unsupported_multipart` for an operation
  with a file upload, a `FileUpload` field or a field of an upload scalar.
- `parameters` is one closed JSON Schema object (`additionalProperties:
  false`) over the path parameters, the query parameters, the input type's
  fields or the scalar arguments, and `publicEncryptionKey` for an
  encrypted endpoint. Nested object types expand to their fields, closed;
  a union is `oneOf` with each member's discriminator pinned; an enum is a
  string whose `enum` lists its serialized values, wherever it appears (an
  argument, a field, a list item, a map value), with `null` among them
  when the property is nullable; a map, as a field or as a body argument,
  is an object whose `additionalProperties` is the value schema (an array
  schema for a map of lists); `Validate<>` bounds carry over. A body field
  that is not required is nullable (`"type": ["string", "null"]`); an
  optional query parameter is left out instead. A `Generic.JSON` property
  is `"type": ["object", "array", "string", "number", "boolean"]`, with
  `"null"` added when it is nullable, or always under
  [`tool_any_json_null = "always"`](/superschematic/reference/naming/#tool_any_json_null).
  A property of a schema
  scalar names it under `x-superschematic-scalar`. A property whose value
  refers to an item gives the reference under
  `x-superschematic-reference`, the search argument's property says
  `"x-superschematic-search": true`, and a sorted page's sort argument
  says `"x-superschematic-sort": true` (see below). A filtered list's
  filter is one property, an object (see below).
- `inputSchemaDigest` is `sha256:` and the hex SHA-256 of `parameters` as
  the generator encodes it (vendor keys first, then `additionalProperties`,
  `type`, `properties`, `required`; in each property its scalar,
  reference, search and sort keys first, in that order), so a change to
  the arguments changes the digest. A tool hook can make the digest
  hash a `Generic.JSON` property's internal type instead of its type
  list (`ToolKeys.DigestInternalTypes`, below).

#### The model-facing schema

With [`model_input_schema_budget`](/superschematic/reference/naming/#model_input_schema_budget)
set, each visible tool's entry also carries `modelInputSchema`: the
schema a model is shown for the tool in place of `parameters`, which stays
the contract a server validates. It is `parameters` written for a reader
that pays for every character:

- A named object type or union used twice or more is written once under
  `$defs` and referred to with `$ref`; a nullable use is `anyOf` the
  reference and `{"type": "null"}`. A scalar is, when that is shorter
  than repeating it. A use whose shape differs (a union member with its
  discriminator pinned, a scalar with its own bounds) stays inline.
- A description that only restates a name is left out: `<Type> object`,
  `<Type> object union`, `<name> parameter`, `Array of <Type> values`,
  `Map of <Type> values`, `A <Scalar> value` and the primitives'. A
  field's own description of a named type sits beside its reference.
- The vendor keys (the scalar, reference, search and sort keys, and
  `ToolKeys.Parameters`) are left out.

When the tool's definition is longer than the budget, the named shapes
that carry the most of their own content are cut, largest first, to a
stub until it fits or none is left: `{"type": "object", "description":
"Abbreviated. Request the full schema of \"<Type>\" to see its fields."}`.
A shape inside a cut one is no longer listed. `modelInputSchemaFull` is
then the same schema with every cut shape spelled out under its name, so
a server can hand a model the shapes it asks for; it is absent when
nothing is cut. The definition is measured as compact JSON: the tool's
`handle` as its name, its `@mcp` description followed by
`\nUse when: <useWhen>` and `\nDo not use when: <doNotUseWhen>` when
`@docs` gives them, and the schema.

The TypeScript and Go SDKs write the keys under the budget; the Rust SDK
writes them only with its tool dispatch (`outputs.sdk.rust.mcpDispatch`),
for an MCP server written in Rust. The core's own MCP endpoint serves
`parameters`. A hidden tool, or an operation without `@mcp`, has neither
key.

A path or query argument, a body argument or a field of the input type,
at any depth, that holds a reference (D61), as `RefersTo` writes it or as
a relation's key derives it, gives the reference resolved:

```json
"productId": {
  "x-superschematic-scalar": "Identity.UUID",
  "x-superschematic-reference": {"target": "ProductView", "options": "catalog.listProducts", "value": "id", "label": "name", "lookup": "ids", "search": "q"},
  "type": "string"
},
"q": {"x-superschematic-search": true, "type": "string", "maxLength": 100}
```

`target` is the type's name and `options` the tool name of the operation
that lists it. `value` and `label` are the target's keys, `lookup` is the
options operation's argument that narrows its list to given values, and
`search` its search argument, which a picker fills with the text a reader
types (D61, amended); each is absent when there is none. When none of the
API's own operations lists the target and an API dependency's does
(D61, amended; D66), `service` names that dependency, and `options` its
tool, as the dependency's own documents name it; `service` is absent for
the API's own options. On a list the key sits on the list's property, and
each item refers. The search argument's property (`SearchQuery`, D62)
says `"x-superschematic-search": true`. The OpenAPI document gives the
same keys, with the target as its component and the options operation by
its `operationId`
([In the documents](/superschematic/reference/references-and-search/#in-the-documents)).

A sorted page's sort argument (`SortBy`, D60 amended) is an optional
string whose `enum` lists its values, each field followed by that field
after `-` (`name`, `-name`, `sku`, `-sku`), as the OpenAPI document's
does. Its description names the
values and the default, and the tool's description asks for the same
sort with each `next`, since a cursor holds the sort it was returned
under:

```json
"sort": {
  "x-superschematic-sort": true,
  "type": "string",
  "description": "The order of the page: a field, or - and a field for descending; ties break by id. A cursor holds the sort it was returned under. One of `name`, `-name`, `sku` or `-sku`; `name` when left out.",
  "enum": ["name", "-name", "sku", "-sku"]
}
```

The tool binds it to the query, as any query argument, and `invokeTool`
passes it to the method's query object; `tools/index.ts` types the
parameter as the union of its values, and each vendor key on its
`JSONSchemaProperty` when a tool holds one. `inputSchemaDigest` changes
only for the tools whose arguments hold a reference, a search or a sort.

A filtered list's filter (`FilterBy`, D106) is one optional property,
named as the argument is: a closed object with a property per field a
caller may filter by. A field's property is `oneOf` two schemas, a value
of the field's type, for equality, and a closed object of the field's
operators: `eq`, `ne`, `gt`, `gte`, `lt` and `lte` a value, `in` and
`notIn` an array of 1 to 100 values, `contains` a string of at least one
character, and `isNull` a boolean. The two differ in their `type`, so the field's
property has none of its own. For
`filter: FilterBy<PartView, ["id", "name", "kind", "quantity"]>`, with the
property of `kind`, an enum, shown:

```json
"filter": {
  "additionalProperties": false,
  "type": "object",
  "description": "The rows the list keeps: each member is a field (id, name, kind, quantity) holding a value, for equality, or an object of operators, and all of them hold at once.",
  "properties": {
    "kind": {
      "description": "Filters by kind: a value it equals, or its operators (eq, ne, in, notIn).",
      "oneOf": [
        {"type": "string", "enum": ["bolt", "nut", "washer"]},
        {
          "additionalProperties": false,
          "type": "object",
          "properties": {
            "eq": {"type": "string", "description": "The field equals the value.", "enum": ["bolt", "nut", "washer"]},
            "in": {
              "type": "array",
              "description": "The field is one of the values, at most 100.",
              "minItems": 1,
              "maxItems": 100,
              "items": {"type": "string", "enum": ["bolt", "nut", "washer"]}
            },
            "ne": {
              "type": "string",
              "description": "The field is not the value: every item eq leaves out, one whose field is null among them.",
              "enum": ["bolt", "nut", "washer"]
            },
            "notIn": {
              "type": "array",
              "description": "The field is none of the values, at most 100: every item in leaves out, one whose field is null among them.",
              "minItems": 1,
              "maxItems": 100,
              "items": {"type": "string", "enum": ["bolt", "nut", "washer"]}
            }
          }
        }
      ]
    }
  }
}
```

The tool's description names the fields after the page's sentence, and
asks a paged tool for the same filter with each cursor, since a cursor
holds no filter:

```
Filters: `filter` keeps the items its members match, a member per field (id, name, kind, quantity), each a value or an object of operators; pass the same `filter` with each `cursor`.
```

`tools/mcp-binding.json` binds the filter as a query argument,
`{"toolParameter": "filter", "required": false, "kind": "query", "target": "query.filter"}`,
among the sources of the method's query object. `invokeTool` passes the
object there, and the SDK method writes it into the query as the bracket
form, `filter[field]=value` and `filter[field][op]=value`
([Filters](/superschematic/guides/api-routes/#filters)). `tools/index.ts`
types the parameter as the SDK's own filter type, here
`CatalogListPartsFilter`, and leaves a `JSONSchemaProperty`'s `type`
optional when a tool takes a filter. `ir.ToolSchemaProperty` writes no
`type` for a property without one.

`ir.ToolManifest` (in the `ir` module) is the Go type of this document and
`ir.ToolBindingManifest` of `tools/mcp-binding.json`. A test in the SDK
generator decodes both with unknown fields refused and checks that
re-encoding gives the same JSON, so a consumer can decode them without its
own copy of the field list.

### `tools/mcp-audit.json`

```json
{
  "schemaVersion": "1.0",
  "apiId": "fixture-mcp",
  "registryDigestInputs": [
    {
      "apiId": "fixture-mcp", "namespace": "order", "operationId": "OrderGetOrderHandler",
      "method": "GET", "path": "/api/orders/{id}", "handle": "get_order",
      "title": "Get an order", "description": "Returns one order by its identifier.",
      "icon": {"name": "receipt"}, "hidden": false, "hiddenReason": "",
      "invocationPolicy": "auto", "requiresAuth": false, "requiredPermissions": [], "capability": "orders.get",
      "lifecycle": "active", "audience": "shoppers", "guidance": {...},
      "replay": {...}, "inputSchemaDigest": "sha256:...", "bindingStatus": "ready"
    }
  ]
}
```

(Shown compact; the file writes one key per line.) Every operation has a
record. An operation without `@mcp` reads `hidden: true` with an empty
reason, an empty invocation policy and `icon: null`, so a reviewer sees
every route and why it is or is not a tool.

### `tools/index.ts`

The TypeScript definitions, one `<Namespace><Method>Params` interface per
tool, and `invokeTool(sdk, name, params)`, which passes the parameters to
the SDK method. A parameter has the type that method takes:

- an enum, object type or union is the types package's type, at its list
  and map shape: `shades: Shade[][]`, `pickup: Address`,
  `swatchByName: Record<string, Swatch>`;
- a field of the input type whose type is a scalar is the input type's own
  field type, `at: PaintInput['at']`, because the types package picks a
  scalar's TypeScript type (`JSDate` for a `Temporal.DateTime`);
- any other parameter is its JSON Schema type (`string`, `number`,
  `boolean`, a list or map of them).

The file imports the types it names from the types package, as the SDK's
namespaces do.

A parameter key is the argument's name in camelCase, while the types
package keeps a field's own name, so `invokeTool` builds each SDK call
from the parameters, in the order the method declares its arguments:

- the path parameters, one argument each (a scoped namespace takes its
  scope in the factory);
- the input type as an object of its fields under their own names:
  `created_by: params.createdBy`;
- or, without an input type, the body arguments as one object in the
  first body position, which the SDK method accepts in place of its
  positional body arguments;
- the query parameters as one object, in the next position;
- `undefined` for each remaining position the method requires, as in
  `tagNote(params.id, { label, weight, comment }, undefined)`, and, for an
  encrypted operation, `{ publicEncryptionKey }` in the options position
  the method declares.

`tools/mcp-binding.json` lists the same positions. A tool whose
`bindingStatus` is `unsupported_multipart` uploads a file, which tool
parameters cannot carry; `invokeTool` throws for it without sending a
request, and the other documents list it as they list any tool.

The SDK package's `tsconfig.json` includes `tools/`, so its build
(`bun run build`) type-checks `tools/index.ts`.

### The replay contract

When the SDK generators build a tool whose `@docs` declares replay
pointers, they resolve each pointer against the tool's `parameters`. Every
segment must name a required argument, every segment but the last an
object with properties; an idempotency key must be a string and an
expected revision a number. Otherwise the build fails:

```
operation OrderOpenReturnHandler replay contract: idempotency pointer "/pickup/postalCode": segment "postalCode" is optional
```

## An API's MCP endpoint

A TypeScript API serves its visible tools over MCP when its config turns
on `outputs.api.mcp` (D81), and so do a Rust API
([A Rust API's endpoint](#a-rust-apis-endpoint)) and a Go one (#660,
below):

```ts
outputs: {
  types: { [TargetLanguage.TypeScript]: { enabled: true } },
  api: { enabled: true, language: "TYPESCRIPT", mcp: true }
}
```

The API package then has `mcp.ts`, the tool table, and `buildRouter`
serves it at `POST /api/mcp`. The table is built from the tool documents
above, whether or not the config enables an SDK: one tool per operation
whose `@mcp` is visible.

| `tools/list` member | From |
| --- | --- |
| `name` | the `@mcp` handle |
| `title`, `description` | the `@docs` title and description |
| `inputSchema` | the tool's `parameters` in `tools/schema.json` |
| `annotations` | the tool's resolved record in `tools/schema.json` (D123): `readOnlyHint`, `destructiveHint` and `idempotentHint`, as [above](#what-the-api-generator-checks) |
| `_meta` | the declared `_meta`, the guidance under `superschematic/operation-guidance`, the invocation policy under its key, plus schema-derived `superschematic/limits` (`rateLimitPerMinute`, `rateLimitKey`, `timeoutSeconds`, `maxBodyBytes`, `taskTtlSeconds`, `taskPollIntervalMs`) and `superschematic/boundaries` (`autonomyClass`, `autonomyMode`, `confirmationRequired`, `requireOwnership`, `requiredPermissions`) when declared |

A hidden or unclassified operation is no tool: it is not listed, and a
call of it is the invalid-params error of a tool the API does not have.
Nor is a `@requireService` operation, as in the documents. A tool whose
operation uploads a file (`unsupported_multipart`), or whose payload is
encrypted, is left out too, since a call's arguments cannot carry a file
and only the SDK seals a payload; `mcp.ts` names each one it leaves out,
and the load warns of each, whether or not `mcp` is on, so `check` and
`build` say so:

```
warning: LineItems.importStatement: the visible @mcp tool import_statement uploads a file (ImportStatementInput.statement), which tool arguments cannot carry, so an API's MCP endpoint leaves it out of tools/list and invokeTool refuses it; declare @mcp({ hidden: true, reason }) to leave it out on purpose
```

A build that routes an operation at `/api/mcp` with `mcp` on is refused,
naming the operation.

A TypeScript API with `outputs.api.standalone` also writes the table as a
document, `mcp-manifest.json`, with each tool's route, confirmation,
replay contract and schemas, for a gateway that lists and runs the tools
without running the API's code
([Standalone bundle and MCP manifest](/superschematic/reference/standalone-bundle/#mcp-manifestjson)).

The endpoint speaks MCP's streamable HTTP transport, statelessly
(`runtime/http/typescript/src/mcp.ts`, copied from the engine's endpoint,
which went with the engine, D103, #587): on the 2025 revisions `initialize`, `ping`, `tools/list` and
`tools/call`, alone or in a batch, each request answered as one `message`
event of a `text/event-stream` body and a notification with 202; on
2026-07-28, `server/discover`, `ping`, `tools/list` and `tools/call`, each
answered as one JSON body, and, when the endpoint has a task set or an
event set, the methods of [MCP Tasks](#mcp-tasks-iomodelcontextprotocoltasks-sep-2663)
and [MCP Events](#mcp-events-iomodelcontextprotocolevents-sep-3415)
(`events/stream` answers a `text/event-stream`); `GET` and `DELETE` answer 405. The runtime's
tests replay the MCP corpus the engine recorded
(`runtime/engine/testdata/http/mcp.json`) through it.

The endpoint authenticates as the API's other routes do: the identity
service of the user model, or the router's `authenticate`, from a
`Bearer` session or a cookie. It needs a caller when a route of the API
does, so without a session it answers 401 with the problem document; an
API whose routes are all public serves it to anyone. An API that is its
own OAuth authorization server (`@userSessions({ oauth })`, TypeScript,
[#695](https://github.com/parable-work/superschematic/issues/695)) also
takes an OAuth access token, and its 401 carries `WWW-Authenticate:
Bearer resource_metadata="..."`, so Claude's connectors sign in from the
endpoint's URL alone
([OAuth](/superschematic/guides/users-and-sessions/#oauth-connecting-claude-and-other-clients)). Each caller's list
holds the tools whose routes it may call: a tool whose operation needs a
permission the caller lacks is not listed, and a call of it is the
invalid-params error. Each call goes through its route's authenticator,
so a tool runs as the principal a request to the route would: a user, a
party holding a grant, or an agent run with its token, acting for the
user whose request it serves
(D156, [Who calls](/superschematic/guides/api-routes/#who-calls)).
An agent run's token reaches only its run's rows, so no tool widens its
scope ([The run's token](/superschematic/guides/agent-runs/#the-runs-token)).

`tools/call` runs in process through the router, as a request to the
route of the tool's operation that carries the endpoint request's
headers (its `Authorization`, cookie, `Service-Authorization` and
forwarded addresses) and its request id. Each argument goes where the
route reads it: a path argument into the path, a query argument into the
query string (a list as repeated keys), a filter (`FilterBy`, D106) into
the query string as the bracket form, and an input type's fields or the
body arguments into the JSON body, as `tools/mcp-binding.json` binds them.
A call that gives no body argument sends `{}` when the route requires a
body and none of its members is required, as Tree's `subtree` does (#1360).
A filter's member that holds a value is `filter[field]=value`, and one
that holds an object of operators is `filter[field][op]=value` for each,
an `in`'s list joined by commas.
So the route's rate limit, body limit, permission check, validation and
timeout apply to the call as to a request:

- a result is the envelope's `data`, as text and, for an object, as
  `structuredContent`; a body that is not JSON, which a
  `@manualRouteRegistration` handler may answer, is its text, or an
  embedded resource for one that is not text;
- a refusal is a tool error (`isError`) whose `structuredContent` is the
  problem document the route answered, its `requestId` the endpoint
  request's;
- an argument the tool does not take is a tool error with a 400 problem,
  `get_order takes id, not "extra"`, and a tool the API does not offer
  the caller is the JSON-RPC error `-32602`,
  `fixture-mcp has no tool "delete_order"`;
- a filter that has no bracket form is a tool error with a 400 problem
  that names the member, and the route is not called: a filter that is
  no object, a member that is null or a list
  (`list_parts: filter.kind is a value, for equality, or an object of operators`,
  for a tool whose handle is `list_parts`), and an operand that is null,
  an object, or a list for any operator but `in`. So is a filter the
  route would read as another one, as the SDKs refuse it before a
  request: an `in` of more than 100 values, an `in`'s value that is blank
  or holds a comma or a space at either end, and a `contains` of no text.
  A field or an operator the operation does not take goes to the route as
  it is, whose 400 at `filter[field]` is the tool error.
- an unexpected error, one that is no refusal the endpoint means to send
  (a store's failed `INSERT`, say), is the JSON-RPC error `-32603`,
  `Internal error`, for any method. Nothing of the error reaches the
  client. The endpoint logs it once, at error level, before it answers,
  in TypeScript, Go and Rust, through the server's logger, as a route logs
  the error behind a 500: the line holds the request id, `mcpMethod`,
  `tool` for `tools/call`, and the error, with its cause chain and a
  database error's SQLSTATE where the runtime reads them (#1170).

A tool whose `@mcp` says `invocationPolicy: "ask"` reads
`"invocationPolicy": "ask"` in its `_meta`, and the endpoint runs it
only once the person confirms the call (below).

`initialize` names the server after the API, at the version its OpenAPI
document states (`openAPIVersion`, `1.0.0` unless set). The router's
`mcp` option sets the rest:

| `RouterOptions.mcp` | What it sets |
| --- | --- |
| `serverInfo` | the `{ name, version }` `initialize` reports |
| `instructions` | the instructions `initialize` gives the client; the config's `outputs.api.mcpInstructions` unless set |
| `rateLimitPerMinute`, `timeoutSeconds` | the endpoint's own rate limit and timeout; each call keeps its route's |
| `confirmationKey` | the key the endpoint signs its confirmations with: required when a tool asks, at least 32 bytes, the same on every replica; the generated entrypoint passes the secret `outputs.api.mcpConfirmationKey` names |
| `confirmationTtlSeconds` | how long a confirmation is good for, 600 unless set |
| `confirmationStore` | where a confirmation is claimed so it redeems once: an `McpConfirmationStore`, in process memory unless given |
| `callGate` | a check of every call before its route runs, after the person's confirmation: the problem the call answers instead, or none to run it. `createAgents`'s `mcpGate` holds an agent run's calls to its autonomy policy, answering `428 approval_required` until the call's approval is approved (D158, [Autonomy](/superschematic/guides/agent-runs/#autonomy)) |
| `tools` | tools served beside the routes': the generated server passes the calendar's and search's for a database that declares them |
| `challenge` | the `WWW-Authenticate` value of the endpoint's 401, for an API that is its own OAuth authorization server |
| `tasks`, `events` | the [MCP Tasks](#mcp-tasks-iomodelcontextprotocoltasks-sep-2663) and [MCP Events](#mcp-events-iomodelcontextprotocolevents-sep-3415) backends, which a generated server passes when the API's database declares their tables |

### Confirming a tool that asks

A tool whose policy is `"ask"` runs only once the person confirms the
call; until then a call runs nothing. Which path a client gets depends on
the revision it speaks and what it says it can do:

| Client | What the first call answers | What runs the call |
| --- | --- | --- |
| 2026-07-28, its envelope's `clientCapabilities` elicit forms (`elicitation: {}` or `elicitation: { form: {} }`) | `resultType: "input_required"`, with one input request, `confirm`, an `elicitation/create` whose `message` is the call's summary and whose `requestedSchema` asks for nothing, and a `requestState` | the client's retry of the call with `inputResponses.confirm` `{ action: "accept" }` and the `requestState` echoed |
| any other: a 2025 revision, or 2026-07-28 without form elicitation | a tool error, `428 confirmation_required`, whose `details` hold `summary`, `confirmationToken` and `expiresAt` | the same call with `confirmationToken` added to its arguments |

Only a call that would run is confirmed. Before the endpoint answers
either, and before it redeems a token or a `requestState`, it checks the
call through the route of the tool's operation, as far as the
implementation: the arguments, decoded and validated as the route decodes
them, and the route's body limit, service clause, authentication and
permission check. A call they refuse answers the route's problem at once,
as a tool error, and no one is asked: an argument the tool does not take
is `400 bad_request`, `update_order takes id, revision, note, not "input"`,
a value the route refuses is its 400, a body over the route's limit its
413, and a caller the route refuses its 401 or 403. A confirmation sent
with such a call, as a token or as a `requestState` with any answer, is
not used up, so it still runs the call it was given for. In TypeScript a
generated `@tableOperation` update, delete, restore or merge checks more before it
asks, writing nothing (#675): a row the caller cannot reach or that does
not exist, a required field set to null, a merge of a row into itself,
and a state change its Workflow does not allow.

What the check cannot see runs once the call is confirmed. A clean
refusal there, a 4xx or a 503, gives the confirmation back, so the same
confirmation runs the call when it is sent again; a 500, which may have
written, keeps it used, as a person's decline does (#675). What the check
cannot see: the route's rate limit, which counts the
calls that run, so a call asked about, confirmed and run takes one token;
the implementation's own checks, such as whether the caller owns the row
(`@requireOwnership` only needs a caller), whether it exists, or whether
its revision still matches; a `@manualRouteRegistration` handler's reading
of the request; and anything that changes in between, such as a session
signed out. A tool the caller's permissions do not cover is not in its
list, and a call of it is the invalid-params error before anything else,
as above.

The official SDK's client answers an `input_required` result itself: it
asks the person through its elicitation handler and retries. A client
that declined (`decline`) or dismissed (`cancel`) the request gets a tool
error, `403 confirmation_declined`, and nothing runs. The two-step token is
for a client that cannot ask the person: its model reads the summary,
shows the person the call, and calls again with the token once they
confirm, and a client that applies the `ask` in `_meta` asks the person
before that second call too.

A 2025 client gets the token even when it declared elicitation at
`initialize`. A 2025 server asks a client mid-call by sending it a
request on the call's event stream, and the client posts its answer as a
new request. The endpoint is stateless: it keeps no
session, so it neither remembers the capabilities `initialize` declared
nor finds the call that waits for an answer, which may be on another
replica or Worker isolate. 2026-07-28 carries the request and the answer
in the call itself, so the endpoint asks there.

`tools/list` lists the `confirmationToken` argument in the input schema of
each tool that asks, optional, so a client that checks arguments sends it.
A tool that asks may not take an argument of that name; the build refuses
one.

The summary is the tool's title and handle and its arguments as JSON with
sorted keys: `Update an order (update_order) with {"id":"…","note":null,"revision":2}`.
Arguments past 2,000 characters are counted, not shown. A
confirmation, the `requestState` and the token alike, is
`v1.<mode>.<expires>.<nonce>.<binding>.<mac>`:

- it binds the API, the tool, the caller (the principal's subject and the
  calling service the auth gate established) and the exact arguments, as
  canonical JSON, so it confirms no other call;
- it expires, ten minutes after it was minted unless
  `confirmationTtlSeconds` says;
- it is claimed once, by its nonce, in the `confirmationStore`;
- it is an HMAC-SHA-256 under the confirmation key, so no one without the
  key makes one or changes one;
- one path's confirmation does not redeem on the other, so a
  `requestState` sent as a token runs nothing the person was not asked
  about.

A confirmation that does not redeem asks again, saying why: `invalid`,
`expired`, `mismatch` (another call, caller or path) or `used`, in the
token's `details.refused` and at the start of its `detail`, or at the
start of the next elicitation's message.

The key is an `@envVars` `Secret<string>` the API's config names, by the
type that declares the field and the field's name, as a stack names the
secret and `outputs.sql.encryption.key` names a database's:

```ts
// schema.config.ts of finances-api
api: { enabled: true, language: "TYPESCRIPT", mcp: true, mcpConfirmationKey: "McpKeys.MCP_CONFIRMATION_KEY" }

// finances-api.schema.ts, or a General service whose class the API's extends
@envVars
export abstract class McpKeys {
  MCP_CONFIRMATION_KEY: Secret<string>;
}
```

The API's `@envVars` class holds the field, its own or one it extends, so
the stack binds the one secret to every deployable of the API and each
server's generated entrypoint builds the router with it:
`buildRouter(implementations, { mcp: { confirmationKey: config.MCP_CONFIRMATION_KEY } })`.
Set it per environment to a random value of at least 32 bytes, with
`stack secrets set`; every replica reads the same value, so a token one
replica minted redeems on another. The build refuses an API whose
endpoint serves a tool that asks and whose config names no key, or whose
`@envVars` lacks the field, saying where the class goes; `mcpConfirmationKey`
without `mcp` fails the config.

The claim that makes a confirmation single-use is kept in process by
default, so with several replicas a token redeems once on each until it
expires. A deployment that needs it once across them passes a
`confirmationStore` its replicas share, whose `claim(id, ttlMs, now)` sets
the id unless it is set (Redis's `SET NX PX`, say).
`memoryStoreConfirmationStore(store, service)` is one over a
[memory store](/superschematic/guides/memory-stores/), under the reserved
`mcp-confirmation` declaration; it refuses a confirmation while the store
is unreachable rather than let it redeem twice (#668). A generated
TypeScript, Go or Rust server whose API has a tool that asks passes one
itself when the API uses a memory store: its rate limits' store, else its
first. On Workers it passes one while that store is available, and
`cloudflare.memorystore` can serve the store from a Durable Object
(#652).

The APIs of one server share its paths, so a server serves one API with
`mcp` on, and the stack's build refuses a second:
`stack shop-stack: server Web serves shop-api and shop-admin, which both turn on outputs.api.mcp, and one server answers POST /api/mcp for one API; serve them from two servers, or turn mcp off in one (D81)`.

A Go API serves the same endpoint (#660). The API package's `mcp.go`
holds the tool table, each tool with its route's method and path, and
`RegisterRoutes` mounts the HTTP runtime's `mcp` endpoint at
`POST /api/mcp`, its options in `Config.MCP`: `ConfirmationKey`, which a
stack's server reads from the API's config; `CallGate`, the dispatcher's
`MCPCallGate` when `Deps` holds one; and `Tools`, the calendar's and
search's tools when the database has them. A call is a request to the
tool's route through the router `RegisterRoutes` was given, as the
caller the endpoint's request authenticated; `tools/list` offers a tool
whose route's permission check and service clause let the caller
through; and a tool that asks is checked through its route's steps and
decoding, stopped before the implementation, before anyone is asked
(D98), the route of a `@manualRouteRegistration` operation and of the
user model's through its middleware alone (#660). `Config.MCP` also takes
`RateLimitPerMinute`, `Timeout` and `Challenge`, the `WWW-Authenticate`
of the endpoint's 401 for an API that is its own OAuth server. The Go
endpoint is held to the engine's recorded exchanges and to the TypeScript
runtime's confirmation tokens, as the Rust one is.

### A key for a call that runs once

A tool call has no headers, so the tool of an
[`@idempotent`](/superschematic/guides/api-routes/#a-call-that-runs-once)
operation takes the key of the call as an argument, `idempotencyKey`
(D140). `tools/list` adds it to the tool's input schema, a string of 1 to
255 characters, required when the operation says `required: true`. A
`tools/call` that sends it runs the route with the argument as its
`Idempotency-Key` header, as the caller the endpoint authenticated:

- a repeat of the call with the same key and the same arguments runs
  nothing and has the first call's result;
- the key with other arguments is the tool error `422
  idempotency_key_reused`, and a repeat while the first call runs `409
  idempotency_in_flight`;
- a key that is no key is `400 idempotency_key_invalid`, and a call with
  none to an operation that requires one `400 idempotency_key_required`.

An `Idempotency-Key` header on the endpoint's own request is not a
call's, and does not reach the route. An operation with an argument of
its own named `idempotencyKey` keeps it as its argument: its tool then
carries no key. The TypeScript, Go and Rust endpoints serve it, and
`tools/schema.json` lists it in the tool's `parameters`, required when the
operation requires a key; `invokeTool` passes it as the SDK method's
`idempotencyKey` option (#594). An operation's `@docs` does not get
`replayMode: "idempotent"` from the decorator.

A tool that asks checks the key before anyone is asked: a repeat of a
call that ran answers the first result at once, with no confirmation, and
a key reused with other arguments (422), one in flight (409), or one
missing or invalid (400) is refused before the person is asked.

### A Rust API's endpoint

A Rust API with `mcp` on serves the same endpoint (D116): the same tool
table, built from the same tool documents, the same transport, held to the
engine's recorded exchanges, and the same confirmation of a tool that
asks, checked through the tool's route first.

```ts
outputs: {
  types: { [TargetLanguage.Rust]: { enabled: true } },
  api: { enabled: true, language: "RUST", mcp: true, mcpConfirmationKey: "McpKeys.MCP_CONFIRMATION_KEY" }
}
```

The API crate then has `src/router/mcp.rs`, which holds the tool table,
each tool naming its operation as `operations::ALL` does
(`order.getOrder`), and `build_router_with` serves it at `POST /api/mcp`.
A `tools/call` is a request to the route of the tool's operation,
answered by the router's own routes through the runtime's `handle`, with
the endpoint request's headers, its request id and what its host put in
its extensions, so the route's authenticator establishes the caller again
and its permission check, service clause, row rule and validation are the
route's. The generated `Api::handle`, which answers a request with no
transport under it, routes `POST /api/mcp` as it routes every operation.

When a tool asks, the module also holds a check of every route: the
route's controls but its rate limit, then its decoding, and no
implementation. They are mounted on a router of their own that no client
reaches, and a call of a tool that asks goes through it before anyone is
asked.

`RouterOptions.mcp` is the runtime's `mcp::EndpointOptions`:

| `RouterOptions.mcp` | What it sets |
| --- | --- |
| `server_info` | the name and version `initialize` reports |
| `instructions` | the instructions `initialize` gives the client; the config's `outputs.api.mcpInstructions` unless set |
| `rate_limit_per_minute`, `timeout_seconds` | the endpoint's own rate limit and timeout; each call keeps its route's |
| `confirmation_key` | the key the endpoint signs its confirmations with: required when a tool asks, at least 32 bytes, the same on every instance |
| `confirmation_ttl_seconds` | how long a confirmation is good for, 600 unless set |
| `confirmation_store` | where a confirmation is claimed so it redeems once: an `mcp::ConfirmationStore`, in the process's memory unless given |
| `call_gate`, `tools`, `challenge` | as `callGate`, `tools` and `challenge` above |
| `tasks`, `events`, `task_runner` | the MCP Tasks and MCP Events backends, and the runner that calls a task's route ([below](#who-runs-a-task)) |

`build_router_with` panics when a tool asks and `confirmation_key` is
absent or short, as it panics without a webhook verifier, so
`build_router`, which takes no options, serves only an API none of whose
tools asks. A stack's generated `main.rs` builds the router with the
secret `outputs.api.mcpConfirmationKey` names:

```rust
let orders_router_options = orders_api::RouterOptions {
    mcp: EndpointOptions::default()
        .with_confirmation_key(orders_config.mcp_confirmation_key.as_str()),
    ..orders_api::RouterOptions::default()
};
```

One process keeps its claims in memory. A server of several instances
passes a `confirmation_store` they share, as a TypeScript deployment
does. The generated server passes one over a memory store when the API
uses one, as [above](#confirming-a-tool-that-asks): its rate limits' store,
else its first.

Where a Rust endpoint differs from a TypeScript one:

- A tool of a `@manualRouteRegistration` operation answers
  `501 not_implemented` on a router that does not mount the manual routes
  (`build_router_with` and `Api::handle`); `build_router_with_manual_routes`
  serves it.
- With no transport under the router (`Api::handle`), the endpoint's own
  `rate_limit_per_minute` and `timeout_seconds`, like each route's
  `@rateLimit`, `@bodyLimit` and `@timeout`, are the host's to hold.
- A Rust app's program builds its API's router itself. Its entrypoint
  hands it the key in its parts, `mcp_confirmation_key`, `Some` of the
  secret `outputs.api.mcpConfirmationKey` names, for the program to pass to
  `with_confirmation_key`. It hands it no confirmation store. The stack's
  build refuses an app whose API serves a tool that asks and whose config
  names no key, as it refuses a server.

## Rules an extension adds

The core checks shapes. Which schemas must classify their operations,
which icon names exist, and whether a visible tool needs the `@docs`
guidance keys are a distribution's rules. It registers them with
`Registry.RegisterCheck`: a `CheckSpec` whose `Verify` walks the
operations and reports what breaks the rule. A check runs on every loaded
schema of its kinds, core kinds included, in every authoring form.

How the tool documents spell their vendor keys, and what an icon set adds
to an icon, is a tool hook: `Registry.RegisterToolHook` with a `ToolHook`
whose `Edit` receives the API schema and a `ToolSet`. The set holds the
keys (`ToolKeys`) and one `Tool` per operation: its namespace, the
schema's operation, and the resolved `mcp` record, which the hook may edit
or replace. Hooks run in registration order, after the api generator
resolves the records and before it checks them for collisions, and every
SDK language reads what they leave.

| `ToolKeys` field | Default | Written as |
| --- | --- | --- |
| `Scalar` | `x-superschematic-scalar` | the key of a property's scalar name; empty leaves it out |
| `Reference` | `x-superschematic-reference` | the key of a property's resolved reference (D61), after the scalar key in the digest input; empty leaves it out |
| `Search` | `x-superschematic-search` | the key, `true`, of the search argument's property (D62), after the reference key in the digest input; empty leaves it out |
| `Sort` | `x-superschematic-sort` | the key, `true`, of a sorted page's sort argument's property (D60, amended), after the search key in the digest input; empty leaves it out, and the property keeps its `enum` |
| `Guidance` | `superschematic/operation-guidance` | the `_meta` key of a visible tool's guidance; empty leaves it out |
| `Parameters` | none | key/value pairs at the root of every argument schema: first in the digest input, after `additionalProperties` in the documents, and as literal types in `tools/index.ts` |
| `DigestInternalTypes` | `false` | `true` makes the digest input write each `Generic.JSON` property's type as the internal `"type": "any"`, in the place of the property's own keys, where the core writes the type list the documents carry; the documents are the same either way. A distribution sets it when it stores digests that a compiler wrote by that rule, so the digests of its unchanged tools stay the same |
| `ModelInputSchemaBudget` | `0` | naming's `model_input_schema_budget`: above 0, each visible tool's [model-facing schema](#the-model-facing-schema) |
| `AnyJSONAlwaysNull` | `false` | naming's `tool_any_json_null = "always"`: each `Generic.JSON` argument property lists `"null"` among its types, nullable or not, in `parameters` and the model-facing schema; the digest hashes that list unless `DigestInternalTypes` is set |

A `Parameters` key may not be empty, repeat, or reuse `type`,
`additionalProperties`, `properties`, `required`, the scalar key, the
reference key, the search key or the sort key, and no two of the scalar,
reference, search and sort keys may be the same. None of those four may
be a JSON Schema keyword that a property is written with or that JSON
Schema reads on one: `type`, `description`, `format`, `pattern`, `enum`,
`minLength`, `maxLength`, `minimum`, `maximum`, `minItems`, `maxItems`,
`items`, `properties`, `required`, `oneOf`, `additionalProperties`,
`$ref`, `allOf`, `anyOf`, `nullable`, `default`, `const`, `title`,
`examples`, `deprecated`, `readOnly`, `writeOnly`, `$id`, `$schema`,
`not`, `if`, `then` or `else`. A hook
that adds or removes tools fails the build, as does a hook error, which
names the hook. The `ir` wire types spell the default keys: a
distribution that renames them decodes its documents with its own
types.

A tool hook's `Entry` adds keys to each tool's entries that the core does
not write. Each SDK generator calls it once per tool, in registration
order and after every hook's `Edit`, with a `ToolEntry`: the tool's name,
operation id and namespace, the schema's operation, the `mcp` record the
documents write, the tool's description and its argument schema as the
documents write it under `parameters`. It returns `ToolEntryKeys`:

| `ToolEntryKeys` field | Written |
| --- | --- |
| `Tool` | in the tool's entry of `tools/schema.json`, after `parameters` and before `returns` |
| `MCP` | in the tool's `mcp` record of `tools/schema.json`, after the core's keys |
| `Audit` | in the tool's entry of `tools/mcp-audit.json`, after `bindingStatus` |

Each list is written in order, after the lists of the hooks registered
before. A key may not be empty, be added twice in its place, or be one the
core writes there (`apigen.CoreToolEntryKeys`): in a tool's entry, `name`,
`operationId`, `title`, `mcp`, `capability`, `lifecycle`, `visibility`,
`audience`, `guidance`, `replay`, `description`, `namespace`, `methodName`,
`httpMethod`, `httpPath`, `requiresAuth`, `requiredPermissions`,
`isScoped`, `bindingStatus`, `inputSchemaDigest`, `parameters`,
`modelInputSchema`, `modelInputSchemaFull` and `returns`; in an `mcp`
record, the keys of `@mcp` (`handle`, `hidden`,
`hiddenReason`, `additive`, `_meta`, `name`, `description`, `icon`,
`annotations`) and the invocation policy's key; in an audit entry, `apiId`,
`namespace`, `operationId`, `method`, `path`, `handle`, `title`,
`description`, `icon`, `hidden`, `hiddenReason`, `requiresAuth`,
`requiredPermissions`, `capability`, `lifecycle`, `audience`, `guidance`,
`replay`, `inputSchemaDigest`, `bindingStatus` and the invocation policy's
key. A value must encode as JSON, and a tool without an `@mcp` record
takes no `MCP` keys. Each refusal fails the build and names the hook and
the tool. `tools/mcp-binding.json`, the provider tool lists and
`tools/index.ts` are not changed, and an `Entry` that adds nothing leaves
every document byte for byte as the core writes it. `ir.ToolManifest`
reads an `mcp` record strictly, its own keys and one invocation policy
key, so a distribution that adds `MCP` keys decodes `tools/schema.json`
with its own types.

A model-facing form of a tool's argument schema, such as one that writes
each shape used twice once under `$defs` and abbreviates large shapes to
fit a size budget, is an `Entry` key: the budget and the description it
is measured with are a distribution's rules, and the core's MCP endpoint
lists each tool with its argument schema as it is.

A distribution's own invocation policy is
`Registry.RegisterToolInvocationPolicy` with a `ToolInvocationPolicy`:

| Field | Core default | Rule |
| --- | --- | --- |
| `Extension` | | the registering extension; required |
| `Key` | `invocationPolicy` | a letter, then letters, digits or underscores; not a key `@mcp` already uses (`handle`, `hidden`, `hiddenReason`, `reason`, `additive`, `_meta`, `name`, `description`, `icon`, `annotations`), nor `hiddenBy`, which the engine's hidden record uses |
| `Values` | `auto`, `ask` | at least one; lowercase letters, digits, `_` and `-`, starting with a letter; each once; in the order `tools/index.ts` lists them |
| `Default` | `auto` | one of `Values` |
| `Confirm` | `ask` | the values whose tools an API's MCP endpoint runs only once the person confirms the call, each one of `Values`, once; empty confirms every value but `Default` |

A registry holds one policy: a second registration fails assembly and
names both extensions. With it registered, `@mcp` and the data forms take
its key and not the core's, a visible tool without the key gets its
default, the IR and every tool document write its key where the core
writes `invocationPolicy`, and an API's MCP endpoint confirms the tools
whose value `Confirm` lists. A policy that lists none confirms every value
but its default, the exception an author opts into, so a distribution
whose policy predates `Confirm` asks before more calls rather than fewer;
one whose values mean otherwise lists them. The position of every line is
the same, so a distribution that already writes a policy under its own
key keeps its bytes. A tool hook may change a tool's value to another
value of the policy.

The TypeScript loader type-checks schema files, so the key must
type-check too. `@superschematic/api` exports `MCPToolOptions`, the
options of a visible tool's `@mcp` besides its handle and `_meta`, for
module augmentation from the extension's authoring package:

```ts
import "@superschematic/api";

declare module "@superschematic/api" {
  interface MCPToolOptions {
    readonly confirm?: "never" | "always";
  }
}
```

A schema whose program does not include the augmentation fails the load
with `'confirm' does not exist in type 'MCPConfig'`. The core key stays in
the type: under an extension's policy it type-checks and fails the load
as an unknown key.

`examples/acme-schematic/ext/mcp.go` does all three: it requires `@mcp` on
every operation of acme's shop API; its hook writes `x-acme-scalar`,
`acme/operation-guidance` and `x-acme-arguments: 1` and gives every tool
icon acme's family and style; and it registers `confirm`, `"never"` or
`"always"`, `"never"` by default, `"always"` confirmed, with the
augmentation in `packages/schema/src/mcp.ts`.

## MCP Tasks (`io.modelcontextprotocol/tasks`, SEP-2663)

A long-running tool can run as a durable task, with the `task` option of
`@mcp` (#1028):

```ts
import { HttpMethod, docs, mcp, rest } from "@superschematic/api";

export class ReportOperations {
  @docs({
    title: "Generate report",
    description: "Compiles a large analytics export in the background.",
    capability: "reports.generate",
    lifecycle: "active",
    visibility: "public"
  })
  @mcp({
    handle: "generate_report",
    task: {
      mode: "required", // or "optional" (default)
      pollIntervalMs: 2000,
      ttlSeconds: 86400,
      cancellable: true
    }
  })
  @rest(HttpMethod.POST, "reports/generate")
  generateReport(input: GenerateReportInput): ReportSummary {
    throw new Error("schema declaration only");
  }
}
```

| `task` member | What it sets |
| --- | --- |
| `mode` | `"optional"`, the default: a client that advertises the tasks extension gets a task, and any other client's call runs synchronously. `"required"`: a client that does not advertise it is refused |
| `pollIntervalMs` | the polling interval the task's results suggest, 2000 unless set |
| `ttlSeconds` | how long the task is kept after it is created, 86400 (24 hours) unless set |
| `cancellable` | whether `tasks/cancel` cancels it, `true` unless set |

A declared `ttlSeconds` and `pollIntervalMs` also reach the tool's `_meta`
under `superschematic/limits`, as `taskTtlSeconds` and `taskPollIntervalMs`
([An API's MCP endpoint](#an-apis-mcp-endpoint)).

### Protocol behavior

- `server/discover` advertises `capabilities.extensions["io.modelcontextprotocol/tasks"] = {}` whenever a `TaskSet` is wired on the MCP endpoint (`options.mcp.tasks` in TypeScript, `Config.MCP.Tasks` in Go, `RouterOptions.mcp.tasks` in Rust).
- When a `2026-07-28` client advertises `io.modelcontextprotocol/tasks`, `tools/call` runs pre-flight route checks first, creates a task, and returns `resultType: "task"` with `taskId`, `status: "working"`, `pollIntervalMs`, and `ttlMs`.
- When `mode: "required"` and the client does not advertise `io.modelcontextprotocol/tasks`, the endpoint refuses the call with a tool error (`code: "task_extension_required"`). When `mode: "optional"`, the tool runs synchronously as usual.
- Clients poll via `tasks/get`, answer mid-flight `input_required` prompts via `tasks/update`, and cooperatively cancel via `tasks/cancel`. All task methods enforce caller isolation and TTL expiration.

### Database backing (required)

Durable MCP tasks require two database classes in the API's database schema
using `@mcpTasks` from `@superschematic/db`:

```ts
import { mcpTasks, queue } from "@superschematic/db";

@mcpTasks("tasks")
export class McpTask {}

@queue()
@mcpTasks("work")
export class McpTaskWork {}
```

The loader expands `McpTask` (task state, caller binding, idempotency key,
status message, `input_requests`, terminal result/error, and TTL expiry) and
`McpTaskWork` (transactional work queue), so `sqlgen`, `ormgen` and the
workers persist and resume tasks across restarts and replicas. A generated TypeScript, Go or Rust server builds
its task set over them, on Postgres or SQLite (#1125). A task survives a
restart, and every replica sees it. A repeat of a `tools/call` with the same
`idempotencyKey` answers the same task.

### Who runs a task

In TypeScript, a server whose database declares both classes, and whose
endpoint serves a task tool, builds the runtime's `SqlMcpTaskStore` over
them (`mcpTaskStore` in the API package's `mcp.ts`). `tools/call` writes the
task and its first work message in one transaction. Declare a `@worker` of
the work queue to run the tasks:

```ts
@worker({ queue: McpTaskWork })
export abstract class RunMcpTasks {}
```

Its entrypoint runs each task's tool call through the API's router, as the
task's caller, and records the result, a tool error, a failure, or nothing
for a task cancelled meanwhile. A Workers drain does not run tasks yet: the
stack's build refuses a worker of the work queue that would run in one, and
says to run it in a container.

In a generated Go server, the API package's `MCPTaskStore` builds the task
set, and `main.go` sets it as `Config.MCP.Tasks`. Every replica runs the
work queue's worker in process. The replica that accepts a task-enabled
call runs it through the tool's route as the caller. It writes the result,
the failure, or the progress (`mcp.TaskOf(ctx).Progress`) to the task row,
and stamps the row while the call runs. The worker fails a task whose
replica stopped before its call ended, with code `-32603` and a message that
asks the client to call the tool again. A completed, failed, or cancelled
task reads the same on any replica and after a restart, until its TTL ends.
A call that was cut off is not run again.

In a generated Rust server, the crate's `Wired` builds a `SqlTaskSet` on
Postgres or on the SQLite file, and the server passes it to the endpoint.
The `@queue() @mcpTasks("work")` queue gets a message for each start,
resume and cancel. The server runs that queue in its own process, with
`Wired::run_mcp_tasks`, and stops it when it stops. Each task runs through
the generated runner, `McpRouteTaskRunner`, which the server mounts on the
endpoint. The runner calls the tool's own route with the task's arguments,
as the synchronous `tools/call` does. The route's auth and permission
checks see the task's caller, not the server. The runner records the
result, or the failure, in the task's row; a cancelled or expired task
stops. `Wire::mcp_task_runner` takes the generated runner and may return
another. An API may declare a `@worker` of the work queue instead. That
worker runs the queue through `Wired`, and the server does not. The worker
mounts no endpoint, so its tasks fail unless `Wire::mcp_task_runner`
returns a runner of the implementation's.

### A task runs as its caller

A task never runs with more than its caller could do. `tools/call` records
the caller's principal in the task row's `callerJson`: its subject, the
calling service, and the permissions it was granted, an API key's narrowed
ones among them. The task's call runs with those permissions only. A task
whose row has no `callerJson` fails and runs nothing.

When the API signs its users in with the identity runtime, the call also
loses each permission the user's roles no longer grant, so a role revoked
since takes effect: TypeScript looks the user up, Go reads the user's roles
from the identity store (`IdentityPermissions`), and Rust narrows each task
to the roles the identity store grants the user now
(`IdentityTaskPermissions`). In TypeScript a user since disabled fails the
task, and in Go a user who is gone does. Without the identity runtime the
recorded permissions stand, unless the implementation looks the caller up
itself: in TypeScript it may export `mcpTaskPrincipal(deps)`, which answers
a function from the task's caller to the principal, and in Rust
`Wire::mcp_task_permissions` may return a lookup. Their answer is narrowed
the same way.

### Tasks on a tenant-scoped database

On a tenant-scoped database (`tenancy: { defaultScoped: true }`), the
tasks table and the work queue are tenant-scoped like any other table and
queue, and the TypeScript, Go and Rust task stores name the tenant in every
statement on them. On Postgres each sets `app.tenant_id` for each one, so
row-level security admits it.

- A task is kept in the tenant of the `tools/call` that made it, the
  request's. An `idempotencyKey` is its tenant's: the same caller's same key
  at a second tenant makes a second task.
- `tasks/get`, `tasks/update` and `tasks/cancel` read the caller's tenant
  alone. A task's id at another tenant's host answers `Unknown task`, also
  for a person who is a member of both tenants.
- The task's work message is written in the task's tenant, and the worker
  runs the task there. It establishes the caller in that tenant, with the
  roles the caller holds in it now, and the tool's route reads and writes
  that tenant's rows.
- A task whose tenant is gone, or whose caller is no longer a member of it,
  fails with a reason and runs nothing.
- The prune of expired tasks sweeps every tenant's.
- A call with no tenant is refused (`NoTenantError` in TypeScript,
  `ErrNoTenant` in Go), as a repository refuses a write.

Marking the tasks table `@tenantGlobal()` instead makes it the
deployment's: one table holds every tenant's tasks, with no row-level
security between them. A task is still its caller's alone, and it still
runs in the tenant of its call. But a person who is a member of two tenants
reads, answers and cancels at one host a task they made at the other, and
an `idempotencyKey` they used at one answers that task at the other.

Leave the work queue tenant-scoped. Its message is what carries the tenant
to the worker. With the queue `@tenantGlobal()` the worker has no tenant to
run a task in, and what follows differs by language (#1269):

- With the tasks table tenant-scoped, a TypeScript or Rust server never
  runs the task, which reads `working` until it expires. A Go server runs
  the call on the replica that took it, in the request's tenant, but no
  worker can fail the task if that replica stops.
- With the tasks table `@tenantGlobal()` too, a Go server still runs the
  call in the request's tenant. A TypeScript or Rust worker runs it outside
  any tenant, where a role granted in a tenant is not held: under the
  identity runtime the task fails in TypeScript, and in Rust its result is
  the route's 403.

## MCP Events (`io.modelcontextprotocol/events`, SEP-3415)

APIs can expose typed asynchronous event feeds over MCP in two ways (#1028):

1. **Domain event sets** via `@mcpEvents(Table)` + `@mcpEvent({...})` from
   `@superschematic/api`, projecting database `@event` declarations through a
   typed filter and `@source` view:

```ts
import { auth, mcpEvent, mcpEvents } from "@superschematic/api";

@mcpEvents(Order)
export class OrderEvents {
  @auth()
  @mcpEvent({
    name: "order.updated",
    event: "order.updated",
    description: "Emitted when an order changes status.",
    modes: ["poll", "push", "webhook"], // default: ["poll", "push"]
    retentionSeconds: 86400,
    webhookMaxTtlSeconds: 86400
  })
  orderUpdated(filter?: OrderEventFilter): OrderEventView {
    throw new Error("schema declaration only");
  }
}
```

2. **Subscribable projections** via `@subscribable({ mode: "delta", cursorField: "updatedAt", mcpEvent: { name: "orders.changed" } })` on a GET read operation (`poll` and `push` modes).

An `@mcpEvents(Table)` class generates no REST routes. Every method carries
`@mcpEvent` and neither `@rest` nor `@mcp`; the loader reads such a method
without `@rest` (#1111). Its return type is a `@source(Table)` view, so a raw
row's columns never reach a reader, and an `event` it names is an `@event`
the table declares. Two events of an API may not share a name.

### Database backing and opt-in webhooks

- `@mcpEvents("log")` backs cursor-resumable `events/poll` and `events/stream` backfill in the API's database schema.
- Delivery modes default to `["poll", "push"]`.
- `"webhook"` (Standard Webhooks) is **opt-in**: enabling `"webhook"` requires `@mcpEvents("subscriptions")`, `@queue() @mcpEvents("deliveries")`, and `outputs.sql.encryption` so client webhook signing secrets are encrypted at rest.
- `events/subscribe` checks every `callbackUrl` against the [webhook target policy](#webhook-targets) and clamps `ttlSeconds` to `webhookMaxTtlSeconds`.
- Outbound deliveries are signed per the Standard Webhooks specification (`webhook-id`, `webhook-timestamp`, `webhook-signature: v1,<base64(HMAC-SHA256)>`).

### Runtime endpoints

Wire an `EventSet` (`options.mcp.events` in TypeScript, `Config.MCP.Events` in Go, `RouterOptions.mcp.events` in Rust) to advertise `capabilities.extensions["io.modelcontextprotocol/events"] = { deliveryModes }` in `server/discover` and serve `events/list`, `events/poll`, `events/stream` (SSE), `events/subscribe`, and `events/unsubscribe`.

An event is read only by a caller its operation's route would admit
(#1125). In TypeScript and Go, an event whose operation needs a signed-in
caller, or names permissions, is left out of `events/list` for any other
caller, and `events/poll`, `events/stream` and `events/subscribe` answer it
as an unknown event. The check is the route's: in TypeScript the
implementation's `permissionMatcher` when it exports one. In Rust, an event
whose operation names permissions is hidden the same way from a caller who
lacks them; the endpoint checks them as it checks a tool's, through the
authenticator's `permits`.

### The event log

A generated TypeScript, Go or Rust server whose API's database declares
`@mcpEvents("log")` keeps its events' occurrences there, on Postgres or
SQLite, and wires the event set itself (#1125). Every replica answers the
same cursors. Each event's occurrences are kept for its `retentionSeconds`,
and a poll from a cursor older than the oldest kept occurrence is answered
`truncated: true`. With `@mcpEvents("subscriptions")`, `events/subscribe`
keeps each subscription there with its signing secret sealed by the
database's field keys.

- **TypeScript.** The server builds the runtime's `SqlMcpEventStore`
  (`mcpEventStore` in `mcp.ts`). A stream wakes on the database's change
  notices (Postgres `LISTEN` on `superschematic_changes`, a SQLite file's
  commits in the process), and looks again every 30 seconds. While it waits
  it sends an SSE comment every 5 seconds, so an idle timeout does not close
  it. `events/subscribe` refuses a callback the webhook target policy
  refuses (`loadWebhookPolicy()` unless the server passes `webhookPolicy`).
- **Go.** The API package's `MCPEventStore` builds the event set over
  `@mcpEvents("log")` and `@mcpEvents("subscriptions")`, and `main.go` sets
  it as `Config.MCP.Events`. Each occurrence in the log has the next `seq`,
  which is its cursor, and the log always keeps an event's last occurrence.
  On Postgres, a write to the log sends `NOTIFY superschematic_mcp_events`
  with the `seq` as the payload, and each replica's LISTEN wakes its
  `events/stream` readers. On SQLite, the file's commit hook wakes them.
- **Rust.** The crate's `Wired` builds a `SqlEventSet` with the API's event
  definitions. The app appends an occurrence with `SqlEventSet::publish`.
  `events/stream` waits up to 25 seconds for the next occurrence when none
  is past its cursor. On Postgres, a publish sends a notice on
  `superschematic_changes`, so the streams of every replica wake. On SQLite,
  a commit to the file wakes them.

### Database events in the log

The notifier bridges the database's `@event` into the log, in TypeScript,
Go and Rust (#1135). Each `@mcpEvent({ event })` of an `@mcpEvents(Table)`
set whose payload is an object type of the API is bridged, when the
database has the notifier. When a write raises the event, the notifier's
worker routes it from its dispatch queue. In the route's transaction, it
reads the row as the system and projects it into the payload type with
secrets masked: Rust clears the type's `Secret<T>` and `Encrypted<T>`
fields, as the Go and TypeScript mask helpers do, so neither the log nor a
webhook carries their values. It then appends one occurrence whose subject
is the row. A route that runs again appends nothing twice. A reader sees
the occurrence only while it reads the row: in TypeScript through the
table's repository, so a reader the repositories cannot act as, one whose
subject is no user's UUID, sees none; in Rust through
`NotifierSubjectAuthorizer`. In Rust, `Wired` hands the notifier a
`McpEventBridge`, and an occurrence's `eventId` is named by the event's id
and the MCP event's name.

`@subscribable({ mcpEvent })` row changes are not bridged yet, in any of
the three.

### Webhook subscriptions and deliveries

This is how an MCP client subscribes. A system that speaks no MCP registers a
URL over REST, with `@mcpEvents("subscriptions", { endpoints: true })` and a
`@webhookEndpointOperations` set ([Webhooks](/superschematic/guides/webhooks/),
#821). Its endpoint is a row of the same table, so what follows holds for both.
An endpoint differs in five ways: it does not expire; `events/unsubscribe` does
not end it, and answers `unsubscribed: false`; its secret may be changed, with
both secrets signing for a while; a test delivery that fails does not count
toward disabling it; and once disabled it is kept, for its owner to enable.

`events/subscribe` records the subscriber in `callerSubject` as JSON: the
caller, the principal's subject and kind, and its permissions.
`events/unsubscribe` matches the caller; in Rust it still matches a row that
holds the caller alone.

An event that offers `"webhook"` fans out in the same transaction as its
occurrence, when the database has `@queue() @mcpEvents("deliveries")`. Each
subscription that has not expired gets a delivery on that queue when three
things hold:

- its subscriber's recorded permissions, narrowed to what it holds now, pass
  the event's check;
- the subscriber reads the row;
- its filter matches.

A user's permissions are narrowed to the roles the identity store says the
user holds now. In TypeScript, a disabled user gets no delivery, a party or
an agent run reads the row through the grants it holds now, and an
implementation that exports `mcpEventSubscriberPrincipal(deps)` answers who
a subscriber is now instead. Without either, the recorded permissions
stand.

On a database with `@teamMembers`, the subscriber reads the row with the
teams it is in when the event fans out, in TypeScript, Go and Rust. They are
read as each runtime reads a caller's teams (TypeScript's
`teamAuthenticator`), in the fan-out's transaction, so a webhook and a poll
read a row as the same principal. A row whose audience names a team goes to
the team's members, and a member removed before the event gets none. An
implementation's `mcpEventSubscriberPrincipal` gets the teams too, unless it
answers `teams` itself (#1167).

Each delivery is a POST of the occurrence and its `subscriptionId`, signed
with the subscription's secret (`webhook-id` is the `eventId`), sent under
the webhook target policy with a 10 second timeout. A 2xx delivers it. A
network error, 408, 429 or 5xx is retried with the queue's backoff until its
retries are spent. Any other answer, a refused target, or a secret that
cannot sign makes the delivery dead at once. Three dead deliveries since a
subscription last took one disable it: it expires.

| | Who runs the deliveries queue | Sends through |
| --- | --- | --- |
| TypeScript | a `@worker` of the queue the API declares, which runs the generated `mcpEventDeliverer`, in a container: the stack's build refuses one in a Workers drain | `postWebhook` under `loadWebhookPolicy()` |
| Go | `main.go`, in process on every replica | `NewWebhookHTTPClient` under `LoadWebhookPolicy()` |
| Rust | the server, in process, with `Wired::run_mcp_webhook_deliveries`, unless the API declares a `@worker` of the queue | `webhook_http_client` under `WebhookPolicy::from_env()`, read once at start |

The subscriptions' secrets are opened with the database's field keys, which
the server reads from the API's config. A Rust API whose events go over a
database with `@mcpEvents("subscriptions")` reads them as one with table
operations does, and the build refuses an API that offers a webhook and has
no such secret. The stack's build refuses a TypeScript worker of the
deliveries queue whose config holds no field keys.

### Events on a tenant-scoped database

On a tenant-scoped database (`tenancy: { defaultScoped: true }`), the
log, the subscriptions and the deliveries queue are tenant-scoped like any
other table, and the TypeScript, Go and Rust stores name the tenant in every
statement on them. On Postgres each sets `app.tenant_id` for each one, so
row-level security admits it.

- An occurrence is written in the tenant of its publish: the request's, or
  the tenant the notifier routes the event in, which is its row's.
- A subscription is kept in its subscriber's tenant, the request's, and
  `events/unsubscribe` finds it only there.
- `events/poll` and `events/stream` read the caller's tenant's occurrences
  alone.
- A fan-out reaches the subscriptions of the occurrence's tenant alone, and
  the deliverer reads a subscription in its delivery's tenant.
- Each tenant's log numbers its occurrences from 1, so a cursor belongs to
  one tenant and says nothing of another's events. Retention, and
  `maxRetainedEvents`, keep each tenant's newest occurrence.
- A publish, a read or a subscription with no tenant is refused
  (`NoTenantError` in TypeScript, `ErrNoTenant` in Go), as a repository
  refuses a write.

Marking the three tables `@tenantGlobal()` instead makes them the
deployment's. Every reader still sees only the events of rows it reads, but
a person who is a member of two tenants and subscribes at one host is also
sent the events of the rows they read in the other, and one sequence numbers
every tenant's occurrences (#1166).

### Webhook targets

A callback URL is checked twice. `events/subscribe` checks its text. The
delivery worker checks every address the host resolves to, as it
connects, so a name that passed the first check and now resolves to a
refused address (DNS rebinding) is not reached.

By default a target must use `https://` and carry no credentials. It must
not be, or resolve to, a private, loopback, link-local, CGNAT, multicast,
unspecified, reserved or cloud metadata address. It must not be a local
name: `localhost`, `*.localhost`, `*.local`, `*.internal`, or a name
without a dot.

Three environment variables open internal targets, for consumers in a
private network or the same cluster. The runtimes read them with the
loaders in the table further down, which a server calls at start:

| Variable | Value |
|---|---|
| `MCP_WEBHOOK_ALLOW_HOSTS` | Host names, separated by commas. An entry is an exact name (`hooks.corp.example`) or `.suffix` for every name under the suffix (`.svc.cluster.local`). A listed host may be a local name and may resolve to a private, loopback, CGNAT or reserved address. |
| `MCP_WEBHOOK_ALLOW_CIDRS` | Ranges, separated by commas, such as `10.20.0.0/16,fd12:3456::/32`. An address in a listed range passes. |
| `MCP_WEBHOOK_ALLOW_HTTP` | `true` or `false` (the default). With `true`, plain `http://` is allowed to a listed host or an address in a listed range, never to other targets. |

A value the loader cannot read is an error that names the variable, so
the server does not start.

Cloud metadata is refused whatever the lists say: `169.254.169.254`,
`fd00:ec2::254`, `metadata.google.internal`, and the link-local ranges
`169.254.0.0/16` and `fe80::/10` where metadata services answer. So are
multicast and unspecified addresses.

A refused URL answers invalid params (`-32602`) whose `data.reason` says
why: `invalid_url`, `credentials`, `https_required`, `metadata`,
`link_local`, `loopback`, `private`, `cgnat`, `multicast`, `unspecified`,
`reserved` or `local_name`. A delivery refused at connect time fails with
one of the address reasons, or `unresolved` when the name resolves to no
address. The three runtimes decide alike
(`runtime/http/testdata/mcp_webhook_policy_parity.json`).

| | TypeScript (`./mcp`) | Go (`mcp`) | Rust (`mcp`) |
|---|---|---|---|
| Policy | `McpWebhookPolicy` | `WebhookPolicy` | `WebhookPolicy` |
| Read the variables | `loadWebhookPolicy()` | `LoadWebhookPolicy()` | `WebhookPolicy::from_env()` |
| Check a URL | `checkWebhookUrl` | `WebhookPolicy.CheckURL` | `WebhookPolicy::check_url` |
| Check a resolved address | `checkWebhookAddress` | `WebhookPolicy.CheckAddress` | `WebhookPolicy::check_address` |
| Deliver | `postWebhook` | `NewWebhookHTTPClient` | `webhook_http_client` (`http-client` feature) |

The delivery helpers resolve the name once, check every address, and
connect to a checked address. They use no proxy and follow no redirect.
In TypeScript, deliver with `postWebhook`, not `fetch`: Bun's `fetch`
resolves the name again on its own, after any check.

The event stores take the policy as an option: `webhookPolicy` in
TypeScript, `WebhookPolicy` in Go and `with_webhook_policy` in Rust. The
older `allowInsecureLocalhost` option (`AllowInsecureLocalhost` in Go,
`with_allow_insecure_localhost` in Rust) still allows `http://` and
`https://` to `localhost`, `127.0.0.1` and `::1`, for local tests.
