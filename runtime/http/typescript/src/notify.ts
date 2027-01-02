import { hex } from './encoding.js';
import type { GrantReach, Principal } from './auth.js';
import { covers } from './auth.js';
import { activeGrants, permissionsOf as rolePermissions, reachesOf, rolesById, rolesByName } from './access.js';
import { identityLapsed, type IdentityStanding } from './parties.js';
import { withCaller } from './caller.js';
import { quietSecondsAt } from './quiet-hours.js';
import { createReplyInterpreter, referenceInText } from './reply-interpreter.js';
import type { AgentTool } from './agents.js';
import { createLogger, type Logger } from './logger.js';
import { repositoriesOf, repositoryOfType, ormTenantScope, type EventDefinition, type PlainRepository } from './orm.js';
import type { ChannelAdapter, DeliveryState, InboundMessage, OutboundWake, PushPlatform, WakePriority, WebhookRequest } from './providers/channel.js';
import type { Providers } from './providers/registry.js';
import type { QueueDefinition } from './queue-core.js';
import { claimsOver, enqueue, workerQueueOf, type QueueSource } from './queue-orm.js';
import { revealed } from './secret.js';
import { sha256Hex } from './sha256.js';
import { mentionedPeople, mentionsDefinitionOf, peopleWhoRead } from './mentions.js';
import { isActiveMember, notificationReaders, readerOf as personReader, withStanding } from './people.js';
import { idKey, uuidValue } from './uuid.js';
import type { WorkerQueue } from './worker.js';

/*
The notifier (D153, D77): events raised on a table's rows, routed by rows,
held to each recipient's audience when sent, and delivered per recipient
through the channel adapters an environment configures (D159), with replies
that run as their sender.

Events. A table declares the events its rows raise with @event (its kind,
the fields its payload carries, the field a notice is titled by, its
default urgency), which its repository's definition carries. raise writes
an event as a message of the notifier's dispatch queue, a D80 queue the
loader filled, in the caller's transaction: it commits with the change that
caused it or not at all, and an enqueue due now wakes the worker on Workers
at once (D151). A behavior's event (D104), which the core writes to its
table's event queue in the command's transaction, reaches the notifier from
the behavior worker's Workers method (fromBehaviorEvent), and a cleared
reference (D154) from its queue's worker (cleared). An @event's raise
(#824) is a trigger on its table that puts a raise step (a new event id,
the table, the row's key and the kind) on the dispatch queue in the
writer's transaction, whatever wrote the row; the worker raises it as raise
would, reading the payload fields from the row, with the step's id, so a
step that runs again raises the event once.

Routing. The worker routes an event in one transaction: each enabled route
of its kind (or *) and table whose filter, in the repositories' filter
syntax, the record matches, names recipients by relation paths of the
record, principals, the subjects a member of the event's payload names
(a Comments mention's or reply's, #713), roles or parties. A recipient
who cannot read the
record, through its table's repository as the recipient (D156: audience
and grants), is not notified, and nothing records that it was skipped. A
recipient who can gets one notice in the inbox, numbered among its own
(a reply names that number), and one delivery on the first channel its
preferences name, sent at once, after its quiet hours, or in its next
digest, by the urgency: urgent ignores quiet hours and escalates through
its route's steps unless acknowledged in time; normal waits out quiet
hours; digest joins the next digest; record sends nothing.

Delivery. A delivery is queued, then sent, delivered and read, or ends
failed or acknowledged. Each is a message of the dispatch queue, due when
it should go (delay on enqueue, D80). An adapter whose health check fails
is skipped, and the notifier raises channel.down, routed as any event, to
the principals the routes name, whose deliveries take the other channels.
A failure, or no delivery report within the timeout from an adapter that
reports them, falls through to the recipient's next channel.

Replies. reply is the entry point an inbound adapter's route calls with a
normalised sender and the text: a sender whose channel identity is
verified (or entered by hand) runs as its principal. The channel kind's
trust row caps the permissions a reply may use (SMS is low unless the
app's rows say otherwise), and an identity entered by hand reaches no
operation past an acknowledgement. A reply names its notice by its
reference number unless exactly one notice waits on its sender on that
channel. ack acknowledges; any other verb is a reply action the app gives
for the notice's event kind, which runs in a transaction as the principal,
held to the action's permission, the same permission the operation's
route requires, through the same repository write. Every reply is a row
of the replies table, its channel and what interpreted its text, and every
action is echoed back with its undo: undo <reference>.

Retention. A delivery that ended is kept DEFAULT_DELIVERY_RETENTION_DAYS,
then prune deletes it; notices and replies are history and stay.
*/

/** How urgent an event is (D153). */
export type Urgency = 'urgent' | 'normal' | 'digest' | 'record';

/** How long a delivery that ended is kept before prune deletes it. */
export const DEFAULT_DELIVERY_RETENTION_DAYS = 90;

/** How long a delivery that an adapter reports on may go unreported before it falls through to the next channel. */
export const DEFAULT_DELIVERY_TIMEOUT_SECONDS = 300;

/** How long an adapter's health check holds before it is asked again. */
export const HEALTH_TTL_MS = 60_000;

/** How long a code sent to an address answers. */
export const CODE_TTL_SECONDS = 1800;

/** How many wrong answers a code takes before it is spent. */
export const CODE_ATTEMPTS = 5;

/** Default maximum active push devices per principal before oldest unseen devices are LRU-evicted (#932). */
export const DEFAULT_PUSH_DEVICE_CAP = 20;

/** Default consecutive failed wake attempts before a push device is auto-revoked (#932). */
export const DEFAULT_PUSH_DEVICE_FAILURE_CAP = 5;

/** Supported push platforms (#932). */
export const PUSH_PLATFORMS: readonly PushPlatform[] = ['apns', 'fcm', 'webpush'];

/** The channel kind of the in-app inbox, which every notice reaches. */
export const INAPP = 'inapp';

/** The prefix of a subject that names a role's holders (a Comments mention of role:<name>, #713). */
export const ROLE_SUBJECT = 'role:';

/** The repository's member a table's Seats operations sit under: the behavior's storage key, as for any use on the type (D103). */
const SEATS_MEMBER = 'seats';

/** An event as raise takes it. */
export interface RaiseInput {
  /** The table whose row raised it, by its type's name; absent for an event of no record (channel.down). */
  readonly table?: string;
  /** The row's key. */
  readonly key?: string;
  readonly kind: string;
  /** What it says beyond the payload fields its @event names, which raise reads from the row. */
  readonly payload?: Readonly<Record<string, unknown>>;
  /** An urgency in place of the event's default. */
  readonly urgency?: Urgency;
  /** The event's id, so a retried handler raises it once; a new one unless set. */
  readonly id?: string;
}

/** An event as it travels on the dispatch queue. */
export interface RaisedEvent {
  readonly id: string;
  readonly table?: string;
  readonly key?: string;
  readonly kind: string;
  readonly urgency?: Urgency;
  readonly payload: Readonly<Record<string, unknown>>;
  readonly at: number;
}

/** Who a route reaches (the route's recipients, D153). */
export type RecipientSpec =
  | { readonly path: string }
  /** The principals a member of the event's payload names, a string or a list (#713): each a user, and role:<name> the holders of the role. A Comments event's subjects. */
  | { readonly payload: string }
  | { readonly principal: string; readonly kind?: 'user' | 'agent' }
  | { readonly role: string }
  | { readonly party: { readonly table: string; readonly key: string } }
  /** An agent (D158), by name: the route puts a run request on the agent dispatcher's queue, about the event's record, in place of a notice. */
  | { readonly agent: string; readonly task?: string }
  /** The users seated in a seat of the event's record (#825), as its table's Seats lists them: through an occupant row or the seat's fromField. */
  | { readonly seat: string };

/** One step of a route's escalation: after the seconds since the step before, the channels it adds and the recipients it adds. */
export interface EscalationStep {
  readonly afterSeconds: number;
  readonly channels?: readonly string[];
  readonly recipients?: readonly RecipientSpec[];
}

/** A message of the dispatch queue. A raise step's event is the id, the table, the row's key and the kind an @event's raise trigger wrote (#824). */
export interface NoticeWork {
  readonly step: 'route' | 'raise' | 'deliver' | 'timeout' | 'escalate' | 'digest' | 'brief';
  readonly event?: unknown;
  readonly notice?: string | null;
  readonly delivery?: string | null;
  readonly recipient?: string | null;
  readonly subscription?: string | null;
}

/** A principal a notice is for, as the notifier names it. */
export interface RecipientRef {
  readonly kind: 'user' | 'party' | 'agent';
  readonly id: string;
  /** A party's table. */
  readonly table?: string;
}

/** A notice as the inbox holds it. */
export type NoticeRow = Readonly<Record<string, unknown>> & {
  readonly id: string;
  readonly recipient: string;
  readonly reference: number;
  readonly eventKind: string;
  readonly urgency: Urgency;
  readonly state: string;
  readonly title: string;
};

/** What a reply action is given. */
export interface ReplyContext {
  /** The transaction it runs in, acting as the reply's principal, whose behaviors' commands run with the reply's permissions. */
  readonly tx: any;
  readonly notice: NoticeRow;
  /** The reply's principal, with the permissions the channel's trust leaves it. */
  readonly principal: Principal;
  /** The words after the verb and the reference. */
  readonly args: readonly string[];
  /** The channel kind it came on. */
  readonly channel: string;
}

/** What a reply's verb runs (D153): the permission it needs, what it does, and how it is undone. */
export interface ReplyAction {
  /** The permission the operation's route requires, which the reply's principal must hold within its channel's trust. */
  readonly permission?: string;
  /** What the echo says was done: "marked done". */
  readonly describe?: string;
  /** Runs the action; what it resolves to is kept for its undo. */
  run(ctx: ReplyContext): Promise<unknown>;
  /** Undoes it with what run resolved to; an action without one cannot be undone, and its echo says so. */
  undo?(ctx: ReplyContext, data: unknown): Promise<void>;
}

/** What a notice says on a channel. */
export interface RenderedNotice {
  readonly subject: string;
  readonly body: string;
}

/** What createNotifier takes. */
export interface NotifierOptions {
  /** The database's ORM (createOrm), opened with no user. */
  readonly orm: any;
  /** The @notifier("dispatch") queue's definition, from the database's ./queues entry. */
  readonly dispatch: QueueDefinition<any>;
  /** The providers an environment configures (D159): every channel slot is a channel the notifier sends on. */
  readonly providers?: Providers;
  /** The reply actions, by event kind (or * for every kind), each by its verb. */
  readonly replies?: Readonly<Record<string, Readonly<Record<string, ReplyAction>>>>;
  /** The channels a recipient with no preference row of any kind is sent on; inapp alone unless set. */
  readonly defaultChannels?: readonly string[];
  /** The kind of address a channel kind sends to; email to email, sms to phone, any other to handle unless set. */
  readonly addressKinds?: Readonly<Record<string, 'email' | 'phone' | 'handle'>>;
  /** What a notice says on a channel; its title, reference and how to answer unless set. */
  readonly render?: (notice: NoticeRow, channel: string) => RenderedNotice;
  /** The permissions a user holds; read from the UserRoleGrant and UserRole tables unless set. */
  readonly permissionsOf?: (recipient: RecipientRef) => Promise<readonly string[]>;
  /**
   * The agent dispatcher (D158) a route's { agent } recipient reaches: its
   * request puts a run request on the dispatcher's queue in the routing
   * transaction (createAgents's notifierAgents). A route that names an
   * agent with none is logged and reaches no one.
   */
  readonly agents?: { request(tx: any, input: Readonly<Record<string, unknown>> & { readonly agent: string }): Promise<unknown> };
  /**
   * A reply interpreter other than keywords (#602, D158): a reply from a
   * user's verified identity whose words name no verb a reply takes goes to
   * a run of this agent, through agents, acting for its sender; the run
   * answers it with replyTool, which the agent's definition lists. Keywords
   * alone unless set. The replies' interpreter column names it,
   * agent:<name>.
   */
  readonly interpret?: { readonly agent: string };
  /** The core's expansion of a recurrence rule (RulesCore.expand, D152), which digests and briefs are dated by. */
  readonly expand?: (input: Record<string, unknown>) => { readonly occurrences: readonly { readonly dueAt: number }[] };
  readonly deliveryTimeoutSeconds?: number;
  readonly deliveryRetentionDays?: number;
  /** Maximum active push devices per principal before LRU eviction (default 20, #932). */
  readonly pushDeviceCap?: number;
  /** Consecutive failed wake deliveries before auto-revoking a push device (default 5, #932). */
  readonly pushDeviceFailureCap?: number;
  /** When true, omit unread badge counts from OutboundWake payloads (#932). */
  readonly zeroMetadataWake?: boolean;
  /**
   * Optional hook invoked by `fromBehaviorEvent` before the default raise.
   * Return an event id (or `""` to suppress raising a notice) when handled;
   * return `undefined` to fall through to the default `member.kind` raise.
   */
  readonly onBehaviorEvent?: (
    tx: any,
    table: string,
    member: string,
    event: { readonly kind: string; readonly key: string; readonly payload?: unknown; readonly at?: number },
    ctx: {
      readonly raise: (tx: any, event: RaiseInput) => Promise<string>;
      readonly agents?: { request(tx: any, input: Readonly<Record<string, unknown>> & { readonly agent: string }): Promise<unknown> };
    }
  ) => Promise<string | undefined> | string | undefined;
  /**
   * Called with each event the notifier routes, in the routing
   * transaction, before its routes: the MCP event bridge (#1106) writes its
   * occurrence into the @mcpEvents("log") there, so it commits with the
   * routing or not at all, and a step that runs again writes it once.
   */
  readonly onRouted?: (tx: any, event: RaisedEvent) => Promise<void>;
  /** The clock; Date's unless set, for a test. */
  readonly now?: () => Date;
  readonly log?: Logger;
}

/** What a reply came to. */
export interface ReplyOutcome {
  /** interpreting: an agent run reads it (NotifierOptions.interpret), and answers on its channel; unmatched: silentIfUnmatched was set and no waiting notice matched. */
  readonly outcome: 'done' | 'refused' | 'unknown' | 'ambiguous' | 'failed' | 'verified' | 'interpreting' | 'unmatched';
  /** The reply's row in the replies table. */
  readonly reply?: string;
  readonly notice?: string;
  readonly verb?: string;
  /** What was echoed back to the sender. */
  readonly echo?: string;
  readonly detail?: string;
  /** The principal it ran as; absent for an unknown sender, which section 7's triage takes. */
  readonly principal?: RecipientRef;
}

/** The input of reply: a message an inbound adapter received, its sender normalised by its channel's kind. */
export interface ReplyInput {
  /** The channel kind it came on: sms, email, chat. */
  readonly channel: string;
  /** The slot whose adapter received it, which the echo goes back through; the first of its kind unless set. */
  readonly slot?: string;
  readonly from: string;
  readonly body: string;
  readonly receivedAt?: Date;
  readonly providerMessageId?: string;
  /** When true, return outcome 'unmatched' silently (no echo) if no waiting notice matches an unreferenced message, allowing user-initiated intake to handle it. */
  readonly silentIfUnmatched?: boolean;
}

