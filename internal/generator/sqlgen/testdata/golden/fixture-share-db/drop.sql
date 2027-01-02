-- Drop statements for schema: fixture-share-db
-- This file is auto-generated. Do not edit manually.
-- WARNING: This will drop all tables and data!

-- Drop the triggers and functions of the search index
DROP TRIGGER IF EXISTS trg_page_comments_messages_search ON page_comments_messages;
DROP FUNCTION IF EXISTS page_comments_messages_search();
DROP TRIGGER IF EXISTS trg_page_search ON page;
DROP FUNCTION IF EXISTS page_search();

-- Drop the triggers and functions that keep whom documents mention
DROP TRIGGER IF EXISTS trg_page_mentions ON page;
DROP FUNCTION IF EXISTS page_mentions();

-- Drop the triggers and functions that keep documents' references
DROP TRIGGER IF EXISTS trg_page_references_document ON page;
DROP FUNCTION IF EXISTS page_references_document();

-- Drop the triggers and functions of references and attachments
DROP TRIGGER IF EXISTS trg_page_references_clear ON page;
DROP FUNCTION IF EXISTS page_references_clear();

-- Drop the triggers and functions that keep an @audience table's
-- effective audience
DROP TRIGGER IF EXISTS trg_page_audience_cascade ON page;
DROP FUNCTION IF EXISTS page_audience_cascade();
DROP TRIGGER IF EXISTS trg_board_audience ON board;
DROP FUNCTION IF EXISTS board_audience();
DROP TRIGGER IF EXISTS trg_note_audience ON note;
DROP FUNCTION IF EXISTS note_audience();
DROP TRIGGER IF EXISTS trg_page_audience ON page;
DROP FUNCTION IF EXISTS page_audience();

-- Drop indexes
DROP INDEX IF EXISTS idx_search_indexing_queue_due_at CASCADE;
DROP INDEX IF EXISTS idx_search_indexing_queue_claim_expires_at CASCADE;
DROP INDEX IF EXISTS idx_search_indexing_queue_updated_at CASCADE;
DROP INDEX IF EXISTS uq_search_indexing_queue_ready_key CASCADE;
DROP INDEX IF EXISTS uq_search_indexing_queue_claimed_key CASCADE;
DROP INDEX IF EXISTS idx_page_mentions_queue_due_at CASCADE;
DROP INDEX IF EXISTS idx_page_mentions_queue_claim_expires_at CASCADE;
DROP INDEX IF EXISTS idx_page_mentions_queue_updated_at CASCADE;
DROP INDEX IF EXISTS idx_page_deadline_queue_due_at CASCADE;
DROP INDEX IF EXISTS idx_page_deadline_queue_claim_expires_at CASCADE;
DROP INDEX IF EXISTS idx_page_deadline_queue_updated_at CASCADE;
DROP INDEX IF EXISTS idx_page_deadline_queue_row_key_use_id_name CASCADE;
DROP INDEX IF EXISTS idx_page_deadline_queue_row_key CASCADE;
DROP INDEX IF EXISTS idx_notice_work_queue_due_at CASCADE;
DROP INDEX IF EXISTS idx_notice_work_queue_claim_expires_at CASCADE;
DROP INDEX IF EXISTS idx_notice_work_queue_updated_at CASCADE;
DROP INDEX IF EXISTS uq_workspace_tenant_host_lower CASCADE;
DROP INDEX IF EXISTS idx_user_api_key_user CASCADE;
DROP INDEX IF EXISTS idx_share_link_target CASCADE;
DROP INDEX IF EXISTS idx_session_user CASCADE;
DROP INDEX IF EXISTS uq_search_index_source CASCADE;
DROP INDEX IF EXISTS idx_search_index_words CASCADE;
DROP INDEX IF EXISTS idx_search_index_audience CASCADE;
DROP INDEX IF EXISTS idx_search_index_scope CASCADE;
DROP INDEX IF EXISTS uq_page_references_target_role CASCADE;
DROP INDEX IF EXISTS idx_page_references_target CASCADE;
DROP INDEX IF EXISTS uq_page_mentioned_people_person CASCADE;
DROP INDEX IF EXISTS idx_page_comments_reads_page_subject CASCADE;
DROP INDEX IF EXISTS idx_page_comments_reactions_page_reaction CASCADE;
DROP INDEX IF EXISTS idx_page_comments_messages_page_message CASCADE;
DROP INDEX IF EXISTS idx_page_comments_messages_blocks CASCADE;
DROP INDEX IF EXISTS idx_page_comments_follows_page_follow CASCADE;
DROP INDEX IF EXISTS idx_page_comments_edits_page_edit CASCADE;
DROP INDEX IF EXISTS idx_page_comments_drafts_page_chunk CASCADE;
DROP INDEX IF EXISTS idx_page_comments_deliveries_page_delivery CASCADE;
DROP INDEX IF EXISTS idx_page_parent CASCADE;
DROP INDEX IF EXISTS idx_page_rank CASCADE;
DROP INDEX IF EXISTS idx_page_effective_audience CASCADE;
DROP INDEX IF EXISTS idx_page_effective_comment CASCADE;
DROP INDEX IF EXISTS idx_page_effective_edit CASCADE;
DROP INDEX IF EXISTS idx_oauth_token_grant CASCADE;
DROP INDEX IF EXISTS idx_oauth_grant_user CASCADE;
DROP INDEX IF EXISTS idx_notice_route_event_kind CASCADE;
DROP INDEX IF EXISTS uq_notice_reference CASCADE;
DROP INDEX IF EXISTS uq_notice_event CASCADE;
DROP INDEX IF EXISTS idx_notice_waiting CASCADE;
DROP INDEX IF EXISTS idx_note_effective_audience CASCADE;
DROP INDEX IF EXISTS idx_note_effective_edit CASCADE;
DROP INDEX IF EXISTS uq_member_membership CASCADE;
DROP INDEX IF EXISTS idx_member_user CASCADE;
DROP INDEX IF EXISTS uq_invitation_open CASCADE;
DROP INDEX IF EXISTS idx_invitation_target CASCADE;
DROP INDEX IF EXISTS idx_invitation_email CASCADE;
DROP INDEX IF EXISTS idx_delivery_notice CASCADE;
DROP INDEX IF EXISTS idx_delivery_provider_message CASCADE;
DROP INDEX IF EXISTS idx_delivery_ended CASCADE;
DROP INDEX IF EXISTS idx_board_effective_audience CASCADE;

