package namespaces

import (
	"context"
	"fmt"

	types "example.com/schemas/types/go/fixture-comments-api"
)

// TicketCommentsNamespace contains API methods for the ticket-comments namespace.
type TicketCommentsNamespace struct {
	client jsonClient
	// Comments holds the operations of the Comments Ticket implements (D103).
	Comments *TicketCommentsCommentsOperations
}

// NewTicketCommentsNamespace creates a TicketCommentsNamespace.
func NewTicketCommentsNamespace(
	client jsonClient,
) *TicketCommentsNamespace {
	return &TicketCommentsNamespace{
		client:   client,
		Comments: &TicketCommentsCommentsOperations{client: client},
	}
}

// TicketCommentsCommentsOperations holds the operations of the Comments Ticket implements (D103).
//
// Endpoints:
// - DeleteMessage: Deletes a message, a composing one included, which drops its draft: its author may, or a caller holding moderatePermission. The message keeps its id, its place, its author and its thread's replies, and loses its body, blocks, mentions, reactions, pin and the text its edits kept. Requires authentication.
// - Edit: Replaces a posted or interrupted message's body, blocks or mentions, keeping what it held before for listEdits; an edit by its author posts an interrupted message. Its author may, within the config's editWindowMs of its postedAt when it sets one; a caller holding moderatePermission may edit any message, at any time. A ref block not on the message before must name an instance the caller may read, and an attachment not on it before must be one the config's attachments allow; a code block equal to the one at its place before keeps its moves. Acting for the author is not being it: only the author's own subject, or moderatePermission, may edit. Requires authentication.
// - Follow: Follows a thread, so each reply that comes to stand in it records a delivery for the caller and the inbox lists it, or with on false stops. A caller follows each thread it posts in and each it is mentioned in without asking, again after it stopped. Following counts the thread's replies from the latest message of the conversation. Only the caller reads it back, so it appends no event, and a caller who may read the instance may call it. Requires authentication.
// - GetMessage: Reads one message of the conversation, a deleted one included; a composing one's body is its draft so far, from which a reader follows the draft signals. Requires authentication.
// - ListEdits: Lists what a message held before each of its edits, oldest first, one page at a time. Requires authentication.
// - ListMessages: Lists a page of the conversation's top-level messages, or with thread a page of that thread's replies, composing and deleted ones included, a composing one with its draft so far as its body, in ascending id order: the latest page when no anchor is given, the page before or after a message id, or the page around a message of the listing. Each page says where the next older and newer ones start. Requires authentication.
// - ListPinned: Lists the conversation's pinned messages, top-level and replies, in ascending id order, one page at a time. Only a posted or interrupted message is pinned: a deleted one loses its pin, and a composing one cannot take one. Requires authentication.
// - ListReactions: Lists who reacted to a message with an emoji, in the order they reacted, one page at a time. Requires authentication.
// - MarkRead: Moves the caller's read marker past the messages it has read: on the conversation's top-level messages, or with thread on that thread's replies. upTo is the greatest message id the caller has shown; every posted or interrupted message of the listing with an id up to it is read, and a streamed reply that comes to stand later is not. The marker never moves back. Only the caller reads it back, so it appends no event, and a caller who may read the instance may call it. Requires authentication.
// - Pin: Pins a posted or interrupted message, top-level or a reply. Needs pinPermission when the config names one. Requires authentication.
// - Post: Posts a message as the caller: top-level, or a reply in the thread of a top-level message, which may quote a message of that thread. A composing message has no thread to reply in and cannot be quoted. A ref block's instance must be one the caller may read, each block's kind one the config allows, and an attachment's uri scheme, media type and size ones the config's attachments allow. A caller acting for someone records that subject as the message's for. A retry with the clientId of a message the caller posted or began returns that message and posts nothing. With the config's reopenOnReply, a reply reopens its resolved thread. A caller holding the config's importPermission may give postedAt, the time the message was posted at, as an import does; a post that gives it without the permission is refused and posts nothing. Requires authentication.
// - Purge: Removes a message, its edits and its reactions from the conversation, and for a top-level message its whole thread; needs moderatePermission. A purged message's id is not reused, and the copies earlier events hold stay until retention prunes them. Requires authentication.
// - React: Adds the caller's reaction to a posted or interrupted message. A message holds at most 20 distinct emoji. Requires authentication.
// - Reopen: Reopens a resolved thread: its top-level message's author may, or a caller holding resolvePermission. With the config's reopenOnReply, a reply that comes to stand in the thread reopens it too, whoever replies. Requires authentication.
// - Resolve: Resolves the thread of a posted or interrupted top-level message: its author may, or a caller holding resolvePermission. Replies may still be posted in it, and leave it resolved unless the config sets reopenOnReply. A caller holding the config's importPermission may give resolvedAt, the time the thread was resolved at, as an import does; a resolve that gives it without the permission is refused and resolves nothing. Requires authentication.
// - Unpin: Unpins a pinned message. Needs pinPermission when the config names one. Requires authentication.
// - Unreact: Removes the caller's reaction from a posted or interrupted message. Requires authentication.
// - View: Reads what comments computes at a read of the Ticket row, as the caller. Requires authentication.
type TicketCommentsCommentsOperations struct {
	client jsonClient
}