/** Input for sending a direct message on a channel without a notice (codes, reset links, conversational agent messages). */
export interface DirectDeliveryInput {
  readonly channel: string;
  readonly to: string;
  readonly subject?: string;
  readonly body: string;
  readonly recipient?: string;
  readonly purpose?: string;
  /** Optional chat thread identifier for 1:1 or multi-party group threads. */
  readonly threadId?: string;
  /** True when delivering to a multi-party group chat thread. */
  readonly isGroup?: boolean;
  /** Optional provider message ID to reply inline to. */
  readonly inReplyTo?: string;
  /** Optional Reply-To header for email channels. */
  readonly replyTo?: string;
}

/** Result of deliverDirect: delivery row id plus adapter's providerMessageId for reply correlation. */
export interface DirectDeliveryResult {
  readonly deliveryId: string;
  readonly providerMessageId: string;
  readonly state: DeliveryState;
  readonly channel: string;
  readonly slot: string;
  readonly to: string;
  readonly threadId?: string;
}

/** A channel identity as the notifier reads it. */
export interface ChannelIdentityRow {
  readonly id: string;
  readonly kind: string;
  readonly address: string;
  readonly principalKind: string;
  readonly principalTable?: string | null;
  readonly principal: string;
  readonly trust: string;
  readonly verifiedAt?: Date | null;
  readonly createdAt?: Date | null;
  /** When the address opted out (D157); nothing is sent to it while set. */
  readonly optedOutAt?: Date | null;
}

/** What addIdentity takes. */
export interface AddIdentityInput {
  readonly kind: 'email' | 'phone' | 'handle';
  readonly address: string;
  readonly principal: RecipientRef;
  /** entered marks it entered by hand, which resolves at the lowest trust; unverified waits for a code. */
  readonly trust?: 'unverified' | 'entered';
}

/** Input for registering or rotating a push device (#932). */
export interface RegisterPushDeviceInput {
  readonly platform: PushPlatform;
  readonly deviceToken: string;
  /** Optional opaque wake capability returned on initial registration to rotate the token in place. */
  readonly wakeCapability?: string;
  /** Optional device key attestation payload (App Attest, Android Key Attestation). */
  readonly keyAttestation?: Readonly<Record<string, unknown>> | null;
  /** Optional session id this device is bound to; revoking the session revokes the device. */
  readonly session?: string | null;
}

/** Result of registering or rotating a push device (#932). Never exposes the token or hashes. */
export interface PushDeviceRegistration {
  readonly id: string;
  readonly platform: PushPlatform;
  /** Returned once on initial registration so the client can rotate its token later. */
  readonly wakeCapability?: string;
  readonly lastSeenAt: Date;
  readonly createdAt: Date;
}

/** Options for cursor-based inbox pull invoked by a woken client (#932). */
export interface PullInboxSinceOptions {
  /** Opaque cursor returned by a previous pullInboxSince call; absent or "0" starts from the beginning. */
  readonly cursor?: string;
  /** Maximum notices to return (default 50, max 200). */
  readonly limit?: number;
  /** Authenticated caller principal used to re-verify record visibility (@audience, @team, @accessGrants). */
  readonly principal?: Principal;
}

/** Result of cursor-based inbox pull (#932). */
export interface PullInboxSinceResult {
  readonly notices: readonly NoticeRow[];
  readonly cursor: string;
  readonly hasMore: boolean;
}

/** The notifier. */
export interface Notifier {
  /** Whether the underlying database declares @notifier("pushDevices") (#932). */
  readonly hasPushDevices: boolean;
  /** Raises an event in tx, the transaction of the change that caused it, and resolves to its id. */
  raise(tx: any, event: RaiseInput): Promise<string>;
  /** Raises a behavior's event (D104), as its behavior worker's Workers method hands it: kind is the use's member, a dot and the behavior's kind. */
  fromBehaviorEvent(tx: any, table: string, member: string, event: { readonly kind: string; readonly key: string; readonly payload?: unknown; readonly at?: number }): Promise<string>;
  /** Raises reference.cleared on the row that held a reference a target's delete cleared (D154), from the cleared queue's message. */
  cleared(tx: any, message: { readonly holderTable: string; readonly holderKey: string; readonly targetTable: string; readonly targetKey: string; readonly role: string }): Promise<string>;
  /**
   * Handles a message of a @mentions queue (#1348), whose id is id: tells each person the message names that the
   * row's documents mention them, as the event <table>.mentioned (page.mentioned) with the writer as its payload's
   * author and the person as its subjects. Someone the documents no longer mention, who is disabled or no active
   * member of the tenant, or who may not read the row now is told nothing, then or later. A message handled twice
   * tells each person once.
   */
  mentioned(message: MentionsMessage, id: string): Promise<void>;
  /** Handles a message of the dispatch queue: the @worker of the queue calls it. */
  handle(message: NoticeWork): Promise<void>;
  /**
   * The dispatch queue as a worker claims it, for runWorker or runFiring: over a pg pool, a SqlDatabase (a D1
   * binding, or openSqlite's connection, D189), or the queue's claims already made.
   */
  workerQueue(source: QueueSource): WorkerQueue;
  /** The entry point of an inbound message (D153, D157): a reply, a verification code, or a sender the notifier does not know. */
  reply(input: ReplyInput): Promise<ReplyOutcome>;
  /** The replies an adapter's @webhook request carries, each through reply. */
  inbound(slot: string, request: WebhookRequest): Promise<readonly ReplyOutcome[]>;
  /** The delivery statuses an adapter's @webhook request carries, applied to the deliveries they name; resolves to how many moved. */
  statuses(slot: string, request: WebhookRequest): Promise<number>;
  /** The health of every channel adapter; one that fails raises channel.down once. */
  checkHealth(): Promise<readonly { readonly slot: string; readonly kind: string; readonly ok: boolean; readonly detail?: string }[]>;
  /** The caller's notices, newest first. */
  inbox(recipient: RecipientRef, options?: { readonly state?: readonly string[]; readonly limit?: number }): Promise<NoticeRow[]>;
  /** Cursor-based inbox pull for woken clients, re-verifying record visibility at read time (#932). */
  pullInboxSince(recipient: RecipientRef, options?: PullInboxSinceOptions): Promise<PullInboxSinceResult>;
  markRead(recipient: RecipientRef, notice: string): Promise<void>;
  acknowledge(recipient: RecipientRef, notice: string, via?: string): Promise<void>;
  /** Registers or rotates a push device for recipient, enforcing the per-principal LRU cap (#932). */
  registerPushDevice(recipient: RecipientRef, input: RegisterPushDeviceInput): Promise<PushDeviceRegistration>;
  /** Revokes one push device owned by recipient (#932). */
  revokePushDevice(recipient: RecipientRef, id: string, reason?: string): Promise<void>;
  /** Revokes all active push devices bound to sessionId (#932). */
  revokeSessionPushDevices(sessionId: string): Promise<number>;
  /** Revokes all active push devices of principalId, optionally keeping keepSessionId (#932). */
  revokePrincipalPushDevices(principalId: string, keepSessionId?: string): Promise<number>;
  /** Adds an address of a principal; unverified until it replies with the code startVerification sends. */
  addIdentity(input: AddIdentityInput): Promise<ChannelIdentityRow>;
  /** Sends a code to an identity's address, which a reply on that channel, or confirmIdentity, answers. */
  startVerification(identity: string, purpose?: 'verify' | 'reset'): Promise<void>;
  /** Checks a code given in the app; resolves to whether it verified. */
  confirmIdentity(identity: string, code: string): Promise<boolean>;
  /** The identities a sender's address resolves through: verified or entered, not revoked. */
  resolveSender(kind: 'email' | 'phone' | 'handle', address: string): Promise<ChannelIdentityRow[]>;
  /** The active (non-revoked, non-opted-out) channel identities of a principal, optionally filtered by address kind. */
  identitiesOf?(principal: RecipientRef, kind?: 'email' | 'phone' | 'handle'): Promise<ChannelIdentityRow[]>;
  /** Sends a message to an address on a channel kind with no notice: a code, a reset link. */
  sendDirect(input: DirectDeliveryInput): Promise<string>;
  /** Sends a direct message on a channel and returns the delivery id and providerMessageId for inline reply threading. */
  deliverDirect?(input: DirectDeliveryInput): Promise<DirectDeliveryResult>;
  /** Starts a subscription's brief at its next time. */
  scheduleSubscription(tx: any, subscription: string): Promise<void>;
  /** Deletes up to limit deliveries that ended past their retention, and resolves to how many. */
  prune(limit: number): Promise<number>;
  /**
   * The tool an interpreting agent run answers its reply with (interpret,
   * #602): createAgents({ tools: { reply: notifier.replyTool } }), listed in
   * the interpreter's definition.
   */
  readonly replyTool: AgentTool;
  /** An interpreting run that ended (createAgents calls it): a reply it did not act on ends refused, and its sender is told. */
  replyRunEnded(input: { readonly reply?: unknown; readonly outcome: string; readonly detail?: string | null }): Promise<void>;
}

/** A message of a @mentions queue (ir.MentionQueueFields): the row, the people a write added to those its documents mention, and who wrote it. */
export interface MentionsMessage {
  readonly rowTable: string;
  readonly rowKey: string;
  readonly people: readonly string[];
  readonly writer?: string | null;
}

/** The id of the event that tells person of message, the same each time the message is handled: a UUID of version 8 made of a hash of the two. */
function mentionEventId(message: string, person: string): string {
  const hash = sha256Hex(`mentioned:${sameId(message)}:${sameId(person)}`);
  const variant = ((parseInt(hash[16]!, 16) & 0x3) | 0x8).toString(16);
  return `${hash.slice(0, 8)}-${hash.slice(8, 12)}-8${hash.slice(13, 16)}-${variant}${hash.slice(17, 20)}-${hash.slice(20, 32)}`;
}

/** The kind of the event a mention in a row of type raises (ir.MentionEventKind): page.mentioned. */
function mentionEventKind(type: string): string {
  return `${type.slice(0, 1).toLowerCase()}${type.slice(1)}.mentioned`;
}

type Values = Record<string, unknown>;

type RepositoryShape = Pick<PlainRepository, 'def' | 'findOne' | 'findMany' | 'createOne' | 'updateOne' | 'updateMany' | 'deleteOne' | 'deleteMany'>;

/** The states of a delivery that has not ended, which an acknowledgement ends. */
const OPEN_DELIVERY_STATES = ['queued', 'sent', 'delivered'];

/** The refusal of a notifier call: an unknown event kind, a notice that is not the caller's. */
export class NotifierError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'NotifierError';
  }
}

/** The same id in one form, whatever form a UUID came in. */
export function sameId(id: unknown): string {
  return idKey(id);
}

/** An address normalised as the kind of address it is: an email address in lower case, a phone number as + and its digits, a handle trimmed (with email handles lowercased and E.164 phone handles normalised). */
export function normaliseAddress(kind: string, address: string): string {
  const text = address.trim();
  if (kind === 'email') {
    const angled = /<([^<>@\s]+@[^<>@\s]+)>/u.exec(text);
    return (angled?.[1] ?? text).trim().toLowerCase();
  }
  if (kind === 'phone') {
    const digits = text.replace(/[^0-9]/gu, '');
    return text.startsWith('+') || text.startsWith('00') ? `+${digits.replace(/^00/u, '')}` : `+${digits}`;
  }
  if (kind === 'handle') {
    if (/^[^@\s]+@[^@\s]+\.[^@\s]+$/u.test(text)) return text.toLowerCase();
    if (/^(?:\+|00)[0-9\s().-]+$/u.test(text)) {
      const digits = text.replace(/[^0-9]/gu, '');
      const normalized = text.startsWith('00') ? digits.slice(2) : digits;
      if (normalized.length >= 7 && normalized.length <= 15) return `+${normalized}`;
    }
  }
  return text;
}

const DEFAULT_ADDRESS_KINDS: Readonly<Record<string, 'email' | 'phone' | 'handle'>> = { email: 'email', sms: 'phone', voice: 'phone' };

/** The SHA-256 of a code, in hex, as the channel identities hold it: the code trimmed and in upper case. */
export function codeHash(code: string): string {
  return sha256Hex(code.trim().toUpperCase());
}

function randomCode(): string {
  const bytes = new Uint8Array(4);
  crypto.getRandomValues(bytes);
  return String(new DataView(bytes.buffer).getUint32(0) % 1_000_000).padStart(6, '0');
}

function newId(): string {
  return crypto.randomUUID();
}

function randomCapability(): string {
  const bytes = new Uint8Array(32);
  crypto.getRandomValues(bytes);
  return hex(bytes);
}

function isWakeChannel(adapter: ChannelAdapter): boolean {
  return adapter.deliveryMode === 'wake' || (typeof adapter.sendWake === 'function' && typeof adapter.send !== 'function');
}

/** The wall minutes of the day at instant in zone. */
export function wallMinutes(at: Date, zone: string): number {
  const parts = new Intl.DateTimeFormat('en-GB', { timeZone: zone, hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }).formatToParts(at);
  const hour = Number(parts.find(p => p.type === 'hour')?.value ?? 0);
  const minute = Number(parts.find(p => p.type === 'minute')?.value ?? 0);
  return hour * 60 + minute;
}

/** The wall date (YYYY-MM-DD) of instant in zone. */
function wallDate(at: Date, zone: string): string {
  return new Intl.DateTimeFormat('en-CA', { timeZone: zone, year: 'numeric', month: '2-digit', day: '2-digit' }).format(at);
}

/**
 * How many seconds from at until the quiet hours [start, end) of zone end,
 * or 0 when at is outside them. A window that crosses midnight
 * (22:00 to 07:00) is read as one, and a window the clocks change inside
 * starts and ends at the instants its wall times are reached in the zone
 * (quiet-hours.ts, #602).
 */
export function quietDelaySeconds(at: Date, zone: string, start: string | null | undefined, end: string | null | undefined): number {
  return quietSecondsAt(at, zone, start, end);
}

/** Whether held, a principal's permissions, may use need within cap, the channel's trust (null: no cap). */
export function replyAllows(held: readonly string[], cap: readonly string[] | null, need: string): boolean {
  if (!held.some(h => covers(h, need))) return false;
  if (cap === null) return true;
  return cap.some(c => covers(c, need));
}

/** held narrowed to cap: each held permission cap covers, and each of cap's that a held one covers. */
export function narrowedPermissions(held: readonly string[], cap: readonly string[] | null): string[] {
  if (cap === null) return [...held];
  const out = new Set<string>();
  for (const h of held) {
    for (const c of cap) {
      if (covers(c, h)) out.add(h);
      else if (covers(h, c)) out.add(c);
    }
  }
  return [...out];
}

const ACK_VERBS = new Set(['ack', 'ok', 'acknowledge', 'acknowledged']);
const UNDO_VERB = 'undo';

/** A reply's words as the keyword interpreter reads them. */
export interface ReadReply {
  /** The first word, in lower case. */
  readonly verb: string;
  /** The reference a second word of digits names, with or without #. */
  readonly reference?: number;
  /** The words after. */
  readonly args: readonly string[];
  readonly ack: boolean;
  readonly undo: boolean;
}

