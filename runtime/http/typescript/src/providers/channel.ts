/*
The channel adapter (D159): what notifications (D153) send through. An
adapter sends a message and reports its health. One whose service posts
delivery statuses and inbound messages back reads them from the request a
@webhook route received (status, inbound): the route is the app's, so the
service's callback runs through the same operation, permissions and audit
as any other caller. Core keeps only an in-app inbox; email, SMS and
messaging bridges are adapters.
*/

/** Where a delivery stands, as the adapter's service reports it. */
export type DeliveryState = 'queued' | 'sent' | 'delivered' | 'read' | 'failed';

/** A message to send. */
export interface OutboundMessage {
  /** The recipient's address on the channel: a phone number, an email address, a chat handle. */
  readonly to: string;
  readonly body: string;
  /** A subject, for a channel that shows one. */
  readonly subject?: string;
  /** The reference number a reply names to say what it answers (D153). */
  readonly reference?: string;
  /** A key the adapter passes to its service so a retried send sends once. */
  readonly idempotencyKey?: string;
  /** The message's id in the channel's threads, for a channel that threads (D157): an email's Message-ID header, which a reply's In-Reply-To names. */
  readonly messageId?: string;
  /** The id of the message it answers: an email's In-Reply-To header. */
  readonly inReplyTo?: string;
  /** The ids of the messages of its thread before it: an email's References header. */
  readonly references?: readonly string[];
  /** Where a reply goes: the deployment's inbound address, for email (D157). */
  readonly replyTo?: string;
  /** Optional chat thread identifier for 1:1 or multi-party group threads. */
  readonly threadId?: string;
  /** True when delivering to a group chat thread rather than a 1:1 DM. */
  readonly isGroup?: boolean;
}

/** What send answers. */
export interface SendResult {
  /** The service's id of the message, which its statuses and replies name. */
  readonly providerMessageId: string;
  readonly state: DeliveryState;
}

/** One delivery status a service reported. */
export interface DeliveryStatus {
  readonly providerMessageId: string;
  readonly state: DeliveryState;
  readonly at: Date;
  /** Why a delivery failed, in the service's words. */
  readonly detail?: string;
}

/** Provider-agnostic metadata extracted by an inbound channel or mailbox adapter. */
export interface InboundMessageMetadata {
  readonly replyTo?: string;
  readonly listUnsubscribe?: string;
  readonly listUnsubscribePost?: boolean;
  readonly autoSubmitted?: string;
  /** Provider-assigned labels or folders, normalized by the adapter. */
  readonly labels?: readonly string[];
  /** Coarse message category assigned by a mailbox or relay (e.g. "primary", "promotions", "updates"). */
  readonly category?: string;
  readonly tags?: readonly string[];
  readonly htmlTitle?: string;
  readonly links?: readonly string[];
  readonly headers?: Readonly<Record<string, string>>;
}

/** One message a service received for the app. */
export interface InboundMessage {
  /** The sender's address on the channel. */
  readonly from: string;
  readonly body: string;
  readonly receivedAt: Date;
  readonly providerMessageId: string;
  /** The id of the message it replies to, when the service threads replies: an email's In-Reply-To, or the service's id of the text it answers. */
  readonly inReplyTo?: string;
  /** The message's own id in the channel's threads: an email's Message-ID (D157). */
  readonly messageId?: string;
  /** The ids of the messages of its thread before it: an email's References. */
  readonly references?: readonly string[];
  /** The addresses it was sent to: the deployment's inbound address, for an email. */
  readonly to?: readonly string[];
  /** Its subject, for a channel that has one. */
  readonly subject?: string;
  /** Optional raw HTML body preserved alongside plain text for email channels. */
  readonly html?: string;
  /** Ingestion mode: real-time channel webhook ('channel', default) or mailbox sync ('mailbox'). */
  readonly source?: 'channel' | 'mailbox';
  /** Provider-agnostic metadata extracted by the adapter. */
  readonly metadata?: InboundMessageMetadata;
  /**
   * What the service found of an email's authentication (D157), each
   * result as the service reports it: pass, fail, softfail, neutral,
   * none, temperror or permerror. The adapter reports; the core decides,
   * and an email whose DMARC did not pass, or whose SPF or DKIM failed, or
   * that reports none, is from an unknown sender.
   */
  readonly authentication?: InboundAuthentication;
  /** The files it came with, which the adapter fetched from its service (a text's photo, an email's attachments). */
  readonly attachments?: readonly InboundAttachment[];
  /**
   * An opt-out or opt-in keyword of the channel the adapter read (D157):
   * out for STOP and its kin, in for START. The core records it on the
   * address's identities and sends nothing to an address that opted out.
   */
  readonly optOut?: 'out' | 'in';
  /**
   * Optional chat thread identifier for 1:1 or multi-party group threads.
   * Outbound replies target `threadId` while auth, permissions, and approvals still
   * resolve strictly to the individual `from` sender identity.
   */
  readonly threadId?: string;
  /** True when the message originated inside a multi-party group chat thread. */
  readonly isGroup?: boolean;
}

