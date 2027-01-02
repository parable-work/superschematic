-- Generated PostgreSQL DDL for schema: fixture-share-db
-- This file is auto-generated. Do not edit manually.

-- Enable required PostgreSQL extensions
-- Note: pgcrypto is only needed for PostgreSQL < 13 (for gen_random_uuid)
-- PostgreSQL 13+ has gen_random_uuid() built-in
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE EXTENSION IF NOT EXISTS citext;


-- Create tables (without foreign key constraints)

CREATE TABLE board (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  title TEXT NOT NULL,
  created_by UUID NOT NULL,
  audience TEXT DEFAULT 'everyone' NOT NULL,
  audience_named UUID[],
  agent_access TEXT DEFAULT 'followRole' NOT NULL,
  effective_audience UUID[],
  effective_agents TEXT DEFAULT 'followRole' NOT NULL,
  UNIQUE ("tenant_id", id)
);

COMMENT ON TABLE board IS 'A list that its owner may open to everyone, with no levels, no links and
no public rows: what a guest and a link meet beside the pages.';

CREATE TABLE delivery (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  notice UUID,
  purpose TEXT DEFAULT 'notice' NOT NULL,
  recipient UUID,
  channel_kind TEXT NOT NULL,
  slot TEXT,
  address TEXT,
  attempt BIGINT DEFAULT 1 NOT NULL,
  state TEXT DEFAULT 'queued' NOT NULL,
  provider_message_id TEXT,
  detail TEXT,
  queued_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  due_at TIMESTAMPTZ,
  sent_at TIMESTAMPTZ,
  delivered_at TIMESTAMPTZ,
  read_at TIMESTAMPTZ,
  failed_at TIMESTAMPTZ,
  acknowledged_at TIMESTAMPTZ,
  ended_at TIMESTAMPTZ,
  UNIQUE ("tenant_id", id),
  CONSTRAINT ck_delivery_attempt CHECK (attempt >= -9007199254740991 AND attempt <= 9007199254740991)
);

COMMENT ON TABLE delivery IS 'Generated from schema type: Delivery';

CREATE TABLE invitation (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  email CITEXT NOT NULL,
  target_type TEXT NOT NULL,
  target_id UUID NOT NULL,
  level TEXT NOT NULL,
  invited_by UUID NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  ends_at TIMESTAMPTZ,
  accepted_at TIMESTAMPTZ,
  accepted_by UUID,
  revoked_at TIMESTAMPTZ,
  UNIQUE ("tenant_id", id),
  CONSTRAINT ck_invitation_email CHECK (length(email) <= 255)
);

COMMENT ON TABLE invitation IS 'Generated from schema type: Invitation';

CREATE TABLE member (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  tenant_id UUID NOT NULL,
  user_id UUID NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  revoked_at TIMESTAMPTZ,
  guest BOOLEAN DEFAULT false NOT NULL
);

COMMENT ON TABLE member IS 'Who belongs to a tenant, a guest of it among them.';

CREATE TABLE note (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  title TEXT NOT NULL,
  created_by UUID NOT NULL,
  audience TEXT DEFAULT 'everyone' NOT NULL,
  audience_named UUID[],
  agent_access TEXT DEFAULT 'followRole' NOT NULL,
  effective_audience UUID[],
  effective_agents TEXT DEFAULT 'followRole' NOT NULL,
  audience_everyone TEXT DEFAULT 'read' NOT NULL,
  audience_edit UUID[],
  effective_edit UUID[],
  UNIQUE ("tenant_id", id)
);

COMMENT ON TABLE note IS 'A note, which a link opens and an address may be invited to, and which is
never public: everyone is every signed-in caller who is no guest, and a
guest or a link sees the notes that name them.';

CREATE TABLE notice (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  recipient UUID NOT NULL,
  recipient_kind TEXT DEFAULT 'user' NOT NULL,
  reference BIGINT NOT NULL,
  event_id UUID NOT NULL,
  event_kind TEXT NOT NULL,
  urgency TEXT NOT NULL,
  subject_table TEXT,
  subject_key TEXT,
  title TEXT NOT NULL,
  body TEXT,
  payload JSONB,
  route UUID,
  state TEXT DEFAULT 'unread' NOT NULL,
  escalation BIGINT DEFAULT 0 NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  read_at TIMESTAMPTZ,
  acknowledged_at TIMESTAMPTZ,
  acknowledged_via TEXT,
  digested_at TIMESTAMPTZ,
  UNIQUE ("tenant_id", id),
  CONSTRAINT ck_notice_reference CHECK (reference >= -9007199254740991 AND reference <= 9007199254740991),
  CONSTRAINT ck_notice_escalation CHECK (escalation >= -9007199254740991 AND escalation <= 9007199254740991)
);

COMMENT ON TABLE notice IS 'What the notifier keeps, which the build fills (D153).';

CREATE TABLE notice_route (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  "name" TEXT NOT NULL,
  event_kind TEXT NOT NULL,
  subject_table TEXT,
  filter JSONB,
  recipients JSONB NOT NULL,
  urgency TEXT,
  escalation JSONB,
  enabled BOOLEAN DEFAULT true NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  created_by UUID,
  UNIQUE ("tenant_id", id)
);

COMMENT ON TABLE notice_route IS 'Generated from schema type: NoticeRoute';

CREATE TABLE oauth_client (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  client_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  "name" TEXT NOT NULL,
  uri TEXT,
  redirect_uris TEXT[] DEFAULT '{}' NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  refreshed_at TIMESTAMPTZ,
  fresh_until TIMESTAMPTZ,
  last_used_at TIMESTAMPTZ,
  UNIQUE (client_id),
  CONSTRAINT ck_oauth_client_client_id CHECK (length(client_id) >= 1)
);

COMMENT ON TABLE oauth_client IS 'An OAuth client: a metadata document''s, cached, or one that registered.';

CREATE TABLE oauth_code (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  client_id UUID NOT NULL,
  user_id UUID,
  grant_id UUID,
  redirect_uri TEXT NOT NULL,
  code_challenge TEXT NOT NULL,
  state TEXT,
  scope TEXT,
  resource TEXT NOT NULL,
  nonce TEXT NOT NULL,
  code_hash VARCHAR(64),
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  expires_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  used_at TIMESTAMPTZ,
  UNIQUE (code_hash),
  CONSTRAINT ck_oauth_code_code_hash CHECK (length(code_hash) >= 64 AND length(code_hash) <= 64 AND code_hash ~ '^[0-9a-f]{64}$')
);

COMMENT ON TABLE oauth_code IS 'An OAuth authorization request: pending while its user consents, then the code its client redeems once.';

CREATE TABLE oauth_grant (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  user_id UUID NOT NULL,
  client_id UUID NOT NULL,
  permissions TEXT[],
  resource TEXT NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  expires_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  last_used_at TIMESTAMPTZ,
  revoked_at TIMESTAMPTZ
);

COMMENT ON TABLE oauth_grant IS 'An OAuth grant: the user who gave it, the client that holds it, the permissions it narrows them to, and when it ends.';

CREATE TABLE oauth_token (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  grant_id UUID NOT NULL,
  kind TEXT NOT NULL,
  token_hash VARCHAR(64) NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  expires_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  used_at TIMESTAMPTZ,
  revoked_at TIMESTAMPTZ,
  UNIQUE (token_hash),
  CONSTRAINT ck_oauth_token_token_hash CHECK (length(token_hash) >= 64 AND length(token_hash) <= 64 AND token_hash ~ '^[0-9a-f]{64}$')
);

COMMENT ON TABLE oauth_token IS 'An OAuth access or refresh token: the grant that issued it, the SHA-256 of its text, and when it ends.';

CREATE TABLE page (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  title TEXT NOT NULL,
  body JSONB,
  aside JSONB,
  parent_id UUID,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  created_by UUID NOT NULL,
  updated_at TIMESTAMPTZ,
  updated_by UUID,
  deleted_at TIMESTAMPTZ,
  deleted_by UUID,
  tree_deleted_with TEXT,
  rank TEXT COLLATE "C",
  audience TEXT DEFAULT 'private' NOT NULL,
  audience_named UUID[],
  agent_access TEXT DEFAULT 'followRole' NOT NULL,
  effective_audience UUID[],
  effective_agents TEXT DEFAULT 'followRole' NOT NULL,
  audience_everyone TEXT DEFAULT 'read' NOT NULL,
  audience_comment UUID[],
  effective_comment UUID[],
  audience_edit UUID[],
  effective_edit UUID[],
  _version BIGINT DEFAULT 1 NOT NULL,
  UNIQUE ("tenant_id", id),
  CONSTRAINT ck_page_title CHECK (length(title) >= 1 AND length(title) <= 200)
);