/** Reads a reply's text (D153): its verb, the reference it names, and its words; the Rust runtime's read_reply. */
export function readReply(text: string): ReadReply {
  const [rawVerb, ...words] = text.trim().split(/\s+/u);
  const verb = (rawVerb ?? '').toLowerCase();
  let reference: number | undefined;
  if (words.length > 0 && /^#?\d+$/u.test(words[0]!)) reference = Number(words.shift()!.replace('#', ''));
  return { verb, ...(reference !== undefined ? { reference } : {}), args: words, ack: ACK_VERBS.has(verb), undo: verb === UNDO_VERB };
}

/** Whether a reply's text is shaped as a code an address answers its verification with. */
export function looksLikeCode(text: string): boolean {
  return /^[0-9A-Za-z]{4,12}$/u.test(text.trim());
}

/** A to-one relation a recipient path steps through or ends at (#808). */
export interface PathRelation {
  /** The relation field name on the schema (assignee, project). */
  readonly field: string;
  /** The foreign-key member on the row (assigneeId, projectId). */
  readonly column: string;
  /** The target table identifier (type name in pure tables, ORM member on a live ORM). */
  readonly target: string;
}

/** A table's key and to-one relations as recipient path resolution reads them (#808). */
export interface PathTable {
  readonly key: string;
  readonly relations?: readonly PathRelation[];
}

function isPlainRecord(value: unknown): value is Readonly<Record<string, unknown>> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

/** Extracts a single scalar key from a raw FK value or nested relation object. */
function extractKey(value: unknown, targetKey: string): { readonly raw: unknown; readonly text: string } | null {
  if (value === null || value === undefined || Array.isArray(value)) return null;
  if (isPlainRecord(value)) {
    const inner = value[targetKey];
    if (inner === null || inner === undefined || typeof inner === 'object') return null;
    const text = String(inner);
    return text === '' ? null : { raw: inner, text };
  }
  const text = String(value);
  return text === '' ? null : { raw: value, text };
}

/** Reads a to-one relation's target key from either its FK column or its relation field. */
function relationKeyOf(row: Readonly<Record<string, unknown>>, relation: PathRelation, targetKey: string): { readonly raw: unknown; readonly text: string } | null {
  return extractKey(row[relation.column], targetKey) ?? extractKey(row[relation.field], targetKey);
}

/** Advances one middle step of a recipient path through a to-one relation. */
function stepPathRelation(
  def: PathTable,
  row: Readonly<Record<string, unknown>>,
  step: string,
  targetKeyOf: (target: string) => string
): { readonly target: string; readonly key: { readonly raw: unknown; readonly text: string } } | null {
  const relation = def.relations?.find(r => r.field === step);
  if (!relation) return null;
  const key = relationKeyOf(row, relation, targetKeyOf(relation.target));
  return key ? { target: relation.target, key } : null;
}

/** Reads recipient ids at the final step of a recipient path: an own field or a to-one relation by field name or key member. */
function readPathRecipients(
  def: PathTable,
  row: Readonly<Record<string, unknown>>,
  step: string,
  targetKeyOf: (target: string) => string
): string[] {
  const relation = def.relations?.find(r => r.field === step || r.column === step);
  if (relation) {
    const key = relationKeyOf(row, relation, targetKeyOf(relation.target));
    return key ? [key.text] : [];
  }
  const value = row[step];
  if (value === null || value === undefined) return [];
  if (Array.isArray(value)) {
    const out: string[] = [];
    for (const item of value) {
      if (item === null || item === undefined || typeof item === 'object') continue;
      const text = String(item);
      if (text !== '') out.push(text);
    }
    return out;
  }
  if (typeof value === 'object') return [];
  const text = String(value);
  return text === '' ? [] : [text];
}

/** Splits a recipient path into steps; returns null for an empty path or empty segment. */
function splitRecipientPath(path: string): string[] | null {
  if (path === '') return null;
  const steps = path.split('.');
  return steps.some(s => s === '') ? null : steps;
}

/**
 * Resolves a recipient path over in-memory tables and rows (#808): each
 * middle step follows a to-one relation by its field name, and the last
 * step reads an own scalar/list field or a to-one relation named by either
 * its field name (assignee) or its key member (assigneeId). Shared with
 * Go's ResolveRecipientPath and Rust's resolve_recipient_path through
 * notify_parity.json.
 */
export function resolveRecipientPath(
  tables: Readonly<Record<string, PathTable>>,
  rows: Readonly<Record<string, Readonly<Record<string, Readonly<Record<string, unknown>>>>>>,
  table: string,
  key: string,
  path: string
): string[] {
  const steps = splitRecipientPath(path);
  if (!steps) return [];
  let def = tables[table];
  let row = rows[table]?.[key];
  if (!def || !row) return [];
  const targetKeyOf = (target: string): string => tables[target]?.key ?? 'id';
  for (let i = 0; i < steps.length; i++) {
    const step = steps[i]!;
    if (i === steps.length - 1) return readPathRecipients(def, row, step, targetKeyOf);
    const next = stepPathRelation(def, row, step, targetKeyOf);
    if (!next) return [];
    def = tables[next.target];
    row = rows[next.target]?.[next.key.text];
    if (!def || !row) return [];
  }
  return [];
}

function pathSpecsOf(specs: readonly RecipientSpec[]): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const spec of specs) {
    if ('path' in spec && !seen.has(spec.path)) {
      seen.add(spec.path);
      out.push(spec.path);
    }
  }
  return out;
}

