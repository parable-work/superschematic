import { IdempotencyKeys, accessLog, channelIdentities, notifier, queue, seedRows } from "@superschematic/db";

// The tables and queues the platform's features keep, each an empty class
// the build fills.

// One message per reference a deleted row held.
@queue()
export abstract class ReferenceCleared {}

// One message per object a file named, once the file is gone.
@queue()
export abstract class FileReleased {}

// One message per row whose indexed text changed.
@queue()
export abstract class SearchIndexing {}

// The notifier: each person's inbox, the deliveries through each channel,
// the routes and preferences as rows, the saved queries people subscribe
// to, each channel's trust, the replies, and the queue its worker drains.
@notifier("inbox")
export abstract class Notice {}

@notifier("deliveries")
export abstract class Delivery {}

// Who hears of what is rows, so the defaults are seed rows: an assignee
// hears of an assignment, and the people a comment mentions or whose
// thread it replies in hear of it.
@seedRows<NoticeRoute>(
  [
    { name: "Assigned to you", eventKind: "issue.assigned", subjectTable: "Issue", recipients: [{ path: "assigneeId" }], enabled: true },
    { name: "Status of what you follow", eventKind: "issue.statusChanged", subjectTable: "Issue", recipients: [{ path: "subscribers" }], enabled: true },
    { name: "Mentions", eventKind: "comments.mentioned", subjectTable: "Issue", recipients: [{ payload: "subjects" }], enabled: true },
    { name: "Replies", eventKind: "comments.replied", subjectTable: "Issue", recipients: [{ payload: "subjects" }], enabled: true },
  ],
  { key: ["name"] }
)
@notifier("routes")
export abstract class NoticeRoute {}

// Everyone hears in the app's inbox, then by email, unless a row of their
// own says otherwise.
@seedRows<NoticePreference>(
  [{ principal: null, eventKind: "*", urgency: "*", channels: ["inapp", "email"], timeZone: "UTC" }],
  { key: ["principal", "eventKind", "urgency"] }
)
@notifier("preferences")
export abstract class NoticePreference {}

@notifier("subscriptions")
export abstract class Subscription {}

@seedRows<ChannelTrust>([{ channelKind: "email", level: "standard", permissions: null }])
@notifier("channelTrust")
export abstract class ChannelTrust {}

@notifier("replies")
export abstract class Reply {}

@queue()
@notifier("dispatch")
export abstract class NoticeWork {}

// The addresses a person is reached at and replies from.
@channelIdentities()
export abstract class ChannelIdentity {}

// The log of calls made with an API key or a grant.
@accessLog()
export abstract class AccessEntry {}

// The keys of the writes a client may retry.
export abstract class IdempotencyKey implements IdempotencyKeys {}