COMMENT ON TABLE page IS 'A page under another or at the top, whom its parent''s readers see and its
own lists add to. It may be public, opened by a link, or shared with an
address that has no account yet, and it tells the people it mentions.';

CREATE TABLE page_comments_conversations (
  "tenant_id" UUID NOT NULL,
  conversation TEXT NOT NULL,
  last_message BIGINT,
  last_reaction BIGINT,
  last_stand BIGINT,
  _version BIGINT DEFAULT 1 NOT NULL,
  PRIMARY KEY ("tenant_id", conversation),
  CONSTRAINT ck_page_comments_conversations_last_message CHECK (last_message >= -9007199254740991 AND last_message <= 9007199254740991),
  CONSTRAINT ck_page_comments_conversations_last_reaction CHECK (last_reaction >= -9007199254740991 AND last_reaction <= 9007199254740991),
  CONSTRAINT ck_page_comments_conversations_last_stand CHECK (last_stand >= -9007199254740991 AND last_stand <= 9007199254740991)
);

COMMENT ON TABLE page_comments_conversations IS 'On a table, one row per row that has had a message, kept for the table as a whole: the greatest message id, reaction number and stand the row''s conversation has given. Every write of a conversation moves its row''s version, which holds two writes of one conversation apart; a delete of the row leaves it, so a row re-created with the key numbers on from it and never reuses an id.';

CREATE TABLE page_comments_deliveries (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  page_id UUID NOT NULL,
  delivery TEXT NOT NULL,
  message BIGINT,
  subject TEXT,
  mention BOOLEAN,
  reply BOOLEAN,
  state TEXT,
  due_at TIMESTAMPTZ,
  token TEXT,
  claimed_by TEXT,
  attempts BIGINT,
  error TEXT,
  created_at TIMESTAMPTZ,
  settled_at TIMESTAMPTZ,
  UNIQUE ("tenant_id", id),
  CONSTRAINT ck_page_comments_deliveries_message CHECK (message >= -9007199254740991 AND message <= 9007199254740991),
  CONSTRAINT ck_page_comments_deliveries_attempts CHECK (attempts >= -9007199254740991 AND attempts <= 9007199254740991)
);

COMMENT ON TABLE page_comments_deliveries IS 'On a table, one row per message and subject that should hear of it, keyed by the message and the subject: each subject a message that comes to stand mentions and each follower of its thread but its author, and each subject an edit adds a mention of. A notifier or an agent dispatcher outside the core claims and settles them with claimDeliveries and settleDeliveries; the core sends nothing. The inbox reads its mentions from them. A delete or a purge of the message deletes them but the claimed ones, and so does a delete of the row.';

CREATE TABLE page_comments_drafts (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  page_id UUID NOT NULL,
  chunk TEXT NOT NULL,
  message BIGINT,
  chunk_offset BIGINT,
  text TEXT,
  UNIQUE ("tenant_id", id),
  CONSTRAINT ck_page_comments_drafts_message CHECK (message >= -9007199254740991 AND message <= 9007199254740991),
  CONSTRAINT ck_page_comments_drafts_chunk_offset CHECK (chunk_offset >= -9007199254740991 AND chunk_offset <= 9007199254740991)
);

COMMENT ON TABLE page_comments_drafts IS 'On a table, one row per chunk a non-empty appendDraft added to a composing message''s draft, keyed by the message and the chunk''s offset: the draft is its chunks in offset order. A finish, an interrupt, a delete or a purge of the message deletes them, and so does a delete of the row.';

CREATE TABLE page_comments_edits (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  page_id UUID NOT NULL,
  edit TEXT NOT NULL,
  message BIGINT,
  number BIGINT,
  body TEXT,
  blocks JSONB,
  mentions JSONB,
  by TEXT,
  for_subject TEXT,
  at TIMESTAMPTZ,
  UNIQUE ("tenant_id", id),
  CONSTRAINT ck_page_comments_edits_message CHECK (message >= -9007199254740991 AND message <= 9007199254740991),
  CONSTRAINT ck_page_comments_edits_number CHECK (number >= -9007199254740991 AND number <= 9007199254740991),
  CONSTRAINT ck_page_comments_edits_body CHECK (body ~ '^[\s\S]*$')
);

COMMENT ON TABLE page_comments_edits IS 'On a table, one row per edit of a message, keyed by the message and the edit''s number: what the message held before the edit, who made it and when. A delete or a purge of the message deletes them, and so does a delete of the row.';

CREATE TABLE page_comments_follows (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  page_id UUID NOT NULL,
  follow TEXT NOT NULL,
  thread BIGINT,
  subject TEXT,
  followed BOOLEAN,
  read_up_to BIGINT,
  updated_at TIMESTAMPTZ,
  UNIQUE ("tenant_id", id),
  CONSTRAINT ck_page_comments_follows_thread CHECK (thread >= -9007199254740991 AND thread <= 9007199254740991),
  CONSTRAINT ck_page_comments_follows_read_up_to CHECK (read_up_to >= -9007199254740991 AND read_up_to <= 9007199254740991)
);

COMMENT ON TABLE page_comments_follows IS 'On a table, one row per subject and thread it has state on, keyed by the thread and the subject: whether it follows the thread, and its read marker on the thread''s replies. A message that stands makes its author follow its thread, and its mentions too, but not a role:<name>; follow sets it, and markRead with a thread moves its marker. A purge of the thread, and a delete of the row, deletes them.';

CREATE TABLE page_comments_messages (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  page_id UUID NOT NULL,
  message TEXT NOT NULL,
  thread BIGINT,
  quotes BIGINT,
  author TEXT,
  for_subject TEXT,
  via TEXT,
  state TEXT,
  body TEXT,
  blocks JSONB,
  mentions JSONB,
  created_at TIMESTAMPTZ,
  posted_at TIMESTAMPTZ,
  stand BIGINT,
  edited_at TIMESTAMPTZ,
  edits BIGINT,
  pinned BOOLEAN,
  client_id TEXT,
  resolved_by TEXT,
  resolved_for TEXT,
  resolved_at TIMESTAMPTZ,
  draft_length BIGINT,
  last_append_at TIMESTAMPTZ,
  UNIQUE ("tenant_id", id),
  CONSTRAINT ck_page_comments_messages_thread CHECK (thread >= -9007199254740991 AND thread <= 9007199254740991),
  CONSTRAINT ck_page_comments_messages_quotes CHECK (quotes >= -9007199254740991 AND quotes <= 9007199254740991),
  CONSTRAINT ck_page_comments_messages_body CHECK (body ~ '^[\s\S]*$'),
  CONSTRAINT ck_page_comments_messages_stand CHECK (stand >= -9007199254740991 AND stand <= 9007199254740991),
  CONSTRAINT ck_page_comments_messages_edits CHECK (edits >= -9007199254740991 AND edits <= 9007199254740991),
  CONSTRAINT ck_page_comments_messages_draft_length CHECK (draft_length >= -9007199254740991 AND draft_length <= 9007199254740991)
);

COMMENT ON TABLE page_comments_messages IS 'On a table, one row per message of the row''s conversation, keyed by its id: its thread and the message it quotes, its author, its state, its body, blocks and mentions, when it was posted and last edited, how many edits it has had, whether it is pinned, the clientId it was posted with, and for a top-level message who resolved its thread and when. A deleted message keeps its row; a purged one loses it. A delete of the row deletes them.';

CREATE TABLE page_comments_reactions (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  page_id UUID NOT NULL,
  reaction TEXT NOT NULL,
  message BIGINT,
  emoji TEXT,
  subject TEXT,
  for_subject TEXT,
  at TIMESTAMPTZ,
  UNIQUE ("tenant_id", id),
  CONSTRAINT ck_page_comments_reactions_message CHECK (message >= -9007199254740991 AND message <= 9007199254740991)
);