/** Creates the notifier over options.orm (D153). */
export function createNotifier(options: NotifierOptions): Notifier {
  const orm = options.orm;
  const log = options.log ?? createLogger({ component: 'notifier' });
  const now = options.now ?? (() => new Date());
  const timeoutSeconds = options.deliveryTimeoutSeconds ?? DEFAULT_DELIVERY_TIMEOUT_SECONDS;
  const retentionDays = options.deliveryRetentionDays ?? DEFAULT_DELIVERY_RETENTION_DAYS;
  const pushDeviceCap = Math.max(1, options.pushDeviceCap ?? DEFAULT_PUSH_DEVICE_CAP);
  const pushDeviceFailureCap = Math.max(1, options.pushDeviceFailureCap ?? DEFAULT_PUSH_DEVICE_FAILURE_CAP);
  const zeroMetadataWake = options.zeroMetadataWake === true;
  const addressKinds = { ...DEFAULT_ADDRESS_KINDS, ...(options.addressKinds ?? {}) };
  const addressKindOf = (channel: string): 'email' | 'phone' | 'handle' => addressKinds[channel] ?? 'handle';

  const all = repositoriesOf<RepositoryShape>(orm);
  const memberOf = (part: string): string | undefined => all.find(([, r]) => r.def.notifier === part)?.[0];
  const parts = {
    inbox: memberOf('inbox'),
    deliveries: memberOf('deliveries'),
    routes: memberOf('routes'),
    preferences: memberOf('preferences'),
    subscriptions: memberOf('subscriptions'),
    trust: memberOf('channelTrust'),
    replies: memberOf('replies'),
    identities: memberOf('channelIdentities'),
    pushDevices: memberOf('pushDevices'),
  };
  for (const part of ['inbox', 'deliveries', 'routes'] as const) {
    if (!parts[part]) throw new TypeError(`createNotifier: the ORM has no @notifier("${part}") table`);
  }
  const tableMember = (db: any, type: string): string | undefined => repositoriesOf<RepositoryShape>(db).find(([, r]) => r.def.name === type)?.[0];
  const repo = (db: any, member: string | undefined): RepositoryShape => {
    if (!member) throw new NotifierError('the database declares no such notifier table');
    return db[member] as RepositoryShape;
  };
  const sys = (db: any): any => db.asSystem();
  /** The UserRole table's member: the grants table's role relation's target, or the table access marks roles. */
  const rolesMemberOf = (db: any): string | undefined => {
    const grants = repositoryOfType<RepositoryShape>(db, 'UserRoleGrant');
    return grants?.def.relations?.find(r => r.field === 'role')?.target ?? repositoriesOf<RepositoryShape>(db).find(([, r]) => r.def.access === 'roles')?.[0];
  };
  const definitionOf = (type: string | undefined): RepositoryShape['def'] | undefined => (type ? all.find(([, r]) => r.def.name === type)?.[1].def : undefined);
  const eventOf = (type: string | undefined, kind: string): EventDefinition | undefined => definitionOf(type)?.events?.find(e => e.kind === kind);

  // ---- channels ----

  interface Channel {
    readonly slot: string;
    readonly kind: string;
    readonly adapter: ChannelAdapter;
  }
  let channels: Promise<Channel[]> | undefined;
  const validateWakeChannelTrust = async (channel: Channel): Promise<void> => {
    if (!isWakeChannel(channel.adapter)) return;
    if (channel.adapter.inbound) {
      throw new NotifierError(`wake channel "${channel.kind}" cannot implement inbound replies (#932)`);
    }
    if (!parts.trust) return;
    const row = await repo(sys(orm), parts.trust).findOne({ channelKind: { eq: channel.kind } });
    if (row) {
      throw new NotifierError(`wake channel "${channel.kind}" cannot be listed as a reply-capable channel in ChannelTrust (#932)`);
    }
  };
  const channelsOf = (): Promise<Channel[]> => {
    channels ??= (async () => {
      const out: Channel[] = [];
      for (const configured of options.providers?.configured('channel') ?? []) {
        const adapter = await options.providers!.channel(configured.slot);
        const channel: Channel = { slot: configured.slot, kind: adapter.kind, adapter };
        await validateWakeChannelTrust(channel);
        out.push(channel);
      }
      return out;
    })();
    return channels;
  };
  const hasWakeChannelOfKind = async (kind: string): Promise<boolean> => (await channelsOf()).some(c => c.kind === kind && isWakeChannel(c.adapter));
  const health = new Map<string, { ok: boolean; detail?: string; at: number }>();
  const healthOf = async (channel: Channel): Promise<{ ok: boolean; detail?: string }> => {
    const cached = health.get(channel.slot);
    if (cached && now().getTime() - cached.at < HEALTH_TTL_MS) return cached;
    let result: { ok: boolean; detail?: string };
    try {
      const answer = await channel.adapter.health();
      result = { ok: answer.ok, ...(answer.detail ? { detail: answer.detail } : {}) };
    } catch (err) {
      result = { ok: false, detail: err instanceof Error ? err.message : String(err) };
    }
    health.set(channel.slot, { ...result, at: now().getTime() });
    if (!result.ok && (!cached || cached.ok)) await alertDown(channel, result.detail);
    return result;
  };
  /** A healthy channel of kind, or undefined, preferring slot. */
  const channelOfKind = async (kind: string, slot?: string | null): Promise<Channel | undefined> => {
    const list = (await channelsOf()).filter(c => c.kind === kind);
    list.sort((a, b) => Number(b.slot === slot) - Number(a.slot === slot));
    for (const channel of list) {
      if ((await healthOf(channel)).ok) return channel;
    }
    return undefined;
  };
  const alertDown = async (channel: Channel, detail: string | undefined): Promise<void> => {
    log.warn('channel down', { slot: channel.slot, kind: channel.kind, ...(detail ? { detail } : {}) });
    // One alert while it is down: an alert of the slot not acknowledged
    // within the hour stands.
    const inbox = repo(sys(orm), parts.inbox);
    const recent = await inbox.findOne({ eventKind: { eq: 'channel.down' }, subjectKey: { eq: channel.slot }, createdAt: { gt: new Date(now().getTime() - 3600_000) } });
    if (recent) return;
    await orm.transaction((tx: any) => raise(tx, { kind: 'channel.down', key: channel.slot, urgency: 'urgent', payload: { slot: channel.slot, channel: channel.kind, ...(detail ? { detail } : {}) } }));
  };

  // ---- raising ----

  /**
   * Raises input in tx. A table's own event is one its @event declares; a
   * behavior's (D104) and a cleared reference's (D154) need no
   * declaration, which only sets their urgency and title.
   */
  const raiseIn = async (tx: any, input: RaiseInput, undeclared = false): Promise<string> => {
    const event = await raisedEvent(tx, input, undeclared);
    // The notifier's own message, whoever the event's caller is: a comment a share link posts tells its readers too (#1360).
    await enqueue(sys(tx), options.dispatch, { step: 'route', event });
    return sameId(event.id);
  };
  const raise = (tx: any, input: RaiseInput): Promise<string> => raiseIn(tx, input);

  /** The event input raises, its payload's declared fields read from its row in tx. */
  const raisedEvent = async (tx: any, input: RaiseInput, undeclared: boolean): Promise<RaisedEvent> => {
    const definition = definitionOf(input.table);
    if (input.table !== undefined && !definition) throw new NotifierError(`raise: ${input.table} is no table of the database`);
    const declared = eventOf(input.table, input.kind);
    if (input.table !== undefined && !declared && !undeclared) throw new NotifierError(`raise: ${input.table} declares no event ${input.kind}; declare it with @event`);
    const payload: Values = {};
    if (declared?.payload?.length && input.key !== undefined && definition) {
      const row = await repo(sys(tx), tableMember(tx, definition.name)).findOne({ [definition.key]: { eq: input.key } });
      for (const field of declared.payload) payload[field] = row?.[field] ?? null;
    }
    Object.assign(payload, input.payload ?? {});
    return {
      id: input.id ?? newId(),
      ...(input.table !== undefined ? { table: input.table } : {}),
      ...(input.key !== undefined ? { key: String(input.key) } : {}),
      kind: input.kind,
      ...(input.urgency ? { urgency: input.urgency } : {}),
      payload,
      at: now().getTime(),
    };
  };

  /**
   * Raises the event of a raise step (#824), which an @event's raise trigger put on the queue: as raise would, its
   * payload read from the row as it is now, and routed at once. Its id is the one the trigger gave the step, so a
   * step that runs again routes the same event, which holds one notice per recipient.
   */
  const raiseStep = async (message: NoticeWork): Promise<void> => {
    const step = (message.event ?? {}) as { id?: unknown; table?: unknown; key?: unknown; kind?: unknown };
    if (typeof step.id !== 'string' || typeof step.table !== 'string' || typeof step.kind !== 'string' || step.key === undefined || step.key === null) {
      throw new NotifierError(`a raise step names no id, table, key and kind: ${JSON.stringify(message.event ?? null)}`);
    }
    await route(await raisedEvent(orm, { id: step.id, table: step.table, key: sameId(step.key), kind: step.kind }, false));
  };

  // ---- recipients ----

  const permissionsOf = async (recipient: RecipientRef): Promise<string[]> => {
    if (options.permissionsOf) return [...(await options.permissionsOf(recipient))];
    if (recipient.kind !== 'user') return [];
    const db = sys(orm);
    const grantsMember = tableMember(db, 'UserRoleGrant');
    const rolesMember = rolesMemberOf(db);
    if (!grantsMember || !rolesMember) return [];
    const grants = await repo(db, grantsMember).findMany({ userId: { eq: recipient.id } }, { limit: 1000, count: false });
    const byId = await rolesById(repo(db, rolesMember), grants.rows.map(grant => grant.roleId));
    return rolePermissions(grants.rows.map(grant => (grant.roleId === null || grant.roleId === undefined ? undefined : byId.get(idKey(grant.roleId)))));
  };

  /** The principal a recipient reads as (D156): a user with its current teams and grants, a party or an agent with its active grants. */
  const readerOf = (recipient: RecipientRef): Promise<Principal> => personReader(orm, recipient, now());

  /** Whether principal reads the record (table, key) through its table's repository. */
  const readsAs = async (tx: any, principal: Principal, table: string, key: string): Promise<boolean> => {
    const definition = definitionOf(table);
    if (!definition) return false;
    const as = tx.as(principal);
    const member = tableMember(as, definition.name);
    if (!member) return false;
    try {
      return (await repo(as, member).findOne({ [definition.key]: { eq: key } })) !== null;
    } catch {
      return false;
    }
  };

  /** Whether recipient reads the event's record, through its table's repository as the recipient. */
  const reads = async (tx: any, recipient: RecipientRef, event: RaisedEvent): Promise<boolean> => {
    if (event.table === undefined || event.key === undefined) return true;
    // Whoever has left the tenant is told nothing, whatever list still names them (#1360).
    if (recipient.kind === 'user' && !(await isActiveMember(orm, recipient.id))) return false;
    return readsAs(tx, await readerOf(recipient), event.table, event.key);
  };

  /** The principals a path of the record names: each middle step a to-one relation, the last an own field of ids or a to-one relation by field name or key member (#808). */
  const followPath = async (tx: any, event: RaisedEvent, path: string): Promise<string[]> => {
    if (event.table === undefined || event.key === undefined) return [];
    const steps = splitRecipientPath(path);
    if (!steps) return [];
    const db = sys(tx);
    let def = definitionOf(event.table);
    if (!def) return [];
    const startMember = tableMember(db, def.name);
    if (!startMember) return [];
    let row = await repo(db, startMember).findOne({ [def.key]: { eq: event.key } });
    const targetKeyOf = (target: string): string => (db[target] as RepositoryShape | undefined)?.def.key ?? 'id';
    for (let i = 0; i < steps.length; i++) {
      if (!row) return [];
      const step = steps[i]!;
      if (i === steps.length - 1) return readPathRecipients(def, row, step, targetKeyOf);
      const next = stepPathRelation(def, row, step, targetKeyOf);
      if (!next) return [];
      const target = db[next.target] as RepositoryShape | undefined;
      if (!target) return [];
      def = target.def;
      row = await target.findOne({ [def.key]: { eq: next.key.raw } });
    }
    return [];
  };

  /** The users who hold the role named name. */
  const holdersOf = async (tx: any, name: string): Promise<RecipientRef[]> => {
    const db = sys(tx);
    const rolesMember = rolesMemberOf(db);
    const grantsMember = tableMember(db, 'UserRoleGrant');
    if (!rolesMember || !grantsMember) return [];
    const role = await repo(db, rolesMember).findOne({ name: { eq: name } });
    if (!role) return [];
    const grants = await repo(db, grantsMember).findMany({ roleId: { eq: role.id } }, { limit: 10000, count: false });
    return grants.rows.map(grant => ({ kind: 'user' as const, id: String(grant.userId) }));
  };

  /** The principals a member of the event's payload names (#713): each a user's id, and role:<name> the role's holders. */
  const payloadPrincipals = async (tx: any, event: RaisedEvent, member: string): Promise<RecipientRef[]> => {
    const value = event.payload[member];
    const named = (Array.isArray(value) ? value : value === null || value === undefined ? [] : [value]).filter((v): v is string => typeof v === 'string' && v !== '');
    const out: RecipientRef[] = [];
    for (const subject of named) {
      if (subject.startsWith(ROLE_SUBJECT)) out.push(...(await holdersOf(tx, subject.slice(ROLE_SUBJECT.length))));
      else out.push({ kind: 'user', id: subject });
    }
    return out;
  };

  /**
   * Whether subject is a user's id (#825): a UUID that keys a row of the
   * database's User table, the UserCredential table's user relation's
   * target, read as the system; with no User table, a UUID.
   */
  const isUser = async (tx: any, subject: string): Promise<boolean> => {
    if (uuidValue(subject) === undefined) return false;
    const db = sys(tx);
    const credentials = tableMember(db, 'UserCredential');
    const users = credentials ? (db[credentials] as RepositoryShape).def.relations?.find(r => r.field === 'user')?.target : undefined;
    const table = users ? (db[users] as RepositoryShape | undefined) : undefined;
    if (!table) return true;
    return (await table.findOne({ [table.def.key]: { eq: subject } })) !== null;
  };

  /**
   * The users seated in seat of the event's record (#825): the subjects its
   * table's Seats lists, through an occupant row or the seat's fromField,
   * read through Seats' own listSeats as the system. A table that
   * implements no Seats or has no such seat reaches no one, and a subject
   * that is no user's id is passed over; each is logged.
   */
  const seatHolders = async (tx: any, event: RaisedEvent, seat: string): Promise<RecipientRef[]> => {
    if (event.table === undefined || event.key === undefined) return [];
    const db = sys(tx);
    const member = tableMember(db, event.table);
    const def = member ? (db[member] as RepositoryShape).def : undefined;
    if (!member || !def?.seats || !Object.hasOwn(def.seats.seats, seat)) {
      log.warn('a route names a seat its record has none of', { subjectTable: event.table, seat });
      return [];
    }
    // A type's Seats sits under the behavior's member, seats (D103).
    const operations = (db[member] as Record<string, unknown>)[SEATS_MEMBER] as { listSeats(key: unknown, params: unknown): Promise<{ readonly items: readonly { readonly subject: string }[] }> } | undefined;
    if (!operations) return [];
    let listed: { readonly items: readonly { readonly subject: string }[] };
    try {
      listed = await operations.listSeats(event.key, { seat });
    } catch (err) {
      // A record deleted since it raised the event holds no one.
      if (err instanceof Error && err.name === 'NotFoundError') return [];
      throw err;
    }
    const out: RecipientRef[] = [];
    for (const { subject } of listed.items) {
      if (await isUser(tx, subject)) out.push({ kind: 'user', id: subject });
      else log.warn('a seated subject is no user, and is passed over', { subjectTable: event.table, subjectKey: event.key, seat, subject });
    }
    return out;
  };

  const recipientsOf = async (tx: any, event: RaisedEvent, specs: readonly RecipientSpec[]): Promise<RecipientRef[]> => {
    const out: RecipientRef[] = [];
    for (const spec of specs) {
      if ('path' in spec) {
        for (const id of await followPath(tx, event, spec.path)) out.push({ kind: 'user', id });
      } else if ('payload' in spec) {
        out.push(...(await payloadPrincipals(tx, event, spec.payload)));
      } else if ('principal' in spec) {
        out.push({ kind: spec.kind ?? 'user', id: spec.principal });
      } else if ('role' in spec) {
        out.push(...(await holdersOf(tx, spec.role)));
      } else if ('party' in spec) {
        out.push({ kind: 'party', id: spec.party.key, table: spec.party.table });
      } else if ('seat' in spec) {
        out.push(...(await seatHolders(tx, event, spec.seat)));
      }
    }
    const seen = new Set<string>();
    return out.filter(r => {
      const key = `${r.kind}:${sameId(r.id)}`;
      if (seen.has(key)) return false;
      seen.add(key);
      return true;
    });
  };

  // ---- preferences ----

  interface Preference {
    readonly channels: readonly string[];
    readonly quietStart?: string | null;
    readonly quietEnd?: string | null;
    readonly timeZone: string;
    readonly digest?: string | null;
  }
  interface FanOut {
    text?: string;
    defaults?: Values[];
  }

  const fallback: Preference = { channels: options.defaultChannels ?? [INAPP], timeZone: 'UTC' };
  const preferred = (rows: Values[], kind: string, urgency: Urgency): Preference => {
    const score = (row: Values): number => (row.principal ? 4 : 0) + (row.eventKind === kind ? 2 : row.eventKind === '*' ? 0 : -100) + (row.urgency === urgency ? 1 : row.urgency === '*' ? 0 : -100);
    const best = rows.filter(row => score(row) >= 0).sort((a, b) => score(b) - score(a))[0];
    if (!best) return fallback;
    return {
      channels: (best.channels as string[]) ?? fallback.channels,
      quietStart: best.quietStart as string | null,
      quietEnd: best.quietEnd as string | null,
      timeZone: (best.timeZone as string | null) ?? 'UTC',
      digest: best.digest as string | null,
    };
  };

  /** Only a route transaction shares default preferences. A delivery or
   * retry reads the current settings again. Preserve the 100-row bound
   * per person even when one recipient has many more settings. */
  const preferencesFor = async (db: any, ids: string[], kind: string, urgency: Urgency, event: FanOut): Promise<Map<string, Preference>> => {
    const selected = new Map<string, Preference>();
    if (!parts.preferences || ids.length === 0 || urgency === 'record') return selected;
    const prefs = repo(sys(db), parts.preferences);
    const defaults = event.defaults ??= (await prefs.findMany({ principal: { isNull: true } }, { limit: 100, count: false })).rows;
    const load = async (group: string[]): Promise<void> => {
      const limit = 100 * group.length;
      const principal = group.length === 1 ? { eq: group[0]! } : { in: group };
      const { rows } = await prefs.findMany({ principal }, { limit, count: false });
      if (group.length > 1 && rows.length >= limit) {
        const mid = Math.floor(group.length / 2);
        await load(group.slice(0, mid));
        return load(group.slice(mid));
      }
      const byId = new Map<string, Values[]>();
      for (const row of rows) {
        const key = sameId(row.principal);
        const list = byId.get(key) ?? [];
        if (list.length < 100) list.push(row);
        byId.set(key, list);
      }
      const standard = preferred(defaults, kind, urgency);
      for (const id of group) {
        const key = sameId(id);
        const personal = byId.get(key);
        selected.set(key, personal ? preferred([...personal, ...defaults], kind, urgency) : standard);
      }
    };
    await load(ids);
    return selected;
  };

  const preferenceOf = async (db: any, recipient: RecipientRef, kind: string, urgency: Urgency): Promise<Preference> =>
    (await preferencesFor(db, [recipient.id], kind, urgency, {})).get(sameId(recipient.id)) ?? fallback;

  /** The channels a notice goes out on: its preference's, the in-app inbox left out, since every notice reaches it. */
  const outward = (list: readonly string[]): string[] => list.filter(c => c !== INAPP);

  // ---- notices and deliveries ----

  const render = options.render ?? ((notice: NoticeRow, channel: string): RenderedNotice => {
    const ask = notice.urgency === 'urgent' ? ` Reply ACK ${notice.reference} to acknowledge.` : '';
    const body = typeof notice.body === 'string' && notice.body ? ` ${notice.body}` : '';
    return { subject: notice.title, body: channel === 'email' ? `${notice.title}${body}\n\nReference ${notice.reference}.${ask}` : `#${notice.reference} ${notice.title}${body}${ask}` };
  });

  /** The title of event's notices: its record's declared title field, or its kind and key. */
  const noticeTitle = async (tx: any, event: RaisedEvent): Promise<string> => {
    const declared = eventOf(event.table, event.kind);
    let title = `${event.kind}${event.key !== undefined ? ` ${event.key}` : ''}`;
    if (declared?.title && event.table !== undefined && event.key !== undefined) {
      const def = definitionOf(event.table)!;
      const row = await repo(sys(tx), tableMember(tx, def.name)).findOne({ [def.key]: { eq: event.key } });
      if (row && row[declared.title] !== null && row[declared.title] !== undefined) title = String(row[declared.title]);
    }
    return title;
  };

  /**
   * Writes and dispatches the notice of event to each recipient that reads
   * its record and holds none yet. The existing notices are read once for
   * them all, and the title once, when the first notice is written.
   */
  const notifyAll = async (tx: any, recipients: readonly RecipientRef[], event: RaisedEvent, shared: FanOut, urgency: Urgency, route: string | null): Promise<void> => {
    const inbox = repo(sys(tx), parts.inbox);
    // Keep IN lists and the number of outstanding row lookups bounded.
    for (let start = 0; start < recipients.length; start += 100) {
      const group = recipients.slice(start, start + 100);
      const held = await inbox.findMany({ eventId: { eq: event.id }, recipient: { in: group.map(r => r.id) } }, { limit: group.length, count: false });
      const noticed = new Set(held.rows.map(row => sameId(row.recipient)));
      const pending = group.filter(r => !noticed.has(sameId(r.id)));
      if (!pending.length) continue;
      const readers = event.table !== undefined && event.key !== undefined ? await notificationReaders(tx, pending, now()) : undefined;
      const preferences = await preferencesFor(tx, pending.map(r => r.id), event.kind, urgency, shared);
      for (const recipient of pending) {
        const key = sameId(recipient.id);
        if (noticed.has(key)) continue;
        if (readers) {
          const principal = readers.get(recipient);
          if (!principal || !(await readsAs(tx, principal, event.table!, event.key!))) continue;
        }
        shared.text ??= await noticeTitle(tx, event);
        const notice = await createNotice(tx, recipient, event, shared.text, urgency, route);
        noticed.add(key);
        await dispatchNotice(tx, notice, recipient, urgency, preferences.get(key) ?? fallback);
      }
    }
  };

  /** Writes recipient's notice of event, titled title: the caller has found that it holds none (notifyAll). */
  const createNotice = async (tx: any, recipient: RecipientRef, event: RaisedEvent, title: string, urgency: Urgency, route: string | null): Promise<NoticeRow> => {
    for (let attempt = 0; ; attempt++) {
      try {
        return (await tx.transaction(async (inner: any) => {
          const box = repo(sys(inner), parts.inbox);
          const last = await box.findOne({ recipient: { eq: recipient.id } }, { orderBy: [{ field: 'reference', desc: true }] });
          return box.createOne({
            recipient: recipient.id,
            recipientKind: recipient.kind,
            reference: Number(last?.reference ?? 0) + 1,
            eventId: event.id,
            eventKind: event.kind,
            urgency,
            subjectTable: event.table ?? null,
            subjectKey: event.key ?? null,
            title,
            payload: event.payload,
            route,
            state: urgency === 'record' ? 'read' : 'unread',
          });
        })) as NoticeRow;
      } catch (err) {
        if (attempt >= 4) throw err;
      }
    }
  };

  const queueDelivery = async (tx: any, notice: NoticeRow, recipient: RecipientRef, channel: string, attempt: number, delaySeconds = 0): Promise<void> => {
    const deliveries = repo(sys(tx), parts.deliveries);
    const delivery = await deliveries.createOne({
      notice: notice.id,
      purpose: 'notice',
      recipient: recipient.id,
      channelKind: channel,
      attempt,
      state: 'queued',
      dueAt: new Date(now().getTime() + delaySeconds * 1000),
    });
    await enqueue(tx, options.dispatch, { step: 'deliver', delivery: delivery.id }, delaySeconds > 0 ? { delaySeconds } : undefined);
  };

  const nextDigestAt = (preference: Preference): number | undefined => {
    if (!preference.digest || !options.expand) return undefined;
    const at = now();
    const expansion = options.expand({ anchor: 'calendar', rule: preference.digest, start: `${wallDate(at, preference.timeZone)}T00:00`, timeZone: preference.timeZone, from: at.getTime(), limit: 1 });
    return expansion.occurrences[0]?.dueAt;
  };

  /** Sends notice to recipient as its urgency says: now, after quiet hours, in the next digest, or not at all. */
  const dispatchNotice = async (tx: any, notice: NoticeRow, recipient: RecipientRef, urgency: Urgency, preference: Preference): Promise<void> => {
    if (urgency === 'record') return;
    const list = outward(preference.channels);
    if (urgency === 'digest') {
      const at = nextDigestAt(preference);
      if (at !== undefined) {
        const inbox = repo(sys(tx), parts.inbox);
        const waiting = await inbox.findMany({ recipient: { eq: recipient.id }, urgency: { eq: 'digest' }, digestedAt: { isNull: true }, id: { ne: notice.id } }, { limit: 1, count: false });
        if (waiting.rows.length === 0) {
          await enqueue(tx, options.dispatch, { step: 'digest', recipient: recipient.id }, { delaySeconds: Math.max(0, Math.ceil((at - now().getTime()) / 1000)) });
        }
        return;
      }
    }
    if (list.length === 0) return;
    const delay = urgency === 'urgent' ? 0 : quietDelaySeconds(now(), preference.timeZone, preference.quietStart, preference.quietEnd);
    await queueDelivery(tx, notice, recipient, list[0]!, 1, delay);
  };

  const route = async (event: RaisedEvent): Promise<void> => {
    await orm.transaction(async (tx: any) => {
      if (options.onRouted) await options.onRouted(tx, event);
      const routes = repo(sys(tx), parts.routes);
      const candidates = (await routes.findMany({ enabled: { eq: true }, eventKind: { in: [event.kind, '*'] } }, { limit: 1000, count: false })).rows;
      const declared = eventOf(event.table, event.kind);
      const shared: FanOut = {};
      for (const row of candidates) {
        if (row.subjectTable && row.subjectTable !== event.table) continue;
        if (row.filter && event.table !== undefined && event.key !== undefined) {
          const def = definitionOf(event.table)!;
          const match = await repo(sys(tx), tableMember(tx, def.name)).findOne({ ...(row.filter as Values), [def.key]: { eq: event.key } });
          if (!match) continue;
        }
        const urgency = ((row.urgency as Urgency | null) ?? event.urgency ?? declared?.urgency ?? 'normal') as Urgency;
        const specs = (row.recipients as RecipientSpec[]) ?? [];
        // A route that names an agent starts its run about the record (D158).
        let agentsRequested = 0;
        for (const spec of specs) {
          if (!('agent' in spec)) continue;
          if (!options.agents) {
            log.warn('a route names an agent, and the notifier has no agent dispatcher', { route: String(row.id), agent: spec.agent });
            continue;
          }
          await options.agents.request(tx, {
            trigger: 'route',
            agent: spec.agent,
            subjectTable: event.table ?? null,
            subjectKey: event.key ?? null,
            event: { id: event.id, kind: event.kind, payload: event.payload },
            requestedBy: { kind: 'route', subject: String(row.id) },
            ...(spec.task ? { input: { task: spec.task } } : {}),
          });
          agentsRequested++;
        }
        const recipients = await recipientsOf(tx, event, specs);
        if (recipients.length === 0 && agentsRequested === 0) {
          const routeName = typeof row.name === 'string' && row.name !== '' ? row.name : String(row.id);
          const paths = pathSpecsOf(specs);
          log.warn('route resolved no recipients', {
            route: routeName,
            routeId: String(row.id),
            eventKind: event.kind,
            ...(event.table !== undefined ? { subjectTable: event.table } : {}),
            ...(paths.length > 0 ? { paths } : {}),
          });
        }
        await notifyAll(tx, recipients, event, shared, urgency, String(row.id));
        const escalation = (row.escalation as EscalationStep[] | null) ?? [];
        if (urgency === 'urgent' && escalation.length > 0 && recipients.length > 0) {
          const inbox = repo(sys(tx), parts.inbox);
          const notices = (await inbox.findMany({ eventId: { eq: event.id }, route: { eq: row.id } }, { limit: 1000, count: false })).rows;
          for (const notice of notices) {
            await enqueue(tx, options.dispatch, { step: 'escalate', notice: notice.id }, { delaySeconds: Math.max(0, escalation[0]!.afterSeconds) });
          }
        }
      }
    });
  };

  const recipientOfNotice = (notice: Values): RecipientRef => ({ kind: (notice.recipientKind as RecipientRef['kind']) ?? 'user', id: String(notice.recipient) });

  const addressOf = async (db: any, recipient: RecipientRef, channel: string): Promise<string | undefined> => {
    if (!parts.identities) return undefined;
    const identities = repo(sys(db), parts.identities);
    // An address that opted out is sent nothing, and a party's identity
    // whose grants have all ended since it was verified may be someone
    // else's now (D157).
    const rows = (
      await identities.findMany(
        { principal: { eq: recipient.id }, kind: { eq: addressKindOf(channel) }, trust: { in: ['verified', 'entered'] }, revokedAt: { isNull: true }, optedOutAt: { isNull: true } },
        { limit: 10, count: false }
      )
    ).rows;
    for (const row of rows) {
      if (!(await identityLapsed(orm, row as unknown as IdentityStanding, now()))) return String(row.address);
    }
    return undefined;
  };

  const ended = (state: string): boolean => state === 'failed' || state === 'acknowledged' || state === 'read';

  /** Falls through from a delivery that failed to the recipient's next channel. */
  const fallThrough = async (tx: any, delivery: Values, detail: string): Promise<void> => {
    const deliveries = repo(sys(tx), parts.deliveries);
    await deliveries.updateOne(delivery.id, { state: 'failed', detail, failedAt: now(), endedAt: now() });
    if (!delivery.notice || delivery.purpose !== 'notice') return;
    const notice = (await repo(sys(tx), parts.inbox).findOne({ id: { eq: delivery.notice } })) as NoticeRow | null;
    if (!notice || notice.state === 'acknowledged' || notice.state === 'done') return;
    const recipient = recipientOfNotice(notice);
    const preference = await preferenceOf(tx, recipient, notice.eventKind, notice.urgency);
    const list = outward(preference.channels);
    const tried = new Set((await deliveries.findMany({ notice: { eq: notice.id } }, { limit: 100, count: false })).rows.map(d => String(d.channelKind)));
    const next = list.find(c => !tried.has(c));
    if (next) await queueDelivery(tx, notice, recipient, next, Number(delivery.attempt ?? 1) + 1);
  };

  /**
   * Blind mobile push wake delivery (#932): fans out an opaque OutboundWake
   * to each active PushDevice of recipient with zero plaintext title, body,
   * table, eventKind, or recordKey. Revokes dead tokens (tokenInvalid) and
   * consecutive permanent failures durably, and falls through to the next
   * preference channel when zero devices succeed.
   */
  const deliverWake = async (id: string, delivery: Values, notice: NoticeRow | null, recipient: RecipientRef | undefined, channel: Channel): Promise<void> => {
    if (!channel.adapter.sendWake) {
      await orm.transaction((tx: any) => fallThrough(tx, { ...delivery, slot: channel.slot }, `wake channel ${channel.kind} implements no sendWake`));
      return;
    }
    if (!parts.pushDevices) {
      await orm.transaction((tx: any) => fallThrough(tx, { ...delivery, slot: channel.slot }, 'the database declares no @notifier("pushDevices") table'));
      return;
    }
    if (!recipient) {
      await orm.transaction((tx: any) => fallThrough(tx, { ...delivery, slot: channel.slot }, 'wake delivery requires a recipient'));
      return;
    }
    // Re-check quiet hours for non-urgent notices so fallthroughs and retries
    // never wake a device during quiet hours while urgent wakes always pass.
    if (notice && notice.urgency !== 'urgent') {
      const preference = await preferenceOf(orm, recipient, notice.eventKind, notice.urgency);
      const delay = quietDelaySeconds(now(), preference.timeZone, preference.quietStart, preference.quietEnd);
      if (delay > 0) {
        await orm.transaction(async (tx: any) => {
          await repo(sys(tx), parts.deliveries).updateOne(id, { dueAt: new Date(now().getTime() + delay * 1000) });
          await enqueue(tx, options.dispatch, { step: 'deliver', delivery: id }, { delaySeconds: delay });
        });
        return;
      }
    }
    const devicesRepo = repo(sys(orm), parts.pushDevices);
    const active = (
      await devicesRepo.findMany(
        { principal: { eq: recipient.id }, revokedAt: { isNull: true } },
        { limit: pushDeviceCap, count: false, orderBy: [{ field: 'lastSeenAt', desc: true }] }
      )
    ).rows;
    if (active.length === 0) {
      await orm.transaction((tx: any) => fallThrough(tx, { ...delivery, slot: channel.slot }, 'the recipient has no active push devices'));
      return;
    }
    const priority: WakePriority = notice?.urgency === 'urgent' ? 'urgent' : 'normal';
    let badge: number | undefined;
    if (!zeroMetadataWake) {
      const unread = await repo(sys(orm), parts.inbox).findMany({ recipient: { eq: recipient.id }, state: { eq: 'unread' } }, { limit: 1000, count: false });
      badge = unread.rows.length;
    }
    let succeeded = 0;
    let firstMessageId = '';
    let firstState: DeliveryState = 'sent';
    let lastDetail = 'all push device wakes failed';
    for (const device of active) {
      const rawToken = device.deviceToken;
      const handle = rawToken === null || rawToken === undefined ? '' : String(revealed(rawToken as string));
      if (!handle) {
        lastDetail = 'push device has no token';
        continue;
      }
      const platform = String(device.platform) as PushPlatform;
      // Structurally zero-plaintext OutboundWake (#932): carries only opaque
      // device handle, platform, fresh wakeId, coarse priority, optional badge,
      // and idempotencyKey.
      const wake: OutboundWake = {
        deviceHandle: handle,
        platform,
        wakeId: newId(),
        priority,
        ...(badge !== undefined ? { badge } : {}),
        idempotencyKey: `${String(id)}:${String(device.id)}`,
      };
      try {
        const result = await channel.adapter.sendWake(wake);
        if (result.tokenInvalid) {
          lastDetail = 'push device token invalid';
          await devicesRepo.updateOne(device.id, { revokedAt: now(), revokedReason: 'tokenInvalid' });
          continue;
        }
        if (result.state === 'failed') {
          lastDetail = 'push service reported failure';
          const failures = Number(device.failedDeliveries ?? 0) + 1;
          await devicesRepo.updateOne(device.id, failures >= pushDeviceFailureCap ? { failedDeliveries: failures, revokedAt: now(), revokedReason: 'failures' } : { failedDeliveries: failures });
          continue;
        }
        if (Number(device.failedDeliveries ?? 0) > 0) {
          await devicesRepo.updateOne(device.id, { failedDeliveries: 0 });
        }
        succeeded++;
        if (succeeded === 1) {
          firstMessageId = result.providerMessageId;
          firstState = result.state === 'queued' ? 'sent' : result.state;
        }
      } catch (err) {
        lastDetail = err instanceof Error ? err.message : String(err);
        log.warn('sendWake failed', { slot: channel.slot, delivery: String(id), device: String(device.id), detail: lastDetail });
        const failures = Number(device.failedDeliveries ?? 0) + 1;
        await devicesRepo.updateOne(device.id, failures >= pushDeviceFailureCap ? { failedDeliveries: failures, revokedAt: now(), revokedReason: 'failures' } : { failedDeliveries: failures });
      }
    }
    if (succeeded === 0) {
      await orm.transaction((tx: any) => fallThrough(tx, { ...delivery, slot: channel.slot }, lastDetail));
      return;
    }
    const deliveries = repo(sys(orm), parts.deliveries);
    await deliveries.updateOne(id, {
      state: firstState,
      slot: channel.slot,
      providerMessageId: firstMessageId || null,
      sentAt: now(),
      ...(firstState === 'delivered' ? { deliveredAt: now() } : {}),
    });
    if (channel.adapter.status && firstState !== 'delivered' && firstState !== 'read') {
      await orm.transaction((tx: any) => enqueue(tx, options.dispatch, { step: 'timeout', delivery: id }, { delaySeconds: timeoutSeconds }));
    } else if (!channel.adapter.status) {
      await deliveries.updateOne(id, { endedAt: now() });
    }
  };

  const deliver = async (id: string): Promise<void> => {
    const deliveries = repo(sys(orm), parts.deliveries);
    const delivery = await deliveries.findOne({ id: { eq: id } });
    if (!delivery || delivery.state !== 'queued') return;
    const notice = delivery.notice ? ((await repo(sys(orm), parts.inbox).findOne({ id: { eq: delivery.notice } })) as NoticeRow | null) : null;
    if (notice && (notice.state === 'acknowledged' || notice.state === 'done')) {
      await deliveries.updateOne(id, { state: 'acknowledged', acknowledgedAt: now(), endedAt: now() });
      return;
    }
    const kind = String(delivery.channelKind);
    const channel = await channelOfKind(kind, delivery.slot as string | null);
    if (!channel) {
      await orm.transaction((tx: any) => fallThrough(tx, delivery, `no ${kind} channel is up`));
      return;
    }
    const recipient = notice ? recipientOfNotice(notice) : undefined;
    // A notice's recipient is held to its record again at send time: one
    // who lost the record since the event reaches nothing.
    if (notice && recipient && notice.subjectTable && notice.subjectKey) {
      const readable = await reads(orm, recipient, { id: '', kind: notice.eventKind, table: String(notice.subjectTable), key: String(notice.subjectKey), payload: {}, at: 0 });
      if (!readable) {
        await deliveries.updateOne(id, { state: 'failed', detail: 'withheld', failedAt: now(), endedAt: now() });
        return;
      }
    }
    if (isWakeChannel(channel.adapter)) {
      await deliverWake(id, delivery, notice, recipient, channel);
      return;
    }
    const address = (delivery.address as string | null) ?? (recipient ? await addressOf(orm, recipient, kind) : undefined);
    if (!address) {
      await orm.transaction((tx: any) => fallThrough(tx, delivery, `the recipient has no verified ${addressKindOf(kind)} address`));
      return;
    }
    if (!channel.adapter.send) {
      await orm.transaction((tx: any) => fallThrough(tx, { ...delivery, slot: channel.slot }, `channel ${kind} implements no send`));
      return;
    }
    const text = notice ? render(notice, kind) : { subject: String(delivery.detail ?? ''), body: String(delivery.detail ?? '') };
    try {
      const sent = await channel.adapter.send({ to: address, subject: text.subject, body: text.body, ...(notice ? { reference: String(notice.reference) } : {}), idempotencyKey: String(id) });
      const state: DeliveryState = sent.state === 'queued' ? 'sent' : sent.state;
      await deliveries.updateOne(id, { state, slot: channel.slot, address, providerMessageId: sent.providerMessageId, sentAt: now(), ...(state === 'delivered' ? { deliveredAt: now() } : {}) });
      if (channel.adapter.status && state !== 'delivered' && state !== 'read') {
        await orm.transaction((tx: any) => enqueue(tx, options.dispatch, { step: 'timeout', delivery: id }, { delaySeconds: timeoutSeconds }));
      } else if (!channel.adapter.status) {
        await deliveries.updateOne(id, { endedAt: now() });
      }
    } catch (err) {
      const detail = err instanceof Error ? err.message : String(err);
      log.warn('send failed', { slot: channel.slot, delivery: String(id), detail });
      await orm.transaction((tx: any) => fallThrough(tx, { ...delivery, slot: channel.slot }, detail));
    }
  };

  const timeout = async (id: string): Promise<void> => {
    const delivery = await repo(sys(orm), parts.deliveries).findOne({ id: { eq: id } });
    if (!delivery || delivery.state !== 'sent') return;
    await orm.transaction((tx: any) => fallThrough(tx, delivery, `not delivered within ${timeoutSeconds} s`));
  };

  const escalate = async (noticeId: string): Promise<void> => {
    await orm.transaction(async (tx: any) => {
      const inbox = repo(sys(tx), parts.inbox);
      const notice = (await inbox.findOne({ id: { eq: noticeId } })) as NoticeRow | null;
      if (!notice || notice.state === 'acknowledged' || notice.state === 'done' || !notice.route) return;
      const routeRow = await repo(sys(tx), parts.routes).findOne({ id: { eq: notice.route } });
      const steps = (routeRow?.escalation as EscalationStep[] | null) ?? [];
      const index = Number(notice.escalation ?? 0);
      const step = steps[index];
      if (!step) return;
      await inbox.updateOne(notice.id, { escalation: index + 1 });
      const recipient = recipientOfNotice(notice);
      const deliveries = repo(sys(tx), parts.deliveries);
      const tried = (await deliveries.findMany({ notice: { eq: notice.id } }, { limit: 100, count: false })).rows;
      for (const channel of step.channels ?? []) {
        await queueDelivery(tx, notice, recipient, channel, tried.length + 1);
      }
      if (step.recipients?.length) {
        const event: RaisedEvent = { id: String(notice.eventId), kind: notice.eventKind, payload: (notice.payload as Values) ?? {}, at: now().getTime(), ...(notice.subjectTable ? { table: String(notice.subjectTable) } : {}), ...(notice.subjectKey ? { key: String(notice.subjectKey) } : {}) };
        await notifyAll(tx, await recipientsOf(tx, event, step.recipients), event, {}, 'urgent', String(notice.route));
      }
      const next = steps[index + 1];
      if (next) await enqueue(tx, options.dispatch, { step: 'escalate', notice: notice.id }, { delaySeconds: Math.max(0, next.afterSeconds) });
    });
  };

  const digest = async (recipientId: string): Promise<void> => {
    const inbox = repo(sys(orm), parts.inbox);
    const waiting = (await inbox.findMany({ recipient: { eq: recipientId }, urgency: { eq: 'digest' }, digestedAt: { isNull: true } }, { limit: 200, count: false, orderBy: [{ field: 'reference' }] })).rows as NoticeRow[];
    if (waiting.length === 0) return;
    const recipient = recipientOfNotice(waiting[0]!);
    const preference = await preferenceOf(orm, recipient, '*', 'digest');
    const channel = outward(preference.channels)[0];
    await orm.transaction(async (tx: any) => {
      await repo(sys(tx), parts.inbox).updateMany({ id: { in: waiting.map(notice => notice.id) } }, { digestedAt: now() });
      if (!channel) return;
      const deliveries = repo(sys(tx), parts.deliveries);
      const lines = waiting.map(n => `#${n.reference} ${n.title}`).join('\n');
      const delivery = await deliveries.createOne({ purpose: 'digest', recipient: recipient.id, channelKind: channel, attempt: 1, state: 'queued', detail: `Your digest\n${lines}` });
      await enqueue(tx, options.dispatch, { step: 'deliver', delivery: delivery.id });
    });
  };

  const scheduleSubscription = async (tx: any, id: string): Promise<void> => {
    if (!parts.subscriptions || !options.expand) throw new NotifierError('scheduleSubscription: the database declares no @notifier("subscriptions"), or the notifier has no expand');
    const subscriptions = repo(sys(tx), parts.subscriptions);
    const row = await subscriptions.findOne({ id: { eq: id } });
    if (!row || !row.enabled) return;
    const expansion = options.expand({ anchor: 'calendar', rule: row.rule, start: row.start, timeZone: row.timeZone, from: now().getTime() + 1000, limit: 1 });
    const at = expansion.occurrences[0]?.dueAt;
    if (at === undefined) return;
    await subscriptions.updateOne(id, { nextAt: new Date(at) });
    await enqueue(tx, options.dispatch, { step: 'brief', subscription: id }, { delaySeconds: Math.max(0, Math.ceil((at - now().getTime()) / 1000)) });
  };

  const brief = async (id: string): Promise<void> => {
    if (!parts.subscriptions) return;
    const row = await repo(sys(orm), parts.subscriptions).findOne({ id: { eq: id } });
    if (!row || !row.enabled) return;
    const recipient: RecipientRef = { kind: 'user', id: String(row.principal) };
    if (!(await isActiveMember(orm, recipient.id))) return;
    const def = definitionOf(String(row.subjectTable));
    let lines: string[] = [];
    if (def) {
      // The saved query runs as its recipient: a row they cannot read is
      // not in their brief.
      const as = orm.as(await readerOf(recipient));
      const rows = (await repo(as, tableMember(as, def.name)).findMany((row.filter as Values) ?? {}, { limit: 50, count: false })).rows;
      lines = rows.map(r => String(r[(row.titleField as string | null) ?? def.key] ?? r[def.key]));
    }
    await orm.transaction(async (tx: any) => {
      const deliveries = repo(sys(tx), parts.deliveries);
      for (const channel of outward((row.channels as string[]) ?? [])) {
        const address = await addressOf(tx, recipient, channel);
        const delivery = await deliveries.createOne({ purpose: 'digest', recipient: recipient.id, channelKind: channel, address: address ?? null, attempt: 1, state: 'queued', detail: `${row.name}\n${lines.join('\n') || 'Nothing to report.'}` });
        await enqueue(tx, options.dispatch, { step: 'deliver', delivery: delivery.id });
      }
      await repo(sys(tx), parts.subscriptions).updateOne(id, { lastSentAt: now() });
      await scheduleSubscription(tx, id);
    });
  };

  const handle = async (message: NoticeWork): Promise<void> => {
    // In no tenant a step finds no route of a tenant's under row-level security,
    // and would find every tenant's without it, and its event is lost (#923): it
    // fails instead, and its queue keeps it.
    const tenants = [parts.inbox, parts.deliveries, parts.routes].map(member => repo(orm, member).def).find(def => def.tenantScoped);
    if (tenants && ormTenantScope(orm).tenant === undefined) {
      throw new NotifierError(`the rows of ${tenants.name} are a tenant's, and the ${message.step} step names none; mark the @notifier("dispatch") queue @tenantScoped() as well`);
    }
    switch (message.step) {
      case 'route':
        return route(message.event as RaisedEvent);
      case 'raise':
        return raiseStep(message);
      case 'deliver':
        return deliverAny(String(message.delivery));
      case 'timeout':
        return timeout(String(message.delivery));
      case 'escalate':
        return escalate(String(message.notice));
      case 'digest':
        return digest(String(message.recipient));
      case 'brief':
        return brief(String(message.subscription));
      default:
        throw new NotifierError(`the dispatch queue holds a step the notifier does not take: ${String((message as { step?: unknown }).step)}`);
    }
  };

  /** Delivers a notice's delivery, or one of no notice (a digest, an echo, a code) to the address it holds or its recipient's. */
  const deliverAny = async (id: string): Promise<void> => {
    const deliveries = repo(sys(orm), parts.deliveries);
    const delivery = await deliveries.findOne({ id: { eq: id } });
    if (!delivery) return;
    if (delivery.notice) return deliver(id);
    if (delivery.state !== 'queued') return;
    const kind = String(delivery.channelKind);
    const channel = await channelOfKind(kind, delivery.slot as string | null);
    const address = (delivery.address as string | null) ?? (delivery.recipient ? await addressOf(orm, { kind: 'user', id: String(delivery.recipient) }, kind) : undefined);
    if (!channel || !address) {
      await deliveries.updateOne(id, { state: 'failed', detail: !channel ? `no ${kind} channel is up` : 'no address', failedAt: now(), endedAt: now() });
      return;
    }
    if (isWakeChannel(channel.adapter) || !channel.adapter.send) {
      await deliveries.updateOne(id, { state: 'failed', slot: channel.slot, detail: `wake channel ${kind} cannot carry plaintext content (#932)`, failedAt: now(), endedAt: now() });
      return;
    }
    const text = String(delivery.detail ?? '');
    const [subject, ...rest] = text.split('\n');
    try {
      const sent = await channel.adapter.send({ to: address, subject: subject ?? '', body: rest.length > 0 ? rest.join('\n') : text, idempotencyKey: String(id) });
      await deliveries.updateOne(id, { state: sent.state === 'queued' ? 'sent' : sent.state, slot: channel.slot, address, providerMessageId: sent.providerMessageId, sentAt: now(), endedAt: now() });
    } catch (err) {
      await deliveries.updateOne(id, { state: 'failed', slot: channel.slot, address, detail: err instanceof Error ? err.message : String(err), failedAt: now(), endedAt: now() });
    }
  };

  const workerQueue = (source: QueueSource): WorkerQueue => workerQueueOf(claimsOver(source, options.dispatch), message => handle(message as NoticeWork), limit => prune(limit));

  const prune = async (limit: number): Promise<number> => {
    const deliveries = repo(sys(orm), parts.deliveries);
    const before = new Date(now().getTime() - retentionDays * 86_400_000);
    const old = (await deliveries.findMany({ endedAt: { lt: before } }, { limit, count: false })).rows;
    if (old.length > 0) await deliveries.deleteMany({ id: { in: old.map(row => row.id) } });
    return old.length;
  };

  // ---- the inbox ----

  const ownNotice = async (db: any, recipient: RecipientRef, id: string): Promise<NoticeRow> => {
    const notice = (await repo(sys(db), parts.inbox).findOne({ id: { eq: id } })) as NoticeRow | null;
    if (!notice || sameId(notice.recipient) !== sameId(recipient.id)) throw new NotifierError('no such notice of the caller');
    return notice;
  };

  const acknowledgeIn = async (tx: any, notice: NoticeRow, via: string): Promise<void> => {
    await repo(sys(tx), parts.inbox).updateOne(notice.id, { state: 'acknowledged', acknowledgedAt: now(), acknowledgedVia: via });
    await acknowledgeDeliveries(tx, notice);
  };

  /** Acknowledges notice's deliveries that have not ended, in one write. */
  const acknowledgeDeliveries = async (tx: any, notice: NoticeRow): Promise<void> => {
    await repo(sys(tx), parts.deliveries).updateMany({ notice: { eq: notice.id }, state: { in: OPEN_DELIVERY_STATES } }, { state: 'acknowledged', acknowledgedAt: now(), endedAt: now() });
  };

  // ---- identities ----

  const identitiesRepo = (db: any): RepositoryShape => {
    if (!parts.identities) throw new NotifierError('the database declares no @channelIdentities table');
    return repo(sys(db), parts.identities);
  };

  const resolveSender = async (kind: 'email' | 'phone' | 'handle', address: string): Promise<ChannelIdentityRow[]> => {
    const rows = (await identitiesRepo(orm).findMany({ kind: { eq: kind }, address: { eq: normaliseAddress(kind, address) }, trust: { in: ['verified', 'entered'] }, revokedAt: { isNull: true } }, { limit: 10, count: false })).rows;
    return rows as unknown as ChannelIdentityRow[];
  };

  const identitiesOf = async (principal: RecipientRef, kind?: 'email' | 'phone' | 'handle'): Promise<ChannelIdentityRow[]> => {
    const filter: Values = {
      principalKind: { eq: principal.kind },
      principal: { eq: principal.id },
      trust: { in: ['verified', 'entered'] },
      revokedAt: { isNull: true },
      ...(kind ? { kind: { eq: kind } } : {}),
    };
    const rows = (await identitiesRepo(orm).findMany(filter, { limit: 50, count: false })).rows as unknown as ChannelIdentityRow[];
    return rows.filter(r => !r.optedOutAt);
  };

  const deliverDirect = async (input: DirectDeliveryInput): Promise<DirectDeliveryResult> => {
    const channel = await channelOfKind(input.channel);
    const deliveries = repo(sys(orm), parts.deliveries);
    const row = await deliveries.createOne({ purpose: input.purpose ?? 'code', recipient: input.recipient ?? null, channelKind: input.channel, address: input.to, attempt: 1, state: 'queued' });
    if (!channel) {
      await deliveries.updateOne(row.id, { state: 'failed', detail: `no ${input.channel} channel is up`, failedAt: now(), endedAt: now() });
      throw new NotifierError(`no ${input.channel} channel is up`);
    }
    if (isWakeChannel(channel.adapter) || !channel.adapter.send) {
      await deliveries.updateOne(row.id, { state: 'failed', slot: channel.slot, detail: `wake channel ${input.channel} cannot carry plaintext content (#932)`, failedAt: now(), endedAt: now() });
      throw new NotifierError(`wake channel ${input.channel} cannot carry plaintext content (#932)`);
    }
    try {
      const sent = await channel.adapter.send({
        to: input.to,
        subject: input.subject ?? '',
        body: input.body,
        idempotencyKey: String(row.id),
        ...(input.threadId ? { threadId: input.threadId } : {}),
        ...(input.isGroup ? { isGroup: true } : {}),
        ...(input.inReplyTo ? { inReplyTo: input.inReplyTo } : {}),
        ...(input.replyTo ? { replyTo: input.replyTo } : {}),
      });
      await deliveries.updateOne(row.id, { state: sent.state === 'queued' ? 'sent' : sent.state, slot: channel.slot, providerMessageId: sent.providerMessageId, sentAt: now(), endedAt: now() });
      return {
        deliveryId: String(row.id),
        providerMessageId: sent.providerMessageId,
        state: sent.state,
        channel: input.channel,
        slot: channel.slot,
        to: input.to,
        ...(input.threadId ? { threadId: input.threadId } : {}),
      };
    } catch (err) {
      await deliveries.updateOne(row.id, { state: 'failed', slot: channel.slot, detail: err instanceof Error ? err.message : String(err), failedAt: now(), endedAt: now() });
      throw err;
    }
  };

  const sendDirect = async (input: DirectDeliveryInput): Promise<string> => (await deliverDirect(input)).deliveryId;

  const channelKindOfAddress = (kind: string): string => Object.entries(addressKinds).find(([, a]) => a === kind)?.[0] ?? kind;

  const startVerification = async (id: string, purpose: 'verify' | 'reset' = 'verify'): Promise<void> => {
    const identities = identitiesRepo(orm);
    const identity = await identities.findOne({ id: { eq: id } });
    if (!identity) throw new NotifierError('no such channel identity');
    const code = randomCode();
    await identities.updateOne(id, { codeHash: codeHash(code), codePurpose: purpose, codeExpiresAt: new Date(now().getTime() + CODE_TTL_SECONDS * 1000), codeAttempts: 0 });
    await sendDirect({
      channel: channelKindOfAddress(String(identity.kind)),
      to: String(identity.address),
      subject: purpose === 'reset' ? 'Your password reset code' : 'Your verification code',
      body: purpose === 'reset' ? `Your password reset code is ${code}. It expires in ${CODE_TTL_SECONDS / 60} minutes.` : `Your code is ${code}. Reply with it to confirm this address.`,
      recipient: String(identity.principal),
      purpose: 'code',
    });
  };

  /** Checks code against identity's pending code of purpose; a wrong one counts, and the last attempt spends it. */
  const checkCode = async (identity: Values, code: string, purpose: string): Promise<boolean> => {
    const identities = identitiesRepo(orm);
    if (identity.codePurpose !== purpose || !identity.codeHash || !identity.codeExpiresAt) return false;
    if (new Date(identity.codeExpiresAt as string).getTime() < now().getTime()) return false;
    if (identity.codeHash !== codeHash(code)) {
      const attempts = Number(identity.codeAttempts ?? 0) + 1;
      await identities.updateOne(identity.id, attempts >= CODE_ATTEMPTS ? { codeHash: null, codePurpose: null, codeExpiresAt: null, codeAttempts: attempts } : { codeAttempts: attempts });
      return false;
    }
    // A code answered verifies the address now, an identity that lapsed
    // (D157) among them, whose grants ended before this.
    await identities.updateOne(identity.id, { codeHash: null, codePurpose: null, codeExpiresAt: null, codeAttempts: 0, trust: 'verified', verifiedAt: now() });
    return true;
  };

  // ---- replies ----

  const trustOf = async (channel: string): Promise<{ level: string; permissions: readonly string[] | null }> => {
    if (!parts.trust) return { level: 'low', permissions: [] };
    const row = await repo(sys(orm), parts.trust).findOne({ channelKind: { eq: channel } });
    // A channel kind with no row of its own is low: a reply on it
    // acknowledges and runs nothing else.
    if (!row) return { level: 'low', permissions: [] };
    return { level: String(row.level), permissions: (row.permissions as string[] | null) ?? null };
  };

  const record = async (db: any, values: Values): Promise<string | undefined> => {
    if (!parts.replies) return undefined;
    const row = await repo(sys(db), parts.replies).createOne(values);
    return String(row.id);
  };

  const echo = async (input: ReplyInput, address: string, text: string, recipient?: string): Promise<void> => {
    try {
      const channel = await channelOfKind(input.channel, input.slot);
      if (!channel || isWakeChannel(channel.adapter) || !channel.adapter.send) return;
      const deliveries = repo(sys(orm), parts.deliveries);
      const row = await deliveries.createOne({ purpose: 'echo', recipient: recipient ?? null, channelKind: input.channel, slot: channel.slot, address, attempt: 1, state: 'queued' });
      const sent = await channel.adapter.send({ to: address, body: text, idempotencyKey: String(row.id) });
      await deliveries.updateOne(row.id, { state: sent.state === 'queued' ? 'sent' : sent.state, providerMessageId: sent.providerMessageId, sentAt: now(), endedAt: now() });
    } catch (err) {
      log.warn('echo failed', { detail: err instanceof Error ? err.message : String(err) });
    }
  };

  const actionOf = (kind: string, verb: string): ReplyAction | undefined => options.replies?.[kind]?.[verb] ?? options.replies?.['*']?.[verb];
  /** Whether verb is a reply action's of any kind, which the keyword reader takes. */
  const keywordVerb = (verb: string): boolean => Object.values(options.replies ?? {}).some(actions => Object.hasOwn(actions, verb));

  const interpreter = createReplyInterpreter({
    ...(options.interpret ? { agent: options.interpret.agent } : {}),
    ...(options.agents ? { request: (tx: any, input: Readonly<Record<string, unknown>> & { readonly agent: string }) => options.agents!.request(tx, input) } : {}),
    orm,
    inbox: db => repo(sys(db), parts.inbox),
    ...(parts.replies ? { replies: (db: any) => repo(sys(db), parts.replies) } : {}),
    ...(parts.identities ? { identities: (db: any) => repo(sys(db), parts.identities) } : {}),
    record,
    echo,
    trustOf,
    actionOf,
    acknowledgeIn,
    acknowledgeDeliveries,
    replyAllows,
    narrowedPermissions,
    sameId,
    now,
  });

  const reply = async (input: ReplyInput): Promise<ReplyOutcome> => {
    if (await hasWakeChannelOfKind(input.channel)) {
      throw new NotifierError(`wake channel "${input.channel}" does not accept replies (#932)`);
    }
    const addressKind = addressKindOf(input.channel);
    const address = normaliseAddress(addressKind, input.from);
    const text = input.body.trim();
    const base = {
      receivedAt: input.receivedAt ?? now(),
      channelKind: input.channel,
      slot: input.slot ?? null,
      address,
      providerMessageId: input.providerMessageId ?? null,
      body: input.body,
      interpreter: 'keyword',
    };
    const identities = await resolveSender(addressKind, address);
    if (identities.length === 0) {
      // An address with a code pending verifies by replying with it.
      if (parts.identities && looksLikeCode(text)) {
        const pending = (await identitiesRepo(orm).findMany({ kind: { eq: addressKind }, address: { eq: address }, codePurpose: { eq: 'verify' }, revokedAt: { isNull: true } }, { limit: 10, count: false })).rows;
        for (const identity of pending) {
          if (await checkCode(identity, text, 'verify')) {
            const id = await record(orm, { ...base, identity: identity.id, principal: identity.principal, verb: 'verify', outcome: 'done' });
            await echo(input, address, 'This address is confirmed.', String(identity.principal));
            return { outcome: 'verified', ...(id ? { reply: id } : {}), verb: 'verify', principal: { kind: identity.principalKind as RecipientRef['kind'], id: String(identity.principal), ...(identity.principalTable ? { table: String(identity.principalTable) } : {}) } };
          }
        }
      }
      const id = await record(orm, { ...base, outcome: 'unknown', detail: 'no verified identity holds the address' });
      return { outcome: 'unknown', ...(id ? { reply: id } : {}) };
    }
    const principals = new Set(identities.map(i => `${i.principalKind}:${sameId(i.principal)}`));
    if (principals.size !== 1) {
      const id = await record(orm, { ...base, outcome: 'ambiguous', detail: 'the address resolves to more than one principal' });
      return { outcome: 'ambiguous', ...(id ? { reply: id } : {}), detail: 'the address resolves to more than one principal' };
    }
    const identity = identities[0]!;
    const recipient: RecipientRef = { kind: identity.principalKind as RecipientRef['kind'], id: String(identity.principal), ...(identity.principalTable ? { table: identity.principalTable } : {}) };
    const withIdentity = { ...base, identity: identity.id, principal: identity.principal };
    const read = readReply(text);
    const verb = read.verb;
    // A reply no keyword reads may name its notice anywhere, as #142, when
    // an agent run would interpret it.
    const interpretable = !read.ack && !read.undo && !keywordVerb(verb) && interpreter.takes(identity, recipient);
    const reference = read.reference ?? (interpretable ? referenceInText(text) : undefined);
    const words = read.args;
    const refuse = async (outcome: ReplyOutcome['outcome'], detail: string, extra: Values = {}): Promise<ReplyOutcome> => {
      const id = await record(orm, { ...withIdentity, verb, ...(reference !== undefined ? { reference } : {}), outcome, detail, ...extra });
      await echo(input, address, detail, recipient.id);
      return { outcome, ...(id ? { reply: id } : {}), verb, detail, echo: detail, principal: recipient, ...(extra.notice ? { notice: String(extra.notice) } : {}) };
    };

    if (read.undo) {
      if (reference === undefined || !parts.replies) return refuse('ambiguous', 'Reply UNDO and the reference number.');
      const notice = (await repo(sys(orm), parts.inbox).findOne({ recipient: { eq: recipient.id }, reference: { eq: reference } })) as NoticeRow | null;
      if (!notice) return refuse('refused', `No notice ${reference} is yours.`);
      const done = (await repo(sys(orm), parts.replies).findMany({ notice: { eq: notice.id }, principal: { eq: recipient.id }, outcome: { eq: 'done' }, undoneAt: { isNull: true } }, { limit: 1, count: false, orderBy: [{ field: 'receivedAt', desc: true }] })).rows[0];
      if (!done) return refuse('refused', `Nothing to undo on ${reference}.`, { notice: notice.id });
      return runUndo(input, address, recipient, withIdentity, notice, done);
    }

    // Which notice it answers: the one it names, or the one waiting.
    const inbox = repo(sys(orm), parts.inbox);
    let notice: NoticeRow | null = null;
    if (reference !== undefined) {
      notice = (await inbox.findOne({ recipient: { eq: recipient.id }, reference: { eq: reference } })) as NoticeRow | null;
      if (!notice) return refuse('refused', `No notice ${reference} is yours.`);
    } else {
      const deliveries = repo(sys(orm), parts.deliveries);
      const open = (await inbox.findMany({ recipient: { eq: recipient.id }, state: { in: ['unread', 'read'] } }, { limit: 50, count: false, orderBy: [{ field: 'reference', desc: true }] })).rows as NoticeRow[];
      const waiting: NoticeRow[] = [];
      for (const candidate of open) {
        const sent = await deliveries.findOne({ notice: { eq: candidate.id }, channelKind: { eq: input.channel }, address: { eq: address } });
        if (sent) waiting.push(candidate);
      }
      if (waiting.length !== 1) {
        if (waiting.length === 0 && input.silentIfUnmatched) {
          return { outcome: 'unmatched', principal: recipient, detail: 'Nothing is waiting on you here.' };
        }
        return refuse('ambiguous', waiting.length === 0 ? 'Nothing is waiting on you here.' : `Name the reference: ${waiting.map(n => `#${n.reference}`).join(', ')}.`);
      }
      notice = waiting[0]!;
    }

    const trust = await trustOf(input.channel);
    // An identity entered by hand runs at the lowest trust: it
    // acknowledges and runs nothing else.
    const cap = identity.trust === 'entered' ? [] : trust.permissions;
    const held = await permissionsOf(recipient);
    const principal = await withStanding(orm, { subject: recipient.id, kind: recipient.kind, permissions: narrowedPermissions(held, cap) });

    if (read.ack) {
      if (notice.state === 'acknowledged' || notice.state === 'done') return refuse('refused', `${notice.reference} is acknowledged already.`, { notice: notice.id });
      let id: string | undefined;
      await orm.transaction(async (tx: any) => {
        await acknowledgeIn(tx, notice!, input.channel);
        id = await record(tx, { ...withIdentity, verb: 'ack', notice: notice!.id, reference: notice!.reference, outcome: 'done', undo: { previous: notice!.state } });
      });
      const said = `Acknowledged ${notice.reference}: ${notice.title}. Reply UNDO ${notice.reference} to undo.`;
      await echo(input, address, said, recipient.id);
      return { outcome: 'done', ...(id ? { reply: id } : {}), notice: notice.id, verb: 'ack', echo: said, principal: recipient };
    }

    const action = actionOf(notice.eventKind, verb);
    // Words no keyword reads, from a verified identity: an agent run interprets them (#602).
    if (!action && interpretable && interpreter.takes(identity, recipient, notice)) return interpreter.hand({ reply: input, address, recipient, withIdentity, notice, text });
    if (!action) return refuse('refused', `"${verb}" is no reply ${notice.reference} takes.`, { notice: notice.id });
    if (action.permission && !replyAllows(held, cap, action.permission)) {
      const detail = held.some(h => covers(h, action.permission!))
        ? `A reply by ${input.channel} may not ${verb}: its trust is ${identity.trust === 'entered' ? 'entered by hand' : trust.level}. Use the app.`
        : `You may not ${verb} ${notice.reference}.`;
      return refuse('refused', detail, { notice: notice.id });
    }
    let id: string | undefined;
    try {
      await withCaller(principal, () =>
        orm.transaction(async (tx: any) => {
          const acting = tx.withBehaviorCaller({ subject: principal.subject, permissions: principal.permissions, channel: input.channel });
          const data = await action.run({ tx: acting, notice: notice!, principal, args: words, channel: input.channel });
          await repo(sys(tx), parts.inbox).updateOne(notice!.id, { state: 'done', acknowledgedAt: notice!.acknowledgedAt ?? now(), acknowledgedVia: input.channel });
          await acknowledgeDeliveries(tx, notice!);
          id = await record(tx, { ...withIdentity, verb, notice: notice!.id, reference: notice!.reference, outcome: 'done', undo: action.undo ? { data: data ?? null, previous: notice!.state } : null });
        })
      );
    } catch (err) {
      return refuse('failed', `${verb} ${notice.reference} failed: ${err instanceof Error ? err.message : String(err)}`, { notice: notice.id });
    }
    const said = `${action.describe ?? `Done: ${verb}`} ${notice.reference}: ${notice.title}.${action.undo ? ` Reply UNDO ${notice.reference} to undo.` : ' This cannot be undone here.'}`;
    await echo(input, address, said, recipient.id);
    return { outcome: 'done', ...(id ? { reply: id } : {}), notice: notice.id, verb, echo: said, principal: recipient };
  };

  const runUndo = async (input: ReplyInput, address: string, recipient: RecipientRef, withIdentity: Values, notice: NoticeRow, done: Values): Promise<ReplyOutcome> => {
    const undo = done.undo as { data?: unknown; previous?: string } | null;
    const held = await permissionsOf(recipient);
    const trust = await trustOf(input.channel);
    const principal = await withStanding(orm, { subject: recipient.id, kind: recipient.kind, permissions: narrowedPermissions(held, trust.permissions) });
    const verb = String(done.verb);
    const action = verb === 'ack' ? undefined : actionOf(notice.eventKind, verb);
    if (!undo || (verb !== 'ack' && !action?.undo)) {
      const id = await record(orm, { ...withIdentity, verb: UNDO_VERB, notice: notice.id, reference: notice.reference, outcome: 'refused', detail: `${verb} cannot be undone here` });
      return { outcome: 'refused', ...(id ? { reply: id } : {}), notice: notice.id, verb: UNDO_VERB, principal: recipient };
    }
    let id: string | undefined;
    await withCaller(principal, () =>
      orm.transaction(async (tx: any) => {
        if (action?.undo) {
          await action.undo({ tx: tx.withBehaviorCaller({ subject: principal.subject, permissions: principal.permissions, channel: input.channel }), notice, principal, args: [], channel: input.channel }, undo.data);
        }
        await repo(sys(tx), parts.inbox).updateOne(notice.id, { state: undo.previous ?? 'read', acknowledgedAt: null, acknowledgedVia: null });
        await repo(sys(tx), parts.replies).updateOne(done.id, { undoneAt: now() });
        id = await record(tx, { ...withIdentity, verb: UNDO_VERB, notice: notice.id, reference: notice.reference, outcome: 'done' });
      })
    );
    const said = `Undone: ${verb} ${notice.reference}.`;
    await echo(input, address, said, recipient.id);
    return { outcome: 'done', ...(id ? { reply: id } : {}), notice: notice.id, verb: UNDO_VERB, echo: said, principal: recipient };
  };

  // ---- push devices and wake pull (#932) ----

  const pushDevicesRepo = (db: any): RepositoryShape => {
    if (!parts.pushDevices) throw new NotifierError('the database declares no @notifier("pushDevices") table');
    return repo(sys(db), parts.pushDevices);
  };

  const registerPushDevice = async (recipient: RecipientRef, input: RegisterPushDeviceInput): Promise<PushDeviceRegistration> => {
    if (!PUSH_PLATFORMS.includes(input.platform)) {
      throw new NotifierError(`platform must be one of ${PUSH_PLATFORMS.join(', ')}; got ${JSON.stringify(input.platform)}`);
    }
    const token = typeof input.deviceToken === 'string' ? input.deviceToken.trim() : '';
    if (!token) throw new NotifierError('deviceToken is required');
    const tokenHash = sha256Hex(token);
    const at = now();
    return orm.transaction(async (tx: any) => {
      const devices = pushDevicesRepo(tx);
      // 1. Rotate an existing device in place when its wakeCapability is presented.
      if (input.wakeCapability && input.wakeCapability.trim() !== '') {
        const capHash = sha256Hex(input.wakeCapability.trim());
        const existing = await devices.findOne({ principal: { eq: recipient.id }, wakeCapabilityHash: { eq: capHash }, revokedAt: { isNull: true } });
        if (existing) {
          // If another active row holds the new token, revoke it so one token belongs to one device.
          const clash = (await devices.findMany({ deviceTokenHash: { eq: tokenHash }, revokedAt: { isNull: true } }, { limit: 20, count: false })).rows;
          for (const row of clash) {
            if (sameId(row.id) !== sameId(existing.id)) {
              await devices.updateOne(row.id, { revokedAt: at, revokedReason: 'reassigned' });
            }
          }
          const updated = await devices.updateOne(existing.id, {
            platform: input.platform,
            deviceToken: token,
            deviceTokenHash: tokenHash,
            ...(input.keyAttestation !== undefined ? { keyAttestation: input.keyAttestation } : {}),
            ...(input.session !== undefined ? { session: input.session } : {}),
            lastSeenAt: at,
            failedDeliveries: 0,
          });
          return {
            id: String(updated.id),
            platform: String(updated.platform) as PushPlatform,
            lastSeenAt: new Date(updated.lastSeenAt as string | Date),
            createdAt: new Date(updated.createdAt as string | Date),
          };
        }
      }
      // 2. Check if this device token is already registered and active.
      const matching = (await devices.findMany({ deviceTokenHash: { eq: tokenHash }, revokedAt: { isNull: true } }, { limit: 20, count: false })).rows;
      let ownExisting: Values | undefined;
      for (const row of matching) {
        if (sameId(row.principal) === sameId(recipient.id) && !ownExisting) {
          ownExisting = row;
        } else {
          // Shared device or reassigned token: revoke the previous owner's binding.
          await devices.updateOne(row.id, { revokedAt: at, revokedReason: 'reassigned' });
        }
      }
      if (ownExisting) {
        const updated = await devices.updateOne(ownExisting.id, {
          platform: input.platform,
          deviceToken: token,
          ...(input.keyAttestation !== undefined ? { keyAttestation: input.keyAttestation } : {}),
          ...(input.session !== undefined ? { session: input.session } : {}),
          lastSeenAt: at,
          failedDeliveries: 0,
        });
        return {
          id: String(updated.id),
          platform: String(updated.platform) as PushPlatform,
          lastSeenAt: new Date(updated.lastSeenAt as string | Date),
          createdAt: new Date(updated.createdAt as string | Date),
        };
      }
      // 3. Register a new device with a fresh opaque wake capability returned once.
      const wakeCapability = randomCapability();
      const created = await devices.createOne({
        principal: recipient.id,
        platform: input.platform,
        deviceToken: token,
        deviceTokenHash: tokenHash,
        wakeCapabilityHash: sha256Hex(wakeCapability),
        keyAttestation: input.keyAttestation ?? null,
        session: input.session ?? null,
        lastSeenAt: at,
        failedDeliveries: 0,
        createdAt: at,
      });
      // 4. Enforce per-principal active device cap by LRU-evicting oldest unseen devices.
      const active = (
        await devices.findMany(
          { principal: { eq: recipient.id }, revokedAt: { isNull: true } },
          { limit: pushDeviceCap + 50, count: false, orderBy: [{ field: 'lastSeenAt', desc: true }, { field: 'createdAt', desc: true }] }
        )
      ).rows;
      if (active.length > pushDeviceCap) {
        for (const excess of active.slice(pushDeviceCap)) {
          if (sameId(excess.id) === sameId(created.id)) continue;
          await devices.updateOne(excess.id, { revokedAt: at, revokedReason: 'evicted' });
        }
      }
      return {
        id: String(created.id),
        platform: String(created.platform) as PushPlatform,
        wakeCapability,
        lastSeenAt: new Date(created.lastSeenAt as string | Date),
        createdAt: new Date(created.createdAt as string | Date),
      };
    });
  };

  const revokePushDevice = async (recipient: RecipientRef, id: string, reason = 'user'): Promise<void> => {
    const devices = pushDevicesRepo(orm);
    const device = await devices.findOne({ id: { eq: id } });
    if (!device || sameId(device.principal) !== sameId(recipient.id)) {
      throw new NotifierError('no such push device of the caller');
    }
    if (device.revokedAt == null) {
      await devices.updateOne(device.id, { revokedAt: now(), revokedReason: reason });
    }
  };

  const revokeSessionPushDevices = async (sessionId: string): Promise<number> => {
    if (!parts.pushDevices || !sessionId) return 0;
    const devices = pushDevicesRepo(orm);
    const active = (await devices.findMany({ session: { eq: sessionId }, revokedAt: { isNull: true } }, { limit: 1000, count: false })).rows;
    if (active.length === 0) return 0;
    const at = now();
    await devices.updateMany({ id: { in: active.map(row => row.id) } }, { revokedAt: at, revokedReason: 'signout' });
    return active.length;
  };

  const revokePrincipalPushDevices = async (principalId: string, keepSessionId?: string): Promise<number> => {
    if (!parts.pushDevices || !principalId) return 0;
    const devices = pushDevicesRepo(orm);
    const active = (await devices.findMany({ principal: { eq: principalId }, revokedAt: { isNull: true } }, { limit: 1000, count: false })).rows;
    const targets = keepSessionId ? active.filter(row => String(row.session ?? '') !== keepSessionId) : active;
    if (targets.length === 0) return 0;
    const at = now();
    await devices.updateMany({ id: { in: targets.map(row => row.id) } }, { revokedAt: at, revokedReason: 'signout' });
    return targets.length;
  };

  const pullInboxSince = async (recipient: RecipientRef, opts: PullInboxSinceOptions = {}): Promise<PullInboxSinceResult> => {
    const rawCursor = opts.cursor?.trim() ?? '';
    let cursorRef = 0;
    if (rawCursor !== '') {
      if (!/^\d+$/u.test(rawCursor)) throw new NotifierError(`cursor must be a non-negative integer; got ${JSON.stringify(rawCursor)}`);
      cursorRef = Number(rawCursor);
    }
    const limit = Math.min(200, Math.max(1, opts.limit ?? 50));
    const principal = opts.principal ?? (await readerOf(recipient));
    const inbox = repo(sys(orm), parts.inbox);
    const notices: NoticeRow[] = [];
    let lastRef = cursorRef;
    let hasMore = false;
    const batchSize = Math.min(200, Math.max(limit * 2, 50));
    while (notices.length < limit) {
      const batch = (
        await inbox.findMany(
          { recipient: { eq: recipient.id }, reference: { gt: lastRef } },
          { limit: batchSize, count: false, orderBy: [{ field: 'reference' }] }
        )
      ).rows as NoticeRow[];
      if (batch.length === 0) break;
      for (let i = 0; i < batch.length; i++) {
        const candidate = batch[i]!;
        const refNum = Number(candidate.reference ?? 0);
        // Re-verify underlying record visibility as the authenticated caller
        // (@audience, @team, @accessGrants) at pull time (#932).
        const subjectTable = candidate.subjectTable ? String(candidate.subjectTable) : undefined;
        const subjectKey = candidate.subjectKey !== null && candidate.subjectKey !== undefined ? String(candidate.subjectKey) : undefined;
        if (subjectTable && subjectKey) {
          const visible = await readsAs(orm, principal, subjectTable, subjectKey);
          if (!visible) {
            lastRef = refNum;
            continue;
          }
        }
        if (notices.length >= limit) {
          hasMore = true;
          break;
        }
        notices.push(candidate);
        lastRef = refNum;
      }
      if (hasMore || batch.length < batchSize) break;
    }
    return { notices, cursor: String(lastRef), hasMore };
  };

  const slotChannel = async (slot: string): Promise<Channel> => {
    const channel = (await channelsOf()).find(c => c.slot === slot);
    if (!channel) throw new NotifierError(`slot ${slot} is no channel of this environment`);
    return channel;
  };

  const order: Readonly<Record<string, number>> = { queued: 0, sent: 1, delivered: 2, read: 3, failed: 4, acknowledged: 5 };

  return {
    hasPushDevices: parts.pushDevices !== undefined,
    raise,
    async fromBehaviorEvent(tx, table, member, event) {
      if (options.onBehaviorEvent) {
        const handled = await options.onBehaviorEvent(tx, table, member, event, {
          raise,
          ...(options.agents ? { agents: options.agents } : {}),
        });
        if (handled !== undefined) return handled;
      }
      return raiseIn(tx, { table, key: event.key, kind: `${member}.${event.kind}`, payload: (event.payload as Values | undefined) ?? {} }, true);
    },
    async cleared(tx, message) {
      return raiseIn(tx, { table: message.holderTable, key: message.holderKey, kind: 'reference.cleared', payload: { targetTable: message.targetTable, targetKey: message.targetKey, role: message.role } }, true);
    },
    async mentioned(message, id) {
      const table = String(message.rowTable);
      if (mentionsDefinitionOf(orm, table) === undefined) throw new NotifierError(`${table} is marked no @mentions`);
      await orm.transaction(async (tx: any) => {
        const still = new Set((await mentionedPeople(tx, table, message.rowKey)).map(sameId));
        const people = (message.people ?? []).map(sameId).filter(person => still.has(person));
        const readers = await peopleWhoRead(tx, table, message.rowKey, people, now());
        for (const person of people) {
          if (!readers.has(person)) continue;
          const payload = { author: message.writer ? sameId(message.writer) : null, subjects: [person] };
          await raiseIn(tx, { table, key: sameId(message.rowKey), kind: mentionEventKind(table), payload, id: mentionEventId(id, person) }, true);
        }
      });
    },
    handle,
    workerQueue,
    reply,
    async inbound(slot, request) {
      const channel = await slotChannel(slot);
      if (isWakeChannel(channel.adapter)) {
        throw new NotifierError(`wake channel "${channel.kind}" does not accept inbound replies (#932)`);
      }
      if (!channel.adapter.inbound) return [];
      const messages: readonly InboundMessage[] = await channel.adapter.inbound(request);
      const out: ReplyOutcome[] = [];
      for (const message of messages) {
        out.push(await reply({ channel: channel.kind, slot, from: message.from, body: message.body, receivedAt: message.receivedAt, providerMessageId: message.providerMessageId }));
      }
      return out;
    },
    async statuses(slot, request) {
      const channel = await slotChannel(slot);
      if (!channel.adapter.status) return 0;
      const deliveries = repo(sys(orm), parts.deliveries);
      let moved = 0;
      for (const status of await channel.adapter.status(request)) {
        const delivery = await deliveries.findOne({ providerMessageId: { eq: status.providerMessageId } });
        if (!delivery || ended(String(delivery.state)) || order[status.state]! <= order[String(delivery.state)]!) continue;
        if (status.state === 'failed') {
          await orm.transaction((tx: any) => fallThrough(tx, delivery, status.detail ?? 'the service reported a failure'));
        } else {
          await deliveries.updateOne(delivery.id, { state: status.state, ...(status.state === 'delivered' ? { deliveredAt: status.at } : {}), ...(status.state === 'read' ? { readAt: status.at, endedAt: status.at } : {}) });
        }
        moved++;
      }
      return moved;
    },
    async checkHealth() {
      const out = [];
      for (const channel of await channelsOf()) {
        health.delete(channel.slot);
        const result = await healthOf(channel);
        out.push({ slot: channel.slot, kind: channel.kind, ok: result.ok, ...(result.detail ? { detail: result.detail } : {}) });
      }
      return out;
    },
    async inbox(recipient, opts = {}) {
      const filter: Values = { recipient: { eq: recipient.id }, ...(opts.state ? { state: { in: opts.state } } : {}) };
      return (await repo(sys(orm), parts.inbox).findMany(filter, { limit: opts.limit ?? 50, count: false, orderBy: [{ field: 'reference', desc: true }] })).rows as NoticeRow[];
    },
    pullInboxSince,
    async markRead(recipient, id) {
      const notice = await ownNotice(orm, recipient, id);
      if (notice.state === 'unread') await repo(sys(orm), parts.inbox).updateOne(notice.id, { state: 'read', readAt: now() });
    },
    async acknowledge(recipient, id, via = INAPP) {
      const notice = await ownNotice(orm, recipient, id);
      if (notice.state === 'acknowledged' || notice.state === 'done') return;
      await orm.transaction((tx: any) => acknowledgeIn(tx, notice, via));
    },
    registerPushDevice,
    revokePushDevice,
    revokeSessionPushDevices,
    revokePrincipalPushDevices,
    async addIdentity(input) {
      const row = await identitiesRepo(orm).createOne({
        kind: input.kind,
        address: normaliseAddress(input.kind, input.address),
        principalKind: input.principal.kind,
        principalTable: input.principal.table ?? null,
        principal: input.principal.id,
        trust: input.trust ?? 'unverified',
        ...(input.trust === 'entered' ? { verifiedAt: now() } : {}),
      });
      return row as unknown as ChannelIdentityRow;
    },
    startVerification,
    async confirmIdentity(id, code) {
      const identity = await identitiesRepo(orm).findOne({ id: { eq: id } });
      return identity ? checkCode(identity, code, 'verify') : false;
    },
    resolveSender,
    identitiesOf,
    sendDirect,
    deliverDirect,
    scheduleSubscription,
    prune,
    replyTool: interpreter.tool,
    replyRunEnded: input => interpreter.ended(input),
  };
}

/** What passwordReset takes: the identity service's store and its reset (D81), and the notifier that sends the code. */
export interface PasswordResetOptions {
  readonly notifier: Notifier;
  /** The database's ORM, whose channel identities the code is held on. */
  readonly orm: any;
  /** The identity service (./identity), whose store finds a login and whose resetPassword writes the new password. */
  readonly identity: {
    readonly store: { findLogin(login: string): Promise<{ readonly user: { readonly id: string } }> };
    resetPassword(userId: string, password: string): Promise<void>;
    /** Throws for a service that takes no passwords, which has nothing to reset. */
    requirePasswords?(): void;
  };
}

/**
 * Password reset over a channel (D81, D153): request sends a code to the
 * email address the login names, through the email adapter, held on the
 * user's email channel identity; complete checks it and writes the new
 * password, which ends every session of the user, and marks the address
 * verified, since its owner proved they read it. request answers alike
 * for a login that does not exist, so it tells no one which do. An
 * identity service without passwords has nothing to reset: both answer its
 * 403 forbidden, and request sends no code.
 */
export function passwordReset(options: PasswordResetOptions) {
  const identitiesOf = (): RepositoryShape => {
    const member = repositoriesOf<RepositoryShape>(options.orm).find(([, r]) => r.def.notifier === 'channelIdentities')?.[0];
    if (!member) throw new NotifierError('passwordReset: the database declares no @channelIdentities table');
    return (options.orm.asSystem() as Record<string, RepositoryShape>)[member]!;
  };
  const identityOf = async (login: string): Promise<Values | undefined> => {
    let user: { readonly id: string };
    try {
      user = (await options.identity.store.findLogin(login)).user;
    } catch {
      return undefined;
    }
    const identities = identitiesOf();
    const address = normaliseAddress('email', login);
    const existing = await identities.findOne({ kind: { eq: 'email' }, address: { eq: address }, principal: { eq: user.id }, revokedAt: { isNull: true } });
    if (existing) return existing;
    if (!address.includes('@')) return undefined;
    return identities.createOne({ kind: 'email', address, principalKind: 'user', principal: user.id, trust: 'unverified' });
  };
  return {
    async request(input: { readonly login: string }): Promise<void> {
      options.identity.requirePasswords?.();
      const identity = await identityOf(input.login);
      if (!identity) return;
      await options.notifier.startVerification(String(identity.id), 'reset');
    },
    async complete(input: { readonly login: string; readonly code: string; readonly password: string }): Promise<boolean> {
      options.identity.requirePasswords?.();
      const identity = await identityOf(input.login);
      if (!identity) return false;
      const identities = identitiesOf();
      if (identity.codePurpose !== 'reset' || !identity.codeHash || !identity.codeExpiresAt || new Date(identity.codeExpiresAt as string).getTime() < Date.now()) return false;
      if (identity.codeHash !== codeHash(input.code)) {
        const attempts = Number(identity.codeAttempts ?? 0) + 1;
        await identities.updateOne(identity.id, attempts >= CODE_ATTEMPTS ? { codeHash: null, codePurpose: null, codeExpiresAt: null, codeAttempts: attempts } : { codeAttempts: attempts });
        return false;
      }
      await options.identity.resetPassword(String(identity.principal), input.password);
      await identities.updateOne(identity.id, { codeHash: null, codePurpose: null, codeExpiresAt: null, codeAttempts: 0, trust: 'verified', verifiedAt: new Date() });
      return true;
    },
  };
}