// DeleteMessage Deletes a message, a composing one included, which drops its draft: its author may, or a caller holding moderatePermission. The message keeps its id, its place, its author and its thread's replies, and loses its body, blocks, mentions, reactions, pin and the text its edits kept.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) DeleteMessage(
	ctx context.Context,
	Id string,
	input types.TicketCommentsDeleteMessageInput,
) (types.TicketCommentsCommentMessage, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/delete-message", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsCommentMessage
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsCommentMessage
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsCommentMessage
		return zero, err
	}
	return out, nil
}

// Edit Replaces a posted or interrupted message's body, blocks or mentions, keeping what it held before for listEdits; an edit by its author posts an interrupted message. Its author may, within the config's editWindowMs of its postedAt when it sets one; a caller holding moderatePermission may edit any message, at any time. A ref block not on the message before must name an instance the caller may read, and an attachment not on it before must be one the config's attachments allow; a code block equal to the one at its place before keeps its moves. Acting for the author is not being it: only the author's own subject, or moderatePermission, may edit.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) Edit(
	ctx context.Context,
	Id string,
	input types.TicketCommentsEditInput,
) (types.TicketCommentsCommentMessage, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/edit", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsCommentMessage
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsCommentMessage
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsCommentMessage
		return zero, err
	}
	return out, nil
}

// Follow Follows a thread, so each reply that comes to stand in it records a delivery for the caller and the inbox lists it, or with on false stops. A caller follows each thread it posts in and each it is mentioned in without asking, again after it stopped. Following counts the thread's replies from the latest message of the conversation. Only the caller reads it back, so it appends no event, and a caller who may read the instance may call it.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) Follow(
	ctx context.Context,
	Id string,
	input types.TicketCommentsFollowInput,
) (types.TicketCommentsFollowResult, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/follow", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsFollowResult
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsFollowResult
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsFollowResult
		return zero, err
	}
	return out, nil
}

// GetMessage Reads one message of the conversation, a deleted one included; a composing one's body is its draft so far, from which a reader follows the draft signals.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) GetMessage(
	ctx context.Context,
	Id string,
	input types.TicketCommentsGetMessageInput,
) (types.TicketCommentsCommentMessage, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/get-message", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsCommentMessage
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsCommentMessage
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsCommentMessage
		return zero, err
	}
	return out, nil
}

// ListEdits Lists what a message held before each of its edits, oldest first, one page at a time.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) ListEdits(
	ctx context.Context,
	Id string,
	input types.TicketCommentsListEditsInput,
) (types.TicketCommentsListEditsResult, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/list-edits", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsListEditsResult
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsListEditsResult
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsListEditsResult
		return zero, err
	}
	return out, nil
}

// ListMessages Lists a page of the conversation's top-level messages, or with thread a page of that thread's replies, composing and deleted ones included, a composing one with its draft so far as its body, in ascending id order: the latest page when no anchor is given, the page before or after a message id, or the page around a message of the listing. Each page says where the next older and newer ones start.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) ListMessages(
	ctx context.Context,
	Id string,
	input types.TicketCommentsListMessagesInput,
) (types.TicketCommentsListMessagesResult, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/list-messages", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsListMessagesResult
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsListMessagesResult
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsListMessagesResult
		return zero, err
	}
	return out, nil
}

// ListPinned Lists the conversation's pinned messages, top-level and replies, in ascending id order, one page at a time. Only a posted or interrupted message is pinned: a deleted one loses its pin, and a composing one cannot take one.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) ListPinned(
	ctx context.Context,
	Id string,
	input types.TicketCommentsListPinnedInput,
) (types.TicketCommentsListPinnedResult, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/list-pinned", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsListPinnedResult
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsListPinnedResult
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsListPinnedResult
		return zero, err
	}
	return out, nil
}

// ListReactions Lists who reacted to a message with an emoji, in the order they reacted, one page at a time.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) ListReactions(
	ctx context.Context,
	Id string,
	input types.TicketCommentsListReactionsInput,
) (types.TicketCommentsListReactionsResult, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/list-reactions", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsListReactionsResult
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsListReactionsResult
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsListReactionsResult
		return zero, err
	}
	return out, nil
}