COMMENT ON TABLE page_comments_reactions IS 'On a table, one row per reaction a subject holds on a message, keyed by its number on the row, which orders reactions: the message, the emoji, the subject and when. unreact deletes the caller''s; a delete or a purge of the message deletes them, and so does a delete of the row.';

CREATE TABLE page_comments_reads (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  page_id UUID NOT NULL,
  subject TEXT NOT NULL,
  up_to BIGINT,
  read_at TIMESTAMPTZ,
  UNIQUE ("tenant_id", id),
  CONSTRAINT ck_page_comments_reads_up_to CHECK (up_to >= -9007199254740991 AND up_to <= 9007199254740991)
);

COMMENT ON TABLE page_comments_reads IS 'On a table, one row per subject that has a read marker on the row''s conversation, keyed by the subject: the greatest stand of the top-level messages it has read, and when it last moved. markRead and a subject''s own top-level message move it, never back. A delete of the row deletes them.';

CREATE TABLE page_mentioned_people (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  page_id UUID NOT NULL,
  person UUID NOT NULL,
  mentioned_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  removed_at TIMESTAMPTZ,
  UNIQUE ("tenant_id", id)
);

COMMENT ON TABLE page_mentioned_people IS 'The people the documents of each Page row mention, which a trigger keeps (#1348).';

CREATE TABLE page_rank_ends (
  "tenant_id" UUID NOT NULL,
  scope TEXT NOT NULL,
  first TEXT,
  last TEXT,
  moves BIGINT,
  _version BIGINT DEFAULT 1 NOT NULL,
  PRIMARY KEY ("tenant_id", scope),
  CONSTRAINT ck_page_rank_ends_moves CHECK (moves >= -9007199254740991 AND moves <= 9007199254740991)
);

COMMENT ON TABLE page_rank_ends IS 'On a table, one row per group, kept for the table as a whole: the lowest and the highest position the group has given, which a delete leaves where they were, and how many placements it has made. Every placement writes it held to the version it read, so two at once never take one position.';

CREATE TABLE page_references (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  page_id UUID NOT NULL,
  target_table TEXT NOT NULL,
  target_key TEXT NOT NULL,
  role TEXT DEFAULT '' NOT NULL,
  added_by UUID,
  added_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  UNIQUE ("tenant_id", id)
);

COMMENT ON TABLE page_references IS 'The rows each Page row points at, by their table and key, each with a role, which a target''s delete clears (D154).';

CREATE TABLE person (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  email CITEXT NOT NULL,
  "name" TEXT NOT NULL,
  UNIQUE (email),
  CONSTRAINT ck_person_email CHECK (length(email) <= 255)
);

COMMENT ON TABLE person IS 'A person who signs in.';

CREATE TABLE search_index (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  source_table TEXT NOT NULL,
  source_key TEXT NOT NULL,
  title TEXT DEFAULT '' NOT NULL,
  body TEXT,
  comments TEXT,
  files TEXT,
  scope TEXT,
  audience UUID[],
  agents TEXT DEFAULT 'followRole' NOT NULL,
  text_hash VARCHAR(64),
  embedding DOUBLE PRECISION[],
  embedding_model TEXT,
  indexed_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  UNIQUE ("tenant_id", id),
  CONSTRAINT ck_search_index_text_hash CHECK (length(text_hash) >= 64 AND length(text_hash) <= 64 AND text_hash ~ '^[0-9a-f]{64}$')
);

COMMENT ON TABLE search_index IS 'The search index of the database''s @searchable tables (D155): one row per record, its text, an optional embedding, and the columns its audience check reads.';

CREATE TABLE "session" (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  user_id UUID NOT NULL,
  token_hash VARCHAR(64) NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  expires_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  last_seen_at TIMESTAMPTZ,
  revoked_at TIMESTAMPTZ,
  UNIQUE (token_hash),
  CONSTRAINT ck_session_token_hash CHECK (length(token_hash) >= 64 AND length(token_hash) <= 64 AND token_hash ~ '^[0-9a-f]{64}$')
);

COMMENT ON TABLE "session" IS 'A signed-in session: the user it signs in, the SHA-256 of its token, and when it ends.';

CREATE TABLE share_link (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  target_type TEXT NOT NULL,
  target_id UUID NOT NULL,
  level TEXT NOT NULL,
  ends_at TIMESTAMPTZ,
  revoked_at TIMESTAMPTZ,
  token_hash VARCHAR(64) NOT NULL,
  created_by UUID NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  UNIQUE ("tenant_id", id),
  UNIQUE ("tenant_id", token_hash),
  CONSTRAINT ck_share_link_token_hash CHECK (length(token_hash) >= 64 AND length(token_hash) <= 64 AND token_hash ~ '^[0-9a-f]{64}$')
);

COMMENT ON TABLE share_link IS 'The links pages are opened by, and the addresses invited to them, whose
fields the build fills.';

CREATE TABLE user_api_key (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  user_id UUID NOT NULL,
  "name" TEXT NOT NULL,
  token_hash VARCHAR(64) NOT NULL,
  token_hint TEXT,
  permissions TEXT[],
  allowed_origins TEXT[],
  allowed_addresses TEXT[],
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  expires_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  last_used_at TIMESTAMPTZ,
  revoked_at TIMESTAMPTZ,
  UNIQUE (token_hash),
  CONSTRAINT ck_user_api_key_name CHECK (length("name") >= 1 AND length("name") <= 100),
  CONSTRAINT ck_user_api_key_token_hash CHECK (length(token_hash) >= 64 AND length(token_hash) <= 64 AND token_hash ~ '^[0-9a-f]{64}$')
);

COMMENT ON TABLE user_api_key IS 'An API key: the user it calls as, its name, the SHA-256 of its token, and when it ends.';

CREATE TABLE user_credential (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  user_id UUID NOT NULL,
  password_hash TEXT NOT NULL,
  password_changed_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  disabled_at TIMESTAMPTZ,
  pending_at TIMESTAMPTZ,
  UNIQUE (user_id)
);

COMMENT ON TABLE user_credential IS 'A user''s password hash, kept apart from the user row.';

CREATE TABLE workspace (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  host TEXT NOT NULL,
  UNIQUE (host)
);

COMMENT ON TABLE workspace IS 'A tenant, resolved from the request''s host.';

CREATE TABLE notice_work_queue (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  step TEXT NOT NULL,
  event JSONB,
  notice UUID,
  delivery UUID,
  recipient UUID,
  subscription UUID,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL
);

COMMENT ON TABLE notice_work_queue IS 'Messages of the queue NoticeWork, one row each.';

CREATE TABLE page_deadline_queue (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  row_key UUID NOT NULL,
  use_id TEXT NOT NULL,
  "name" TEXT NOT NULL,
  at BIGINT NOT NULL,
  payload JSONB,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT ck_page_deadline_queue_at CHECK (at >= -9007199254740991 AND at <= 9007199254740991)
);

COMMENT ON TABLE page_deadline_queue IS 'The deadlines Page''s behaviors arm, one message per row, use and deadline, due when it falls due (D103).';

CREATE TABLE page_mentions_queue (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  row_table TEXT NOT NULL,
  row_key TEXT NOT NULL,
  people UUID[] DEFAULT '{}' NOT NULL,
  writer UUID,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL
);

COMMENT ON TABLE page_mentions_queue IS 'One message for each write of a page whose documents mention someone new.';

CREATE TABLE search_indexing_queue (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  source_table TEXT NOT NULL,
  source_key TEXT NOT NULL,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL
);

COMMENT ON TABLE search_indexing_queue IS 'One message per page whose words changed.';

-- Add foreign key constraints

ALTER TABLE board
  ADD CONSTRAINT fk_board_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE delivery
  ADD CONSTRAINT fk_delivery_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE invitation
  ADD CONSTRAINT fk_invitation_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE member
  ADD CONSTRAINT fk_member_tenant_id
  FOREIGN KEY (tenant_id)
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE member
  ADD CONSTRAINT fk_member_user_id
  FOREIGN KEY (user_id)
  REFERENCES person(id)
  ON DELETE CASCADE;

