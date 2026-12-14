package sdk

import (
	"example.com/schemas/sdk/go/fixture-comments-api/namespaces"
	"fmt"
)

// FixtureCommentsApiSDK is the root client for fixture-comments-api endpoints.
type FixtureCommentsApiSDK struct {
	client *HTTPClient
	// TicketCommentsNamespace exposes ticket-comments namespace operations.
	//
	// Endpoints:
	// - Comments.DeleteMessage: Deletes a message, a composing one included, which drops its draft: its author may, or a caller holding moderatePermission. The message keeps its id, its place, its author and its thread's replies, and loses its body, blocks, mentions, reactions, pin and the text its edits kept. Requires authentication.
	// - Comments.Edit: Replaces a posted or interrupted message's body, blocks or mentions, keeping what it held before for listEdits; an edit by its author posts an interrupted message. Its author may, within the config's editWindowMs of its postedAt when it sets one; a caller holding moderatePermission may edit any message, at any time. A ref block not on the message before must name an instance the caller may read, and an attachment not on it before must be one the config's attachments allow; a code block equal to the one at its place before keeps its moves. Acting for the author is not being it: only the author's own subject, or moderatePermission, may edit. Requires authentication.
	// - Comments.Follow: Follows a thread, so each reply that comes to stand in it records a delivery for the caller and the inbox lists it, or with on false stops. A caller follows each thread it posts in and each it is mentioned in without asking, again after it stopped. Following counts the thread's replies from the latest message of the conversation. Only the caller reads it back, so it appends no event, and a caller who may read the instance may call it. Requires authentication.
	// - Comments.GetMessage: Reads one message of the conversation, a deleted one included; a composing one's body is its draft so far, from which a reader follows the draft signals. Requires authentication.
	// - Comments.ListEdits: Lists what a message held before each of its edits, oldest first, one page at a time. Requires authentication.
	// - Comments.ListMessages: Lists a page of the conversation's top-level messages, or with thread a page of that thread's replies, composing and deleted ones included, a composing one with its draft so far as its body, in ascending id order: the latest page when no anchor is given, the page before or after a message id, or the page around a message of the listing. Each page says where the next older and newer ones start. Requires authentication.
	// - Comments.ListPinned: Lists the conversation's pinned messages, top-level and replies, in ascending id order, one page at a time. Only a posted or interrupted message is pinned: a deleted one loses its pin, and a composing one cannot take one. Requires authentication.
	// - Comments.ListReactions: Lists who reacted to a message with an emoji, in the order they reacted, one page at a time. Requires authentication.
	// - Comments.MarkRead: Moves the caller's read marker past the messages it has read: on the conversation's top-level messages, or with thread on that thread's replies. upTo is the greatest message id the caller has shown; every posted or interrupted message of the listing with an id up to it is read, and a streamed reply that comes to stand later is not. The marker never moves back. Only the caller reads it back, so it appends no event, and a caller who may read the instance may call it. Requires authentication.
	// - Comments.Pin: Pins a posted or interrupted message, top-level or a reply. Needs pinPermission when the config names one. Requires authentication.
	// - Comments.Post: Posts a message as the caller: top-level, or a reply in the thread of a top-level message, which may quote a message of that thread. A composing message has no thread to reply in and cannot be quoted. A ref block's instance must be one the caller may read, each block's kind one the config allows, and an attachment's uri scheme, media type and size ones the config's attachments allow. A caller acting for someone records that subject as the message's for. A retry with the clientId of a message the caller posted or began returns that message and posts nothing. With the config's reopenOnReply, a reply reopens its resolved thread. A caller holding the config's importPermission may give postedAt, the time the message was posted at, as an import does; a post that gives it without the permission is refused and posts nothing. Requires authentication.
	// - Comments.Purge: Removes a message, its edits and its reactions from the conversation, and for a top-level message its whole thread; needs moderatePermission. A purged message's id is not reused, and the copies earlier events hold stay until retention prunes them. Requires authentication.
	// - Comments.React: Adds the caller's reaction to a posted or interrupted message. A message holds at most 20 distinct emoji. Requires authentication.
	// - Comments.Reopen: Reopens a resolved thread: its top-level message's author may, or a caller holding resolvePermission. With the config's reopenOnReply, a reply that comes to stand in the thread reopens it too, whoever replies. Requires authentication.
	// - Comments.Resolve: Resolves the thread of a posted or interrupted top-level message: its author may, or a caller holding resolvePermission. Replies may still be posted in it, and leave it resolved unless the config sets reopenOnReply. A caller holding the config's importPermission may give resolvedAt, the time the thread was resolved at, as an import does; a resolve that gives it without the permission is refused and resolves nothing. Requires authentication.
	// - Comments.Unpin: Unpins a pinned message. Needs pinPermission when the config names one. Requires authentication.
	// - Comments.Unreact: Removes the caller's reaction from a posted or interrupted message. Requires authentication.
	// - Comments.View: Reads what comments computes at a read of the Ticket row, as the caller. Requires authentication.
	TicketCommentsNamespace *namespaces.TicketCommentsNamespace
}

// New creates a new FixtureCommentsApiSDK.
func New(config SDKConfig) (*FixtureCommentsApiSDK, error) {
	if config.BaseURL == "" {
		return nil, fmt.Errorf("base URL is required")
	}

	client, err := NewHTTPClient(config)
	if err != nil {
		return nil, fmt.Errorf("create HTTP client: %w", err)
	}
	sdk := &FixtureCommentsApiSDK{
		client:                  client,
		TicketCommentsNamespace: namespaces.NewTicketCommentsNamespace(client),
	}
	return sdk, nil
}

// SetToken sets the static auth token used by the SDK client.
func (s *FixtureCommentsApiSDK) SetToken(token string) {
	s.client.SetToken(token)
}

// ClearToken removes the static auth token used by the SDK client.
func (s *FixtureCommentsApiSDK) ClearToken() {
	s.client.ClearToken()
}

// SetPublicEncryptionKey sets the default key for encrypted requests.
func (s *FixtureCommentsApiSDK) SetPublicEncryptionKey(key *PublicEncryptionKey) {
	s.client.SetPublicEncryptionKey(key)
}