// MarkRead Moves the caller's read marker past the messages it has read: on the conversation's top-level messages, or with thread on that thread's replies. upTo is the greatest message id the caller has shown; every posted or interrupted message of the listing with an id up to it is read, and a streamed reply that comes to stand later is not. The marker never moves back. Only the caller reads it back, so it appends no event, and a caller who may read the instance may call it.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) MarkRead(
	ctx context.Context,
	Id string,
	input types.TicketCommentsMarkReadInput,
) (types.TicketCommentsMarkReadResult, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/mark-read", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsMarkReadResult
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsMarkReadResult
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsMarkReadResult
		return zero, err
	}
	return out, nil
}

// Pin Pins a posted or interrupted message, top-level or a reply. Needs pinPermission when the config names one.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) Pin(
	ctx context.Context,
	Id string,
	input types.TicketCommentsPinInput,
) (types.TicketCommentsCommentMessage, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/pin", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsCommentMessage
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsCommentMessage
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsCommentMessage
		return zero, err
	}
	return out, nil
}

// Post Posts a message as the caller: top-level, or a reply in the thread of a top-level message, which may quote a message of that thread. A composing message has no thread to reply in and cannot be quoted. A ref block's instance must be one the caller may read, each block's kind one the config allows, and an attachment's uri scheme, media type and size ones the config's attachments allow. A caller acting for someone records that subject as the message's for. A retry with the clientId of a message the caller posted or began returns that message and posts nothing. With the config's reopenOnReply, a reply reopens its resolved thread. A caller holding the config's importPermission may give postedAt, the time the message was posted at, as an import does; a post that gives it without the permission is refused and posts nothing.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) Post(
	ctx context.Context,
	Id string,
	input types.TicketCommentsPostInput,
) (types.TicketCommentsCommentMessage, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/post", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsCommentMessage
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsCommentMessage
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsCommentMessage
		return zero, err
	}
	return out, nil
}

// Purge Removes a message, its edits and its reactions from the conversation, and for a top-level message its whole thread; needs moderatePermission. A purged message's id is not reused, and the copies earlier events hold stay until retention prunes them.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) Purge(
	ctx context.Context,
	Id string,
	input types.TicketCommentsPurgeInput,
) (types.TicketCommentsPurgeResult, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/purge", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsPurgeResult
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsPurgeResult
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsPurgeResult
		return zero, err
	}
	return out, nil
}

// React Adds the caller's reaction to a posted or interrupted message. A message holds at most 20 distinct emoji.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) React(
	ctx context.Context,
	Id string,
	input types.TicketCommentsReactInput,
) (types.TicketCommentsCommentMessage, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/react", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsCommentMessage
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsCommentMessage
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsCommentMessage
		return zero, err
	}
	return out, nil
}

// Reopen Reopens a resolved thread: its top-level message's author may, or a caller holding resolvePermission. With the config's reopenOnReply, a reply that comes to stand in the thread reopens it too, whoever replies.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) Reopen(
	ctx context.Context,
	Id string,
	input types.TicketCommentsReopenInput,
) (types.TicketCommentsCommentMessage, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/reopen", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsCommentMessage
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsCommentMessage
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsCommentMessage
		return zero, err
	}
	return out, nil
}

// Resolve Resolves the thread of a posted or interrupted top-level message: its author may, or a caller holding resolvePermission. Replies may still be posted in it, and leave it resolved unless the config sets reopenOnReply. A caller holding the config's importPermission may give resolvedAt, the time the thread was resolved at, as an import does; a resolve that gives it without the permission is refused and resolves nothing.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) Resolve(
	ctx context.Context,
	Id string,
	input types.TicketCommentsResolveInput,
) (types.TicketCommentsCommentMessage, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/resolve", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsCommentMessage
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsCommentMessage
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsCommentMessage
		return zero, err
	}
	return out, nil
}

// Unpin Unpins a pinned message. Needs pinPermission when the config names one.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) Unpin(
	ctx context.Context,
	Id string,
	input types.TicketCommentsUnpinInput,
) (types.TicketCommentsCommentMessage, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/unpin", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsCommentMessage
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsCommentMessage
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsCommentMessage
		return zero, err
	}
	return out, nil
}

// Unreact Removes the caller's reaction from a posted or interrupted message.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) Unreact(
	ctx context.Context,
	Id string,
	input types.TicketCommentsUnreactInput,
) (types.TicketCommentsCommentMessage, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/unreact", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketCommentsCommentMessage
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketCommentsCommentMessage
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsCommentMessage
		return zero, err
	}
	return out, nil
}

// View Reads what comments computes at a read of the Ticket row, as the caller.
// Requires authentication.
func (n *TicketCommentsCommentsOperations) View(
	ctx context.Context,
	Id string,
) (types.TicketCommentsViewResult, error) {
	path := fmt.Sprintf("/api/ticket/%v/comments/view", pathSegment(Id))

	var requestBody any
	var out types.TicketCommentsViewResult
	if err := n.client.DoJSON(
		ctx,
		"GET",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketCommentsViewResult
		return zero, err
	}
	return out, nil
}