-- Drop version bump triggers and functions
DROP TRIGGER IF EXISTS trg_page_rank_ends_bump_version ON page_rank_ends;
DROP FUNCTION IF EXISTS page_rank_ends_bump_version();
DROP TRIGGER IF EXISTS trg_page_comments_conversations_bump_version ON page_comments_conversations;
DROP FUNCTION IF EXISTS page_comments_conversations_bump_version();
DROP TRIGGER IF EXISTS trg_page_bump_version ON page;
DROP FUNCTION IF EXISTS page_bump_version();

-- Drop join tables first

-- Drop tables in reverse order (to handle foreign key dependencies)
DROP TABLE IF EXISTS search_indexing_queue CASCADE;
DROP TABLE IF EXISTS page_mentions_queue CASCADE;
DROP TABLE IF EXISTS page_deadline_queue CASCADE;
DROP TABLE IF EXISTS notice_work_queue CASCADE;
DROP TABLE IF EXISTS workspace CASCADE;
DROP TABLE IF EXISTS user_credential CASCADE;
DROP TABLE IF EXISTS user_api_key CASCADE;
DROP TABLE IF EXISTS share_link CASCADE;
DROP TABLE IF EXISTS "session" CASCADE;
DROP TABLE IF EXISTS search_index CASCADE;
DROP TABLE IF EXISTS person CASCADE;
DROP TABLE IF EXISTS page_references CASCADE;
DROP TABLE IF EXISTS page_rank_ends CASCADE;
DROP TABLE IF EXISTS page_mentioned_people CASCADE;
DROP TABLE IF EXISTS page_comments_reads CASCADE;
DROP TABLE IF EXISTS page_comments_reactions CASCADE;
DROP TABLE IF EXISTS page_comments_messages CASCADE;
DROP TABLE IF EXISTS page_comments_follows CASCADE;
DROP TABLE IF EXISTS page_comments_edits CASCADE;
DROP TABLE IF EXISTS page_comments_drafts CASCADE;
DROP TABLE IF EXISTS page_comments_deliveries CASCADE;
DROP TABLE IF EXISTS page_comments_conversations CASCADE;
DROP TABLE IF EXISTS page CASCADE;
DROP TABLE IF EXISTS oauth_token CASCADE;
DROP TABLE IF EXISTS oauth_grant CASCADE;
DROP TABLE IF EXISTS oauth_code CASCADE;
DROP TABLE IF EXISTS oauth_client CASCADE;
DROP TABLE IF EXISTS notice_route CASCADE;
DROP TABLE IF EXISTS notice CASCADE;
DROP TABLE IF EXISTS note CASCADE;
DROP TABLE IF EXISTS member CASCADE;
DROP TABLE IF EXISTS invitation CASCADE;
DROP TABLE IF EXISTS delivery CASCADE;
DROP TABLE IF EXISTS board CASCADE;

-- Note: Extensions are not dropped automatically
-- To drop extensions, run:
-- DROP EXTENSION IF EXISTS pgcrypto CASCADE;
-- DROP EXTENSION IF EXISTS citext CASCADE;