ALTER TABLE note
  ADD CONSTRAINT fk_note_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE notice
  ADD CONSTRAINT fk_notice_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE notice_route
  ADD CONSTRAINT fk_notice_route_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_code
  ADD CONSTRAINT fk_oauth_code_client_id
  FOREIGN KEY (client_id)
  REFERENCES oauth_client(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_code
  ADD CONSTRAINT fk_oauth_code_user_id
  FOREIGN KEY (user_id)
  REFERENCES person(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_code
  ADD CONSTRAINT fk_oauth_code_grant_id
  FOREIGN KEY (grant_id)
  REFERENCES oauth_grant(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_grant
  ADD CONSTRAINT fk_oauth_grant_user_id
  FOREIGN KEY (user_id)
  REFERENCES person(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_grant
  ADD CONSTRAINT fk_oauth_grant_client_id
  FOREIGN KEY (client_id)
  REFERENCES oauth_client(id)
  ON DELETE CASCADE;

ALTER TABLE oauth_token
  ADD CONSTRAINT fk_oauth_token_grant_id
  FOREIGN KEY (grant_id)
  REFERENCES oauth_grant(id)
  ON DELETE CASCADE;

ALTER TABLE page
  ADD CONSTRAINT fk_page_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page
  ADD CONSTRAINT fk_page_parent_id
  FOREIGN KEY ("tenant_id", parent_id)
  REFERENCES page("tenant_id", id)
  ON DELETE SET NULL ("parent_id");

ALTER TABLE page_comments_conversations
  ADD CONSTRAINT fk_page_comments_conversations_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page_comments_deliveries
  ADD CONSTRAINT fk_page_comments_deliveries_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page_comments_deliveries
  ADD CONSTRAINT fk_page_comments_deliveries_page_id
  FOREIGN KEY ("tenant_id", page_id)
  REFERENCES page("tenant_id", id)
  ON DELETE CASCADE;

ALTER TABLE page_comments_drafts
  ADD CONSTRAINT fk_page_comments_drafts_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page_comments_drafts
  ADD CONSTRAINT fk_page_comments_drafts_page_id
  FOREIGN KEY ("tenant_id", page_id)
  REFERENCES page("tenant_id", id)
  ON DELETE CASCADE;

ALTER TABLE page_comments_edits
  ADD CONSTRAINT fk_page_comments_edits_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page_comments_edits
  ADD CONSTRAINT fk_page_comments_edits_page_id
  FOREIGN KEY ("tenant_id", page_id)
  REFERENCES page("tenant_id", id)
  ON DELETE CASCADE;

ALTER TABLE page_comments_follows
  ADD CONSTRAINT fk_page_comments_follows_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page_comments_follows
  ADD CONSTRAINT fk_page_comments_follows_page_id
  FOREIGN KEY ("tenant_id", page_id)
  REFERENCES page("tenant_id", id)
  ON DELETE CASCADE;

ALTER TABLE page_comments_messages
  ADD CONSTRAINT fk_page_comments_messages_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page_comments_messages
  ADD CONSTRAINT fk_page_comments_messages_page_id
  FOREIGN KEY ("tenant_id", page_id)
  REFERENCES page("tenant_id", id)
  ON DELETE CASCADE;

ALTER TABLE page_comments_reactions
  ADD CONSTRAINT fk_page_comments_reactions_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page_comments_reactions
  ADD CONSTRAINT fk_page_comments_reactions_page_id
  FOREIGN KEY ("tenant_id", page_id)
  REFERENCES page("tenant_id", id)
  ON DELETE CASCADE;

ALTER TABLE page_comments_reads
  ADD CONSTRAINT fk_page_comments_reads_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page_comments_reads
  ADD CONSTRAINT fk_page_comments_reads_page_id
  FOREIGN KEY ("tenant_id", page_id)
  REFERENCES page("tenant_id", id)
  ON DELETE CASCADE;

ALTER TABLE page_mentioned_people
  ADD CONSTRAINT fk_page_mentioned_people_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page_mentioned_people
  ADD CONSTRAINT fk_page_mentioned_people_page_id
  FOREIGN KEY ("tenant_id", page_id)
  REFERENCES page("tenant_id", id)
  ON DELETE CASCADE;

ALTER TABLE page_rank_ends
  ADD CONSTRAINT fk_page_rank_ends_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page_references
  ADD CONSTRAINT fk_page_references_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page_references
  ADD CONSTRAINT fk_page_references_page_id
  FOREIGN KEY ("tenant_id", page_id)
  REFERENCES page("tenant_id", id)
  ON DELETE CASCADE;

ALTER TABLE search_index
  ADD CONSTRAINT fk_search_index_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE "session"
  ADD CONSTRAINT fk_session_user_id
  FOREIGN KEY (user_id)
  REFERENCES person(id)
  ON DELETE CASCADE;

ALTER TABLE share_link
  ADD CONSTRAINT fk_share_link_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE user_api_key
  ADD CONSTRAINT fk_user_api_key_user_id
  FOREIGN KEY (user_id)
  REFERENCES person(id)
  ON DELETE CASCADE;

ALTER TABLE user_credential
  ADD CONSTRAINT fk_user_credential_user_id
  FOREIGN KEY (user_id)
  REFERENCES person(id)
  ON DELETE CASCADE;

ALTER TABLE notice_work_queue
  ADD CONSTRAINT fk_notice_work_queue_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page_deadline_queue
  ADD CONSTRAINT fk_page_deadline_queue_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE page_mentions_queue
  ADD CONSTRAINT fk_page_mentions_queue_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

ALTER TABLE search_indexing_queue
  ADD CONSTRAINT fk_search_indexing_queue_tenant_id
  FOREIGN KEY ("tenant_id")
  REFERENCES workspace(id)
  ON DELETE CASCADE;

-- Create indexes

CREATE INDEX idx_board_effective_audience ON board USING GIN (effective_audience);

CREATE INDEX idx_delivery_notice ON delivery USING BTREE (notice);

CREATE INDEX idx_delivery_provider_message ON delivery USING BTREE (provider_message_id);

CREATE INDEX idx_delivery_ended ON delivery USING BTREE (ended_at);

CREATE UNIQUE INDEX uq_invitation_open ON invitation USING BTREE ("tenant_id", target_type, target_id, email) WHERE accepted_at IS NULL AND revoked_at IS NULL;

CREATE INDEX idx_invitation_target ON invitation USING BTREE (target_type, target_id);

CREATE INDEX idx_invitation_email ON invitation USING BTREE (email);

CREATE UNIQUE INDEX uq_member_membership ON member USING BTREE (tenant_id, user_id);

CREATE INDEX idx_member_user ON member USING BTREE (user_id);

CREATE INDEX idx_note_effective_audience ON note USING GIN (effective_audience);

CREATE INDEX idx_note_effective_edit ON note USING GIN (effective_edit);

CREATE UNIQUE INDEX uq_notice_reference ON notice USING BTREE ("tenant_id", recipient, reference);

CREATE UNIQUE INDEX uq_notice_event ON notice USING BTREE ("tenant_id", event_id, recipient);

CREATE INDEX idx_notice_waiting ON notice USING BTREE (recipient, state);

CREATE INDEX idx_notice_route_event_kind ON notice_route USING BTREE (event_kind);

CREATE INDEX idx_oauth_grant_user ON oauth_grant USING BTREE (user_id);

CREATE INDEX idx_oauth_token_grant ON oauth_token USING BTREE (grant_id);

CREATE INDEX idx_page_parent ON page USING BTREE (parent_id);

CREATE INDEX idx_page_rank ON page USING BTREE (rank);

CREATE INDEX idx_page_effective_audience ON page USING GIN (effective_audience);

CREATE INDEX idx_page_effective_comment ON page USING GIN (effective_comment);

CREATE INDEX idx_page_effective_edit ON page USING GIN (effective_edit);

CREATE UNIQUE INDEX idx_page_comments_deliveries_page_delivery ON page_comments_deliveries USING BTREE ("tenant_id", page_id, delivery);

CREATE UNIQUE INDEX idx_page_comments_drafts_page_chunk ON page_comments_drafts USING BTREE ("tenant_id", page_id, chunk);

CREATE UNIQUE INDEX idx_page_comments_edits_page_edit ON page_comments_edits USING BTREE ("tenant_id", page_id, edit);

CREATE UNIQUE INDEX idx_page_comments_follows_page_follow ON page_comments_follows USING BTREE ("tenant_id", page_id, follow);

CREATE UNIQUE INDEX idx_page_comments_messages_page_message ON page_comments_messages USING BTREE ("tenant_id", page_id, message);

CREATE INDEX idx_page_comments_messages_blocks ON page_comments_messages USING GIN (blocks jsonb_path_ops);

CREATE UNIQUE INDEX idx_page_comments_reactions_page_reaction ON page_comments_reactions USING BTREE ("tenant_id", page_id, reaction);

CREATE UNIQUE INDEX idx_page_comments_reads_page_subject ON page_comments_reads USING BTREE ("tenant_id", page_id, subject);

CREATE UNIQUE INDEX uq_page_mentioned_people_person ON page_mentioned_people USING BTREE ("tenant_id", page_id, person);

CREATE UNIQUE INDEX uq_page_references_target_role ON page_references USING BTREE ("tenant_id", page_id, target_table, target_key, role);

CREATE INDEX idx_page_references_target ON page_references USING BTREE (target_table, target_key);

CREATE UNIQUE INDEX uq_search_index_source ON search_index USING BTREE ("tenant_id", source_table, source_key);

CREATE INDEX idx_search_index_words ON search_index USING GIN (((setweight(to_tsvector('simple'::regconfig, COALESCE(title, '')), 'A') || setweight(to_tsvector('simple'::regconfig, COALESCE(body, '')), 'B') || setweight(to_tsvector('simple'::regconfig, COALESCE(comments, '')), 'C') || setweight(to_tsvector('simple'::regconfig, COALESCE(files, '')), 'D'))));

CREATE INDEX idx_search_index_audience ON search_index USING GIN (audience);

CREATE INDEX idx_search_index_scope ON search_index USING BTREE (scope);

CREATE INDEX idx_session_user ON "session" USING BTREE (user_id);

CREATE INDEX idx_share_link_target ON share_link USING BTREE (target_type, target_id);

CREATE INDEX idx_user_api_key_user ON user_api_key USING BTREE (user_id);

CREATE UNIQUE INDEX uq_workspace_tenant_host_lower ON workspace USING BTREE ((lower(host)));

CREATE INDEX idx_notice_work_queue_due_at ON notice_work_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_notice_work_queue_claim_expires_at ON notice_work_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_notice_work_queue_updated_at ON notice_work_queue USING BTREE (updated_at) WHERE state = 'done';

CREATE INDEX idx_page_deadline_queue_due_at ON page_deadline_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_page_deadline_queue_claim_expires_at ON page_deadline_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_page_deadline_queue_updated_at ON page_deadline_queue USING BTREE (updated_at) WHERE state = 'done';

CREATE UNIQUE INDEX idx_page_deadline_queue_row_key_use_id_name ON page_deadline_queue USING BTREE ("tenant_id", row_key, use_id, "name") WHERE state IN ('ready', 'claimed');

CREATE INDEX idx_page_deadline_queue_row_key ON page_deadline_queue USING BTREE (row_key);

CREATE INDEX idx_page_mentions_queue_due_at ON page_mentions_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_page_mentions_queue_claim_expires_at ON page_mentions_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_page_mentions_queue_updated_at ON page_mentions_queue USING BTREE (updated_at) WHERE state = 'done';

CREATE INDEX idx_search_indexing_queue_due_at ON search_indexing_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_search_indexing_queue_claim_expires_at ON search_indexing_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_search_indexing_queue_updated_at ON search_indexing_queue USING BTREE (updated_at) WHERE state = 'done';

CREATE UNIQUE INDEX uq_search_indexing_queue_ready_key ON search_indexing_queue USING BTREE ("tenant_id", source_table, source_key) WHERE state = 'ready';

CREATE UNIQUE INDEX uq_search_indexing_queue_claimed_key ON search_indexing_queue USING BTREE ("tenant_id", source_table, source_key) WHERE state = 'claimed';

-- Enable Row-Level Security for tenant-scoped tables

ALTER TABLE "board" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "board" FORCE ROW LEVEL SECURITY;
CREATE POLICY "board_tenant_isolation" ON "board"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "delivery" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "delivery" FORCE ROW LEVEL SECURITY;
CREATE POLICY "delivery_tenant_isolation" ON "delivery"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "invitation" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "invitation" FORCE ROW LEVEL SECURITY;
CREATE POLICY "invitation_tenant_isolation" ON "invitation"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "note" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "note" FORCE ROW LEVEL SECURITY;
CREATE POLICY "note_tenant_isolation" ON "note"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "notice" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "notice" FORCE ROW LEVEL SECURITY;
CREATE POLICY "notice_tenant_isolation" ON "notice"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "notice_route" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "notice_route" FORCE ROW LEVEL SECURITY;
CREATE POLICY "notice_route_tenant_isolation" ON "notice_route"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "page" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "page" FORCE ROW LEVEL SECURITY;
CREATE POLICY "page_tenant_isolation" ON "page"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "page_comments_conversations" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "page_comments_conversations" FORCE ROW LEVEL SECURITY;
CREATE POLICY "page_comments_conversations_tenant_isolation" ON "page_comments_conversations"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "page_comments_deliveries" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "page_comments_deliveries" FORCE ROW LEVEL SECURITY;
CREATE POLICY "page_comments_deliveries_tenant_isolation" ON "page_comments_deliveries"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "page_comments_drafts" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "page_comments_drafts" FORCE ROW LEVEL SECURITY;
CREATE POLICY "page_comments_drafts_tenant_isolation" ON "page_comments_drafts"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "page_comments_edits" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "page_comments_edits" FORCE ROW LEVEL SECURITY;
CREATE POLICY "page_comments_edits_tenant_isolation" ON "page_comments_edits"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "page_comments_follows" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "page_comments_follows" FORCE ROW LEVEL SECURITY;
CREATE POLICY "page_comments_follows_tenant_isolation" ON "page_comments_follows"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "page_comments_messages" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "page_comments_messages" FORCE ROW LEVEL SECURITY;
CREATE POLICY "page_comments_messages_tenant_isolation" ON "page_comments_messages"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "page_comments_reactions" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "page_comments_reactions" FORCE ROW LEVEL SECURITY;
CREATE POLICY "page_comments_reactions_tenant_isolation" ON "page_comments_reactions"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "page_comments_reads" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "page_comments_reads" FORCE ROW LEVEL SECURITY;
CREATE POLICY "page_comments_reads_tenant_isolation" ON "page_comments_reads"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "page_mentioned_people" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "page_mentioned_people" FORCE ROW LEVEL SECURITY;
CREATE POLICY "page_mentioned_people_tenant_isolation" ON "page_mentioned_people"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "page_rank_ends" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "page_rank_ends" FORCE ROW LEVEL SECURITY;
CREATE POLICY "page_rank_ends_tenant_isolation" ON "page_rank_ends"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "page_references" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "page_references" FORCE ROW LEVEL SECURITY;
CREATE POLICY "page_references_tenant_isolation" ON "page_references"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "search_index" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "search_index" FORCE ROW LEVEL SECURITY;
CREATE POLICY "search_index_tenant_isolation" ON "search_index"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "share_link" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "share_link" FORCE ROW LEVEL SECURITY;
CREATE POLICY "share_link_tenant_isolation" ON "share_link"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "notice_work_queue" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "notice_work_queue" FORCE ROW LEVEL SECURITY;
CREATE POLICY "notice_work_queue_tenant_isolation" ON "notice_work_queue"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "page_deadline_queue" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "page_deadline_queue" FORCE ROW LEVEL SECURITY;
CREATE POLICY "page_deadline_queue_tenant_isolation" ON "page_deadline_queue"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "page_mentions_queue" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "page_mentions_queue" FORCE ROW LEVEL SECURITY;
CREATE POLICY "page_mentions_queue_tenant_isolation" ON "page_mentions_queue"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE "search_indexing_queue" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "search_indexing_queue" FORCE ROW LEVEL SECURITY;
CREATE POLICY "search_indexing_queue_tenant_isolation" ON "search_indexing_queue"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

-- Create version bump functions and triggers for optimistic entities

CREATE OR REPLACE FUNCTION page_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_page_bump_version
  BEFORE UPDATE ON page
  FOR EACH ROW EXECUTE FUNCTION page_bump_version();

CREATE OR REPLACE FUNCTION page_comments_conversations_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_page_comments_conversations_bump_version
  BEFORE UPDATE ON page_comments_conversations
  FOR EACH ROW EXECUTE FUNCTION page_comments_conversations_bump_version();

CREATE OR REPLACE FUNCTION page_rank_ends_bump_version() RETURNS trigger AS $$
BEGIN
  -- BEFORE UPDATE: the stored row takes the next version.
  NEW._version := OLD._version + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_page_rank_ends_bump_version
  BEFORE UPDATE ON page_rank_ends
  FOR EACH ROW EXECUTE FUNCTION page_rank_ends_bump_version();

-- Create the functions and triggers that keep an @audience table's
-- effective audience: the row's audience resolved, through its parent for
-- inherit, whatever writes the row, and again for each child that inherits
-- when a parent's changes

CREATE OR REPLACE FUNCTION board_audience() RETURNS trigger AS $$
DECLARE
  parent_audience UUID[];
  parent_agents TEXT;
  has_parent BOOLEAN := FALSE;
  own UUID[];
BEGIN
  -- The @audience of Board (D156): the row's audience resolved into
  -- effective_audience and effective_agents, whatever writes the row.
  IF NEW.audience IS NULL OR NEW.audience NOT IN ('everyone', 'private', 'named') THEN
    RAISE EXCEPTION 'board.audience is none of everyone, private, named: %', NEW.audience
      USING ERRCODE = 'check_violation', CONSTRAINT = 'board_audience';
  END IF;
  IF NEW.agent_access IS NULL OR NEW.agent_access NOT IN ('followRole', 'readOnly', 'none') THEN
    RAISE EXCEPTION 'board.agent_access is none of followRole, readOnly, none: %', NEW.agent_access
      USING ERRCODE = 'check_violation', CONSTRAINT = 'board_audience';
  END IF;
  own := array_remove(ARRAY[NEW.created_by]::UUID[], NULL);
  NEW.effective_audience := CASE NEW.audience
    WHEN 'everyone' THEN NULL
    WHEN 'private' THEN own
    WHEN 'named' THEN own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL)
    -- inherit: the parent's, or the owner's alone with no parent.
    ELSE CASE WHEN has_parent THEN parent_audience ELSE own END
  END;
  NEW.effective_agents := NEW.agent_access;
  -- An inherited agent access is the least open of the two.
  IF has_parent AND array_position(ARRAY['followRole', 'readOnly', 'none'], parent_agents) > array_position(ARRAY['followRole', 'readOnly', 'none'], NEW.agent_access) THEN
    NEW.effective_agents := parent_agents;
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_board_audience
  BEFORE INSERT OR UPDATE ON board
  FOR EACH ROW EXECUTE FUNCTION board_audience();

CREATE OR REPLACE FUNCTION note_audience() RETURNS trigger AS $$
DECLARE
  parent_audience UUID[];
  parent_edit UUID[];
  parent_agents TEXT;
  has_parent BOOLEAN := FALSE;
  own UUID[];
BEGIN
  -- The @audience of Note (D156): the row's audience resolved into
  -- effective_audience and effective_agents, whatever writes the row.
  IF NEW.audience IS NULL OR NEW.audience NOT IN ('everyone', 'private', 'named') THEN
    RAISE EXCEPTION 'note.audience is none of everyone, private, named: %', NEW.audience
      USING ERRCODE = 'check_violation', CONSTRAINT = 'note_audience';
  END IF;
  IF NEW.agent_access IS NULL OR NEW.agent_access NOT IN ('followRole', 'readOnly', 'none') THEN
    RAISE EXCEPTION 'note.agent_access is none of followRole, readOnly, none: %', NEW.agent_access
      USING ERRCODE = 'check_violation', CONSTRAINT = 'note_audience';
  END IF;
  IF NEW.audience_everyone IS NULL OR NEW.audience_everyone NOT IN ('read', 'edit') THEN
    RAISE EXCEPTION 'note.audience_everyone is none of read, edit: %', NEW.audience_everyone
      USING ERRCODE = 'check_violation', CONSTRAINT = 'note_audience';
  END IF;
  own := array_remove(ARRAY[NEW.created_by]::UUID[], NULL);
  -- The principal that stands for every signed-in caller is in no list (#1360).
  IF '00000000-0000-8000-8000-000000000e01'::UUID = ANY (own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)) THEN
    RAISE EXCEPTION 'note names 00000000-0000-8000-8000-000000000e01 in a list or as its owner, which stands for every signed-in caller; set audience to everyone'
      USING ERRCODE = 'check_violation', CONSTRAINT = 'note_audience';
  END IF;
  NEW.effective_audience := CASE NEW.audience
    WHEN 'everyone' THEN ARRAY['00000000-0000-8000-8000-000000000e01'::UUID] || own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    WHEN 'private' THEN own
    WHEN 'named' THEN own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    -- inherit: the parent's, or the owner's with no parent, and the row's
    -- own lists beside them (#1360).
    ELSE CASE WHEN has_parent THEN CASE WHEN parent_audience IS NOT NULL THEN ARRAY(SELECT DISTINCT member FROM unnest(parent_audience || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)) AS member ORDER BY member) END ELSE own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL) END
  END;
  -- edit: whoever holds it, or a later level.
  NEW.effective_edit := CASE
    WHEN NEW.audience = 'everyone' AND NEW.audience_everyone IN ('edit') THEN ARRAY['00000000-0000-8000-8000-000000000e01'::UUID] || own || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    WHEN NEW.audience IN ('everyone', 'named') THEN own || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    WHEN NEW.audience = 'inherit' AND has_parent THEN CASE WHEN parent_edit IS NOT NULL THEN ARRAY(SELECT DISTINCT member FROM unnest(parent_edit || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)) AS member ORDER BY member) END
    WHEN NEW.audience = 'inherit' THEN own || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    ELSE own
  END;
  NEW.effective_agents := NEW.agent_access;
  -- An inherited agent access is the least open of the two.
  IF has_parent AND array_position(ARRAY['followRole', 'readOnly', 'none'], parent_agents) > array_position(ARRAY['followRole', 'readOnly', 'none'], NEW.agent_access) THEN
    NEW.effective_agents := parent_agents;
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_note_audience
  BEFORE INSERT OR UPDATE ON note
  FOR EACH ROW EXECUTE FUNCTION note_audience();

CREATE OR REPLACE FUNCTION page_audience() RETURNS trigger AS $$
DECLARE
  parent_audience UUID[];
  parent_comment UUID[];
  parent_edit UUID[];
  parent_agents TEXT;
  has_parent BOOLEAN := FALSE;
  own UUID[];
BEGIN
  -- The @audience of Page (D156): the row's audience resolved into
  -- effective_audience and effective_agents, whatever writes the row.
  IF NEW.audience IS NULL OR NEW.audience NOT IN ('everyone', 'private', 'named', 'inherit', 'public') THEN
    RAISE EXCEPTION 'page.audience is none of everyone, private, named, inherit, public: %', NEW.audience
      USING ERRCODE = 'check_violation', CONSTRAINT = 'page_audience';
  END IF;
  IF NEW.agent_access IS NULL OR NEW.agent_access NOT IN ('followRole', 'readOnly', 'none') THEN
    RAISE EXCEPTION 'page.agent_access is none of followRole, readOnly, none: %', NEW.agent_access
      USING ERRCODE = 'check_violation', CONSTRAINT = 'page_audience';
  END IF;
  IF NEW.audience_everyone IS NULL OR NEW.audience_everyone NOT IN ('read', 'comment', 'edit') THEN
    RAISE EXCEPTION 'page.audience_everyone is none of read, comment, edit: %', NEW.audience_everyone
      USING ERRCODE = 'check_violation', CONSTRAINT = 'page_audience';
  END IF;
  own := array_remove(ARRAY[NEW.created_by]::UUID[], NULL);
  -- The principal that stands for every signed-in caller is in no list (#1360).
  IF '00000000-0000-8000-8000-000000000e01'::UUID = ANY (own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_comment, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)) THEN
    RAISE EXCEPTION 'page names 00000000-0000-8000-8000-000000000e01 in a list or as its owner, which stands for every signed-in caller; set audience to everyone'
      USING ERRCODE = 'check_violation', CONSTRAINT = 'page_audience';
  END IF;
  IF NEW.audience = 'inherit' AND NEW.parent_id IS NOT NULL THEN
    SELECT p.effective_audience, p.effective_comment, p.effective_edit, p.effective_agents INTO parent_audience, parent_comment, parent_edit, parent_agents
      FROM page p WHERE p."tenant_id" = NEW."tenant_id" AND p.id = NEW.parent_id;
    has_parent := FOUND;
  END IF;
  NEW.effective_audience := CASE NEW.audience
    -- Null is anyone, signed in or not (#1360).
    WHEN 'public' THEN NULL
    WHEN 'everyone' THEN ARRAY['00000000-0000-8000-8000-000000000e01'::UUID] || own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_comment, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    WHEN 'private' THEN own
    WHEN 'named' THEN own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_comment, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    -- inherit: the parent's, or the owner's with no parent, and the row's
    -- own lists beside them (#1360).
    ELSE CASE WHEN has_parent THEN CASE WHEN parent_audience IS NOT NULL THEN ARRAY(SELECT DISTINCT member FROM unnest(parent_audience || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_comment, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)) AS member ORDER BY member) END ELSE own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_comment, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL) END
  END;
  -- comment: whoever holds it, or a later level.
  NEW.effective_comment := CASE
    WHEN NEW.audience IN ('everyone', 'public') AND NEW.audience_everyone IN ('comment', 'edit') THEN ARRAY['00000000-0000-8000-8000-000000000e01'::UUID] || own || array_remove(COALESCE(NEW.audience_comment, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    WHEN NEW.audience IN ('everyone', 'public', 'named') THEN own || array_remove(COALESCE(NEW.audience_comment, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    WHEN NEW.audience = 'inherit' AND has_parent THEN CASE WHEN parent_comment IS NOT NULL THEN ARRAY(SELECT DISTINCT member FROM unnest(parent_comment || array_remove(COALESCE(NEW.audience_comment, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)) AS member ORDER BY member) END
    WHEN NEW.audience = 'inherit' THEN own || array_remove(COALESCE(NEW.audience_comment, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    ELSE own
  END;
  -- edit: whoever holds it, or a later level.
  NEW.effective_edit := CASE
    WHEN NEW.audience IN ('everyone', 'public') AND NEW.audience_everyone IN ('edit') THEN ARRAY['00000000-0000-8000-8000-000000000e01'::UUID] || own || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    WHEN NEW.audience IN ('everyone', 'public', 'named') THEN own || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    WHEN NEW.audience = 'inherit' AND has_parent THEN CASE WHEN parent_edit IS NOT NULL THEN ARRAY(SELECT DISTINCT member FROM unnest(parent_edit || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)) AS member ORDER BY member) END
    WHEN NEW.audience = 'inherit' THEN own || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    ELSE own
  END;
  NEW.effective_agents := NEW.agent_access;
  -- An inherited agent access is the least open of the two.
  IF has_parent AND array_position(ARRAY['followRole', 'readOnly', 'none'], parent_agents) > array_position(ARRAY['followRole', 'readOnly', 'none'], NEW.agent_access) THEN
    NEW.effective_agents := parent_agents;
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_page_audience
  BEFORE INSERT OR UPDATE ON page
  FOR EACH ROW EXECUTE FUNCTION page_audience();

CREATE OR REPLACE FUNCTION page_audience_cascade() RETURNS trigger AS $$
BEGIN
  -- The children that inherit the audience of Page (D156), resolved
  -- again when its own resolved audience changes.
  IF NEW.effective_audience IS DISTINCT FROM OLD.effective_audience OR NEW.effective_comment IS DISTINCT FROM OLD.effective_comment OR NEW.effective_edit IS DISTINCT FROM OLD.effective_edit OR NEW.effective_agents IS DISTINCT FROM OLD.effective_agents THEN
    UPDATE page SET audience = audience WHERE "tenant_id" = NEW."tenant_id" AND parent_id = NEW.id AND audience = 'inherit';
  END IF;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_page_audience_cascade
  AFTER UPDATE ON page
  FOR EACH ROW EXECUTE FUNCTION page_audience_cascade();

-- Create the functions and triggers of references and attachments: a
-- target's delete clears the references to its rows and tells each row
-- that held one, and a file's delete releases the object it named

CREATE OR REPLACE FUNCTION page_references_clear() RETURNS trigger AS $$
BEGIN
  -- The references to the rows of Page a statement deleted (D154),
  -- cleared, and the row that held each told on its cleared queue.
  DELETE FROM page_references AS r USING old_rows AS o WHERE r."tenant_id" = o."tenant_id" AND r.target_table = 'Page' AND r.target_key = o.id::text;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_page_references_clear
  AFTER DELETE ON page
  REFERENCING OLD TABLE AS old_rows FOR EACH STATEMENT EXECUTE FUNCTION page_references_clear();

-- Create the functions and triggers that keep the references a table's
-- documents hold

CREATE OR REPLACE FUNCTION page_references_document() RETURNS trigger AS $$
BEGIN
  -- The rows the documents of a row of Page point at (#1348), kept beside
  -- the references an app adds, under a role of their own.
  WITH found AS MATERIALIZED (
    SELECT DISTINCT holder, tenant, target, key FROM (
    SELECT holder, tenant, target, CASE target
      WHEN 'Page' THEN (SELECT t.id::text FROM page AS t WHERE t.id = named.uuid AND t.tenant_id = named.tenant)
    END AS key FROM (
    SELECT named.*, CASE WHEN named.key ~ '^[0-9A-Fa-f]{8}(-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}$' THEN named.key::uuid WHEN named.key ~ '^[0-9A-Za-z]{1,22}$' THEN (SELECT (lpad(to_hex(mod(div(b.n, 79228162514264337593543950336), 4294967296)::bigint), 8, '0') || lpad(to_hex(mod(div(b.n, 18446744073709551616), 4294967296)::bigint), 8, '0') || lpad(to_hex(mod(div(b.n, 4294967296), 4294967296)::bigint), 8, '0') || lpad(to_hex(mod(div(b.n, 1), 4294967296)::bigint), 8, '0'))::uuid FROM (SELECT sum((strpos('0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz', substr(named.key, i, 1)) - 1) * 62::numeric ^ (length(named.key) - i)) AS n FROM generate_series(1, length(named.key)) AS i) AS b WHERE b.n < 340282366920938463463374607431768211456) END AS uuid FROM (
      SELECT DISTINCT NEW.id AS holder, NEW."tenant_id" AS tenant, coalesce(kind.target, node.v->'attrs'->>'table') AS target, node.v->'attrs'->>kind.attr AS key
      FROM (VALUES (NEW.body), (NEW.aside)) AS doc(v)
      CROSS JOIN LATERAL jsonb_path_query(doc.v, 'strict $.** ? (@.type == "mention" || @.type == "rowLink" || @.type == "PageCard")') AS node(v)
      JOIN (VALUES ('mention', 'key', NULL), ('rowLink', 'key', NULL), ('PageCard', 'page', 'Page')) AS kind(type, attr, target) ON kind.type = node.v->>'type'
    ) AS named
    ) AS named
  ) AS found WHERE key IS NOT NULL
  ), gone AS (
    DELETE FROM page_references AS r WHERE r.page_id = NEW.id AND r.role = '@document'
      AND NOT EXISTS (SELECT 1 FROM found WHERE found.target = r.target_table AND found.key = r.target_key)
  )
  INSERT INTO page_references ("tenant_id", page_id, target_table, target_key, role)
  SELECT tenant, holder, target, key, '@document' FROM found WHERE true
  ON CONFLICT DO NOTHING;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_page_references_document
  AFTER INSERT OR UPDATE OF body, aside ON page
  FOR EACH ROW EXECUTE FUNCTION page_references_document();

-- Create the functions and triggers that keep whom a table's documents
-- mention, and enqueue those a write adds

CREATE OR REPLACE FUNCTION page_mentions() RETURNS trigger AS $$
DECLARE
  mentioned UUID[];
  told UUID[];
  wrote UUID := COALESCE(NEW.updated_by, NEW.created_by);
BEGIN
  -- The people the documents of a row of Page mention (#1348). One the row
  -- did not mention before the write is told, but its writer, and but one
  -- whose mention was taken out within 24 hours.
  SELECT COALESCE(array_agg(found.key::uuid ORDER BY found.key), '{}') INTO mentioned FROM (
    SELECT DISTINCT holder, target, key FROM (
    SELECT holder, target, CASE target
      WHEN 'Person' THEN (SELECT t.id::text FROM person AS t WHERE t.id = named.uuid)
    END AS key FROM (
    SELECT named.*, CASE WHEN named.key ~ '^[0-9A-Fa-f]{8}(-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}$' THEN named.key::uuid WHEN named.key ~ '^[0-9A-Za-z]{1,22}$' THEN (SELECT (lpad(to_hex(mod(div(b.n, 79228162514264337593543950336), 4294967296)::bigint), 8, '0') || lpad(to_hex(mod(div(b.n, 18446744073709551616), 4294967296)::bigint), 8, '0') || lpad(to_hex(mod(div(b.n, 4294967296), 4294967296)::bigint), 8, '0') || lpad(to_hex(mod(div(b.n, 1), 4294967296)::bigint), 8, '0'))::uuid FROM (SELECT sum((strpos('0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz', substr(named.key, i, 1)) - 1) * 62::numeric ^ (length(named.key) - i)) AS n FROM generate_series(1, length(named.key)) AS i) AS b WHERE b.n < 340282366920938463463374607431768211456) END AS uuid FROM (
      SELECT DISTINCT NEW.id AS holder, coalesce(kind.target, node.v->'attrs'->>'table') AS target, node.v->'attrs'->>kind.attr AS key
      FROM (VALUES (NEW.body), (NEW.aside)) AS doc(v)
      CROSS JOIN LATERAL jsonb_path_query(doc.v, 'strict $.** ? (@.type == "mention")') AS node(v)
      JOIN (VALUES ('mention', 'key', NULL)) AS kind(type, attr, target) ON kind.type = node.v->>'type'
    ) AS named
    ) AS named
  ) AS found WHERE key IS NOT NULL
  ) AS found;
  SELECT COALESCE(array_agg(m.id ORDER BY m.id), '{}') INTO told FROM unnest(mentioned) AS m(id)
    WHERE m.id IS DISTINCT FROM wrote AND NOT EXISTS (SELECT 1 FROM page_mentioned_people AS held
      WHERE held."tenant_id" = NEW."tenant_id" AND held.page_id = NEW.id AND held.person = m.id AND (held.removed_at IS NULL OR held.removed_at > CURRENT_TIMESTAMP - INTERVAL '24 hours'));
  DELETE FROM page_mentioned_people WHERE "tenant_id" = NEW."tenant_id" AND page_id = NEW.id AND removed_at <= CURRENT_TIMESTAMP - INTERVAL '24 hours' AND person <> ALL (mentioned);
  UPDATE page_mentioned_people SET removed_at = CURRENT_TIMESTAMP WHERE "tenant_id" = NEW."tenant_id" AND page_id = NEW.id AND removed_at IS NULL AND person <> ALL (mentioned);
  UPDATE page_mentioned_people SET removed_at = NULL, mentioned_at = CURRENT_TIMESTAMP WHERE "tenant_id" = NEW."tenant_id" AND page_id = NEW.id AND removed_at IS NOT NULL AND person = ANY (mentioned);
  INSERT INTO page_mentioned_people ("tenant_id", page_id, person, mentioned_at)
    SELECT NEW."tenant_id", NEW.id, m.id, CURRENT_TIMESTAMP FROM unnest(mentioned) AS m(id)
    ON CONFLICT DO NOTHING;
  IF cardinality(told) > 0 THEN
    INSERT INTO page_mentions_queue ("tenant_id", row_table, row_key, people, writer)
    VALUES (NEW."tenant_id", 'Page', NEW.id::text, told, wrote);
  END IF;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_page_mentions
  AFTER INSERT OR UPDATE OF body, aside ON page
  FOR EACH ROW EXECUTE FUNCTION page_mentions();

-- Create the functions and triggers of the search index: a row's delete
-- deletes its index row, a change of its audience is copied into it, and a
-- change of its text, its conversation or its files enqueues the row

CREATE OR REPLACE FUNCTION page_search() RETURNS trigger AS $$
BEGIN
  -- The search index row of a row of Page (D155): deleted with the row,
  -- its access copied in the writer's transaction, and the row enqueued
  -- for its text to be indexed again when that changed.
  IF TG_OP = 'DELETE' THEN
    DELETE FROM search_index WHERE "tenant_id" = OLD."tenant_id" AND source_table = 'Page' AND source_key = OLD.id::text;
    RETURN NULL;
  END IF;
  IF TG_OP = 'UPDATE' AND OLD.id IS DISTINCT FROM NEW.id THEN
    DELETE FROM search_index WHERE "tenant_id" = OLD."tenant_id" AND source_table = 'Page' AND source_key = OLD.id::text;
  END IF;
  IF NEW.deleted_at IS NOT NULL THEN
    DELETE FROM search_index WHERE "tenant_id" = NEW."tenant_id" AND source_table = 'Page' AND source_key = NEW.id::text;
    RETURN NULL;
  END IF;
  UPDATE search_index SET audience = NEW.effective_audience, agents = NEW.effective_agents
    WHERE "tenant_id" = NEW."tenant_id" AND source_table = 'Page' AND source_key = NEW.id::text
      AND (audience IS DISTINCT FROM NEW.effective_audience OR agents IS DISTINCT FROM NEW.effective_agents);
  IF TG_OP = 'INSERT'
     OR OLD.id IS DISTINCT FROM NEW.id
     OR OLD.deleted_at IS NOT NULL
     OR ROW(OLD.title, OLD.body) IS DISTINCT FROM ROW(NEW.title, NEW.body) THEN
    INSERT INTO search_indexing_queue ("tenant_id", source_table, source_key)
    VALUES (NEW."tenant_id", 'Page', NEW.id::text) ON CONFLICT (tenant_id, source_table, source_key) WHERE state = 'ready' DO NOTHING;
  END IF;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_page_search
  AFTER INSERT OR UPDATE OR DELETE ON page
  FOR EACH ROW EXECUTE FUNCTION page_search();

CREATE OR REPLACE FUNCTION page_comments_messages_search() RETURNS trigger AS $$
BEGIN
  -- The row of Page whose text the write of PageCommentsMessages changed (D155),
  -- enqueued for its index row to be built again.
  IF TG_OP = 'DELETE' THEN
    INSERT INTO search_indexing_queue ("tenant_id", source_table, source_key)
    VALUES (OLD."tenant_id", 'Page', OLD.page_id::text) ON CONFLICT (tenant_id, source_table, source_key) WHERE state = 'ready' DO NOTHING;
    RETURN NULL;
  END IF;
  IF TG_OP = 'INSERT' OR ROW(OLD.body, OLD.state) IS DISTINCT FROM ROW(NEW.body, NEW.state) THEN
    INSERT INTO search_indexing_queue ("tenant_id", source_table, source_key)
    VALUES (NEW."tenant_id", 'Page', NEW.page_id::text) ON CONFLICT (tenant_id, source_table, source_key) WHERE state = 'ready' DO NOTHING;
  END IF;
  IF TG_OP = 'UPDATE' AND OLD.page_id IS DISTINCT FROM NEW.page_id THEN
    INSERT INTO search_indexing_queue ("tenant_id", source_table, source_key)
    VALUES (OLD."tenant_id", 'Page', OLD.page_id::text) ON CONFLICT (tenant_id, source_table, source_key) WHERE state = 'ready' DO NOTHING;
  END IF;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_page_comments_messages_search
  AFTER INSERT OR UPDATE OR DELETE ON page_comments_messages
  FOR EACH ROW EXECUTE FUNCTION page_comments_messages_search();