/** An email's authentication results, as an inbound adapter's service reports them (D157). */
export interface InboundAuthentication {
  readonly spf?: string;
  readonly dkim?: string;
  readonly dmarc?: string;
}

/** A file an inbound message came with, its bytes fetched by the adapter. */
export interface InboundAttachment {
  readonly name: string;
  readonly mediaType: string;
  readonly bytes: Uint8Array;
}

/** A request a @webhook route received from the adapter's service, as the route read it. */
export interface WebhookRequest {
  /** The request's headers, names in lower case. */
  readonly headers: Readonly<Record<string, string>>;
  /** The raw body, which a signature covers. */
  readonly body: string;
}

/** What health answers. An adapter that is not ok is skipped, and the others carry the alert that it is down. */
export interface ChannelHealth {
  readonly ok: boolean;
  readonly detail?: string;
}

/** How a channel adapter carries notices (D159, #932): content (default) carries rendered text; wake carries an opaque zero-plaintext signal alone. */
export type ChannelDeliveryMode = 'content' | 'wake';

/** The push service a wake device targets (#932). */
export type PushPlatform = 'apns' | 'fcm' | 'webpush';

/** Coarse wake priority hint; never an event kind, table, or title (#932). */
export type WakePriority = 'urgent' | 'normal';

/**
 * A blind wake signal (#932). Structurally carries zero plaintext notice
 * fields (no title, body, subject, table, eventKind, or recordKey).
 */
export interface OutboundWake {
  /** Opaque device routing handle (never raw user ID or deployment hostname unless configured). */
  readonly deviceHandle: string;
  /** Platform target ("apns" | "fcm" | "webpush"). */
  readonly platform: PushPlatform;
  /** Opaque wake nonce/cursor so the client knows a new notice arrived without reading PII. */
  readonly wakeId: string;
  /** Coarse priority hint only ("urgent" | "normal"); never event kind, table, or title. */
  readonly priority: WakePriority;
  /** Optional unread badge integer (omitted when zero-metadata mode is enabled). */
  readonly badge?: number;
  /** Idempotency key for deduplicating retries. */
  readonly idempotencyKey?: string;
}

/** What sendWake answers (#932). */
export interface WakeSendResult extends SendResult {
  /** True when the push service reported the device token unregistered/dead (APNs 410, FCM UNREGISTERED). */
  readonly tokenInvalid?: boolean;
}

/** A channel adapter. */
export interface ChannelAdapter {
  /** The kind of channel it sends on: "sms", "email", "chat", "push". A channel kind's trust level is data (D153). */
  readonly kind: string;
  /** Delivery mode: "content" (default) or "wake" (#932). */
  readonly deliveryMode?: ChannelDeliveryMode;
  send?(message: OutboundMessage): Promise<SendResult>;
  /** Required when deliveryMode === "wake". Receives zero plaintext title/body/table fields (#932). */
  sendWake?(wake: OutboundWake): Promise<WakeSendResult>;
  health(): Promise<ChannelHealth>;
  /** The delivery statuses a callback request carries; a service that reports none leaves it out. */
  status?(request: WebhookRequest): Promise<readonly DeliveryStatus[]>;
  /** The messages an inbound request carries; a send-only or wake adapter leaves it out. */
  inbound?(request: WebhookRequest): Promise<readonly InboundMessage[]>;
}
